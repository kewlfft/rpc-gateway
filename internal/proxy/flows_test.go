package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func newTestProxy(t *testing.T, chainType string, targets ...NodeProviderConfig) *Proxy {
	t.Helper()
	config := createConfig()
	config.Path = t.Name()
	config.ChainType = chainType
	config.Logger = quietLogger
	config.Targets = targets
	return newProxy(t, config)
}

// newProxy builds a proxy whose taint timers and upstream connections end
// with the test.
func newProxy(t *testing.T, config Config) *Proxy {
	t.Helper()
	p, err := NewProxy(config)
	require.NoError(t, err)
	t.Cleanup(func() {
		p.hcm.Stop()
		for _, hc := range p.hcm.checkers {
			hc.httpClient.CloseIdleConnections()
		}
	})
	return p
}

func httpTarget(name, url string) NodeProviderConfig {
	return NodeProviderConfig{Name: name, Connection: ConnectionConfig{HTTP: HTTPConnection{URL: url}}}
}

func postRPC(p *Proxy, path string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	return postBody(p, path, []byte(`{"jsonrpc":"2.0","id":9,"method":"eth_chainId"}`), func(req *http.Request) {
		req.Header.Set("Content-Type", "application/json")
		if mutate != nil {
			mutate(req)
		}
	})
}

func postBody(p *Proxy, path string, body []byte, mutate func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	if mutate != nil {
		mutate(req)
	}
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)
	return rr
}

func TestProviderQueryIsKeptAndMerged(t *testing.T) {
	var gotQuery atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery.Store(r.URL.RawQuery)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	defer upstream.Close()
	p := newTestProxy(t, "", httpTarget("p", upstream.URL+"/?apikey=secret"))

	require.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	assert.Equal(t, "apikey=secret", gotQuery.Load(), "provider query must survive a client request without query")

	require.Equal(t, http.StatusOK, postRPC(p, "/?x=1", nil).Code)
	assert.Equal(t, "apikey=secret&x=1", gotQuery.Load())
}

func TestHopByHopHeadersAreNotForwarded(t *testing.T) {
	var got http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("Proxy-Authenticate", "Basic")
		w.Header().Set("X-Upstream", "kept")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	defer upstream.Close()
	p := newTestProxy(t, "", httpTarget("p", upstream.URL))

	rr := postRPC(p, "/", func(r *http.Request) {
		r.Header.Set("Connection", "X-Secret")
		r.Header.Set("X-Secret", "s")
		r.Header.Set("Te", "trailers")
		r.Header.Set("X-Client", "kept")
	})
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Empty(t, got.Get("X-Secret"), "headers named in Connection are hop-by-hop")
	assert.Empty(t, got.Get("Te"))
	assert.Equal(t, "kept", got.Get("X-Client"))
	assert.Empty(t, rr.Header().Get("Keep-Alive"))
	assert.Empty(t, rr.Header().Get("Proxy-Authenticate"))
	assert.Equal(t, "kept", rr.Header().Get("X-Upstream"))
}

func TestClientErrorsDoNotTaintProviders(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	statusA, statusB := http.StatusMethodNotAllowed, http.StatusMethodNotAllowed
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.WriteHeader(statusA)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		if statusB != http.StatusOK {
			w.WriteHeader(statusB)
			_, _ = w.Write([]byte("method not allowed"))
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	defer b.Close()
	p := newTestProxy(t, "", httpTarget("a", a.URL), httpTarget("b", b.URL))
	tainted := func() (bool, bool) {
		return p.hcm.GetHealthChecker("a", "http").IsTainted(), p.hcm.GetHealthChecker("b", "http").IsTainted()
	}

	// Every provider rejects the request: the client gets the provider's answer, nobody is tainted
	rr := postRPC(p, "/", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)
	assert.Equal(t, "method not allowed", rr.Body.String())
	ta, tb := tainted()
	assert.False(t, ta)
	assert.False(t, tb)

	// One provider rejects, the next accepts: failover still works, still no taint
	statusB = http.StatusOK
	rr = postRPC(p, "/", nil)
	assert.Equal(t, http.StatusOK, rr.Code)
	ta, tb = tainted()
	assert.False(t, ta)
	assert.False(t, tb)

	// A real provider error still taints, once it repeats
	statusA = http.StatusBadGateway
	for range suspectTaintThreshold {
		ta, _ = tainted()
		assert.False(t, ta)
		assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	}
	ta, _ = tainted()
	assert.True(t, ta)
}

func TestTronPathKeepsEscapedCharacters(t *testing.T) {
	var gotURI string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		_, _ = w.Write([]byte(`{}`))
	}))
	defer upstream.Close()
	p := newTestProxy(t, "tron", httpTarget("p", upstream.URL))

	require.Equal(t, http.StatusOK, postRPC(p, "/wallet/a%3Fb", nil).Code)
	assert.Equal(t, "/wallet/a%3Fb", gotURI)
}

func TestErrorResponseKeepsIDWithCharsetContentType(t *testing.T) {
	p := newTestProxy(t, "") // no providers at all
	rr := postRPC(p, "/", func(r *http.Request) { r.Header.Set("Content-Type", "application/json; charset=utf-8") })
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	assert.Contains(t, rr.Body.String(), `"id":9`)
}

// wsUpstream starts an echo WebSocket server counting accepted connections.
// If silent, it accepts but never reads, so it never answers pings.
func wsUpstream(t *testing.T, silent bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var conns atomic.Int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conns.Add(1)
		defer conn.Close()
		if silent {
			// Raw read: never processes (or answers) pings, returns once the conn closes
			_, _ = conn.UnderlyingConn().Read(make([]byte, 1))
			return
		}
		for {
			mt, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(mt, msg)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &conns
}

// wsGateway serves a Proxy with one WebSocket target; an optional ping interval
// overrides the default for that proxy only.
func wsGateway(tb testing.TB, upstreamURL string, ping ...time.Duration) *httptest.Server {
	tb.Helper()
	config := createConfig()
	config.Path = tb.Name()
	config.Timeout = 200 * time.Millisecond
	config.Logger = quietLogger
	config.Targets = []NodeProviderConfig{{Name: "p", Connection: ConnectionConfig{
		WebSocket: WebSocketConnection{URL: "ws" + strings.TrimPrefix(upstreamURL, "http")},
	}}}
	p, err := NewProxy(config)
	require.NoError(tb, err)
	if len(ping) > 0 {
		p.targets[0].GetWebSocketProxy().pingInterval = ping[0]
	}
	gw := httptest.NewServer(p)
	tb.Cleanup(gw.Close)
	return gw
}

func TestWebSocketDialsUpstreamOncePerClient(t *testing.T) {
	upstream, conns := wsUpstream(t, false)
	gw := wsGateway(t, upstream.URL)

	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte("hi")))
	_, msg, err := client.ReadMessage()
	require.NoError(t, err)
	assert.Equal(t, "hi", string(msg))
	assert.Equal(t, int32(1), conns.Load(), "one upstream connection per client")
}

