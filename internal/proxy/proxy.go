package proxy

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	rpcerrors "github.com/kewlfft/rpc-gateway/internal/errors"
)

// Proxy represents an RPC proxy with health checking and failover
type Proxy struct {
	hcm         *HealthCheckManager
	timeout     time.Duration
	logger      *slog.Logger
	targets     []*NodeProvider
	chainType   string
	healthyPool sync.Pool
}

// RandomizeProviders randomizes the order of providers
func (p *Proxy) RandomizeProviders() {
	rand.Shuffle(len(p.targets), func(i, j int) { //nolint:gosec // provider order, not a secret
		p.targets[i], p.targets[j] = p.targets[j], p.targets[i]
	})
}

// NewProxy creates a new proxy
func NewProxy(config Config) (*Proxy, error) {
	// Create health check manager
	hcm, err := NewHealthCheckManager(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create health check manager: %w", err)
	}

	proxy := &Proxy{
		hcm:       hcm,
		timeout:   config.Timeout,
		logger:    config.Logger,
		chainType: config.ChainType,
	}
	proxy.healthyPool.New = func() any { return new(make([]*NodeProvider, 0, len(config.Targets))) }

	// Create providers for each target with pre-allocated capacity
	proxy.targets = make([]*NodeProvider, 0, len(config.Targets))
	for _, target := range config.Targets {
		p := NewNodeProvider(target, config.Timeout, config.Logger)
		// Link health checkers directly to the node provider for high performance health checks
		wsChecker := hcm.GetHealthChecker(target.Name, "websocket")
		p.SetHealthCheckers(hcm.GetHealthChecker(target.Name, "http"), wsChecker)
		if ws := p.GetWebSocketProxy(); ws != nil && wsChecker != nil {
			wsChecker.SetUnhealthyCallback(func() {
				if n := len(ws.closeSessions()); n > 0 {
					config.Logger.Info("closed websocket sessions of unhealthy provider",
						"path", config.Path, "name", target.Name, "sessions", n)
				}
			})
		}
		proxy.targets = append(proxy.targets, p)
	}

	// The health check manager is started by RPCGateway.Start()
	return proxy, nil
}

// HasNodeProviderFailed checks if a provider has failed based on status code
func (p *Proxy) HasNodeProviderFailed(statusCode int) bool {
	// Consider any non-2xx status code as a failure
	return statusCode < 200 || statusCode >= 300
}

