package proxy

import (
	"bytes"
	"compress/gzip"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createConfig() Config {
	return Config{
		Timeout: time.Second * 3,
		HealthChecks: HealthCheckConfig{
			Interval:           time.Second * 5,
			BlockDiffThreshold: 2,
		},
		Targets: []NodeProviderConfig{},
	}
}

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write([]byte(s))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func gunzipped(t *testing.T, b []byte) string {
	t.Helper()
	r, err := gzip.NewReader(bytes.NewReader(b))
	require.NoError(t, err)
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(out)
}

// rpcErrorMessage is the message of the JSON-RPC error the gateway answered.
func rpcErrorMessage(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	var response struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	require.NoError(t, jsonv2.Unmarshal(rr.Body.Bytes(), &response))
	return response.Error.Message
}

func unavailable(w http.ResponseWriter, _ *http.Request) {
	http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
}

// A failing first provider: the request body goes on to the next one, whose
// answer comes back unchanged.
func TestHttpFailoverProxyRerouteRequests(t *testing.T) {
	const body = `{"this_is": "body"}`
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}))
	defer failing.Close()
	var received []byte
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ = io.ReadAll(r.Body)
		w.Write(received)
	}))
	defer echo.Close()

	p := newTestProxy(t, "", httpTarget("Server1", failing.URL), httpTarget("Server2", echo.URL))
	rr := postBody(p, "/", []byte(body), nil)

	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "text/plain; charset=utf-8", rr.Header().Get("Content-Type"))
	assert.Equal(t, body, string(received))
	assert.Equal(t, body, rr.Body.String())
}

// Gzip passes through untouched both ways: the provider gets the client's
// compressed body and the client gets the provider's.
func TestHttpFailoverProxyPassesGzipThrough(t *testing.T) {
	const request, response = `{"method":"test"}`, `{"result":"test"}`
	var gotEncoding, gotLength, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Content-Encoding")
		gotLength = r.Header.Get("Content-Length")
		body, _ := io.ReadAll(r.Body)
		gotBody = gunzipped(t, body)
		out := gzipped(t, response)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(out)))
		w.Write(out)
	}))
	defer upstream.Close()

	p := newTestProxy(t, "", httpTarget("Server1", upstream.URL))
	sent := gzipped(t, request)
	rr := postBody(p, "/", sent, func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") })

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "gzip", gotEncoding)
	assert.Equal(t, strconv.Itoa(len(sent)), gotLength)
	assert.Equal(t, request, gotBody)
	assert.Equal(t, "gzip", rr.Header().Get("Content-Encoding"))
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))
	assert.Equal(t, response, gunzipped(t, rr.Body.Bytes()))
}

func TestTronProxyURLRedirection(t *testing.T) {
	var gotPath, gotMethod, gotKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotKey = r.URL.Path, r.Header.Get("TRON-PRO-API-KEY")
		var req struct {
			Method string `json:"method"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = jsonv2.Unmarshal(body, &req)
		gotMethod = req.Method
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"result":"test"}`))
	}))
	defer upstream.Close()

	target := httpTarget("Server1", upstream.URL)
	target.Connection.HTTP.Headers = map[string]string{"TRON-PRO-API-KEY": "test-api-key"}
	p := newTestProxy(t, "tron", target)

	for _, tc := range []struct{ name, body, method string }{
		{"path-based request", `{}`, ""},
		{"json-rpc method request", `{"method":"wallet/getnowblock"}`, "wallet/getnowblock"},
		{"invalid json request", `invalid json`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := postBody(p, "/wallet/getnowblock", []byte(tc.body), nil)
			assert.Equal(t, http.StatusOK, rr.Code)
			assert.Equal(t, "/wallet/getnowblock", gotPath)
			assert.Equal(t, tc.method, gotMethod)
			assert.Equal(t, "test-api-key", gotKey)
		})
	}
}

