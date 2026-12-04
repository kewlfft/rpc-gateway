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
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const contentLength = "Content-Length"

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

func TestHttpFailoverProxyRerouteRequests(t *testing.T) {
	fakeRPC1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = jsonv2.Unmarshal(body, &req)

		// Handle health check requests
		if method, ok := req["method"].(string); ok {
			switch method {
			case "eth_blockNumber":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1234"}`))
				return
			case "eth_call":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"}`))
				return
			}
		}

		// For actual requests, return 500 to simulate failure
		http.Error(w,
			http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}))
	defer fakeRPC1Server.Close()

	fakeRPC2Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = jsonv2.Unmarshal(body, &req)

		// Handle health check requests
		if method, ok := req["method"].(string); ok {
			switch method {
			case "eth_blockNumber":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1234"}`))
				return
			case "eth_call":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"}`))
				return
			}
		}

		// For actual requests, echo the body back
		w.Write(body)
	}))
	defer fakeRPC2Server.Close()

	rpcGatewayConfig := createConfig()
	rpcGatewayConfig.Targets = []NodeProviderConfig{
		{
			Name:       "Server1",
			Connection: ConnectionConfig{HTTP: HTTPConnection{URL: fakeRPC1Server.URL, Headers: nil}, WebSocket: WebSocketConnection{URL: ""}},
		},
		{
			Name:       "Server2",
			Connection: ConnectionConfig{HTTP: HTTPConnection{URL: fakeRPC2Server.URL, Headers: nil}, WebSocket: WebSocketConnection{URL: ""}},
		},
	}
	rpcGatewayConfig.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	// Setup HttpFailoverProxy but not starting the HealthCheckManager
	// so the no target will be tainted or marked as unhealthy by the HealthCheckManager
	httpFailoverProxy, err := NewProxy(rpcGatewayConfig)
	assert.NoError(t, err)
	assert.NotNil(t, httpFailoverProxy)

	requestBody := bytes.NewBufferString(`{"this_is": "body"}`)
	req, err := http.NewRequest(http.MethodPost, "/", requestBody)

	assert.Nil(t, err)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(httpFailoverProxy.ServeHTTP)
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	// This test makes sure that the request's body is forwarded to
	// the next RPC Provider
	//
	assert.Equal(t, `{"this_is": "body"}`, rr.Body.String())
}

func TestHttpFailoverProxyDecompressRequest(t *testing.T) {
	var receivedHeaderContentEncoding, receivedHeaderContentLength string
	fakeRPC1Server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = jsonv2.Unmarshal(body, &req)

		// Handle health check requests
		if method, ok := req["method"].(string); ok {
			switch method {
			case "eth_blockNumber":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1234"}`))
				return
			case "eth_call":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"}`))
				return
			}
		}

		// Store headers only for non-health-check requests (the actual test request)
		receivedHeaderContentEncoding = r.Header.Get("Content-Encoding")
		receivedHeaderContentLength = r.Header.Get(contentLength)
		w.Header().Set("Content-Type", "application/json")
		// Write a gzipped response
		var respBuf bytes.Buffer
		gzipWriter := gzip.NewWriter(&respBuf)
		_, _ = gzipWriter.Write([]byte(`{"body": "content"}`))
		_ = gzipWriter.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", respBuf.Len()))
		w.Write(respBuf.Bytes())
	}))
	defer fakeRPC1Server.Close()
	rpcGatewayConfig := createConfig()
	rpcGatewayConfig.Targets = []NodeProviderConfig{
		{
			Name:       "Server1",
			Connection: ConnectionConfig{HTTP: HTTPConnection{URL: fakeRPC1Server.URL, Headers: nil}, WebSocket: WebSocketConnection{URL: ""}},
		},
	}
	rpcGatewayConfig.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	// Disable health checks for this test

	// Setup HttpFailoverProxy but not starting the HealthCheckManager
	// so the no target will be tainted or marked as unhealthy by the HealthCheckManager
	httpFailoverProxy, err := NewProxy(rpcGatewayConfig)
	assert.NotNil(t, httpFailoverProxy)
	assert.NoError(t, err)

	var buf bytes.Buffer
	g := gzip.NewWriter(&buf)

	_, err = g.Write([]byte(`{"body": "content"}`))
	assert.NoError(t, err)
	assert.NoError(t, g.Close())

	gzippedBody := buf.Bytes()

	req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader(gzippedBody))
	assert.NoError(t, err)

	req.Header.Add("Content-Encoding", "gzip")

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(httpFailoverProxy.ServeHTTP)
	handler.ServeHTTP(rr, req)

	// Verify response headers
	assert.Equal(t, "gzip", rr.Header().Get("Content-Encoding"))
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))

	// Decompress the response body before comparing
	reader, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("Failed to create gzip reader: %v", err)
	}
	decompressed, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("Failed to decompress response body: %v", err)
	}

	assert.Equal(t, `{"body": "content"}`, string(decompressed))
	assert.Equal(t, "gzip", receivedHeaderContentEncoding)
	assert.Equal(t, strconv.Itoa(len(rr.Body.Bytes())), receivedHeaderContentLength)
}

