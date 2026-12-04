package proxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

// Tests that wait (timeouts, backoffs, check schedules) run in a synctest
// bubble, where the clock is fake and jumps ahead whenever every goroutine is
// blocked: they take no real time. A bubble can't wait on real sockets, so
// their upstreams are in-memory servers (fakeUpstream), which the proxy and
// health checkers reach through the dialContext hook.

// fakeDials maps "host:port" to the dialer of the in-memory server standing
// for it; any other address is dialed for real.
var (
	fakeDials sync.Map
	fakeSeq   atomic.Int32
)

// TestMain routes the transports' dials through fakeDials.
func TestMain(m *testing.M) {
	dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dial, ok := fakeDials.Load(addr); ok {
			return dial.(func(context.Context, string, string) (net.Conn, error))(ctx, network, addr)
		}
		return new(net.Dialer).DialContext(ctx, network, addr)
	}
	os.Exit(m.Run())
}

// fakeServer serves handler on an in-memory network, under a URL of its own.
// It stands in for httptest.NewServer wherever the test runs in a bubble.
func fakeServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewTestServer(t, handler)
	addr := fmt.Sprintf("up%d.test:80", fakeSeq.Add(1))
	fakeDials.Store(addr, srv.Client().Transport.(*http.Transport).DialContext)
	t.Cleanup(func() { fakeDials.Delete(addr) })
	srv.URL = "http://" + strings.TrimSuffix(addr, ":80")
	return srv
}

// bubble runs a test on the fake clock. Proxies made in it must come from
// newTestProxy or newTimeoutProxy, which end their timers and connections
// with the test: a bubble doesn't finish while goroutines of its own remain.
func bubble(t *testing.T, f func(t *testing.T)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		// Work still in flight when the test returns must settle first: the
		// clock stops with the test, so nothing would time out afterwards
		defer synctest.Wait()
		f(t)
	})
}