func TestWebSocketDropsSilentPeerAndLeaksNoGoroutines(t *testing.T) {
	upstream, _ := wsUpstream(t, true)
	gw := wsGateway(t, upstream.URL, 50*time.Millisecond)

	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
			if !assert.NoError(t, err) {
				return
			}
			defer client.Close()
			// Upstream never answers pings: the gateway must give up and close us
			_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, _, err = client.ReadMessage()
			var netErr net.Error
			if assert.Error(t, err) {
				assert.False(t, errorsAsTimeout(err, &netErr), "client should be closed by the gateway, not time out itself")
			}
		})
	}
	wg.Wait()

	// Ping goroutines and pipes must be gone once connections end. Count only
	// goroutines inside the WebSocket proxy: other tests run background checkers.
	proxyGoroutines := func() (int, string) {
		buf := make([]byte, 1<<20)
		all := string(buf[:runtime.Stack(buf, true)])
		n := 0
		for g := range strings.SplitSeq(all, "\n\n") {
			if strings.Contains(g, "proxy.(*WebSocketProxy).serve") {
				n++
			}
		}
		return n, all
	}
	deadline := time.Now().Add(2 * time.Second)
	n, dump := proxyGoroutines()
	for n > 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		n, dump = proxyGoroutines()
	}
	if !assert.Zero(t, n, "WebSocket proxy goroutines leaked") {
		t.Log(dump)
	}
}

func errorsAsTimeout(err error, target *net.Error) bool {
	return errors.As(err, target) && (*target).Timeout()
}

func TestRequestBodySizeLimit(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	defer upstream.Close()
	p := newTestProxy(t, "", httpTarget("p", upstream.URL))
	gw := httptest.NewServer(p)
	defer gw.Close()

	post := func(body io.Reader, contentLength int64) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, gw.URL, body)
		require.NoError(t, err)
		req.ContentLength = contentLength // -1 sends chunked, without a declared length
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}

	// At the limit: forwarded
	atLimit := strings.Repeat(" ", MaxRequestBodySize-2) + "{}"
	assert.Equal(t, http.StatusOK, post(strings.NewReader(atLimit), int64(len(atLimit))).StatusCode)

	// Over the limit, declared length: rejected before reading
	over := atLimit + " "
	assert.Equal(t, http.StatusRequestEntityTooLarge, post(strings.NewReader(over), int64(len(over))).StatusCode)

	// Over the limit, chunked (no length): rejected while reading
	assert.Equal(t, http.StatusRequestEntityTooLarge, post(io.NopCloser(strings.NewReader(over)), -1).StatusCode)

	assert.Equal(t, int32(1), hits.Load(), "oversized requests must not reach the provider")
	assert.False(t, p.hcm.GetHealthChecker("p", "http").IsTainted(), "oversized requests must not taint")
}

// streamingUpstream sends response headers after headerDelay, then `chunks`
// chunks separated by gap, flushing each one.
func streamingUpstream(t *testing.T, headerDelay, gap time.Duration, chunks int) *httptest.Server {
	t.Helper()
	srv := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(headerDelay)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for i := range chunks {
			if i > 0 {
				time.Sleep(gap)
			}
			_, _ = w.Write([]byte(strings.Repeat("x", 2*maxReadAheadBody)))
			w.(http.Flusher).Flush()
		}
	}))
	return srv
}

func newTimeoutProxy(t *testing.T, timeout time.Duration, urls ...string) *Proxy {
	t.Helper()
	config := createConfig()
	config.Path = t.Name()
	config.Timeout = timeout
	config.Logger = quietLogger
	for i, u := range urls {
		config.Targets = append(config.Targets, httpTarget(fmt.Sprintf("p%d", i), u))
	}
	return newProxy(t, config)
}

func TestLongStreamingResponseIsNotCutByTimeout(t *testing.T) {
	bubble(t, func(t *testing.T) {
		const timeout = 200 * time.Millisecond
		// 12 chunks, 100 ms apart: ~1.1 s total, over 5x the timeout, never stalling
		p := newTimeoutProxy(t, timeout, streamingUpstream(t, 0, 100*time.Millisecond, 12).URL)
		start := time.Now()
		rr := postRPC(p, "/", nil)
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 12*2*maxReadAheadBody, rr.Body.Len(), "full body must arrive")
		assert.Greater(t, time.Since(start), 5*timeout)
		assert.False(t, p.hcm.GetHealthChecker("p0", "http").IsTainted())
	})
}

func TestSlowFirstByteFailsOver(t *testing.T) {
	bubble(t, func(t *testing.T) {
		const timeout = 200 * time.Millisecond
		slow := streamingUpstream(t, time.Second, 0, 1)
		fast := streamingUpstream(t, 0, 0, 1)
		p := newTimeoutProxy(t, timeout, slow.URL, fast.URL)
		start := time.Now()
		rr := postRPC(p, "/", nil)
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, 2*maxReadAheadBody, rr.Body.Len())
		assert.Less(t, time.Since(start), 800*time.Millisecond, "must give up on the slow provider after ~timeout")
		assert.False(t, p.hcm.GetHealthChecker("p0", "http").IsTainted(), "one timeout may be the request's own")
		for range suspectTaintThreshold - 1 {
			assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		}
		assert.True(t, p.hcm.GetHealthChecker("p0", "http").IsTainted(), "slow on every request: tainted")
		assert.False(t, p.hcm.GetHealthChecker("p1", "http").IsTainted())
	})
}

func TestStallMidResponseIsCutAndTainted(t *testing.T) {
	bubble(t, func(t *testing.T) {
		const timeout = 200 * time.Millisecond
		// Second chunk comes 2 s after the first: a stall well over the timeout
		p := newTimeoutProxy(t, timeout, streamingUpstream(t, 0, 2*time.Second, 2).URL)
		start := time.Now()
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		rr := httptest.NewRecorder()
		// The response is aborted, not ended cleanly: cut short, it must not look complete
		assert.PanicsWithValue(t, http.ErrAbortHandler, func() { p.ServeHTTP(rr, req) })
		assert.Less(t, time.Since(start), time.Second, "stall must be cut after ~timeout")
		assert.Equal(t, 2*maxReadAheadBody, rr.Body.Len(), "only the data sent before the stall")
		assert.True(t, p.hcm.GetHealthChecker("p0", "http").IsTainted())
	})
}

