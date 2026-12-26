package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	jsonv2 "encoding/json/v2"

	"github.com/gorilla/websocket"
)

type JSONRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// parseHex parses a 0x-prefixed (or bare) hex quantity to uint64.
func parseHex(s string) (uint64, error) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if len(s) == 0 {
		return 0, errors.New("empty hex quantity")
	}
	return strconv.ParseUint(s, 16, 64)
}

// rateLimitedError is a provider's HTTP 429, or its rate-limit JSON-RPC error; wait is the provider's Retry-After hint (0 if none).
type rateLimitedError struct{ wait time.Duration }

func (e *rateLimitedError) Error() string { return "rate limited" }

// rateLimited reports whether a JSON-RPC error is the provider's rate limit or
// quota. A revert reason (code 3) is the contract's own text, whatever it says.
func (e *JSONRPCError) rateLimited() bool {
	if e == nil || e.Code == 3 {
		return false
	}
	m := strings.ToLower(e.Message)
	return e.Code == http.StatusTooManyRequests || (!strings.Contains(m, "revert") &&
		(strings.Contains(m, "rate limit") || strings.Contains(m, "too many requests") || strings.Contains(m, "request limit reached")))
}

// err returns e as an error, a rateLimitedError if it is one; nil if e is nil.
func (e *JSONRPCError) err() error {
	switch {
	case e == nil:
		return nil
	case e.rateLimited():
		return fmt.Errorf("RPC error: %s: %w", e.Message, &rateLimitedError{})
	}
	return fmt.Errorf("RPC error: code=%d message=%s", e.Code, e.Message)
}

// rateLimitedBody reports whether a whole response body, gzipped if encoding
// says so, is a JSON-RPC rate-limit error (see rateLimited), or a batch of nothing else.
func rateLimitedBody(b []byte, encoding string) bool {
	if strings.EqualFold(encoding, "gzip") {
		if len(b) > 1<<10 {
			return false // errors compress to less: spare unzipping a real answer
		}
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return false
		}
		if b, err = io.ReadAll(io.LimitReader(zr, 64<<10)); err != nil {
			return false
		}
	}
	if !bytes.Contains(b, []byte(`"error"`)) {
		return false
	}
	if !bytes.HasPrefix(bytes.TrimSpace(b), []byte("[")) {
		b = slices.Concat([]byte("["), b, []byte("]"))
	}
	var out []struct {
		Error *JSONRPCError `json:"error"`
	}
	if jsonv2.Unmarshal(b, &out) != nil {
		return false
	}
	for _, r := range out {
		if !r.Error.rateLimited() {
			return false
		}
	}
	return len(out) > 0
}

// newPost builds a health-check POST with the provider's headers. It is marked
// idempotent (the nil key is not sent), so the transport resends it when the
// provider closes a kept-alive connection as it goes out.
func newPost(ctx context.Context, url, body string, headers map[string]string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header["Idempotency-Key"] = nil
	setHeaders(req, headers)
	return req, nil
}

// setHeaders sets a provider's configured headers on req.
func setHeaders(req *http.Request, headers map[string]string) {
	for key, value := range headers {
		if strings.EqualFold(key, "Host") {
			req.Host = value // net/http ignores it among the headers
			continue
		}
		req.Header.Set(key, value)
	}
}

// statusError describes a failed provider response.
func statusError(resp *http.Response) error {
	if resp.StatusCode == http.StatusTooManyRequests {
		return &rateLimitedError{retryAfter(resp.Header)}
	}
	return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
}

// dialWebSocket opens a WebSocket connection to a provider. The error of a refused
// handshake has its HTTP status, which says why (e.g. 403 IP blocked, 429 rate limited).
func dialWebSocket(ctx context.Context, url string, timeout time.Duration) (*websocket.Conn, error) {
	dialer := websocket.Dialer{
		HandshakeTimeout:  timeout,
		ReadBufferSize:    bufferSize,
		WriteBufferSize:   bufferSize,
		EnableCompression: true,
	}
	conn, resp, err := dialer.DialContext(ctx, url, nil)
	if resp != nil {
		_ = resp.Body.Close() // handshake response: nothing to read
		if err != nil {
			err = fmt.Errorf("%w (%w)", err, statusError(resp))
		}
	}
	return conn, err
}

// Input and result of an eth_call to the EVM SHA-256 precompile (0x02).
// The precompile returns a deterministic hash of the calldata, proving the node
// executed EVM/precompile logic — not merely stubbed eth_call or echoed input.
const (
	sha256PrecompileInput  = "0xdeadbeef"
	sha256PrecompileExpect = "0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"
)

func (h *HealthChecker) callSHA256(ctx context.Context) error {
	call := map[string]string{"to": "0x0000000000000000000000000000000000000002", "data": sha256PrecompileInput}
	resp, err := h.call(ctx, "eth_call", call, "latest")
	if err != nil {
		return err
	}
	if result, _ := resp.Result.(string); !strings.EqualFold(result, sha256PrecompileExpect) {
		return fmt.Errorf("unexpected result %v", resp.Result)
	}
	return nil
}
