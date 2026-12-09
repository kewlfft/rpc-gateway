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

// upstreamCloseInfo contains error and whether it's a graceful close from upstream
type upstreamCloseInfo struct {
	err             error
	isGracefulClose bool
}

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
	errCh := make(chan upstreamCloseInfo, 3)

	// pipe streams each message from src to dst without buffering or parsing it.
	pipe := func(src, dst *websocket.Conn, direction string) {
		fail := func(what string, err error, graceful bool) {
			p.logger.Debug(direction+" "+what+" error",
				"error", err,
				"target_url", p.targetURL,
				"is_close", graceful)
			errCh <- upstreamCloseInfo{err: err, isGracefulClose: graceful}
		}
		for {
			mt, reader, err := src.NextReader()
			if err == nil {
				err = src.SetReadDeadline(time.Now().Add(readTimeout))
			}
			if err != nil {
				// A close frame from upstream is a graceful close to forward to the client
				// (IsCloseError with no codes always returns false, so check the type)
				_, isClose := errors.AsType[*websocket.CloseError](err)
				fail("read", err, direction == "target->client" && isClose)
				return
			}
			writer, err := dst.NextWriter(mt)
			if err != nil {
				fail("write", err, false)
				return
			}
			if _, err := io.Copy(writer, reader); err != nil {
				writer.Close()
				fail("copy", err, false)
				return
			}
			if err := writer.Close(); err != nil {
				fail("close", err, false)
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
				errCh <- upstreamCloseInfo{err: err, isGracefulClose: false}
				return
			}
			if err := targetConn.WriteControl(websocket.PingMessage, nil, deadline); err != nil {
				errCh <- upstreamCloseInfo{err: err, isGracefulClose: false}
				return
			}
		}
	}()

	var closeInfo upstreamCloseInfo
	select {
	case closeInfo = <-errCh:
	case <-kill:
		closeInfo = upstreamCloseInfo{err: errors.New("provider unhealthy")}
		_ = clientConn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseServiceRestart, "provider unhealthy, reconnect"), time.Now().Add(2*time.Second))
	}
	// If upstream closed gracefully, forward a close frame to the client
	if closeInfo.isGracefulClose {
		_ = clientConn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(2*time.Second))
	}
	clientConn.Close()
	targetConn.Close()
	p.logger.Debug("websocket proxy terminated",
		"reason", closeInfo.err,
		"target_url", p.targetURL,
		"graceful_close", closeInfo.isGracefulClose)
}

// createNewConnection dials a new upstream WebSocket connection, or returns nil on failure.
func (p *WebSocketProxy) createNewConnection() *websocket.Conn {
	dialer := websocket.Dialer{
		HandshakeTimeout:  p.timeout,
		ReadBufferSize:    bufferSize,
		WriteBufferSize:   bufferSize,
		EnableCompression: true,
	}

	conn, resp, err := dialer.Dial(p.targetURL, nil)
	if err != nil {
		// The status (e.g. 403 IP blocked, 429 rate limited) says why a handshake failed
		status := 0
		if resp != nil {
			status = resp.StatusCode
			_ = resp.Body.Close()
		}
		p.logger.Error("failed to create new connection", "error", err, "status", status)
		return nil
	}
	return conn
}