// A provider that resets the connection mid-response is at fault, even though
// a client going away fails with the same error (connection reset).
func TestProviderResetMidResponseIsTainted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Length", "100000")
		_, _ = w.Write([]byte(strings.Repeat("x", 1000)))
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_ = conn.(*net.TCPConn).SetLinger(0) // close with RST
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	p := newTimeoutProxy(t, time.Second, srv.URL)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
	assert.PanicsWithValue(t, http.ErrAbortHandler, func() { p.ServeHTTP(httptest.NewRecorder(), req) })
	assert.True(t, p.hcm.GetHealthChecker("p0", "http").IsTainted())
}

// failingWriter fails every body write, like a client that is gone or timed out.
type failingWriter struct {
	discardWriter
	err error
}

func (w *failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestClientWriteErrorIsNotBlamedOnProvider(t *testing.T) {
	for _, err := range []error{syscall.ECONNRESET, os.ErrDeadlineExceeded} {
		p := newTimeoutProxy(t, time.Second, streamingUpstream(t, 0, 0, 3).URL)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		w := &failingWriter{h: make(http.Header), err: err}
		assert.NotPanics(t, func() { p.ServeHTTP(w, req) })
		assert.False(t, p.hcm.GetHealthChecker("p0", "http").IsTainted(), err.Error())
	}
}

// slowWriter accepts data slowly, like a client on a poor link.
type slowWriter struct {
	discardWriter
	delay time.Duration
}

func (w *slowWriter) Write(b []byte) (int, error) {
	time.Sleep(w.delay)
	return len(b), nil
}

func TestSlowClientIsNotBlamedOnProvider(t *testing.T) {
	bubble(t, func(t *testing.T) {
		const timeout = 200 * time.Millisecond
		// Provider is fast; the client takes 2x the timeout to accept each write
		p := newTimeoutProxy(t, timeout, streamingUpstream(t, 0, 0, 3).URL)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{}`))
		w := &slowWriter{h: make(http.Header), delay: 2 * timeout}
		p.ServeHTTP(w, req)
		assert.False(t, p.hcm.GetHealthChecker("p0", "http").IsTainted())
	})
}

func TestRetryAfterParsing(t *testing.T) {
	for _, tc := range []struct {
		headers map[string]string
		want    time.Duration
	}{
		{map[string]string{"Retry-After": "60"}, 60 * time.Second},
		{map[string]string{"Retry-After": "1"}, time.Second},
		{map[string]string{"X-Ratelimit-Reset": "1"}, time.Second},
		{map[string]string{"X-Ratelimit-Reset": "0"}, 0}, // base.org: "now", use default
		{map[string]string{"Retry-After": "garbage"}, 0},
		{map[string]string{}, 0},
	} {
		h := http.Header{}
		for k, v := range tc.headers {
			h.Set(k, v)
		}
		assert.Equal(t, tc.want, retryAfter(h), "%v", tc.headers)
	}
	// HTTP date and Unix timestamp forms
	h := http.Header{"Retry-After": {time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)}}
	assert.InDelta(t, 30, retryAfter(h).Seconds(), 1.5)
	h = http.Header{"X-Ratelimit-Reset": {fmt.Sprint(time.Now().Add(20 * time.Second).Unix())}}
	assert.InDelta(t, 20, retryAfter(h).Seconds(), 1.5)
	h = http.Header{"X-Ratelimit-Reset": {fmt.Sprint(time.Now().Add(20 * time.Second).UnixMilli())}}
	assert.InDelta(t, 20, retryAfter(h).Seconds(), 1.5, "milliseconds timestamp")
}

// rateLimitedUpstream answers 429 (with optional Retry-After) while limited is set,
// counting live requests and eth_blockNumber probes separately.
type rateLimitedUpstream struct {
	limited      atomic.Bool
	retryAfter   string
	live, probes atomic.Int32
	URL          string
}

func newRateLimitedUpstream(t *testing.T, retryAfter string) *rateLimitedUpstream {
	t.Helper()
	u := &rateLimitedUpstream{retryAfter: retryAfter}
	u.URL = fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.UserAgent() != userAgent:
			u.live.Add(1)
		case strings.Contains(string(body), "eth_blockNumber"):
			u.probes.Add(1)
		default: // eth_chainId, second request of a probe
		}
		if u.limited.Load() {
			if u.retryAfter != "" {
				w.Header().Set("Retry-After", u.retryAfter)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x10"}`))
	})).URL
	return u
}

func TestRateLimitedProviderRecoversViaProbe(t *testing.T) {
	bubble(t, func(t *testing.T) {
		a := newRateLimitedUpstream(t, "") // no hint: 1 s default, doubling
		b := newRateLimitedUpstream(t, "")
		p := newTestProxy(t, "", httpTarget("a", a.URL), httpTarget("b", b.URL))
		hcA := p.hcm.GetHealthChecker("a", "http")

		a.limited.Store(true)
		require.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code, "fails over to b")
		require.True(t, hcA.IsTainted())

		// First probe after ~1 s: still limited, so a stays tainted and the wait doubles
		time.Sleep(1300 * time.Millisecond)
		assert.Equal(t, int32(1), a.probes.Load())
		assert.True(t, hcA.IsTainted())

		// Limit lifts; the next probe (~2 s later) restores a
		a.limited.Store(false)
		for range 4 { // live traffic meanwhile goes to b only
			require.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		}
		time.Sleep(2300 * time.Millisecond)
		assert.Equal(t, int32(2), a.probes.Load())
		assert.False(t, hcA.IsTainted())
		assert.Equal(t, int32(1), a.live.Load(), "no live request reached a while it was limited")

		// Back to priority order: a serves again
		require.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		assert.Equal(t, int32(2), a.live.Load())
	})
}

func TestRateLimitHonoursRetryAfter(t *testing.T) {
	bubble(t, func(t *testing.T) {
		a := newRateLimitedUpstream(t, "3")
		b := newRateLimitedUpstream(t, "")
		p := newTestProxy(t, "", httpTarget("a", a.URL), httpTarget("b", b.URL))
		hcA := p.hcm.GetHealthChecker("a", "http")

		a.limited.Store(true)
		require.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		a.limited.Store(false)

		time.Sleep(1500 * time.Millisecond) // past the 1 s default, before Retry-After
		assert.True(t, hcA.IsTainted())
		assert.Zero(t, a.probes.Load(), "no probe before Retry-After elapses")

		time.Sleep(2000 * time.Millisecond)
		assert.Equal(t, int32(1), a.probes.Load())
		assert.False(t, hcA.IsTainted())
	})
}

// When every endpoint is tainted at once (likely a problem on our side), the
// tainted ones are tried anyway; wrong-chain endpoints never are.
func TestAllTaintedProvidersAreTriedAsLastResort(t *testing.T) {
	var served, wrongServed atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	defer up.Close()
	wrong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrongServed.Add(1)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x38"}`))
	}))
	defer wrong.Close()
	p := newTestProxy(t, "", httpTarget("wrong", wrong.URL), httpTarget("a", up.URL))
	t.Cleanup(p.hcm.Stop)
	p.hcm.GetHealthChecker("wrong", "http").wrongChain.Store(true)
	p.hcm.GetHealthChecker("a", "http").TaintHealthCheck("network blip")

	assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	assert.Equal(t, int32(1), served.Load())
	assert.Zero(t, wrongServed.Load())
}

