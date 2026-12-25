package proxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// chainUpstream answers after latency with a block number, or not at all while
// down. It counts the requests that aren't health checks.
type chainUpstream struct {
	latency time.Duration
	block   atomic.Uint64
	down    atomic.Bool
	live    atomic.Int32
}

func (u *chainUpstream) serve(t *testing.T) string {
	t.Helper()
	return fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.UserAgent() != userAgent {
			u.live.Add(1)
		}
		if u.down.Load() {
			time.Sleep(time.Minute)
			return
		}
		time.Sleep(u.latency)
		if strings.Contains(string(body), "eth_blockNumber") {
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":"0x%x"}`, u.block.Load())
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		mockEVMHealthRPC(w, r)
	})).URL
}

// startChain runs the health checks of a path with a 20 s interval.
func startChain(t *testing.T, ups ...*chainUpstream) *Proxy {
	t.Helper()
	config := createConfig()
	config.Path = t.Name()
	config.Logger = quietLogger
	config.Timeout = 2 * time.Second
	config.HealthChecks.Interval = 20 * time.Second
	for i, u := range ups {
		config.Targets = append(config.Targets, httpTarget(fmt.Sprintf("p%d", i), u.serve(t)))
	}
	p := newProxy(t, config)
	p.hcm.Start(t.Context())
	return p
}

// After an outage of every provider, those that answer are back at the next
// check, however long their backoff has grown; until then a dead one is tried
// first. One that comes back behind the others stays out, even answering first.
func TestOutageOfAllRecoversAtNextCheck(t *testing.T) {
	bubble(t, func(t *testing.T) {
		dead, b, c := &chainUpstream{}, &chainUpstream{latency: 100 * time.Millisecond}, &chainUpstream{latency: 100 * time.Millisecond}
		behind := &chainUpstream{}
		dead.down.Store(true)
		p := startChain(t, dead, b, c, behind)
		time.Sleep(65 * time.Second)
		require.True(t, p.targets[1].IsHealthy("http"))
		b.down.Store(true)
		c.down.Store(true)
		behind.down.Store(true)
		time.Sleep(5 * time.Minute)
		require.False(t, p.targets[1].IsHealthy("http"))
		b.down.Store(false)
		c.down.Store(false)
		behind.down.Store(false)
		b.block.Store(1000)
		c.block.Store(1000)
		time.Sleep(25 * time.Second) // an interval, and the check itself
		assert.False(t, p.targets[0].IsHealthy("http"))
		assert.True(t, p.targets[1].IsHealthy("http"))
		assert.True(t, p.targets[2].IsHealthy("http"))
		assert.False(t, p.targets[3].IsHealthy("http"))
	})
}

// While others serve, a failing endpoint's checks still back off.
func TestBackoffKeptWhilePeersServe(t *testing.T) {
	bubble(t, func(t *testing.T) {
		dead, b := &chainUpstream{}, &chainUpstream{}
		dead.down.Store(true)
		p := startChain(t, dead, b)
		time.Sleep(10 * time.Minute)
		hc := p.hcm.GetHealthChecker("p0", "http")
		hc.mu.Lock()
		defer hc.mu.Unlock()
		assert.Greater(t, time.Until(hc.taint.until), 20*time.Second)
	})
}

// A stalled node that answers before its peers isn't put back in service at
// each recheck until they do; one that caught up is.
func TestLaggingNodeStaysOutAtRecheck(t *testing.T) {
	bubble(t, func(t *testing.T) {
		local := &chainUpstream{latency: time.Millisecond}
		b, c := &chainUpstream{latency: 150 * time.Millisecond}, &chainUpstream{latency: 200 * time.Millisecond}
		for _, u := range []*chainUpstream{local, b, c} {
			u.block.Store(1000)
		}
		p := startChain(t, local, b, c)
		time.Sleep(35 * time.Second)
		require.True(t, p.targets[0].IsHealthy("http"))
		b.block.Store(2000)
		c.block.Store(2000)
		time.Sleep(20 * time.Second)
		require.False(t, p.targets[0].IsHealthy("http"))
		for range 10 * 60 * 20 { // 10 min
			time.Sleep(50 * time.Millisecond)
			require.False(t, p.targets[0].IsHealthy("http"), "back in service while behind")
		}
		local.block.Store(2000)
		time.Sleep(20 * time.Minute)
		assert.True(t, p.targets[0].IsHealthy("http"))
	})
}

