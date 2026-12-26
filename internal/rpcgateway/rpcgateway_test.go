package rpcgateway

import (
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kewlfft/rpc-gateway/internal/proxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderRandomization(t *testing.T) {
	config := Config{
		Port: "3000",
		Proxies: []ProxyConfig{
			{
				Path:    "test",
				Timeout: time.Second,
				HealthChecks: proxy.HealthCheckConfig{
					Interval:           time.Second,
					BlockDiffThreshold: 2,
				},
				Targets: []proxy.NodeProviderConfig{
					{Name: "provider1", Connection: proxy.ConnectionConfig{
						HTTP: proxy.HTTPConnection{URL: "http://provider1"},
					}},
					{Name: "provider2", Connection: proxy.ConnectionConfig{
						HTTP: proxy.HTTPConnection{URL: "http://provider2"},
					}},
					{Name: "provider3", Connection: proxy.ConnectionConfig{
						HTTP: proxy.HTTPConnection{URL: "http://provider3"},
					}},
				},
			},
		},
	}

	initialOrder := []string{"provider1", "provider2", "provider3"}

	changed := false
	for range 10 {
		gateway, err := NewRPCGateway(config)
		require.NoError(t, err)
		require.Equal(t, initialOrder, getProviderOrder(gateway, "test"))
		gateway.SetRandomizeProviders(true)
		if !slices.Equal(initialOrder, getProviderOrder(gateway, "test")) {
			changed = true
			break
		}
	}
	assert.True(t, changed, "Provider order should change after randomization")
}

func TestSetRandomizeProvidersShufflesOnlyOnce(t *testing.T) {
	config := Config{
		Port:               "3000",
		RandomizeProviders: true, // already shuffled by the constructor
		Proxies: []ProxyConfig{{
			Path:         "test",
			Timeout:      time.Second,
			HealthChecks: proxy.HealthCheckConfig{Interval: time.Second},
		}},
	}
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		config.Proxies[0].Targets = append(config.Proxies[0].Targets, proxy.NodeProviderConfig{
			Name: name, Connection: proxy.ConnectionConfig{HTTP: proxy.HTTPConnection{URL: "http://" + name}},
		})
	}
	gateway, err := NewRPCGateway(config)
	require.NoError(t, err)
	order := getProviderOrder(gateway, "test")
	for range 5 {
		gateway.SetRandomizeProviders(true)
		assert.Equal(t, order, getProviderOrder(gateway, "test"), "already-randomized providers must not be reshuffled")
	}
}

func getProviderOrder(gateway *RPCGateway, path string) []string {
	targets := gateway.proxies[path].GetTargets()
	names := make([]string, len(targets))
	for i, t := range targets {
		names[i] = t.Name()
	}
	return names
}