// A lagging or wrong-chain provider must end the sessions already open on it,
// telling clients to reconnect (1012), or long-lived subscribers would stay
// on it. Other taints must not: a failed check is about a new connection, not
// the open ones, and neither is a live-request failure or a 429.
func TestUnhealthyProviderClosesOpenWebSocketSessions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		taint  func(hcm *HealthCheckManager, hc *HealthChecker)
		closes bool
	}{
		{"block lag", func(hcm *HealthCheckManager, hc *HealthChecker) {
			now := time.Now()
			hc.setBlockNumber(100, now)
			hcm.GetHealthChecker("q", "websocket").setBlockNumber(200, now)
			hcm.checkBlockLag(now)
		}, true},
		{"health check failure", func(_ *HealthCheckManager, hc *HealthChecker) { hc.TaintHealthCheck("timeout") }, false},
		{"wrong chain", func(hcm *HealthCheckManager, hc *HealthChecker) {
			hcm.lagMu.Lock()
			defer hcm.lagMu.Unlock()
			for _, c := range hcm.checkers { // p/websocket on chain 56, the two others on 1
				id := "1"
				if c == hc {
					id = "56"
				}
				c.setNetwork(id)
			}
			hcm.checkNetworks()
		}, true},
		{"live request failure", func(_ *HealthCheckManager, hc *HealthChecker) { hc.TaintHTTP() }, false},
		{"rate limited", func(_ *HealthCheckManager, hc *HealthChecker) { hc.TaintRateLimited(time.Minute) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, _ := wsUpstream(t, false)
			wsURL := "ws" + strings.TrimPrefix(upstream.URL, "http")
			config := createConfig()
			config.Path = t.Name()
			config.Logger = quietLogger
			config.Targets = []NodeProviderConfig{
				{Name: "p", Connection: ConnectionConfig{HTTP: HTTPConnection{URL: "http://p"}, WebSocket: WebSocketConnection{URL: wsURL}}},
				{Name: "q", Connection: ConnectionConfig{HTTP: HTTPConnection{URL: "http://q"}, WebSocket: WebSocketConnection{URL: wsURL}}},
			}
			p, err := NewProxy(config)
			require.NoError(t, err)
			t.Cleanup(p.hcm.Stop)
			gw := httptest.NewServer(p)
			t.Cleanup(gw.Close)

			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
			require.NoError(t, err)
			defer client.Close()
			require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte("ping")))
			_, _, err = client.ReadMessage() // session is up
			require.NoError(t, err)

			tc.taint(p.hcm, p.hcm.GetHealthChecker("p", "websocket"))

			_ = client.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
			_, _, err = client.ReadMessage()
			if tc.closes {
				assert.True(t, websocket.IsCloseError(err, websocket.CloseServiceRestart), "want close 1012, got %v", err)
				return
			}
			var netErr interface{ Timeout() bool }
			require.ErrorAs(t, err, &netErr, "session must stay open, got %v", err)
			assert.True(t, netErr.Timeout())
		})
	}
}

// A request that times out or gets a 5xx on every provider (say a heavy
// trace) is probably the cause itself: only the first provider is tainted,
// and failover stops after two such failures.
func TestExpensiveRequestTaintsOnlyTheFirstProvider(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"timeout", func(w http.ResponseWriter, r *http.Request) {
			select { // slower than the proxy timeout
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
		}},
		{"5xx", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusInternalServerError) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bubble(t, func(t *testing.T) {
				var hits [3]atomic.Int32
				targets := make([]NodeProviderConfig, 3)
				for i := range targets {
					srv := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						hits[i].Add(1)
						tc.handler(w, r)
					}))
					targets[i] = httpTarget(fmt.Sprintf("p%d", i), srv.URL)
				}
				config := createConfig()
				config.Path = t.Name()
				config.Logger = quietLogger
				config.Timeout = 100 * time.Millisecond
				config.Targets = targets
				p := newProxy(t, config)

				assert.Equal(t, http.StatusServiceUnavailable, postRPC(p, "/", nil).Code)
				assert.Equal(t, int32(1), hits[1].Load())
				assert.Zero(t, hits[2].Load(), "failover stops after two")
				for i := range targets {
					assert.False(t, p.hcm.GetHealthChecker(fmt.Sprintf("p%d", i), "http").IsTainted(), "one request taints nobody")
				}

				// Only suspectTaintThreshold such requests in a row taint the first provider
				for range suspectTaintThreshold - 1 {
					assert.False(t, p.hcm.GetHealthChecker("p0", "http").IsTainted())
					postRPC(p, "/", nil)
				}
				assert.True(t, p.hcm.GetHealthChecker("p0", "http").IsTainted(), "first provider of each request")
				assert.False(t, p.hcm.GetHealthChecker("p1", "http").IsTainted(), "the second never counts")
				assert.False(t, p.hcm.GetHealthChecker("p2", "http").IsTainted())
			})
		})
	}
}

// Connection errors say something about the provider: each one is tainted
// and failover goes on to the next.
func TestConnectionErrorsStillTaintEveryProvider(t *testing.T) {
	dead := func() string { // a closed port: connection refused
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		return srv.URL
	}
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	t.Cleanup(ok.Close)
	p := newTestProxy(t, "", httpTarget("d0", dead()), httpTarget("d1", dead()), httpTarget("d2", dead()), httpTarget("ok", ok.URL))
	t.Cleanup(p.hcm.Stop)

	assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	for _, n := range []string{"d0", "d1", "d2"} {
		assert.True(t, p.hcm.GetHealthChecker(n, "http").IsTainted(), n)
	}
}

// A success between two slow requests clears the count: occasional heavy
// requests never add up to a taint.
func TestSuccessResetsSuspectFailures(t *testing.T) {
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	p := newTimeoutProxy(t, time.Second, srv.URL)
	for range 2 * suspectTaintThreshold {
		fail.Store(true)
		postRPC(p, "/", nil)
		fail.Store(false)
		assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	}
	assert.False(t, p.hcm.GetHealthChecker("p0", "http").IsTainted())
}

