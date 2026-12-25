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

// rateLimitedError is a health check or WebSocket dial answered with HTTP 429, or with a
// rate-limit JSON-RPC error; wait is the provider's Retry-After hint (0 if none).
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

// statusError describes a non-200 health check response.
func statusError(resp *http.Response) error {
	if resp.StatusCode == http.StatusTooManyRequests {
		return &rateLimitedError{retryAfter(resp.Header)}
	}
	return fmt.Errorf("unexpected status code: %d", resp.StatusCode)
}

// dialError adds to a failed WebSocket dial the handshake's HTTP status, which
// says why (e.g. 403 IP blocked, 429 rate limited); resp is nil without one.
func dialError(err error, resp *http.Response) error {
	if resp == nil {
		return err
	}
	return fmt.Errorf("%w (%w)", err, statusError(resp))
}

// sha256PrecompileProbe is eth_call against the EVM SHA-256 precompile (0x02).
// The precompile returns a deterministic hash of the calldata, proving the node
// executed EVM/precompile logic — not merely stubbed eth_call or echoed input.
const (
	sha256PrecompileInput  = "0xdeadbeef"
	sha256PrecompileExpect = "0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"
)

func performEthCallHealthCheck(ctx context.Context, client *http.Client, url string, headers map[string]string) error {
	const ethCallRaw = `{
		"method": "eth_call",
		"params": [
			{
				"to": "0x0000000000000000000000000000000000000002",
				"data": "` + sha256PrecompileInput + `"
			},
			"latest"
		],
		"id": 1,
		"jsonrpc": "2.0"
	}`

	req, err := newPost(ctx, url, ethCallRaw, headers)
	if err != nil {
		return fmt.Errorf("ethCallHealth: new request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ethCallHealth: do request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("ethCallHealth: %w", statusError(resp))
	}

	var result JSONRPCResponse
	if err := jsonv2.UnmarshalRead(resp.Body, &result); err != nil {
		return fmt.Errorf("ethCallHealth: decode: %w", err)
	}
	if err := result.Error.err(); err != nil {
		return fmt.Errorf("ethCallHealth: %w", err)
	}
	if result.Result == nil || result.Result == "" {
		return fmt.Errorf("ethCallHealth: empty result")
	}

	resultStr, ok := result.Result.(string)
	if !ok {
		return fmt.Errorf("invalid result type")
	}
	if !strings.EqualFold(resultStr, sha256PrecompileExpect) {
		return fmt.Errorf("ethCallHealth: unexpected result %q", resultStr)
	}
	return nil
}
