package proxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWebSocketProxy_PipesBothWaysAndForwardsClose checks that messages pass through
// unchanged in both directions (text and binary) and that a graceful upstream close
// reaches the client as a normal close frame.
func TestWebSocketProxy_PipesBothWaysAndForwardsClose(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if string(msg) == "bye" {
				_ = conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				return
			}
			// Echo, then push an unsolicited notification
			_ = conn.WriteMessage(mt, msg)
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0x1","result":{"number":"0x1"}}}`))
		}
	}))
	defer upstream.Close()

	gateway := wsGateway(t, upstream.URL)

	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	expect := func(wantType int, want string) {
		t.Helper()
		mt, msg, err := client.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if mt != wantType || string(msg) != want {
			t.Fatalf("got type %d %q, want type %d %q", mt, msg, wantType, want)
		}
	}
	notification := `{"jsonrpc":"2.0","method":"eth_subscription","params":{"subscription":"0x1","result":{"number":"0x1"}}}`

	req := `{"jsonrpc":"2.0","id":1,"method":"eth_subscribe","params":["newHeads"]}`
	if err := client.WriteMessage(websocket.TextMessage, []byte(req)); err != nil {
		t.Fatal(err)
	}
	expect(websocket.TextMessage, req)
	expect(websocket.TextMessage, notification)

	bin := []byte{0x00, 0xff, 0x10}
	if err := client.WriteMessage(websocket.BinaryMessage, bin); err != nil {
		t.Fatal(err)
	}
	expect(websocket.BinaryMessage, string(bin))
	expect(websocket.TextMessage, notification)

	if err := client.WriteMessage(websocket.TextMessage, []byte("bye")); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err = client.ReadMessage()
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("expected normal close from upstream, got %v", err)
	}
}

// Upstream's close code and reason reach the client; a dropped connection
// reaches it as a drop (1006), not as a normal close.
func TestWebSocketForwardsCloseCode(t *testing.T) {
	for name, tc := range map[string]struct {
		frame []byte // nil: drop the connection
		code  int
		text  string
	}{
		"restart":  {websocket.FormatCloseMessage(1012, "restarting"), 1012, "restarting"},
		"app code": {websocket.FormatCloseMessage(4001, "quota"), 4001, "quota"},
		"no code":  {[]byte{}, 1005, ""},
		"drop":     {nil, 1006, io.ErrUnexpectedEOF.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if tc.frame != nil {
					_ = conn.WriteControl(websocket.CloseMessage, tc.frame, time.Now().Add(time.Second))
				}
			}))
			defer up.Close()
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsGateway(t, up.URL).URL, "http"), nil)
			require.NoError(t, err)
			defer client.Close()
			_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
			_, _, err = client.ReadMessage()
			assert.Equal(t, &websocket.CloseError{Code: tc.code, Text: tc.text}, err)
		})
	}
}

// A 429 on a live WebSocket dial gets the probed rate-limit taint, for as long
// as the provider asks.
func TestWebSocketDial429GetsRateLimitTaint(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer up.Close()
	p := newTestProxy(t, "", NodeProviderConfig{Name: "p", Connection: ConnectionConfig{
		WebSocket: WebSocketConnection{URL: "ws" + strings.TrimPrefix(up.URL, "http")},
	}})
	gw := httptest.NewServer(p)
	defer gw.Close()
	_, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
	require.Error(t, err)
	hc := p.targets[0].wsChecker
	hc.mu.Lock()
	defer hc.mu.Unlock()
	assert.True(t, hc.taint.cfg.Probe)
	assert.Equal(t, 45*time.Second, hc.taint.waitTime)
}

// Whatever the upstream sent before its close frame, and the frame itself,
// reach a client that is still sending: closing with its data unread would
// reset the connection and discard what it hasn't received yet.
func TestWebSocketCloseKeepsTail(t *testing.T) {
	const messages = 1500
	payload := bytes.Repeat([]byte("x"), 1024)
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		go func() {
			for range messages {
				_ = conn.WriteMessage(websocket.TextMessage, payload)
			}
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(4001, "bye"), time.Now().Add(time.Minute))
		}()
		for { // until the close is answered
			if _, _, err := conn.NextReader(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(upstream.Close)
	gw := wsGateway(t, upstream.URL)

	for range 10 {
		client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
		require.NoError(t, err)
		go func() {
			for client.WriteMessage(websocket.TextMessage, payload) == nil {
			}
		}()
		got := 0
		for err == nil {
			if _, _, err = client.ReadMessage(); err == nil {
				got++
				if got%100 == 0 {
					time.Sleep(time.Millisecond) // reads slower than the upstream sends
				}
			}
		}
		_ = client.Close()
		assert.Equal(t, messages, got)
		assert.True(t, websocket.IsCloseError(err, 4001), "%v", err)
	}
}

// A client that never answers the close frame doesn't keep the session open.
func TestWebSocketCloseUnansweredEnds(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
			_, _, _ = conn.NextReader()
			_ = conn.Close()
		}
	}))
	t.Cleanup(upstream.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsGateway(t, upstream.URL).URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	start := time.Now()
	_, err = io.Copy(io.Discard, client.UnderlyingConn()) // raw: no close reply
	assert.NoError(t, err)
	assert.Less(t, time.Since(start), 2*closeWait)
}