// A rate-limit error in a 200 response is a 429 in all but status: fail over
// and give the provider the probed rate-limit taint. Other JSON-RPC errors are
// the request's own answer and pass through, untainted; so does a rate-limit
// error from the last provider.
func TestRateLimitErrorInOKResponseFailsOver(t *testing.T) {
	const ok = `{"jsonrpc":"2.0","id":9,"result":"0x1"}`
	const limitedItem = `{"jsonrpc":"2.0","id":9,"error":{"code":429,"message":"Your app has exceeded its compute units per second capacity. If you have retries enabled, you can safely ignore this message. If not, check out https://docs.alchemy.com/reference/throughput"}}`
	for _, tc := range []struct {
		name, body string
		limited    bool
	}{
		{"infura", `{"jsonrpc":"2.0","id":9,"error":{"code":-32005,"message":"daily request count exceeded, request rate limited"}}`, true},
		{"quicknode", `{"jsonrpc":"2.0","id":9,"error":{"code":-32007,"message":"100/second request limit reached - reduce calls per second or upgrade your account at quicknode.com"}}`, true},
		{"code 429", `{"jsonrpc":"2.0","id":9,"error":{"code":429,"message":"Your app has exceeded its compute units per second capacity"}}`, true},
		{"too many", `{"jsonrpc":"2.0","id":9,"error":{"code":-32000,"message":"Too Many Requests"}}`, true},
		{"revert", `{"jsonrpc":"2.0","id":9,"error":{"code":3,"message":"execution reverted: rate limit exceeded","data":"0x"}}`, false},
		{"logs range", `{"jsonrpc":"2.0","id":9,"error":{"code":-32005,"message":"query returned more than 10000 results"}}`, false},
		{"gas", `{"jsonrpc":"2.0","id":9,"error":{"code":-32000,"message":"gas required exceeds allowance (30000000)"}}`, false},
		{"batch", `[` + strings.Repeat(limitedItem+`,`, 9) + limitedItem + `]`, true},
		{"batch partly served", `[` + limitedItem + `,{"jsonrpc":"2.0","id":10,"result":"0x1"}]`, false},
		{"empty batch", `["error"]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(a.Close)
			b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(ok))
			}))
			t.Cleanup(b.Close)
			p := newTestProxy(t, "", httpTarget("a", a.URL), httpTarget("b", b.URL))
			hcA := p.hcm.GetHealthChecker("a", "http")

			rr := postRPC(p, "/", nil)
			assert.Equal(t, http.StatusOK, rr.Code)
			if !tc.limited {
				assert.Equal(t, tc.body, rr.Body.String(), "the request's own answer")
				assert.False(t, hcA.IsTainted())
				return
			}
			assert.Equal(t, ok, rr.Body.String(), "failed over")
			require.True(t, hcA.IsTainted())
			hcA.mu.Lock()
			assert.True(t, hcA.taint.cfg.Probe, "rate-limit taint")
			hcA.mu.Unlock()

			// The last provider's answer goes back to the client as is
			only := newTestProxy(t, "", httpTarget("a", a.URL))
			rr = postRPC(only, "/", nil)
			assert.Equal(t, tc.body, rr.Body.String())
		})
	}
}

// Overlapping timeouts or 5xx count once: a burst of heavy requests, slow
// everywhere, says nothing about the provider they all hit first.
func TestConcurrentSuspectFailuresCountOnce(t *testing.T) {
	bubble(t, func(t *testing.T) {
		bad := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		good := streamingUpstream(t, 0, 0, 1)
		p := newTimeoutProxy(t, time.Second, bad.URL, good.URL)
		var wg sync.WaitGroup
		for range suspectTaintThreshold {
			wg.Go(func() { assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code) })
		}
		wg.Wait()
		assert.False(t, p.hcm.GetHealthChecker("p0", "http").IsTainted())
	})
}

// A provider closing a kept-alive connection as a request goes out is not a
// provider failure: the request is retried on a new connection.
func TestServerClosedIdleConnectionIsRetriedNotTainted(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if hits.Add(1) == 2 {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	t.Cleanup(srv.Close)
	p := newTestProxy(t, "", httpTarget("p", srv.URL))

	require.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code, "retried on a new connection")
	assert.Equal(t, int32(3), hits.Load())
	assert.False(t, p.hcm.GetHealthChecker("p", "http").IsTainted())
}

// A HEAD answer has a Content-Length but no body: nothing to read ahead, and
// no reason to taint.
func TestHeadRequestDoesNotTaint(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusMethodNotAllowed} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "40")
				w.WriteHeader(status)
			}))
			t.Cleanup(srv.Close)
			p := newTestProxy(t, "", httpTarget("p", srv.URL))
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, httptest.NewRequest(http.MethodHead, "/", nil))
			assert.Equal(t, status, rr.Code)
			assert.False(t, p.hcm.GetHealthChecker("p", "http").IsTainted())
		})
	}
}

// A gzipped rate-limit error (the client's Accept-Encoding is forwarded) is
// still recognised, and the client gets the next provider's answer as sent.
func TestGzippedRateLimitErrorFailsOver(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte(`{"jsonrpc":"2.0","id":9,"error":{"code":-32005,"message":"request rate limited"}}`))
	_ = zw.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(gz.Bytes())
	}))
	t.Cleanup(a.Close)
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	t.Cleanup(b.Close)
	p := newTestProxy(t, "", httpTarget("a", a.URL), httpTarget("b", b.URL))
	rr := postRPC(p, "/", func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") })
	assert.Equal(t, `{"jsonrpc":"2.0","id":9,"result":"0x1"}`, rr.Body.String())
	assert.True(t, p.hcm.GetHealthChecker("a", "http").IsTainted())
}

// The server's WriteTimeout runs from the request's arrival: a slow answer,
// or failing over slowly, must still reach the client, not a dropped connection.
func TestSlowResponseOutlastsServerWriteTimeout(t *testing.T) {
	slow := func(delay time.Duration) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(delay):
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	post := func(p *Proxy) (int, string) {
		gw := httptest.NewUnstartedServer(p)
		gw.Config.WriteTimeout = 300 * time.Millisecond // less than the wait below
		gw.Start()
		t.Cleanup(gw.Close)
		resp, err := http.Post(gw.URL, "application/json", strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"eth_chainId"}`))
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(body)
	}

	status, body := post(newTimeoutProxy(t, time.Second, slow(400*time.Millisecond)))
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, "0x1")

	status, body = post(newTimeoutProxy(t, 200*time.Millisecond, slow(time.Second), slow(time.Second)))
	assert.Equal(t, http.StatusServiceUnavailable, status)
	assert.Contains(t, body, "All providers failed")
}

// A WebSocket from a page of another site is refused; one without Origin, as
// bots send, or from the gateway's own host is not.
func TestWebSocketRefusesCrossOrigin(t *testing.T) {
	upstream, _ := wsUpstream(t, false)
	gw := wsGateway(t, upstream.URL)
	url := "ws" + strings.TrimPrefix(gw.URL, "http")

	_, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {"http://evil.example"}})
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	for _, h := range []http.Header{nil, {"Origin": {gw.URL}}} {
		c, _, err := websocket.DefaultDialer.Dial(url, h)
		require.NoError(t, err)
		_ = c.Close()
	}
}