// isHopByHop reports whether a canonical header key applies to a single connection
// and must not be forwarded by a proxy (RFC 9110 section 7.6.1).
func isHopByHop(key string) bool {
	switch key {
	case "Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authenticate",
		"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}

// withoutHopByHop returns h, or a copy of h without hop-by-hop headers (including
// any listed in Connection) if it has any. h itself is never modified.
func withoutHopByHop(h http.Header) http.Header {
	has := false
	for k := range h { // a handful of keys: cheaper than probing each hop-by-hop name
		if isHopByHop(k) {
			has = true
			break
		}
	}
	if !has {
		return h
	}
	out := h.Clone()
	for _, v := range out["Connection"] {
		for name := range strings.SplitSeq(v, ",") {
			out.Del(strings.TrimSpace(name))
		}
	}
	for k := range out {
		if isHopByHop(k) {
			delete(out, k)
		}
	}
	return out
}

// isClientError reports whether an upstream status most likely reflects a bad
// request rather than a bad provider. Such responses fail over without tainting.
// On Tron the client's path is forwarded, so a 404 is a mistyped path.
func (p *Proxy) isClientError(status int) bool {
	switch status {
	case http.StatusNotFound:
		return p.chainType == "tron"
	case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusRequestEntityTooLarge,
		http.StatusRequestURITooLong, http.StatusUnsupportedMediaType,
		http.StatusUnprocessableEntity, http.StatusRequestHeaderFieldsTooLarge:
		return true
	}
	return false
}

// isRefusal reports whether an upstream error status says nothing about the
// provider's health: fail over without tainting, but it isn't the client's error.
// A 401 or 403 may be about a method outside the provider's plan, and a 404 about
// the request's Content-Type (Nethermind). A dead key or URL fails the health
// checks too, which taint for it.
func isRefusal(status int) bool {
	return status < 500 && status != http.StatusTooManyRequests && status != http.StatusRequestTimeout
}

// retryAfter reads how long a rate-limited provider asks us to wait: Retry-After
// (seconds or HTTP date), else X-RateLimit-Reset (seconds, or a Unix timestamp).
// It returns 0 when the provider gives no usable hint.
func retryAfter(h http.Header) time.Duration {
	if v := h.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil {
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(v); err == nil {
			return time.Until(t)
		}
	}
	if secs, err := strconv.ParseInt(h.Get("X-Ratelimit-Reset"), 10, 64); err == nil && secs > 0 {
		if secs > 1e11 { // Unix timestamp in milliseconds
			secs /= 1000
		}
		if secs > 1e9 { // Unix timestamp
			return time.Until(time.Unix(secs, 0))
		}
		return time.Duration(secs) * time.Second
	}
	return 0
}

// joinQuery appends the client's query to the provider URL's own query, so
// provider credentials passed as query parameters are kept.
func joinQuery(provider, client string) string {
	switch {
	case provider == "":
		return client
	case client == "":
		return provider
	}
	return provider + "&" + client
}

// appendPath appends an API path (with its leading slash) to a provider URL,
// ahead of the URL's query if it has one and without doubling a trailing slash.
func appendPath(base, path string) string {
	base, query, hasQuery := strings.Cut(base, "?")
	out := strings.TrimSuffix(base, "/") + path
	if hasQuery {
		out += "?" + query
	}
	return out
}

// copyResponse copies headers, status code, and body from the source response to the target response writer:
// head, the part of the body already read, then the rest of it.
// An error is the provider's if resp.Body recorded one (see stallTimeoutReader), else the client's.
func (p *Proxy) copyResponse(w http.ResponseWriter, resp *http.Response, head, buf []byte) error {
	maps.Copy(w.Header(), withoutHopByHop(resp.Header))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(head); err != nil { //nolint:gosec // a proxy passes the answer on as is
		return err
	}

	// Stream the rest of the body directly. The body wrapper hides WriterTo, so give
	// io.CopyBuffer a buffer for writers without ReadFrom (http.response has
	// ReadFrom and streams through its own bufio buffer instead).
	_, err := io.CopyBuffer(w, resp.Body, buf)
	return err
}

// getConnectionType determines the connection type based on the request
func (p *Proxy) getConnectionType(r *http.Request) string {
	if websocket.IsWebSocketUpgrade(r) {
		return "websocket"
	}
	return "http"
}

// maxSuspectFailures is how many providers a request may time out or get a 5xx
// on before failover stops: by then the request itself is the likely cause.
// A 408 counts as a 5xx here and below.
const maxSuspectFailures = 2

// suspectTaintThreshold is how many requests in a row must time out or get a
// 5xx on a provider, with no success in between, before it is tainted.
const suspectTaintThreshold = 3

// requestState tracks one client request across the providers it is tried on.
type requestState struct {
	suspect   int             // timeouts and 5xx so far: may be caused by the request itself
	seen      uint32          // the provider's suspectFailures when the current attempt started
	clientErr int             // status of a provider's client-error answer, if any: the request's own mistake
	providers []*NodeProvider // to try it on, in order
}

// handleProviderFailure taints the failed provider and logs the failure.
// A timeout or 5xx (suspect) may be caused by the request itself, e.g. a
// heavy trace or eth_call that is slow everywhere. Only the first one of a
// request counts against a provider, and the provider is tainted once
// suspectTaintThreshold requests in a row have failed on it that way, so
// expensive requests can't take healthy providers out. The count moves only
// from the attempt's snapshot of it, so failures of overlapping requests
// count once, and a success during the attempt usually voids its failure.
// Connection errors, timeouts included, say something about the provider and always taint.
func (p *Proxy) handleProviderFailure(target *NodeProvider, r *http.Request, rs *requestState, suspect bool, start time.Time, statusCode int, err error) {
	name := target.Name()
	duration := time.Since(start).Milliseconds()

	connectionType := p.getConnectionType(r)
	if suspect {
		rs.suspect++
	}
	if hc := target.HealthChecker(connectionType); hc != nil {
		switch {
		case !suspect:
			hc.TaintHTTP()
		case rs.suspect == 1 && hc.suspectFailures.CompareAndSwap(rs.seen, rs.seen+1) && rs.seen+1 >= suspectTaintThreshold:
			hc.suspectFailures.Store(0)
			hc.TaintHTTP()
		}
	}

	p.logger.Debug("provider failed, trying next",
		"provider", name,
		"status", statusCode,
		"error", err,
		"method", r.Method,
		"upstream_path", r.URL.Path,
		"path", p.hcm.path,
		"duration_ms", duration,
		"connectionType", connectionType,
	)
}

func (p *Proxy) logSuccessfulRequest(r *http.Request, name string, status int, start time.Time) {
	// Hot path: skip building log attributes unless debug is enabled
	if !p.logger.Enabled(r.Context(), slog.LevelDebug) {
		return
	}
	duration := time.Since(start).Milliseconds()
	p.logger.Debug("request handled",
		"provider", name,
		"status", status,
		"method", r.Method,
		"path", p.hcm.path,
		"duration_ms", duration,
	)
}

// errUpstreamTimeout is the cancel cause when a provider exceeds the timeout,
// either waiting for response headers or within a single body read.
var errUpstreamTimeout = errors.New("upstream timeout")

// WriteTimeout is the gateway server's write timeout. The server counts it
// from the request's arrival; restartWriteTimeout counts it again from each read
// of the response, so neither waiting on providers nor a long response eats it,
// only a client that takes this long over one read's worth of data.
const WriteTimeout = 90 * time.Second

func restartWriteTimeout(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(WriteTimeout))
}

var copyBufPool = sync.Pool{New: func() any { return new(make([]byte, 32<<10)) }}

// maxReadAheadBody caps what is read ahead of a response body to look for a
// rate-limit error (see readAhead): a few hundred bytes, for each call of a batch.
const maxReadAheadBody = 4096

// stallTimeoutReader arms the timer for the duration of each Read only, so time
// spent writing to a slow client is never counted against the provider.
//
// It also records a failed read in err, which tells a provider failing
// mid-response from a client that stopped reading: the copy returns an error
// either way, and both sides can fail with the same one (connection reset).
type stallTimeoutReader struct {
	io.ReadCloser
	w       http.ResponseWriter // its write timeout restarts after each read
	timer   *time.Timer
	timeout time.Duration
	err     error // first read error other than io.EOF
}

func (s *stallTimeoutReader) Read(b []byte) (int, error) {
	s.timer.Reset(s.timeout)
	n, err := s.ReadCloser.Read(b)
	s.timer.Stop()
	restartWriteTimeout(s.w)
	if err != nil && err != io.EOF && s.err == nil {
		s.err = err
	}
	return n, err
}

// forwardResult tells ServeHTTP whether to try the next provider.
type forwardResult int

const (
	forwardRetry forwardResult = iota // failed before anything was written to the client
	forwardDone                       // response sent, or client gone / response already committed
)

// readAhead reads a small body, or the start of one of unknown length (chunked),
// into buf, and reports whether it is a rate-limit error. The read still times
// out, and records its error, per stallTimeoutReader.
func readAhead(method string, resp *http.Response, buf []byte) (head []byte, limited bool) {
	n := resp.ContentLength
	if n == 0 || (n > maxReadAheadBody && !isHTML(resp)) || method == http.MethodHead {
		return nil, false
	}
	if n < 0 || n > maxReadAheadBody {
		n = maxReadAheadBody
	}
	read, _ := io.ReadFull(resp.Body, buf[:n]) // short if the body ends first
	head = buf[:read]
	// Of unknown length, a full buffer is the start of a longer body, not a small error
	limited = (resp.ContentLength > 0 || read < maxReadAheadBody) && resp.StatusCode < 300 && rateLimitedBody(head, resp.Header.Get("Content-Encoding"))
	return head, limited
}

func isHTML(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html")
}

// isWebPage reports whether a response whose body starts with head is a web page
// (maintenance, a login) rather than an answer, which some may serve as text/html.
func isWebPage(resp *http.Response, head []byte) bool {
	if !isHTML(resp) {
		return false
	}
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(bytes.NewReader(head))
		if err != nil {
			return false
		}
		start := make([]byte, 64)
		n, _ := io.ReadFull(zr, start) // short if the page or head ends first
		head = start[:n]
	}
	return bytes.HasPrefix(bytes.TrimSpace(head), []byte("<"))
}

