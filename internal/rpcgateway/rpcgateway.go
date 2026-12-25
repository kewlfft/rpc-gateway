package rpcgateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/kewlfft/rpc-gateway/internal/proxy"
	"go.yaml.in/yaml/v3"
)

const (
	serverReadTimeout       = 90 * time.Second
	serverReadHeaderTimeout = 10 * time.Second
	serverIdleTimeout       = 90 * time.Second
	shutdownGrace           = 5 * time.Second // for requests in flight when stopping
)

type RPCGateway struct {
	config  Config
	proxies map[string]*proxy.Proxy
	server  *http.Server
}

func (r *RPCGateway) Start(c context.Context) error {
	// Bind first so a busy port fails Start synchronously
	ln, err := net.Listen("tcp", r.server.Addr)
	if err != nil {
		return fmt.Errorf("rpc-gateway port %s not available: %w", r.config.Port, err)
	}

	// Start all health check managers (non-blocking)
	for _, p := range r.proxies {
		p.GetHealthCheckManager().Start(c)
	}

	// Start main server
	go func() {
		if err := r.server.Serve(ln); isUnexpectedServerError(err) {
			slog.Error("rpc-gateway server error", "error", err)
			os.Exit(1) // it no longer serves: let the service manager restart it
		}
	}()

	return nil
}

// isUnexpectedServerError reports whether err is a real error, i.e. non-nil and not
// http.ErrServerClosed (which is expected during shutdown)
func isUnexpectedServerError(err error) bool {
	return err != nil && !errors.Is(err, http.ErrServerClosed)
}

func (r *RPCGateway) Stop() {
	slog.Info("shutting down rpc-gateway")

	// Stop main server: let requests in flight finish, within shutdownGrace
	ctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := r.server.Shutdown(ctx); err != nil {
		if err := r.server.Close(); isUnexpectedServerError(err) {
			slog.Error("error stopping rpc-gateway server", "error", err)
		}
	}

	// Shutdown leaves WebSockets alone: tell their clients to reconnect
	var wg sync.WaitGroup
	for _, p := range r.proxies {
		wg.Go(p.CloseWebSockets)
	}
	wg.Wait()

	// Stop health check managers last
	for _, p := range r.proxies {
		p.GetHealthCheckManager().Stop()
	}

	slog.Info("rpc-gateway shutdown complete")
}

// validate rejects configs that would misbehave silently: a missing interval
// makes health checks run back to back, a zero timeout fails every request,
// duplicate paths or provider names shadow each other, a malformed path or URL
// fails requests, and an unknown chain type skips health checks.
func (c Config) validate() error {
	if c.Port == "" {
		return errors.New("invalid config: port is required")
	}
	paths := make(map[string]bool, len(c.Proxies))
	for _, p := range c.Proxies {
		switch {
		case p.Path == "":
			return errors.New("invalid config: proxy without a path")
		case path.Clean("/"+p.Path) != "/"+p.Path || strings.ContainsAny(p.Path, " \t{}"):
			return fmt.Errorf("invalid config: path %q: must have no leading or trailing slash, empty or dot segments, spaces or braces", p.Path)
		case !slices.Contains([]string{"", "evm", "solana", "tron"}, p.ChainType):
			return fmt.Errorf("invalid config: path %q: unknown chainType %q (evm, solana or tron)", p.Path, p.ChainType)
		case paths[p.Path]:
			return fmt.Errorf("invalid config: duplicate path %q", p.Path)
		}
		paths[p.Path] = true
		if timeout, err := time.ParseDuration(p.Timeout); err != nil || timeout <= 0 {
			return fmt.Errorf("invalid config: path %q: timeout %q must be a positive duration", p.Path, p.Timeout)
		}
		if p.HealthChecks.Interval <= 0 {
			return fmt.Errorf("invalid config: path %q: healthChecks.interval must be a positive duration", p.Path)
		}
		if len(p.Targets) == 0 {
			return fmt.Errorf("invalid config: path %q has no targets", p.Path)
		}
		names := make(map[string]bool, len(p.Targets))
		for _, t := range p.Targets {
			switch {
			case t.Name == "":
				return fmt.Errorf("invalid config: path %q: target without a name", p.Path)
			case names[t.Name]:
				return fmt.Errorf("invalid config: path %q: duplicate target name %q", p.Path, t.Name)
			case t.Connection.HTTP.URL == "" && t.Connection.WebSocket.URL == "":
				return fmt.Errorf("invalid config: path %q: target %q has no URL", p.Path, t.Name)
			case !validURL(t.Connection.HTTP.URL, "http"):
				return fmt.Errorf("invalid config: path %q: target %q: HTTP URL must be http(s)://host", p.Path, t.Name)
			case !validURL(t.Connection.WebSocket.URL, "ws"):
				return fmt.Errorf("invalid config: path %q: target %q: WebSocket URL must be ws(s)://host", p.Path, t.Name)
			}
			names[t.Name] = true
		}
	}
	return nil
}

// validURL reports whether raw is empty (endpoint not configured) or a URL with
// a host and the given scheme or its TLS form.
func validURL(raw, scheme string) bool {
	u, err := url.Parse(raw)
	return raw == "" || (err == nil && u.Host != "" && (u.Scheme == scheme || u.Scheme == scheme+"s"))
}