// Providers that can't be connected to are tainted at once and don't count as
// the request's own timeouts, so the healthy one behind them is reached.
func TestUnreachableProvidersFailOver(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var pending atomic.Int32
		for _, host := range []string{"silent1.test:80", "silent2.test:80"} {
			fakeDials.Store(host, func(ctx context.Context, _, _ string) (net.Conn, error) {
				pending.Add(1)
				defer pending.Add(-1)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			defer fakeDials.Delete(host)
		}
		up := &chainUpstream{}
		p := newTimeoutProxy(t, 200*time.Millisecond, "http://silent1.test", "http://silent2.test", up.serve(t))
		assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		assert.True(t, p.targets[0].httpChecker.IsTainted())
		assert.True(t, p.targets[1].httpChecker.IsTainted())
		start := time.Now()
		assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		assert.Zero(t, time.Since(start))
		time.Sleep(10 * time.Second)
		assert.Zero(t, pending.Load(), "dials still pending")
	})
}

// Sessions on a lagging provider are closed only if clients have another
// WebSocket provider to go to: at once, or as soon as one is back.
func TestLagClosesSessionsOnlyWithAlternative(t *testing.T) {
	for name, tc := range map[string]struct {
		bBlock uint64
		bDown  bool
		closes bool
	}{
		"alternative":  {bBlock: 200, closes: true},
		"other down":   {bBlock: 200, bDown: true},
		"other behind": {bBlock: 100},
	} {
		t.Run(name, func(t *testing.T) {
			ws := func(name string) NodeProviderConfig {
				upstream, _ := wsUpstream(t, false)
				return NodeProviderConfig{Name: name, Connection: ConnectionConfig{
					WebSocket: WebSocketConnection{URL: "ws" + strings.TrimPrefix(upstream.URL, "http")},
				}}
			}
			p := newTestProxy(t, "", ws("a"), ws("b"), httpTarget("c", "http://c.test"), httpTarget("d", "http://d.test"))
			a, b := p.hcm.GetHealthChecker("a", "websocket"), p.hcm.GetHealthChecker("b", "websocket")
			if tc.bDown {
				b.TaintHealthCheck()
			}
			gw := httptest.NewServer(p)
			t.Cleanup(gw.Close)
			client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
			require.NoError(t, err)
			defer client.Close()
			echo := func() error {
				_ = client.WriteMessage(websocket.TextMessage, []byte("x"))
				_, _, err := client.ReadMessage()
				return err
			}
			require.NoError(t, echo())

			now := time.Now()
			a.setBlockNumber(100, now)
			b.setBlockNumber(tc.bBlock, now)
			p.hcm.GetHealthChecker("c", "http").setBlockNumber(200, now)
			p.hcm.GetHealthChecker("d", "http").setBlockNumber(200, now)
			p.hcm.checkBlockLag(now)
			require.True(t, a.IsTainted())
			if !tc.closes {
				require.NoError(t, echo())
				b.RemoveTaint() // back in service
			}
			assert.True(t, websocket.IsCloseError(echo(), websocket.CloseServiceRestart))
		})
	}
}

// Checks made while the whole path is out don't grow the backoffs: once the
// first provider is back, the others follow within the initial one.
func TestOutageDoesNotGrowBackoff(t *testing.T) {
	bubble(t, func(t *testing.T) {
		first, later := &chainUpstream{}, &chainUpstream{}
		p := startChain(t, first, later)
		time.Sleep(65 * time.Second)
		first.down.Store(true)
		later.down.Store(true)
		time.Sleep(5 * time.Minute)
		first.down.Store(false)
		time.Sleep(25 * time.Second)
		require.True(t, p.targets[0].IsHealthy("http"))
		require.False(t, p.targets[1].IsHealthy("http"))
		later.down.Store(false)
		time.Sleep(healthCheckTaintConfig.InitialWaitTime + 25*time.Second)
		assert.True(t, p.targets[1].IsHealthy("http"))
	})
}