// forwardRequest handles both standard and Tron requests with direct streaming
// header is the client's header without hop-by-hop fields; it must not be modified.
// If last is set, a client-error response is returned to the client instead of failing over.
func (p *Proxy) forwardRequest(w http.ResponseWriter, r *http.Request, rs *requestState, header http.Header, body []byte, start time.Time, target *NodeProvider, urlPath string, last bool) forwardResult {
	name := target.Name()
	hc := target.httpChecker // never nil: it is what makes target a candidate
	rs.seen = hc.suspectFailures.Load()
	answers := hc.answers.Load()

	// Detached from r.Context(), so a client cancel never looks like a provider failure.
	// One timer enforces p.timeout twice: first until the response headers arrive,
	// then per body read (see stallTimeoutReader), so a large response may stream
	// for as long as it needs while a stalled provider is still cut off.
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	timer := time.AfterFunc(p.timeout, func() { cancel(errUpstreamTimeout) })
	defer timer.Stop()
	var connected, reused atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			connected.Store(true)
			reused.Store(info.Reused)
		},
	})

	// Create request with proper URL using the new context
	// urlPath is a configured provider's URL (plus, on Tron, the client's path)
	req, err := http.NewRequestWithContext(traced, r.Method, urlPath, bytes.NewReader(body)) //nolint:gosec // see above
	if err != nil {
		p.logger.Error("Failed to create request",
			"error", err,
			"method", r.Method,
			"path", r.URL.Path,
			"provider_url", urlPath)
		p.handleProviderFailure(target, r, rs, false, start, http.StatusServiceUnavailable, err)
		return forwardRetry
	}

	req.URL.RawQuery = joinQuery(req.URL.RawQuery, r.URL.RawQuery)

	customHeaders := target.config.Connection.HTTP.Headers
	if len(customHeaders) == 0 && req.URL.User == nil {
		// Nothing to add: forward the client's headers as-is. The transport never
		// modifies request headers, so sharing the map is safe and saves a copy.
		req.Header = header
	} else {
		// Copy so provider-specific headers never leak into the shared header,
		// which is reused when failing over to the next provider
		maps.Copy(req.Header, header)
		setHeaders(req, customHeaders)
		// Basic auth from a "user:pass@" provider URL, as http.Client would add it
		if u := req.URL.User; u != nil && req.Header.Get("Authorization") == "" {
			password, _ := u.Password()
			req.SetBasicAuth(u.Username(), password)
		}
	}

	// Call the transport directly: http.Client would clone all headers (for redirects)
	// and arm a second deadline timer per request. Our ctx already enforces p.timeout,
	// and redirects are not followed (a 3xx counts as a provider failure).
	resp, err := hc.httpClient.Transport.RoundTrip(req) // connections shared with the health checks
	if err != nil {
		// Our timer, or the transport's ResponseHeaderTimeout (same duration),
		// whichever fired first
		netErr, isNetErr := errors.AsType[net.Error](err)
		timedOut := errors.Is(context.Cause(ctx), errUpstreamTimeout) || (isNetErr && netErr.Timeout())
		if timedOut {
			p.logger.Warn("No response headers within timeout",
				"error", err,
				"url", urlPath,
				"method", r.Method,
				"connected", connected.Load(),
				"timeout", p.timeout)
		} else {
			p.logger.Error("Request failed",
				"error", err,
				"url", urlPath,
				"method", r.Method)
		}
		// Without a connection, the request can't be what took too long
		suspect := timedOut && connected.Load()
		if suspect && reused.Load() && hc.answers.Load() == answers {
			// Maybe not the request, but a network change that cut all the provider's
			// open connections: the next requests would time out on them one by one
			hc.httpClient.CloseIdleConnections()
		}
		p.handleProviderFailure(target, r, rs, suspect, start, http.StatusServiceUnavailable, err)
		return forwardRetry
	}
	hc.answers.Add(1)
	defer resp.Body.Close()
	// Headers are in: from now on the timeout applies to each body read, not the total
	timer.Stop()
	respBody := &stallTimeoutReader{ReadCloser: resp.Body, w: w, timer: timer, timeout: p.timeout}
	resp.Body = respBody

	// A bad request (e.g. a GET, malformed JSON) gets the same answer from every
	// provider: try the next one without tainting, and hand the last answer back.
	if p.isClientError(resp.StatusCode) && !last {
		rs.clientErr = resp.StatusCode
		p.logger.Debug("provider rejected request as client error, trying next",
			"provider", name,
			"status", resp.StatusCode,
			"method", r.Method,
			"path", p.hcm.path)
		return forwardRetry
	}

	// Check for non-2xx status codes
	if p.HasNodeProviderFailed(resp.StatusCode) && !p.isClientError(resp.StatusCode) {
		if isRefusal(resp.StatusCode) {
			p.logger.Debug("provider refused request, trying next",
				"provider", name,
				"status", resp.StatusCode,
				"method", r.Method,
				"path", p.hcm.path)
			return forwardRetry
		}
		p.logger.Error("Provider returned error status",
			"provider", name,
			"status", resp.StatusCode,
			"method", r.Method,
			"url", urlPath)
		if resp.StatusCode == http.StatusTooManyRequests {
			hc.TaintRateLimited(retryAfter(resp.Header)) // handleProviderFailure's taint is then a no-op
		}
		suspect := resp.StatusCode != http.StatusTooManyRequests // a 5xx or 408; a 429 is about the provider
		p.handleProviderFailure(target, r, rs, suspect, start, resp.StatusCode, nil)
		return forwardRetry
	}

	// A rate-limit JSON-RPC error in a 2xx is a 429 in all but status. It is handed
	// back to the client if there is no other provider to try.
	buf := copyBufPool.Get().(*[]byte) //nolint:forcetypeassert // the pool only holds *[]byte
	defer copyBufPool.Put(buf)
	head, limited := readAhead(r.Method, resp, *buf)
	if respBody.err != nil {
		// Out of time before any answer: as suspect as waiting for the headers
		timedOut := errors.Is(context.Cause(ctx), errUpstreamTimeout)
		p.handleProviderFailure(target, r, rs, timedOut, start, resp.StatusCode, respBody.err)
		return forwardRetry
	}
	if isWebPage(resp, head) {
		p.logger.Debug("provider answered with a web page, trying next", "provider", name, "path", p.hcm.path)
		return forwardRetry
	}
	if limited {
		hc.TaintRateLimited(retryAfter(resp.Header))
		if !last || len(p.withTainted(rs, "http")) > len(rs.providers) {
			p.handleProviderFailure(target, r, rs, false, start, resp.StatusCode, &rateLimitedError{})
			return forwardRetry
		}
	}

	// The provider answered: earlier timeouts or 5xx on it were the requests' own
	if hc.suspectFailures.Load() != 0 {
		hc.suspectFailures.Store(0)
	}

	if err := p.copyResponse(w, resp, head, *buf); err != nil {
		// Headers are already sent, so there is no failing over either way
		if respBody.err == nil {
			// The write failed: client gone or too slow to read. Not the provider's fault
			p.logger.Debug("Client disconnected during response streaming",
				"error", err,
				"url", urlPath,
				"method", r.Method)
			return forwardDone
		}
		p.logger.Error("Provider failed during response streaming",
			"error", err,
			"provider", name,
			"url", urlPath,
			"method", r.Method,
			"path", p.hcm.path)
		p.handleProviderFailure(target, r, rs, false, start, resp.StatusCode, err)
		// Abort the connection instead of ending the response cleanly: a chunked
		// response cut short would otherwise look complete to the client
		panic(http.ErrAbortHandler)
	}

	p.logSuccessfulRequest(r, name, resp.StatusCode, start)
	return forwardDone
}