func TestHttpFailoverProxyWithCompressionSupportedTarget(t *testing.T) {
	// Create a test server that supports compression
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read request body
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("Failed to read request body: %v", err)
		}

		// Check if this is a health check request (no gzip encoding)
		contentEncoding := r.Header.Get("Content-Encoding")
		if contentEncoding != "gzip" {
			// Likely a health check request - try to parse as JSON
			var req map[string]any
			if err := jsonv2.Unmarshal(body, &req); err == nil {
				if method, ok := req["method"].(string); ok {
					switch method {
					case "eth_blockNumber":
						w.Header().Set("Content-Type", "application/json")
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1234"}`))
						return
					case "eth_call":
						w.Header().Set("Content-Type", "application/json")
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"}`))
						return
					}
				}
			}
		}

		// For test requests, verify gzip encoding
		if contentEncoding != "gzip" {
			t.Errorf("Expected Content-Encoding: gzip, got: %s", contentEncoding)
		}

		// Decompress gzipped request body
		var decompressedBody []byte
		if contentEncoding == "gzip" {
			gzipReader, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatalf("Failed to create gzip reader: %v", err)
			}
			decompressedBody, err = io.ReadAll(gzipReader)
			gzipReader.Close()
			if err != nil {
				t.Fatalf("Failed to decompress request body: %v", err)
			}
		} else {
			decompressedBody = body
		}

		if len(decompressedBody) == 0 {
			t.Error("Expected non-empty request body")
		}

		// Create a gzipped response
		var respBuf bytes.Buffer
		gzipWriter := gzip.NewWriter(&respBuf)
		if _, err := gzipWriter.Write([]byte(`{"result":"test"}`)); err != nil {
			t.Fatalf("Failed to write gzipped response: %v", err)
		}
		if err := gzipWriter.Close(); err != nil {
			t.Fatalf("Failed to close gzip writer: %v", err)
		}

		// Set response headers
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", respBuf.Len()))

		w.WriteHeader(http.StatusOK)

		// Write the gzipped response
		if _, err := w.Write(respBuf.Bytes()); err != nil {
			t.Fatalf("Failed to write response: %v", err)
		}
	}))
	defer server.Close()

	// Create proxy configuration
	config := Config{
		Targets: []NodeProviderConfig{
			{
				Name: "test",
				Connection: ConnectionConfig{
					HTTP: HTTPConnection{URL: server.URL,
						Headers: nil},
					WebSocket: WebSocketConnection{URL: ""},
				},
			},
		},
		Timeout: 5 * time.Second,
		Logger:  slog.Default(),
	}

	// Create proxy
	proxy, err := NewProxy(config)
	if err != nil {
		t.Fatalf("Failed to create proxy: %v", err)
	}

	// Create a gzipped request
	var reqBuf bytes.Buffer
	gzipWriter := gzip.NewWriter(&reqBuf)
	if _, err := gzipWriter.Write([]byte(`{"method":"test"}`)); err != nil {
		t.Fatalf("Failed to write gzipped request: %v", err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatalf("Failed to close gzip writer: %v", err)
	}

	// Create request
	req, err := http.NewRequest("POST", "/", bytes.NewReader(reqBuf.Bytes()))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Content-Type", "application/json")

	// Create response recorder
	rr := httptest.NewRecorder()

	// Send request through proxy
	proxy.ServeHTTP(rr, req)

	// Verify response
	if status := rr.Code; status != http.StatusOK {
		t.Errorf("Expected status code %d, got %d", http.StatusOK, status)
	}

	// Verify response headers
	fmt.Printf("Response headers: %+v\n", rr.Header())
	if contentEncoding := rr.Header().Get("Content-Encoding"); contentEncoding != "gzip" {
		t.Errorf("Expected Content-Encoding: gzip, got: %s", contentEncoding)
	}

	// Verify response body
	reader, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("Failed to create gzip reader: %v", err)
	}
	decompressed, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("Failed to decompress response body: %v", err)
	}
	expectedBody := `{"result":"test"}`
	if string(decompressed) != expectedBody {
		t.Errorf("Expected response body %s, got %s", expectedBody, string(decompressed))
	}
}

