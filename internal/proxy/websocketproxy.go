package proxy

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const bufferSize = 16384

// defaultPingInterval is how often both sides of a proxied WebSocket are pinged.
const defaultPingInterval = 15 * time.Second

var upgrader = websocket.Upgrader{
	ReadBufferSize:  bufferSize,
	WriteBufferSize: bufferSize,
	// CheckOrigin unset: a request from a page of another site is refused
}

// WebSocketProxy pipes a client WebSocket to a dedicated upstream connection.
// Subscriptions live on that upstream connection and end with it.
type WebSocketProxy struct {
	targetURL    string
	logger       *slog.Logger
	timeout      time.Duration // Timeout for connection attempts and pings
	pingInterval time.Duration // defaultPingInterval; per instance so tests can shorten it

	mu       sync.Mutex
	sessions map[chan struct{}]struct{} // open sessions; closing a channel ends its session
}

func NewWebSocketProxy(targetURL string, timeout time.Duration, logger *slog.Logger) *WebSocketProxy {
	return &WebSocketProxy{
		targetURL:    targetURL,
		logger:       logger,
		timeout:      timeout,
		pingInterval: defaultPingInterval,
		sessions:     make(map[chan struct{}]struct{}),
	}
}

// CloseSessions ends every open session, telling clients to reconnect (close
// code 1012, service restart) so they are routed to a healthy provider. A
// taint only steers new connections; without this, long-lived subscribers
// would stay on a lagging or wrong-chain provider indefinitely.
func (p *WebSocketProxy) CloseSessions() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.sessions)
	for kill := range p.sessions {
		close(kill)
		delete(p.sessions, kill)
	}
	return n
}

func (p *WebSocketProxy) register() chan struct{} {
	kill := make(chan struct{})
	p.mu.Lock()
	p.sessions[kill] = struct{}{}
	p.mu.Unlock()
	return kill
}

func (p *WebSocketProxy) unregister(kill chan struct{}) {
	p.mu.Lock()
	delete(p.sessions, kill) // no-op if CloseSessions already removed it
	p.mu.Unlock()
}

// serve upgrades the client and pipes it to the already-dialed upstream
// connection, which it takes ownership of.
func (p *WebSocketProxy) serve(w http.ResponseWriter, r *http.Request, targetConn *websocket.Conn) {
	defer targetConn.Close()
	clientConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		p.logger.Error("websocket upgrade failed", "error", err)
		return
	}
	defer clientConn.Close()
	kill := p.register()
	defer p.unregister(kill)

	// Detect dead peers: pings go out every p.pingInterval, and each pong or message
	// pushes the read deadline out. A peer silent for longer than readTimeout is
	// dropped instead of leaving the other side waiting forever.
	readTimeout := 2*p.pingInterval + p.timeout
	for _, c := range []*websocket.Conn{clientConn, targetConn} {
		_ = c.SetReadDeadline(time.Now().Add(readTimeout))
		c.SetPongHandler(func(string) error {
			return c.SetReadDeadline(time.Now().Add(readTimeout))
		})
	}

	// Buffer of 3 to handle errors from 2 pipes + ping goroutine without blocking
	errCh := make(chan error, 3)

	// pipe streams each message from src to dst without buffering or parsing it.
	pipe := func(src, dst *websocket.Conn, direction string) {
		fail := func(what string, err error) {
			p.logger.Debug(direction+" "+what+" error",
				"error", err,
				"target_url", p.targetURL)
			errCh <- err
		}
		for {
			mt, reader, err := src.NextReader()
			if err == nil {
				err = src.SetReadDeadline(time.Now().Add(readTimeout))
			}
			if err != nil {
				fail("read", err)
				return
			}
			writer, err := dst.NextWriter(mt)
			if err != nil {
				fail("write", err)
				return
			}
			if _, err := io.Copy(writer, reader); err != nil {
				writer.Close()
				fail("copy", err)
				return
			}
			if err := writer.Close(); err != nil {
				fail("close", err)
				return
			}
		}
	}

	go pipe(clientConn, targetConn, "client->target")
	go pipe(targetConn, clientConn, "target->client")

	// Periodic ping to keep both connections alive; stops when serve returns
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(p.pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}
			deadline := time.Now().Add(p.timeout)
			if err := clientConn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				errCh <- err
				return
			}
			if err := targetConn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				errCh <- err
				return
			}
		}
	}()

	var reason error
	select {
	case reason = <-errCh:
	case <-kill:
		reason = &websocket.CloseError{Code: websocket.CloseServiceRestart, Text: "provider unhealthy, reconnect"}
	}
	// Forward upstream's close frame to the client as is (the client's own was
	// already answered: this write is refused then). gorilla reports a dropped
	// connection as 1006, which is never sent: the client sees a drop too
	if ce, ok := errors.AsType[*websocket.CloseError](reason); ok && ce.Code != websocket.CloseAbnormalClosure {
		_ = clientConn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(ce.Code, ce.Text), time.Now().Add(2*time.Second))
	}
	clientConn.Close()
	targetConn.Close()
	p.logger.Debug("websocket proxy terminated",
		"reason", reason,
		"target_url", p.targetURL)
}

// createNewConnection dials a new upstream WebSocket connection.
func (p *WebSocketProxy) createNewConnection() (*websocket.Conn, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout:  p.timeout,
		ReadBufferSize:    bufferSize,
		WriteBufferSize:   bufferSize,
		EnableCompression: true,
	}

	conn, resp, err := dialer.Dial(p.targetURL, nil)
	if resp != nil {
		_ = resp.Body.Close() // handshake response: nothing to read
	}
	if err != nil {
		err = dialError(err, resp)
		p.logger.Error("failed to create new connection", "error", err)
		return nil, err
	}
	return conn, nil
}