// ServeHTTP forwards the request to the first healthy provider, failing over on errors.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	connType := p.getConnectionType(r)
	isWebSocket := connType == "websocket"

	var bodyBytes []byte
	if !isWebSocket {
		var err error
		bodyBytes, err = readBody(w, r)
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			rpcerrors.WriteJSONRPCError(w, r, fmt.Sprintf("Request body exceeds %d bytes", MaxRequestBodySize), http.StatusRequestEntityTooLarge, nil)
			return
		}
		if err != nil {
			p.logger.Error("failed to read request body",
				"error", err,
				"method", r.Method,
				"path", r.URL.Path)
			rpcerrors.WriteJSONRPCError(w, r, "Failed to read request body", http.StatusBadRequest, nil)
			return
		}
	}

	if p.hcm.ChainConflict() {
		rpcerrors.WriteJSONRPCError(w, r, fmt.Sprintf("Providers for chain %s report different networks (chain ID or genesis hash); see the gateway log", p.hcm.path), http.StatusServiceUnavailable, bodyBytes)
		return
	}

	pooled := p.getHealthyProviders(connType)
	defer p.healthyPool.Put(pooled)
	healthyProviders := *pooled
	if len(healthyProviders) == 0 {
		// Last resort: every endpoint tainted at once more likely means a
		// problem on our side (network, DNS) than all providers failing, so
		// try the tainted ones rather than refuse the request
		healthyProviders = p.appendLastResortProviders(healthyProviders, connType)
		if len(healthyProviders) > 0 {
			p.logger.Debug("no healthy providers, trying tainted ones", "path", p.hcm.path, "count", len(healthyProviders))
		}
	}
	if len(healthyProviders) == 0 {
		providerDetails := p.collectProviderDetails(connType)
		rpcerrors.WriteJSONRPCError(w, r, fmt.Sprintf("No healthy providers available for chain %s", p.hcm.path), http.StatusServiceUnavailable, bodyBytes, providerDetails...)
		return
	}

	var header http.Header
	if !isWebSocket {
		header = withoutHopByHop(r.Header)
		// Marks the request idempotent (a nil key is not sent), so the transport
		// resends it when the provider closes a kept-alive connection as it goes out
		if _, ok := header["Idempotency-Key"]; !ok {
			header["Idempotency-Key"] = nil
		}
		// Credentials are the provider config's, never the client's
		delete(header, "Authorization")
		delete(header, "Cookie")
	}

	rs := requestState{providers: healthyProviders}
	for i := 0; i < len(rs.providers); i++ {
		target := rs.providers[i]
		name := target.Name()

		// Client gone: don't fail over (or taint) on its behalf
		if i > 0 && r.Context().Err() != nil {
			// It may have closed its sending side only, and still read the answer
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		if isWebSocket {
			wsProxy := target.GetWebSocketProxy()
			if wsProxy == nil {
				continue
			}

			// Dial upstream BEFORE upgrading (the upgrade commits the HTTP response),
			// so a failed dial can still fail over to the next provider
			targetConn, err := wsProxy.createNewConnection()
			if err != nil {
				if hc := target.HealthChecker(connType); hc != nil {
					if rl, ok := errors.AsType[*rateLimitedError](err); ok {
						hc.TaintRateLimited(rl.wait)
					} else {
						hc.TaintHTTP()
					}
				}
				p.logger.Debug("WebSocket connection failed, trying next provider",
					"failed_provider", name,
					"total_providers", len(rs.providers))
				if i == len(rs.providers)-1 {
					rs.providers = p.withTainted(&rs, connType)
				}
				continue
			}
			// Connected - safe to upgrade; the proxy takes over targetConn
			wsProxy.serve(w, r, targetConn)
			return
		}

		url := target.config.Connection.HTTP.URL
		if p.chainType == "tron" {
			// Escaped form, so encoded characters (e.g. %3F) keep their meaning
			url = appendPath(url, r.URL.EscapedPath())
		}

		last := i == len(rs.providers)-1
		if p.forwardRequest(w, r, &rs, header, bodyBytes, start, target, url, last) == forwardDone {
			return
		}
		if last {
			rs.providers = p.withTainted(&rs, connType)
		}
		if rs.suspect >= maxSuspectFailures {
			p.logger.Warn("request timed out or failed on several providers, not failing over further",
				"path", p.hcm.path, "providers_failed", i+1, "timeouts_or_5xx", rs.suspect)
			break
		}
	}

	restartWriteTimeout(w)
	providerDetails := p.collectProviderDetails(connType)
	msg := fmt.Sprintf("All providers failed for chain %s", p.hcm.path)
	if rs.clientErr != 0 {
		msg = fmt.Sprintf("Request rejected by a provider (HTTP %d); other providers failed for chain %s", rs.clientErr, p.hcm.path)
	}
	rpcerrors.WriteJSONRPCError(w, r, msg, cmp.Or(rs.clientErr, http.StatusServiceUnavailable), bodyBytes, providerDetails...)
}