// newLogger logs JSON to stderr, with times in UTC.
func newLogger(level slog.Level) *slog.Logger {
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				a.Value = slog.TimeValue(a.Value.Time().UTC())
			}
			return a
		},
	}))
}

func NewRPCGateway(config Config) (*RPCGateway, error) {
	// Set log level based on LOG_LEVEL environment variable
	logLevelStr := strings.ToLower(os.Getenv("LOG_LEVEL"))
	logLevelMap := map[string]slog.Level{
		"debug": slog.LevelDebug,
		"info":  slog.LevelInfo,
		"warn":  slog.LevelWarn,
		"error": slog.LevelError,
	}
	logLevel, exists := logLevelMap[logLevelStr]
	if !exists {
		logLevel = slog.LevelWarn // Default to warn
	}

	if err := config.validate(); err != nil {
		return nil, err
	}

	proxies := make(map[string]*proxy.Proxy, len(config.Proxies))

	logger := newLogger(logLevel)
	// The gateway's own start and stop lines always appear
	slog.SetDefault(newLogger(min(logLevel, slog.LevelInfo)))
	slog.Info("configured log level", "configured", logLevel.String(), "LOG_LEVEL", os.Getenv("LOG_LEVEL"))

	// Create health check managers and proxies for each proxy config
	for i, proxyConfig := range config.Proxies {
		timeout, err := time.ParseDuration(proxyConfig.Timeout)
		if err != nil {
			return nil, fmt.Errorf("invalid timeout: %w", err)
		}

		// Create proxy configuration
		proxyCfg := proxy.Config{
			Path:         proxyConfig.Path,
			ChainType:    proxyConfig.ChainType,
			Timeout:      timeout,
			HealthChecks: proxyConfig.HealthChecks,
			Targets:      proxyConfig.Targets,
			Logger:       logger,
			PathIndex:    i, // Pass the path index for incremental staggering
		}

		// Create proxy
		p, err := proxy.NewProxy(proxyCfg)
		if err != nil {
			return nil, fmt.Errorf("failed to create proxy: %w", err)
		}

		proxies[proxyConfig.Path] = p
	}

	// Randomize providers if enabled
	if config.RandomizeProviders {
		for _, p := range proxies {
			p.RandomizeProviders()
		}
		slog.Info("providers randomized at startup")
	}

	r := http.NewServeMux()

	// Handle each proxy path
	for path, p := range proxies {
		chainType := p.GetChainType()
		pathPrefix := "/" + path
		isTron := chainType == "tron"

		handler := func(w http.ResponseWriter, r *http.Request) {
			// WebSocket requests don't need path modification
			if websocket.IsWebSocketUpgrade(r) {
				p.ServeHTTP(w, r)
				return
			}
			// Trim path prefix and handle tron special case
			trimmed := strings.TrimPrefix(r.URL.Path, pathPrefix)
			if isTron && trimmed == "" {
				trimmed = "/"
			}
			r.URL.Path = trimmed
			// Keep the escaped form consistent with Path (used for tron upstream paths)
			if r.URL.RawPath != "" {
				r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, pathPrefix)
			}
			p.ServeHTTP(w, r)
		}

		// Register base path and subtree ("/path/" already matches every sub-path, incl. tron's)
		r.HandleFunc(pathPrefix, handler)
		r.HandleFunc(pathPrefix+"/", handler)
	}

	return &RPCGateway{
		config:  config,
		proxies: proxies,
		server: &http.Server{
			Addr:              ":" + config.Port,
			Handler:           r,
			WriteTimeout:      proxy.WriteTimeout,
			ReadTimeout:       serverReadTimeout,
			ReadHeaderTimeout: serverReadHeaderTimeout,
			IdleTimeout:       serverIdleTimeout,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		},
	}, nil
}

// LoadConfig reads and validates a configuration file. Decoding is strict: unknown keys (typos,
// removed options such as "metrics") are errors instead of being silently ignored.
func LoadConfig(file string) (Config, error) {
	var config Config
	data, err := os.ReadFile(file)
	if err != nil {
		return config, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&config); err != nil && !errors.Is(err, io.EOF) {
		return config, fmt.Errorf("invalid config %s: %w", file, err)
	}
	return config, config.validate()
}

// NewRPCGatewayFromConfigFile creates an instance of RPCGateway from provided configuration file.
func NewRPCGatewayFromConfigFile(s string) (*RPCGateway, error) {
	config, err := LoadConfig(s)
	if err != nil {
		return nil, err
	}

	paths := make([]string, 0, len(config.Proxies))
	for _, p := range config.Proxies {
		paths = append(paths, p.Path)
	}
	slog.Info("Loaded config", "proxies", len(config.Proxies), "paths", paths)

	return NewRPCGateway(config)
}

// SetRandomizeProviders enables provider randomization and shuffles all proxies,
// unless providers were already randomized (via config or an earlier call).
func (r *RPCGateway) SetRandomizeProviders(randomize bool) {
	if !randomize || r.config.RandomizeProviders {
		return
	}
	r.config.RandomizeProviders = true
	for _, p := range r.proxies {
		p.RandomizeProviders()
	}
	slog.Info("providers randomized from CLI flag")
}
