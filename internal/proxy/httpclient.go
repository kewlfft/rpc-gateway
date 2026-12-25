package proxy

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"sync"
	"time"
)

// Shared TLS session cache for faster reconnects to HTTPS upstream RPC hosts.
var tlsSessionCache = tls.NewLRUClientSessionCache(128)

var (
	httpClientsMu sync.Mutex
	httpClients   = make(map[string]*http.Client)
)

// dialContext is the transports' dialer; tests replace it to reach in-memory servers.
var dialContext = new(net.Dialer).DialContext

// CreateOptimizedHTTPClient returns the shared HTTP client for a proxy path, creating it
// on first use. User requests and health checks for the same path share one connection
// pool; the timeout of the first call for a key wins.
func CreateOptimizedHTTPClient(key string, timeout time.Duration) *http.Client {
	httpClientsMu.Lock()
	defer httpClientsMu.Unlock()

	if client, ok := httpClients[key]; ok {
		return client
	}

	// Connecting is bounded, or a hung dial or TLS handshake leaks; not by
	// timeout, as a slow one completes after its request gave up, for the next to use
	connectTimeout := max(timeout, 10*time.Second)

	client := &http.Client{
		Timeout: timeout,
		// Live requests don't follow redirects (a 3xx is a provider failure), so
		// health checks must not either, or a redirecting provider would pass
		// every check and fail every request
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				ctx, cancel := context.WithTimeout(ctx, connectTimeout)
				defer cancel()
				return dialContext(ctx, network, addr)
			},
			MaxIdleConns:          512,
			MaxIdleConnsPerHost:   64,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: timeout,
			TLSHandshakeTimeout:   connectTimeout,
			DisableCompression:    true, // forward gzip as-is instead of auto-decompressing
			ForceAttemptHTTP2:     true,
			// Ping an HTTP/2 connection idle for timeout and drop it if the ping goes
			// unanswered (15 s default): without this a connection dead after a
			// network blip is reused forever
			HTTP2: &http.HTTP2Config{SendPingTimeout: timeout},
			TLSClientConfig: &tls.Config{
				ClientSessionCache: tlsSessionCache,
			},
		},
	}
	httpClients[key] = client
	return client
}