// MaxRequestBodySize caps HTTP request bodies (16 MiB: far above blob transactions
// or large batches), so a client cannot make the gateway buffer unbounded data.
const MaxRequestBodySize = 16 << 20

// readBody reads and closes the request body, up to MaxRequestBodySize, sizing
// the buffer from Content-Length when known to avoid repeated growth.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	defer r.Body.Close()
	if r.ContentLength > MaxRequestBodySize {
		return nil, &http.MaxBytesError{Limit: MaxRequestBodySize}
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodySize)
	if n := r.ContentLength; n > 0 && n <= maxPresizedBody {
		// net/http caps the body at Content-Length, so an exact-size read suffices
		buf := make([]byte, n)
		if _, err := io.ReadFull(r.Body, buf); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return buf, nil
	}
	return io.ReadAll(r.Body)
}

// maxPresizedBody caps the Content-Length we trust for pre-allocation.
const maxPresizedBody = 1 << 20

// GetHealthCheckManager returns the health check manager for this proxy
func (p *Proxy) GetHealthCheckManager() *HealthCheckManager {
	return p.hcm
}

// CloseWebSockets ends the path's open WebSocket sessions and waits for their end.
func (p *Proxy) CloseWebSockets() {
	var closing []*wsSession
	for _, target := range p.targets {
		if ws := target.GetWebSocketProxy(); ws != nil {
			closing = append(closing, ws.closeSessions()...)
		}
	}
	for _, s := range closing {
		<-s.done
	}
}

