// Run the gateway's health check once on every HTTP/WS URL of a config and
// report the failures, and the paths whose URLs are on different networks.
//
//	go run -C ~/dev/rpc-gateway ./cmd/check-rpc [flags] [config.yml]
//
// Exit 1 if there are any.
package main

import (
	"cmp"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/kewlfft/rpc-gateway/internal/proxy"
	"github.com/kewlfft/rpc-gateway/internal/rpcgateway"
)

type result struct {
	proxy.HealthCheckerConfig
	ms      int64
	block   uint64
	network string
	err     error
}

// endpoints lists the config's URLs, in its order; a timeout of 0 means the path's.
func endpoints(cfg rpcgateway.Config, timeout time.Duration) []result {
	var out []result
	for _, p := range cfg.Proxies {
		pathTimeout, _ := time.ParseDuration(p.Timeout) // validated by LoadConfig
		for _, t := range p.Targets {
			for _, e := range []struct{ kind, url string }{
				{"http", t.Connection.HTTP.URL}, {"websocket", t.Connection.WebSocket.URL},
			} {
				if e.url != "" {
					out = append(out, result{HealthCheckerConfig: proxy.HealthCheckerConfig{
						Logger: slog.New(slog.DiscardHandler), URL: e.url, Name: t.Name, Timeout: cmp.Or(timeout, pathTimeout), Path: p.Path,
						ChainType: p.ChainType, ConnectionType: e.kind, Headers: t.Connection.HTTP.Headers,
					}})
				}
			}
		}
	}
	return out
}

// mixedPaths lists the paths whose URLs are on different networks: the gateway
// excludes the odd ones out, or refuses to serve the path.
func mixedPaths(results []result) []string {
	var mixed []string
	networks := make(map[string]string)
	for _, r := range results {
		if r.network == "" {
			continue
		}
		if n, ok := networks[r.Path]; !ok {
			networks[r.Path] = r.network
		} else if n != r.network && !slices.Contains(mixed, r.Path) {
			mixed = append(mixed, r.Path)
		}
	}
	return mixed
}

func main() {
	timeout := flag.Duration("timeout", 0, "timeout of each check (default: the path's, as in the gateway)")
	concurrency := flag.Int("c", 20, "max concurrent checks")
	home, _ := os.UserHomeDir()
	cfgPath := filepath.Join(home, ".config", "bots", "rpc_config.yml")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: check-rpc [flags] [config.yml]\n\nDefault: %s\n\n", cfgPath)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() > 0 {
		cfgPath = flag.Arg(0)
	}
	cfg, err := rpcgateway.LoadConfig(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}

	results := endpoints(cfg, *timeout)
	fmt.Printf("config: %s\nurls: %d\n\n", cfgPath, len(results))
	sem := make(chan struct{}, max(*concurrency, 1))
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			r, start := &results[i], time.Now()
			r.block, r.network, r.err = proxy.NewHealthChecker(r.HealthCheckerConfig).Check()
			r.ms = time.Since(start).Milliseconds()
		})
	}
	wg.Wait()

	fail := 0
	for _, r := range results {
		status := "OK  "
		if r.err != nil {
			status, fail = "FAIL", fail+1
		}
		fmt.Printf("%s %-4s %-16s %-9s %5dms  block=%d network=%s  %s\n", status, r.Path, r.Name, r.ConnectionType, r.ms, r.block, r.network, r.URL)
		if r.err != nil {
			fmt.Printf("     → %v\n", r.err)
		}
	}
	mixed := mixedPaths(results)
	for _, p := range mixed {
		fmt.Printf("FAIL %s: its URLs are on different networks\n", p)
	}
	fmt.Printf("\n%d ok, %d fail\n", len(results)-fail, fail)
	if fail+len(mixed) > 0 {
		os.Exit(1)
	}
}
