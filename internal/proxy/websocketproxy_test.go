package proxy

import (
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