// GetChainType returns the chain type of the proxy
func (p *Proxy) GetChainType() string {
	return p.chainType
}

// GetTargets returns the targets slice (not a copy)
func (p *Proxy) GetTargets() []*NodeProvider {
	return p.targets
}

// getHealthyProviders returns only healthy providers for the given connection type.
// The slice is pooled (by pointer, so pooling it doesn't allocate): put it back
// in healthyPool when done. Its capacity holds every provider, so appending to
// it never moves it.
func (p *Proxy) getHealthyProviders(connType string) *[]*NodeProvider {
	healthy := p.healthyPool.Get().(*[]*NodeProvider) //nolint:forcetypeassert // the pool only holds this type
	*healthy = (*healthy)[:0]
	for _, target := range p.targets {
		if target.IsHealthy(connType) {
			*healthy = append(*healthy, target)
		}
	}
	return healthy
}

// withTainted returns the request's providers, all of which failed it, with the
// tainted ones to try next: one may have recovered since. None is added after a
// response timeout, 5xx or client error: that may be the request's own doing, not
// worth waiting on dead providers for.
func (p *Proxy) withTainted(rs *requestState, connType string) []*NodeProvider {
	if rs.suspect > 0 || rs.clientErr != 0 {
		return rs.providers
	}
	return p.appendLastResortProviders(rs.providers, connType)
}