// A message upstream doesn't finish never reaches the client as a whole one.
func TestWebSocketTruncatedMessageIsNotDelivered(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			writer, _ := conn.NextWriter(websocket.TextMessage)
			_, _ = writer.Write(make([]byte, 100<<10)) // over the buffer: sent as a first fragment
			_ = conn.Close()
		}
	}))
	t.Cleanup(upstream.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsGateway(t, upstream.URL).URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	_, _, err = client.ReadMessage()
	assert.Error(t, err)
}

// A session whose client stopped reading, with a large message blocked towards
// it, still ends soon after the client closes, or upstream refuses a write.
func TestWebSocketBlockedClientSessionEnds(t *testing.T) {
	t.Parallel()
	for name, limit := range map[string]time.Duration{"client closes": 2 * time.Second, "upstream fails": closeWait + time.Second} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ended := make(chan time.Time, 1)
			upgrader := websocket.Upgrader{}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
					_ = conn.WriteMessage(websocket.BinaryMessage, make([]byte, 64<<20)) // blocks until the session ends
					_ = conn.Close()
				}
			}))
			t.Cleanup(upstream.Close)
			p := NewWebSocketProxy("ws"+strings.TrimPrefix(upstream.URL, "http"), time.Second, quietLogger)
			gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target, err := p.createNewConnection()
				if err != nil {
					return
				}
				if name == "upstream fails" {
					_ = target.SetWriteDeadline(time.Now().Add(-time.Second))
				}
				p.serve(w, r, target)
				ended <- time.Now()
			}))
			t.Cleanup(gw.Close)
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
			require.NoError(t, err)
			defer client.Close()
			time.Sleep(300 * time.Millisecond) // the message is under way and blocked
			start := time.Now()
			if name == "client closes" {
				err = client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second))
			} else {
				err = client.WriteMessage(websocket.TextMessage, []byte("{}"))
			}
			require.NoError(t, err)
			select {
			case end := <-ended:
				assert.Less(t, end.Sub(start), limit)
			case <-time.After(8 * time.Second):
				t.Error("session still open")
			}
		})
	}
}

// A client that pauses reading for longer than the timeout, with data blocked
// towards it, keeps its session.
func TestWebSocketClientMayPause(t *testing.T) {
	t.Parallel()
	const size = 64 << 20 // more than the sockets' buffers hold
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			_ = conn.WriteMessage(websocket.BinaryMessage, make([]byte, size))
			_, _, _ = conn.ReadMessage()
			_ = conn.Close()
		}
	}))
	t.Cleanup(upstream.Close)
	p := NewWebSocketProxy("ws"+strings.TrimPrefix(upstream.URL, "http"), 100*time.Millisecond, quietLogger)
	p.pingInterval = time.Second
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if target, err := p.createNewConnection(); err == nil {
			p.serve(w, r, target)
		}
	}))
	t.Cleanup(gw.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	time.Sleep(p.pingInterval + 5*p.timeout) // a ping comes due meanwhile
	_, msg, err := client.ReadMessage()
	require.NoError(t, err)
	assert.Len(t, msg, size)
}

// A message that takes longer than the read timeout to deliver isn't cut.
func TestWebSocketLargeMessageToSlowClient(t *testing.T) {
	t.Parallel()
	const size = 48 << 20 // more than the sockets' buffers hold
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			_ = conn.WriteMessage(websocket.BinaryMessage, make([]byte, size))
			_, _, _ = conn.ReadMessage()
			_ = conn.Close()
		}
	}))
	t.Cleanup(upstream.Close)
	p := NewWebSocketProxy("ws"+strings.TrimPrefix(upstream.URL, "http"), 200*time.Millisecond, quietLogger)
	p.pingInterval = 400 * time.Millisecond // read timeout: 1 s
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if target, err := p.createNewConnection(); err == nil {
			p.serve(w, r, target)
		}
	}))
	t.Cleanup(gw.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	_, reader, err := client.NextReader()
	require.NoError(t, err)
	var n int64
	for err == nil {
		var part int64
		part, err = io.CopyN(io.Discard, reader, size/40)
		n += part
		time.Sleep(50 * time.Millisecond) // 2 s in all
	}
	assert.ErrorIs(t, err, io.EOF)
	assert.EqualValues(t, size, n)
}