// Credentials are the provider config's: the client's Authorization and
// Cookie never reach a provider, nor replace a provider URL's own.
func TestClientCredentialsAreNotForwarded(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	}))
	t.Cleanup(srv.Close)
	creds := func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer client")
		r.Header.Set("Cookie", "a=b")
	}

	p := newTestProxy(t, "", httpTarget("p", srv.URL))
	require.Equal(t, http.StatusOK, postRPC(p, "/", creds).Code)
	assert.Empty(t, got.Get("Authorization"))
	assert.Empty(t, got.Get("Cookie"))

	p = newTestProxy(t, "", httpTarget("p", strings.Replace(srv.URL, "://", "://user:pass@", 1)))
	require.Equal(t, http.StatusOK, postRPC(p, "/", creds).Code)
	r := &http.Request{Header: got}
	user, pass, ok := r.BasicAuth()
	assert.True(t, ok)
	assert.Equal(t, "user:pass", user+":"+pass)
}

// A request rejected as the client's own mistake and then failing elsewhere
// keeps the client-error status, not a generic 503.
func TestClientErrorStatusSurvivesLaterFailure(t *testing.T) {
	status := func(code int) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	p := newTestProxy(t, "", httpTarget("a", status(http.StatusBadRequest)), httpTarget("b", status(http.StatusBadGateway)))
	rr := postRPC(p, "/", nil)
	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Contains(t, rr.Body.String(), "rejected by a provider (HTTP 400)")
}

// On Tron the client's path is forwarded: a 404 is a mistyped path, the
// client's own, and taints nobody.
func TestTron404IsAClientError(t *testing.T) {
	notFound := func() string {
		srv := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(srv.Close)
		return srv.URL
	}
	p := newTestProxy(t, "tron", httpTarget("a", notFound()), httpTarget("b", notFound()))
	assert.Equal(t, http.StatusNotFound, postRPC(p, "/wallet/nosuchcall", nil).Code)
	assert.False(t, p.hcm.GetHealthChecker("a", "http").IsTainted())
	assert.False(t, p.hcm.GetHealthChecker("b", "http").IsTainted())
}

// A provider refusing a request (a method outside its plan) is passed over
// without a taint, however many refuse it. The credentials are the gateway's, so
// the refusal isn't passed on as the client's own.
func TestRefusedRequestFailsOverWithoutTaint(t *testing.T) {
	upstream := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	a, b := httpTarget("a", upstream(401, "no")), httpTarget("b", upstream(403, "not in plan"))
	ok := httpTarget("ok", upstream(200, `{"jsonrpc":"2.0","id":9,"result":"0x1"}`))
	down := httpTarget("down", upstream(500, "down"))
	for name, tc := range map[string]struct {
		targets []NodeProviderConfig
		status  int
		body    string
	}{
		"one accepts": {[]NodeProviderConfig{a, b, ok}, 200, `"0x1"`},
		"all refuse":  {[]NodeProviderConfig{a, b}, 503, "All providers failed"},
		"other down":  {[]NodeProviderConfig{a, down}, 503, "All providers failed"},
		// What Nethermind answers without a JSON Content-Type
		"not found": {[]NodeProviderConfig{httpTarget("c", upstream(404, "")), ok}, 200, `"0x1"`},
	} {
		t.Run(name, func(t *testing.T) {
			p := newTestProxy(t, "", tc.targets...)
			var log bytes.Buffer
			p.logger = slog.New(slog.NewTextHandler(&log, nil))
			rr := postRPC(p, "/", nil)
			assert.Equal(t, tc.status, rr.Code)
			assert.Contains(t, rr.Body.String(), tc.body)
			assert.NotRegexp(t, "status=40[134]", log.String(), "a refusal per request would flood the log")
			for _, target := range p.targets {
				assert.True(t, target.IsHealthy("http"), target.Name())
			}
		})
	}
}

// The gateway's own errors echo the request's id exactly, beyond float64's
// precision too.
func TestErrorResponseKeepsExactID(t *testing.T) {
	p := newTestProxy(t, "", httpTarget("p", "http://127.0.0.1:1"))
	for sent, want := range map[string]string{
		`{"jsonrpc":"2.0","id":1766600000123456789}`: `1766600000123456789`,
		`{"jsonrpc":"2.0","id":"abc"}`:               `"abc"`,
		`{"jsonrpc":"2.0"}`:                          `null`,
		`{"jsonrpc":"2.0","id":5,"x":1,"x":2}`:       `5`,
		`{"jsonrpc":"2.0","id":{"a":1,"a":2}}`:       `null`,
		`[{"jsonrpc":"2.0","id":1}]`:                 `null`,
	} {
		rr := postBody(p, "/", []byte(sent), func(r *http.Request) { r.Header.Set("Content-Type", "application/json") })
		assert.Contains(t, rr.Body.String(), `"id":`+want, sent)
	}
	rr := postBody(p, "/", []byte(`{"jsonrpc":"2.0","id":5}`), nil)
	assert.Contains(t, rr.Body.String(), `"id":5`, "without a Content-Type")
}

// A TLS handshake that never completes is given up: the transport's dial isn't
// tied to the request, so without a limit its connection would stay open.
func TestHungTLSHandshakeIsClosed(t *testing.T) {
	bubble(t, func(t *testing.T) {
		start := time.Now()
		var closed atomic.Int64
		fakeDials.Store("hung.test:443", func(context.Context, string, string) (net.Conn, error) {
			conn, peer := net.Pipe()
			go func() {
				_, _ = io.Copy(io.Discard, peer)
				closed.Store(int64(time.Since(start)))
			}()
			return conn, nil
		})
		defer fakeDials.Delete("hung.test:443")
		p := newTimeoutProxy(t, 100*time.Millisecond, "https://hung.test")
		assert.Equal(t, http.StatusServiceUnavailable, postRPC(p, "/", nil).Code)
		time.Sleep(time.Minute)
		assert.Equal(t, 10*time.Second, time.Duration(closed.Load()))
	})
}

// A TLS handshake slower than the path's timeout fails its request, but still
// completes for the ones after it.
func TestSlowTLSHandshakeServesLaterRequests(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(mockEVMHealthRPC))
	defer up.Close()
	fakeDials.Store("slow.test:443", func(ctx context.Context, network, _ string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, up.Listener.Addr().String())
		return &slowFirstRead{Conn: conn}, err
	})
	defer fakeDials.Delete("slow.test:443")
	p := newTimeoutProxy(t, 100*time.Millisecond, "https://slow.test")
	p.targets[0].httpChecker.httpClient.Transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // the test's own server
	assert.Equal(t, http.StatusServiceUnavailable, postRPC(p, "/", nil).Code)
	time.Sleep(400 * time.Millisecond)
	assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
}