func TestHTTPFailoverProxyWhenCannotConnectToPrimaryProvider(t *testing.T) {
	var receivedBody []byte
	fakeRPCServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = jsonv2.Unmarshal(body, &req)

		// Handle health check requests
		if method, ok := req["method"].(string); ok {
			switch method {
			case "eth_blockNumber":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1234"}`))
				return
			case "eth_call":
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"}`))
				return
			}
		}

		// Store non-health-check requests (the actual test request)
		receivedBody = body

		// Default: echo back the request body
		w.Write(body)
	}))
	defer fakeRPCServer.Close()

	rpcGatewayConfig := createConfig()

	rpcGatewayConfig.Targets = []NodeProviderConfig{
		{
			Name:       "Server1",
			Connection: ConnectionConfig{HTTP: HTTPConnection{URL: fakeRPCServer.URL}},
		},
	}

	rpcGatewayConfig.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	// Disable health checks for this test

	// Setup HttpFailoverProxy but not starting the HealthCheckManager
	// so the no target will be tainted or marked as unhealthy by the HealthCheckManager
	httpFailoverProxy, err := NewProxy(rpcGatewayConfig)
	assert.NotNil(t, httpFailoverProxy)
	assert.NoError(t, err)

	req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"body": "content"}`)))
	assert.NoError(t, err)

	rr := httptest.NewRecorder()
	handler := http.HandlerFunc(httpFailoverProxy.ServeHTTP)
	handler.ServeHTTP(rr, req)

	// Verify request handling
	assert.Equal(t, []byte(`{"body": "content"}`), receivedBody, "Received body should match the original content")

	// Verify response
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "text/plain; charset=utf-8", rr.Header().Get("Content-Type"))
	assert.Equal(t, []byte(`{"body": "content"}`), rr.Body.Bytes())
}

func TestTronProxyURLRedirection(t *testing.T) {
	var receivedPath, receivedMethod string
	var receivedHeaders http.Header
	fakeRPCServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedPath = r.URL.Path
		receivedHeaders = r.Header
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = jsonv2.Unmarshal(body, &req)
		if method, ok := req["method"].(string); ok {
			receivedMethod = method
		} else {
			receivedMethod = ""
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"result":"test"}`))
	}))
	defer fakeRPCServer.Close()

	rpcGatewayConfig := createConfig()
	rpcGatewayConfig.ChainType = "tron"
	rpcGatewayConfig.Targets = []NodeProviderConfig{
		{
			Name:       "Server1",
			Connection: ConnectionConfig{HTTP: HTTPConnection{URL: fakeRPCServer.URL, Headers: map[string]string{"TRON-PRO-API-KEY": "test-api-key"}}, WebSocket: WebSocketConnection{URL: ""}},
		},
	}
	rpcGatewayConfig.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	proxy, err := NewProxy(rpcGatewayConfig)
	assert.NoError(t, err)
	assert.NotNil(t, proxy)

	t.Run("path-based request", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "/wallet/getnowblock", bytes.NewReader([]byte(`{}`)))
		assert.NoError(t, err)

		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "/wallet/getnowblock", receivedPath)
		assert.Equal(t, "test-api-key", receivedHeaders.Get("TRON-PRO-API-KEY"))
	})

	t.Run("json-rpc method request", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "/wallet/getnowblock", bytes.NewReader([]byte(`{"method":"wallet/getnowblock"}`)))
		assert.NoError(t, err)

		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "/wallet/getnowblock", receivedPath)
		assert.Equal(t, "wallet/getnowblock", receivedMethod)
		assert.Equal(t, "test-api-key", receivedHeaders.Get("TRON-PRO-API-KEY"))
	})

	t.Run("invalid json request", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodPost, "/wallet/getnowblock", bytes.NewReader([]byte(`invalid json`)))
		assert.NoError(t, err)

		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "/wallet/getnowblock", receivedPath)
		assert.Equal(t, "test-api-key", receivedHeaders.Get("TRON-PRO-API-KEY"))
	})
}