// appendLastResortProviders appends the providers not in dst that have a health
// checker for connType and are on the path's chain, tainted or not. Those that
// failed a health check come last: a live request may have tainted the others
// through no fault of theirs (a heavy trace cut short on every provider).
func (p *Proxy) appendLastResortProviders(dst []*NodeProvider, connType string) []*NodeProvider {
	for _, all := range []bool{false, true} {
		for _, target := range p.targets {
			if hc := target.HealthChecker(connType); hc != nil && !hc.wrongChain.Load() &&
				(all || !hc.awaitsRecheck()) && !slices.Contains(dst, target) {
				dst = append(dst, target)
			}
		}
	}
	return dst
}

// collectProviderDetails collects diagnostic information about all providers
func (p *Proxy) collectProviderDetails(connType string) []string {
	providerDetails := make([]string, len(p.targets))
	for i, target := range p.targets {
		name := target.Name()
		checker := target.HealthChecker(connType)
		switch {
		case checker == nil:
			providerDetails[i] = name + ":no_checker"
		case checker.IsTainted():
			providerDetails[i] = name + ":tainted"
		case checker.wrongChain.Load():
			providerDetails[i] = name + ":wrong_chain"
		default:
			providerDetails[i] = name + ":healthy"
		}
	}
	return providerDetails
}