// slowFirstRead delays a connection's first read: the TLS server's answer.
type slowFirstRead struct {
	net.Conn
	once sync.Once
}

func (c *slowFirstRead) Read(b []byte) (int, error) {
	c.once.Do(func() { time.Sleep(300 * time.Millisecond) })
	return c.Conn.Read(b)
}

// A response streams for as long as it keeps coming, past the server's write
// timeout too.
func TestLongResponseOutlastsWriteTimeout(t *testing.T) {
	bubble(t, func(t *testing.T) {
		const chunks = 200 // one per second
		gw := fakeServer(t, newTimeoutProxy(t, 5*time.Second, streamingUpstream(t, 0, time.Second, chunks).URL))
		gw.Config.WriteTimeout = WriteTimeout
		resp, err := gw.Client().Post(gw.URL, "application/json", strings.NewReader(`{}`))
		require.NoError(t, err)
		defer resp.Body.Close()
		n, err := io.Copy(io.Discard, resp.Body)
		require.NoError(t, err)
		assert.EqualValues(t, chunks*2*maxReadAheadBody, n)
	})
}

// What a provider answers to one request, whatever its method, taints it only if
// it is a rate limit: a dead URL fails the health checks too.
func TestStatusDoesNotTaint(t *testing.T) {
	for status, taints := range map[int]bool{301: false, 404: false, 429: true} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			t.Cleanup(srv.Close)
			p := newTestProxy(t, "", httpTarget("a", srv.URL))
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, httptest.NewRequest(method, "/", nil))
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
			assert.Equal(t, taints, p.targets[0].httpChecker.IsTainted(), "%s %d", method, status)
		}
	}
}

// A body of unknown length is read ahead too: a rate-limit error in it fails
// over, and any other body reaches the client whole.
func TestChunkedResponsesAreReadAhead(t *testing.T) {
	const limited = `{"jsonrpc":"2.0","id":9,"error":{"code":429,"message":"rate limit"}}`
	for body, want := range map[string]string{
		limited: "ok",
		`{"jsonrpc":"2.0","id":9,"result":"0x1"}`: `{"jsonrpc":"2.0","id":9,"result":"0x1"}`,
		strings.Repeat("x", maxReadAheadBody):     strings.Repeat("x", maxReadAheadBody),
		strings.Repeat("y", 5*maxReadAheadBody):   strings.Repeat("y", 5*maxReadAheadBody),
		"":                                        "",
	} {
		upstream := func(body string) string {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.(http.Flusher).Flush() // no Content-Length
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(srv.Close)
			return srv.URL
		}
		p := newTestProxy(t, "", httpTarget("a", upstream(body)), httpTarget("b", upstream("ok")))
		assert.Equal(t, want, postRPC(p, "/", nil).Body.String())
		assert.Equal(t, body == limited, p.targets[0].httpChecker.IsTainted())
	}
}

// Headers without a body in time are as suspect as no headers: an expensive
// request stops after two providers and taints none.
func TestStallBeforeBodyIsSuspect(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var hits atomic.Int32
		urls := make([]string, 4)
		for i := range urls {
			urls[i] = fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.(http.Flusher).Flush()
				time.Sleep(2 * time.Second)
			})).URL
		}
		p := newTimeoutProxy(t, 200*time.Millisecond, urls...)
		assert.Equal(t, http.StatusServiceUnavailable, postRPC(p, "/", nil).Code)
		assert.EqualValues(t, maxSuspectFailures, hits.Load())
		for _, target := range p.targets {
			assert.False(t, target.httpChecker.IsTainted(), target.Name())
		}
	})
}

// A sized rate-limit error is recognised up to the read-ahead's full size.
func TestSizedRateLimitFillingReadAhead(t *testing.T) {
	body := `{"jsonrpc":"2.0","id":9,"error":{"code":429,"message":"rate limit"}}`
	body += strings.Repeat(" ", maxReadAheadBody-len(body))
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		_, _ = io.WriteString(w, body)
	}))
	defer limited.Close()
	ok := httptest.NewServer(http.HandlerFunc(mockEVMHealthRPC))
	defer ok.Close()
	p := newTestProxy(t, "", httpTarget("a", limited.URL), httpTarget("b", ok.URL))
	assert.Contains(t, postRPC(p, "/", nil).Body.String(), "0x1234")
	assert.True(t, p.targets[0].httpChecker.IsTainted())
}

// A client that closed only its sending side is told of the failure, not given
// an empty 200.
func TestHalfClosedClientGetsErrorOnFailover(t *testing.T) {
	slowFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(slowFail.Close)
	gw := httptest.NewServer(newTestProxy(t, "", httpTarget("a", slowFail.URL), httpTarget("b", slowFail.URL)))
	t.Cleanup(gw.Close)
	conn, err := net.Dial("tcp", gw.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	_, err = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

// Paths and providers never share a connection pool, whatever their names.
func TestProvidersHaveTheirOwnClient(t *testing.T) {
	a := CreateOptimizedHTTPClient(t.Name(), time.Second)
	b := CreateOptimizedHTTPClient("proxy-"+t.Name(), time.Minute)
	assert.NotSame(t, a, b)
	p := newTestProxy(t, "", httpTarget("a", "http://p.test"), httpTarget("b", "http://p.test"))
	assert.NotSame(t, p.targets[0].httpChecker.httpClient, p.targets[1].httpChecker.httpClient)
}

// A failed check is blamed on the request that failed.
func TestTaintDetailNamesTheFailedRequest(t *testing.T) {
	for chainType, method := range map[string]string{"evm": "eth_chainId", "solana": "getGenesisHash"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			switch {
			case strings.Contains(string(body), method):
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"not available"}}`)
			case chainType == "solana":
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":5}`)
			default:
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x5"}`)
			}
		}))
		t.Cleanup(srv.Close)
		p := newTestProxy(t, chainType, httpTarget("p", srv.URL))
		_, _, err := p.targets[0].httpChecker.Check()
		assert.ErrorContains(t, err, method+": RPC error")
	}
}

// A Solana slot is dated when it arrives, not after the unsubscribe answer.
func TestSolanaSlotIsDatedOnArrival(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var sent atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":1,"result":1}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","method":"slotNotification","params":{"result":{"slot":1000}}}`))
		sent.Store(time.Now().UnixNano())
		_, _, _ = conn.ReadMessage()
		time.Sleep(300 * time.Millisecond)
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":2,"result":true}`))
	}))
	t.Cleanup(srv.Close)
	p := newTestProxy(t, "solana", NodeProviderConfig{Name: "p", Connection: ConnectionConfig{
		WebSocket: WebSocketConnection{URL: "ws" + strings.TrimPrefix(srv.URL, "http")},
	}})
	hc := p.hcm.GetHealthChecker("p", "websocket")
	hc.CheckAndSetHealth()
	require.Equal(t, uint64(1000), hc.BlockNumber())
	assert.WithinDuration(t, time.Unix(0, sent.Load()), hc.sample.Load().at, 200*time.Millisecond)
}