func TestAllProvidersFailingScenarios(t *testing.T) {
	t.Run("all providers have no HTTP health checkers", func(t *testing.T) {
		config := createConfig()
		config.Targets = []NodeProviderConfig{
			{
				Name: "Provider1",
				Connection: ConnectionConfig{
					HTTP:      HTTPConnection{URL: "", Headers: nil}, // Empty URL means no health checker
					WebSocket: WebSocketConnection{URL: ""},
				},
			},
			{
				Name: "Provider2",
				Connection: ConnectionConfig{
					HTTP:      HTTPConnection{URL: "", Headers: nil}, // Empty URL means no health checker
					WebSocket: WebSocketConnection{URL: ""},
				},
			},
		}
		config.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

		proxy, err := NewProxy(config)
		require.NoError(t, err)
		require.NotNil(t, proxy)

		req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)

		var response map[string]any
		err = jsonv2.Unmarshal(rr.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Equal(t, "No healthy providers available for chain ", response["error"].(map[string]any)["message"])
	})

	t.Run("all providers are tainted", func(t *testing.T) {
		// Create a server that fails health checks
		failingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Always return error for health checks
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		}))
		defer failingServer.Close()

		config := createConfig()
		config.Targets = []NodeProviderConfig{
			{
				Name: "Provider1",
				Connection: ConnectionConfig{
					HTTP:      HTTPConnection{URL: failingServer.URL, Headers: nil},
					WebSocket: WebSocketConnection{URL: ""},
				},
			},
			{
				Name: "Provider2",
				Connection: ConnectionConfig{
					HTTP:      HTTPConnection{URL: failingServer.URL, Headers: nil},
					WebSocket: WebSocketConnection{URL: ""},
				},
			},
		}
		config.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

		proxy, err := NewProxy(config)
		require.NoError(t, err)
		require.NotNil(t, proxy)

		// Run one health check per provider: both fail and get tainted
		hcm := proxy.GetHealthCheckManager()
		t.Cleanup(hcm.Stop)
		for _, target := range config.Targets {
			hcm.GetHealthChecker(target.Name, "http").CheckAndSetHealth()
		}

		// Verify all providers are tainted
		for _, target := range config.Targets {
			checker := hcm.GetHealthChecker(target.Name, "http")
			require.NotNil(t, checker, "Health checker should exist for %s", target.Name)
			assert.True(t, checker.IsTainted(), "Provider %s should be tainted", target.Name)
		}

		req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)

		// All tainted at once: tried anyway as a last resort; here they fail too
		var response map[string]any
		err = jsonv2.Unmarshal(rr.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"].(map[string]any)["message"], "All providers failed")
	})

	t.Run("all providers fail during request forwarding", func(t *testing.T) {
		bubble(t, func(t *testing.T) {
			// Create servers that accept health checks but fail actual requests
			server1 := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var req map[string]any
				jsonv2.Unmarshal(body, &req)

				// Handle health check requests successfully
				if method, ok := req["method"].(string); ok {
					switch method {
					case "eth_blockNumber", "eth_chainId":
						w.Header().Set("Content-Type", "application/json")
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1234"}`))
						return
					case "eth_call":
						w.Header().Set("Content-Type", "application/json")
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"}`))
						return
					}
				}

				// Fail actual requests
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}))
			defer server1.Close()

			server2 := fakeServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				var req map[string]any
				jsonv2.Unmarshal(body, &req)

				// Handle health check requests successfully
				if method, ok := req["method"].(string); ok {
					switch method {
					case "eth_blockNumber", "eth_chainId":
						w.Header().Set("Content-Type", "application/json")
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1234"}`))
						return
					case "eth_call":
						w.Header().Set("Content-Type", "application/json")
						w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x5f78c33274e43fa9de5659265c1d917e25c03722dcb0b8d27db8d5feaa813953"}`))
						return
					}
				}

				// Fail actual requests
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}))
			defer server2.Close()

			config := createConfig()
			config.Targets = []NodeProviderConfig{
				{
					Name: "Provider1",
					Connection: ConnectionConfig{
						HTTP:      HTTPConnection{URL: server1.URL, Headers: nil},
						WebSocket: WebSocketConnection{URL: ""},
					},
				},
				{
					Name: "Provider2",
					Connection: ConnectionConfig{
						HTTP:      HTTPConnection{URL: server2.URL, Headers: nil},
						WebSocket: WebSocketConnection{URL: ""},
					},
				},
			}
			config.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

			config.Path = t.Name()
			proxy := newProxy(t, config)

			// Start health check manager
			hcm := proxy.GetHealthCheckManager()
			hcm.Start(t.Context())

			// Wait for health checks to pass (providers should be healthy)
			time.Sleep(2 * time.Second)

			// Verify providers are healthy initially
			for _, target := range config.Targets {
				checker := hcm.GetHealthChecker(target.Name, "http")
				require.NotNil(t, checker, "Health checker should exist for %s", target.Name)
				assert.False(t, checker.IsTainted(), "Provider %s should be healthy initially", target.Name)
			}

			// Use a method that won't match health check methods
			req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_getBalance","params":["0x123", "latest"]}`)))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")

			rr := httptest.NewRecorder()
			proxy.ServeHTTP(rr, req)

			// Should get 503 because all providers fail during forwarding
			assert.Equal(t, http.StatusServiceUnavailable, rr.Code, "Expected 503 when all providers fail")

			var response map[string]any
			err = jsonv2.Unmarshal(rr.Body.Bytes(), &response)
			require.NoError(t, err)
			require.NotNil(t, response["error"], "Response should have error field")
			assert.Contains(t, response["error"].(map[string]any)["message"].(string), "All providers failed")
		})
	})

	t.Run("mix of no checkers and tainted providers", func(t *testing.T) {
		failingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "Service Unavailable", http.StatusServiceUnavailable)
		}))
		defer failingServer.Close()

		config := createConfig()
		config.Targets = []NodeProviderConfig{
			{
				Name: "Provider1",
				Connection: ConnectionConfig{
					HTTP:      HTTPConnection{URL: "", Headers: nil}, // No health checker
					WebSocket: WebSocketConnection{URL: ""},
				},
			},
			{
				Name: "Provider2",
				Connection: ConnectionConfig{
					HTTP:      HTTPConnection{URL: failingServer.URL, Headers: nil}, // Will be tainted
					WebSocket: WebSocketConnection{URL: ""},
				},
			},
		}
		config.Logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

		proxy, err := NewProxy(config)
		require.NoError(t, err)
		require.NotNil(t, proxy)

		// Run Provider2's health check: it fails and gets tainted
		hcm := proxy.GetHealthCheckManager()
		t.Cleanup(hcm.Stop)
		hcm.GetHealthChecker("Provider2", "http").CheckAndSetHealth()

		// Verify Provider2 is tainted
		checker2 := hcm.GetHealthChecker("Provider2", "http")
		require.NotNil(t, checker2)
		assert.True(t, checker2.IsTainted(), "Provider2 should be tainted")

		// Verify Provider1 has no checker
		checker1 := hcm.GetHealthChecker("Provider1", "http")
		assert.Nil(t, checker1, "Provider1 should have no health checker")

		req, err := http.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"jsonrpc":"2.0","id":1,"method":"eth_blockNumber","params":[]}`)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")

		rr := httptest.NewRecorder()
		proxy.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusServiceUnavailable, rr.Code)

		// The tainted provider is tried as a last resort; the one without a
		// checker never is
		var response map[string]any
		err = jsonv2.Unmarshal(rr.Body.Bytes(), &response)
		require.NoError(t, err)
		assert.Contains(t, response["error"].(map[string]any)["message"], "All providers failed")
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