func TestConfigRejectsUnknownKeys(t *testing.T) {
	write := func(content string) string {
		path := t.TempDir() + "/config.yml"
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	valid := `
port: "3000"
proxies:
  - path: eth
    timeout: 1s
    healthChecks:
      interval: 60s
    targets:
      - name: p1
        connection:
          http:
            url: http://p1
`
	gateway, err := NewRPCGatewayFromConfigFile(write(valid))
	require.NoError(t, err)
	assert.Equal(t, []string{"p1"}, getProviderOrder(gateway, "eth"))

	// The removed metrics section is now an error
	_, err = NewRPCGatewayFromConfigFile(write(valid + "metrics:\n  port: 9010\n"))
	assert.ErrorContains(t, err, "field metrics not found")

	// So is a typo in a nested key
	_, err = NewRPCGatewayFromConfigFile(write(strings.Replace(valid, "timeout:", "timout:", 1)))
	assert.ErrorContains(t, err, "field timout not found")

	// check-rpc's loader refuses what the gateway refuses
	_, err = LoadConfig(write(strings.Replace(valid, "path: eth", "path: /eth", 1)))
	assert.ErrorContains(t, err, "slash")
}

func TestConfigValidation(t *testing.T) {
	valid := func() Config {
		return Config{
			Port: "3000",
			Proxies: []ProxyConfig{{
				Path:         "validation",
				Timeout:      time.Second,
				HealthChecks: proxy.HealthCheckConfig{Interval: time.Minute, BlockDiffThreshold: 2},
				Targets: []proxy.NodeProviderConfig{
					{Name: "a", Connection: proxy.ConnectionConfig{HTTP: proxy.HTTPConnection{URL: "http://a"}}},
					{Name: "b", Connection: proxy.ConnectionConfig{HTTP: proxy.HTTPConnection{URL: "http://b"}}},
				},
			}},
		}
	}
	require.NoError(t, valid().validate())
	c := valid()
	c.Proxies[0].Path, c.Proxies[0].ChainType = "eth/mainnet", "tron"
	c.Proxies[0].Targets[0].Connection = proxy.ConnectionConfig{
		HTTP:      proxy.HTTPConnection{URL: "https://user:pass@a:8545/v1?key=x"}, //nolint:gosec // made up
		WebSocket: proxy.WebSocketConnection{URL: "wss://a/ws"},
	}
	require.NoError(t, c.validate())

	for name, tc := range map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"no port":          {func(c *Config) { c.Port = "" }, "port"},
		"no path":          {func(c *Config) { c.Proxies[0].Path = "" }, "path"},
		"duplicate path":   {func(c *Config) { c.Proxies = append(c.Proxies, c.Proxies[0]) }, "duplicate path"},
		"no timeout":       {func(c *Config) { c.Proxies[0].Timeout = 0 }, "timeout"},
		"negative timeout": {func(c *Config) { c.Proxies[0].Timeout = -time.Second }, "timeout"},
		"no interval":      {func(c *Config) { c.Proxies[0].HealthChecks.Interval = 0 }, "interval"},
		"no targets":       {func(c *Config) { c.Proxies[0].Targets = nil }, "no targets"},
		"unnamed target":   {func(c *Config) { c.Proxies[0].Targets[0].Name = "" }, "without a name"},
		"duplicate target": {func(c *Config) { c.Proxies[0].Targets[1].Name = "a" }, "duplicate target"},
		"target sans URL":  {func(c *Config) { c.Proxies[0].Targets[0].Connection.HTTP.URL = "" }, "no URL"},
		"leading slash":    {func(c *Config) { c.Proxies[0].Path = "/eth" }, "slash"},
		"trailing slash":   {func(c *Config) { c.Proxies[0].Path = "eth/" }, "slash"},
		"space in path":    {func(c *Config) { c.Proxies[0].Path = "e th" }, "spaces"},
		"wildcard path":    {func(c *Config) { c.Proxies[0].Path = "{x}" }, "braces"},
		"chain type":       {func(c *Config) { c.Proxies[0].ChainType = "Solana" }, "chainType"},
		"no scheme":        {func(c *Config) { c.Proxies[0].Targets[0].Connection.HTTP.URL = "127.0.0.1:1" }, "HTTP URL"},
		"no host":          {func(c *Config) { c.Proxies[0].Targets[0].Connection.HTTP.URL = "http:///x" }, "HTTP URL"},
		"http as ws":       {func(c *Config) { c.Proxies[0].Targets[0].Connection.WebSocket.URL = "https://a" }, "WebSocket URL"},
	} {
		t.Run(name, func(t *testing.T) {
			c := valid()
			tc.mutate(&c)
			_, err := NewRPCGateway(c)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// Stopping the gateway tells WebSocket clients to reconnect, and waits for it.
func TestStopClosesWebSockets(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := upgrader.Upgrade(w, r, nil); err == nil {
			_, _, _ = conn.ReadMessage()
			_ = conn.Close()
		}
	}))
	t.Cleanup(upstream.Close)
	config := Config{Port: "0", Proxies: []ProxyConfig{{
		Path: "ws", Timeout: time.Second, HealthChecks: proxy.HealthCheckConfig{Interval: time.Minute},
		Targets: []proxy.NodeProviderConfig{{Name: "p", Connection: proxy.ConnectionConfig{
			WebSocket: proxy.WebSocketConnection{URL: "ws" + strings.TrimPrefix(upstream.URL, "http")},
		}}},
	}}}
	gateway, err := NewRPCGateway(config)
	require.NoError(t, err)
	front := httptest.NewServer(gateway.server.Handler)
	t.Cleanup(front.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(front.URL, "http")+"/ws", nil)
	require.NoError(t, err)
	defer client.Close()

	closed := make(chan error, 1)
	go func() {
		_, _, err := client.ReadMessage()
		closed <- err
	}()
	time.Sleep(50 * time.Millisecond) // the session is registered
	gateway.Stop()
	select {
	case err := <-closed:
		assert.True(t, websocket.IsCloseError(err, websocket.CloseServiceRestart), "%v", err)
	case <-time.After(time.Second):
		t.Error("session still open")
	}
}