// The same goes for a WebSocket check whose answer makes no sense.
func TestWebSocketCheckNamesTheFailedRequest(t *testing.T) {
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			result := "0x5"
			if strings.Contains(string(msg), "eth_chainId") {
				result = "mainnet"
			}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":1,"result":"`+result+`"}`))
		}
	}))
	t.Cleanup(srv.Close)
	p := newTestProxy(t, "", NodeProviderConfig{Name: "p", Connection: ConnectionConfig{
		WebSocket: WebSocketConnection{URL: "ws" + strings.TrimPrefix(srv.URL, "http")},
	}})
	_, _, err := p.hcm.GetHealthChecker("p", "websocket").Check()
	assert.ErrorContains(t, err, "eth_chainId: invalid result")
}

// A 408 says the request took too long, like a 504: it counts as a timeout.
func TestRequestTimeoutStatusIsSuspect(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusRequestTimeout)
	}))
	defer slow.Close()
	p := newTestProxy(t, "", httpTarget("a", slow.URL), httpTarget("b", slow.URL), httpTarget("c", slow.URL))
	for i := range suspectTaintThreshold {
		assert.False(t, p.targets[0].httpChecker.IsTainted(), "after %d requests", i)
		assert.Equal(t, http.StatusServiceUnavailable, postRPC(p, "/", nil).Code)
	}
	assert.True(t, p.targets[0].httpChecker.IsTainted(), "repeated")
	assert.False(t, p.targets[1].httpChecker.IsTainted())
	assert.False(t, p.targets[2].httpChecker.IsTainted())
}

// A Host among a provider's headers applies to live requests and health checks.
func TestConfiguredHostHeader(t *testing.T) {
	var hosts sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts.Store(r.Host, true)
		mockEVMHealthRPC(w, r)
	}))
	defer srv.Close()
	target := httpTarget("a", srv.URL)
	target.Connection.HTTP.Headers = map[string]string{"host": "rpc.internal"}
	p := newTestProxy(t, "", target)
	require.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	_, _, err := p.targets[0].httpChecker.Check()
	require.NoError(t, err)
	hosts.Range(func(host, _ any) bool { return assert.Equal(t, "rpc.internal", host) })
}

// A provider in service that refuses a request doesn't keep it from the tainted
// ones, tried once each; one on another chain is left out.
func TestRefusedRequestTriesTaintedProviders(t *testing.T) {
	var refusals, answers atomic.Int32
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refusals.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer refusing.Close()
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answers.Add(1)
		mockEVMHealthRPC(w, r)
	}))
	defer working.Close()
	p := newTestProxy(t, "", httpTarget("a", refusing.URL), httpTarget("wrong", working.URL), httpTarget("b", refusing.URL), httpTarget("c", working.URL))
	p.targets[1].httpChecker.wrongChain.Store(true)
	p.targets[2].httpChecker.TaintHTTP()
	p.targets[3].httpChecker.TaintHTTP()
	assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
	assert.EqualValues(t, 2, refusals.Load())
	assert.EqualValues(t, 1, answers.Load())

	p.targets[3].httpChecker.wrongChain.Store(true)
	assert.Equal(t, http.StatusServiceUnavailable, postRPC(p, "/", nil).Code)
	assert.EqualValues(t, 4, refusals.Load(), "each tried once")
}

// A web page in a 2xx (maintenance, a login) is no answer to an RPC request: the
// next provider is tried. JSON is one, whatever its Content-Type.
func TestWebPageFailsOver(t *testing.T) {
	const page, answer = "\n<!DOCTYPE html><html>maintenance</html>", `{"jsonrpc":"2.0","id":9,"result":"<html>"}`
	gzipped := func(s string) string {
		var b strings.Builder
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write([]byte(s))
		_ = zw.Close()
		return b.String()
	}
	for name, tc := range map[string]struct {
		body, contentType, encoding string
		page                        bool
	}{
		"page":         {page, "text/html; charset=utf-8", "", true},
		"large page":   {page + strings.Repeat(" ", 2*maxReadAheadBody), "text/html", "", true},
		"gzipped page": {gzipped(page), "text/html", "gzip", true},
		"answer":       {answer, "text/html", "", false},
		"gzipped":      {gzipped(answer), "text/html", "gzip", false},
		"empty":        {"", "text/html", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)))
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer a.Close()
			b := httptest.NewServer(http.HandlerFunc(mockEVMHealthRPC))
			defer b.Close()
			p := newTestProxy(t, "", httpTarget("a", a.URL), httpTarget("b", b.URL))
			body := postRPC(p, "/", nil).Body.String()
			if tc.page {
				assert.Contains(t, body, "0x1234")
				assert.Equal(t, http.StatusServiceUnavailable, postRPC(newTestProxy(t, "", httpTarget("a", a.URL)), "/", nil).Code)
			} else {
				assert.Equal(t, tc.body, body)
			}
			assert.False(t, p.targets[0].httpChecker.IsTainted(), "left to the health checks")
		})
	}
}

// With every provider tainted, one that failed a health check is tried after
// those that live requests tainted, so a dead one doesn't delay each request.
func TestLastResortTriesFailedChecksLast(t *testing.T) {
	bubble(t, func(t *testing.T) {
		p := newTimeoutProxy(t, time.Second, streamingUpstream(t, 5*time.Second, 0, 1).URL, streamingUpstream(t, 0, 0, 1).URL)
		p.targets[0].httpChecker.TaintHealthCheck()
		p.targets[1].httpChecker.TaintHTTP()
		start := time.Now()
		assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		assert.Zero(t, time.Since(start))
	})
}

// When the last provider in service fails a request, tainted ones are tried, as
// one may have recovered; but not after a timeout or 5xx, the request's own
// doing maybe.
func TestTaintedTriedWhenLastInServiceFails(t *testing.T) {
	const limited = `{"jsonrpc":"2.0","id":9,"error":{"code":429,"message":"rate limit"}}`
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }))
	t.Cleanup(good.Close)
	for name, tc := range map[string]struct {
		fail http.HandlerFunc
		want int
	}{
		"429":             {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }, http.StatusOK},
		"rate-limit body": {func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, limited) }, http.StatusOK},
		"cut":             {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, http.StatusOK},
		"500":             {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			bad := httptest.NewServer(tc.fail)
			t.Cleanup(bad.Close)
			p := newTimeoutProxy(t, time.Second, good.URL, bad.URL)
			p.targets[0].httpChecker.TaintHealthCheck()
			rr := postRPC(p, "/", nil)
			assert.Equal(t, tc.want, rr.Code)
			assert.NotContains(t, rr.Body.String(), "rate limit")
		})
	}
}