func TestAllProvidersFailingScenarios(t *testing.T) {
	t.Run("all providers have no HTTP health checkers", func(t *testing.T) {
		// No URL, no health checker
		p := newTestProxy(t, "", httpTarget("Provider1", ""), httpTarget("Provider2", ""))

		rr := postRPC(p, "/", nil)
		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
		assert.Equal(t, "No healthy providers available for chain "+t.Name(), rpcErrorMessage(t, rr))
	})

	t.Run("all providers are tainted", func(t *testing.T) {
		failing := httptest.NewServer(http.HandlerFunc(unavailable))
		defer failing.Close()
		p := newTestProxy(t, "", httpTarget("Provider1", failing.URL), httpTarget("Provider2", failing.URL))

		// One health check per provider: both fail and get tainted
		for _, name := range []string{"Provider1", "Provider2"} {
			checker := p.GetHealthCheckManager().GetHealthChecker(name, "http")
			require.NotNil(t, checker, name)
			checker.CheckAndSetHealth()
			assert.True(t, checker.IsTainted(), name)
		}

		// All tainted at once: tried anyway as a last resort; here they fail too
		rr := postRPC(p, "/", nil)
		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
		assert.Contains(t, rpcErrorMessage(t, rr), "All providers failed")
	})

	t.Run("all providers fail during request forwarding", func(t *testing.T) {
		bubble(t, func(t *testing.T) {
			// Health checks pass, every other request fails
			healthyButFailing := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if bytes.Contains(body, []byte("eth_getBalance")) {
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				mockEVMHealthRPC(w, r)
			})
			p := newTestProxy(t, "",
				httpTarget("Provider1", fakeServer(t, healthyButFailing).URL),
				httpTarget("Provider2", fakeServer(t, healthyButFailing).URL))

			hcm := p.GetHealthCheckManager()
			hcm.Start(t.Context())
			time.Sleep(2 * time.Second)
			for _, name := range []string{"Provider1", "Provider2"} {
				checker := hcm.GetHealthChecker(name, "http")
				require.NotNil(t, checker, name)
				assert.False(t, checker.IsTainted(), "%s should be healthy initially", name)
			}

			rr := postBody(p, "/", []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x123", "latest"]}`), nil)
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
			assert.Contains(t, rpcErrorMessage(t, rr), "All providers failed")
		})
	})

	t.Run("mix of no checkers and tainted providers", func(t *testing.T) {
		failing := httptest.NewServer(http.HandlerFunc(unavailable))
		defer failing.Close()
		p := newTestProxy(t, "", httpTarget("Provider1", ""), httpTarget("Provider2", failing.URL))

		hcm := p.GetHealthCheckManager()
		assert.Nil(t, hcm.GetHealthChecker("Provider1", "http"), "Provider1 has no health checker")
		checker := hcm.GetHealthChecker("Provider2", "http")
		require.NotNil(t, checker)
		checker.CheckAndSetHealth()
		assert.True(t, checker.IsTainted(), "Provider2 should be tainted")

		// The tainted provider is tried as a last resort; the one without a
		// checker never is
		rr := postRPC(p, "/", nil)
		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
		assert.Contains(t, rpcErrorMessage(t, rr), "All providers failed")
	})
}

func TestProxyResponsesDoNotLeakInternalHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	defer upstream.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer failing.Close()

	serve := func(urls ...string) *httptest.ResponseRecorder {
		config := createConfig()
		config.Targets = nil
		for i, u := range urls {
			config.Targets = append(config.Targets, NodeProviderConfig{
				Name:       fmt.Sprintf("p%d", i),
				Connection: ConnectionConfig{HTTP: HTTPConnection{URL: u}},
			})
		}
		config.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		p, err := NewProxy(config)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"eth_chainId"}`))
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		p.ServeHTTP(rr, req)
		return rr
	}

	// Failover from a failing provider to a working one: success, no internal header
	rr := serve(failing.URL, upstream.URL)
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`, rr.Body.String())
	assert.Empty(t, rr.Header().Get("X-Status-Set"))

	// All providers failing: JSON-RPC error with request id, no internal header
	rr = serve(failing.URL)
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	assert.Contains(t, rr.Body.String(), `"id":7`)
	assert.Empty(t, rr.Header().Get("X-Status-Set"))
}

func TestProxyUpstreamHeaders(t *testing.T) {
	type seen struct {
		apiKey, auth, clientHdr string
	}
	var gotA, gotB seen
	capture := func(dst *seen, status int) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			*dst = seen{r.Header.Get("X-Api-Key"), r.Header.Get("Authorization"), r.Header.Get("X-Client")}
			if status != http.StatusOK {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(status)
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
		}))
	}
	// A redirects (must count as a failure, not be followed); B succeeds
	a := capture(&gotA, http.StatusTemporaryRedirect)
	defer a.Close()
	b := capture(&gotB, http.StatusOK)
	defer b.Close()

	config := createConfig()
	config.Path = "headers-test"
	config.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	config.Targets = []NodeProviderConfig{
		{Name: "a", Connection: ConnectionConfig{HTTP: HTTPConnection{URL: a.URL, Headers: map[string]string{"X-Api-Key": "key-a"}}}},
		{Name: "b", Connection: ConnectionConfig{HTTP: HTTPConnection{URL: strings.Replace(b.URL, "http://", "http://user:pass@", 1)}}},
	}
	p, err := NewProxy(config)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`))
	req.Header.Set("X-Client", "c1")
	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, seen{"key-a", "", "c1"}, gotA)
	assert.Equal(t, seen{"", "Basic dXNlcjpwYXNz", "c1"}, gotB, "provider A's header must not leak to B; B gets URL basic auth")
	assert.Empty(t, req.Header.Get("X-Api-Key"), "client request headers must not be modified")
}