// While the path is refused for a chain conflict, sessions have nowhere to go.
func TestLagKeepsSessionsDuringChainConflict(t *testing.T) {
	ws := func(name string) NodeProviderConfig {
		upstream, _ := wsUpstream(t, false)
		return NodeProviderConfig{Name: name, Connection: ConnectionConfig{
			WebSocket: WebSocketConnection{URL: "ws" + strings.TrimPrefix(upstream.URL, "http")},
		}}
	}
	p := newTestProxy(t, "", ws("a"), ws("b"))
	a, b := p.hcm.GetHealthChecker("a", "websocket"), p.hcm.GetHealthChecker("b", "websocket")
	b.TaintHealthCheck()
	gw := httptest.NewServer(p)
	t.Cleanup(gw.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gw.URL, "http"), nil)
	require.NoError(t, err)
	defer client.Close()

	a.TaintBlockLag("behind")
	p.hcm.chainConflict.Store(true)
	b.RemoveTaint()
	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte("x")))
	_, _, err = client.ReadMessage()
	assert.NoError(t, err)
}

// A provider found lagging while its own check runs is not lifted by that check,
// even if the wait before the lift outlasts the taint.
func TestLagFoundDuringCheckIsKept(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var hc *HealthChecker
		tainted := false
		server := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "eth_call") {
				hc.TaintBlockLag("behind")
				tainted = true
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			mockEVMHealthRPC(w, r)
		}))
		hc = NewHealthChecker(HealthCheckerConfig{
			URL: server.URL, Name: "a", Path: t.Name(), Interval: 2 * time.Minute, Timeout: 45 * time.Second, Logger: quietLogger,
		})
		t.Cleanup(func() {
			hc.Stop()
			hc.httpClient.CloseIdleConnections()
		})
		hc.ethCallCheckCounter.Store(1) // the next check includes eth_call
		hc.CheckAndSetHealth()
		require.True(t, tainted)
		assert.True(t, hc.IsTainted())
	})
}

// losingConn is a connection whose network can go away: from then on what is
// written to it is lost, without an error.
type losingConn struct {
	net.Conn
	lost *atomic.Int32 // connections up to this number
	n    int32
}

func (c losingConn) Write(b []byte) (int, error) {
	if c.n <= c.lost.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// Connections kept open that a network change has cut are dropped at the first
// timeout on one, not tried one by one. Those of a provider that still answers
// other requests stay: it is the request that is slow.
func TestLostConnectionsAreNotReused(t *testing.T) {
	bubble(t, func(t *testing.T) {
		var opened, lost [3]atomic.Int32
		urls := make([]string, 0, 3)
		for i := range 3 {
			url := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(10 * time.Millisecond) // requests overlap, each on its own connection
				if r.URL.RawQuery == "slow" {
					time.Sleep(time.Second)
				}
				mockEVMHealthRPC(w, r)
			})).URL
			urls = append(urls, url)
			addr := strings.TrimPrefix(url, "http://") + ":80"
			dial, _ := fakeDials.Load(addr)
			fakeDials.Store(addr, func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := dial.(func(context.Context, string, string) (net.Conn, error))(ctx, network, addr)
				return losingConn{c, &lost[i], opened[i].Add(1)}, err
			})
		}
		p := newTimeoutProxy(t, 200*time.Millisecond, urls...)
		burst := func() {
			var wg sync.WaitGroup
			for range 10 {
				wg.Go(func() { assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code) })
			}
			wg.Wait()
		}
		for _, target := range p.targets { // each provider's turn to serve
			burst()
			target.httpChecker.TaintHealthCheck()
		}
		for i, target := range p.targets {
			target.httpChecker.RemoveTaint()
			lost[i].Store(opened[i].Load())
		}

		// Failover stops after two timeouts
		assert.Equal(t, http.StatusServiceUnavailable, postRPC(p, "/", nil).Code)
		start := time.Now()
		for range 10 {
			assert.Equal(t, http.StatusOK, postRPC(p, "/", nil).Code)
		}
		assert.Equal(t, 100*time.Millisecond, time.Since(start), "no more timeouts")

		burst()
		before := opened[0].Load()
		var slow sync.WaitGroup
		slow.Go(func() { postRPC(p, "/?slow", nil) })
		time.Sleep(50 * time.Millisecond)
		burst()
		slow.Wait()
		burst()
		assert.LessOrEqual(t, opened[0].Load(), before+2, "connections kept but the slow request's own")
	})
}
