package proxy

import (
	"errors"
	"fmt"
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

// closeWait is how long the end of a session may take: delivering the close
// frame and what came before it, and the answer to it.
const closeWait = 2 * time.Second

var errUpstreamGone = errors.New("upstream write failed")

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

	// Buffered so its 4 senders never block: 2 pipes, closeWait timer, pings
	errCh := make(chan error, 4)

	// pipe streams each message from src to dst without buffering or parsing it.
	pipe := func(src, dst *websocket.Conn, direction string) error {
		fail := func(what string, err error) error {
			p.logger.Debug(direction+" "+what+" error",
				"error", err,
				"target_url", p.targetURL)
			return err
		}
		for {
			mt, reader, err := src.NextReader()
			if err == nil {
				err = src.SetReadDeadline(time.Now().Add(readTimeout))
			}
			if err != nil {
				return fail("read", err)
			}
			writer, err := dst.NextWriter(mt)
			if err != nil {
				return fail("write", err)
			}
			if _, err := io.Copy(writer, reader); err != nil {
				// writer is left open: closing it would pass the part off as a whole message
				return fail("copy", err)
			}
			if err := writer.Close(); err != nil {
				return fail("close", err)
			}
		}
	}

	go func() { errCh <- pipe(targetConn, clientConn, "target->client") }()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		_ = pipe(clientConn, targetConn, "client->target") // logged there
		// If it is upstream that failed, the other pipe still delivers what it
		// sent, for closeWait at most. Meanwhile the client's messages are read and
		// dropped: closing with some unread resets the connection, and the client
		// loses what it hasn't received yet
		time.AfterFunc(closeWait, func() { errCh <- errUpstreamGone })
		var err error
		for err == nil {
			_, _, err = clientConn.NextReader() // fails at once if the client is gone
		}
		errCh <- fmt.Errorf("client: %v", err) //nolint:errorlint // its close frame isn't one to forward
	}()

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
			for _, c := range []*websocket.Conn{clientConn, targetConn} {
				err := c.WriteControl(websocket.PingMessage, nil, deadline)
				if errors.Is(err, websocket.ErrCloseSent) {
					return // closing: the pipes end the session
				}
				if err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	var reason error
	select {
	case reason = <-errCh:
	case <-kill:
		reason = &websocket.CloseError{Code: websocket.CloseServiceRestart, Text: "provider unhealthy, reconnect"}
	}
	// Forward upstream's close frame to the client as is. gorilla reports a dropped
	// connection as 1006, which is never sent: the client sees a drop too
	if ce, ok := errors.AsType[*websocket.CloseError](reason); ok && ce.Code != websocket.CloseAbnormalClosure {
		err := clientConn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(ce.Code, ce.Text), time.Now().Add(closeWait))
		targetConn.Close() // ends a write to it that blocks the client's pipe
		if err == nil {
			select {
			case <-clientDone: // it answered
			case <-time.After(closeWait):
			}
		}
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
