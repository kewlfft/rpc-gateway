package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// webSocketStagger is how long after a path's HTTP checks its WebSocket ones start.
const webSocketStagger = 500 * time.Millisecond

// HealthCheckManager manages health checks for multiple node providers
type HealthCheckManager struct {
	config   HealthCheckConfig
	checkers []*HealthChecker
	path     string
	// O(1) health checker lookups; written only during construction
	checkerMap map[string]*HealthChecker // key: "name:connectionType"
	timeout    time.Duration

	lagMu             sync.Mutex  // serializes checkBlockLag
	unconfirmedLeader string      // provider last set aside as block reference; under lagMu
	chainConflict     atomic.Bool // endpoints disagree on the chain ID: path not served
	logger            *slog.Logger
}

// NewHealthCheckManager creates a new health check manager
func NewHealthCheckManager(config Config) (*HealthCheckManager, error) {
	checkers := make([]*HealthChecker, 0, len(config.Targets)*2) // *2 for both HTTP and WebSocket

	// Create the manager first so we can use it in the callbacks
	hcm := &HealthCheckManager{
		config:     config.HealthChecks,
		path:       config.Path,
		checkerMap: make(map[string]*HealthChecker),
		timeout:    config.Timeout,
		logger:     config.Logger,
	}

	for _, target := range config.Targets {
		config.Logger.Debug("Creating health checker",
			"provider", target.Name,
			"chainType", config.ChainType,
			"path", config.Path)

		// Create health checkers for both HTTP and WebSocket if configured
		connections := []struct {
			url      string
			connType string
		}{
			{target.Connection.HTTP.URL, "http"},
			{target.Connection.WebSocket.URL, "websocket"},
		}

		for _, conn := range connections {
			if conn.url == "" {
				continue
			}

			// Stagger paths by 1 s each so their checks don't all fire at once
			initialDelay := time.Duration(config.PathIndex) * time.Second
			if conn.connType == "websocket" {
				initialDelay += webSocketStagger
			}

			checker := NewHealthChecker(HealthCheckerConfig{
				Logger:         config.Logger,
				URL:            conn.url,
				Name:           target.Name,
				Interval:       config.HealthChecks.Interval,
				Timeout:        config.Timeout,
				Path:           config.Path,
				ChainType:      config.ChainType,
				ConnectionType: conn.connType,
				Headers:        target.Connection.HTTP.Headers,
				InitialDelay:   initialDelay,
			})

			checker.SetBlockNumberUpdateCallback(func() { hcm.checkBlockLag(time.Now()) })
			checker.peerInService = func() bool { return hcm.peerInService(checker) }
			checker.onTaintLifted = hcm.closeLaggingSessions

			checkers = append(checkers, checker)
			hcm.checkerMap[target.Name+":"+conn.connType] = checker
		}
	}

	hcm.checkers = checkers
	return hcm, nil
}

// Start starts all health checkers (non-blocking)
func (h *HealthCheckManager) Start(ctx context.Context) {
	// Non-blocking; one shared epoch keeps all checkers of the path in step,
	// staggered only by their InitialDelay
	epoch := time.Now()
	for _, checker := range h.checkers {
		checker.startAt(ctx, epoch)
	}
}

// Stop cancels pending taint removals of all health checkers
func (h *HealthCheckManager) Stop() {
	for _, checker := range h.checkers {
		checker.Stop()
	}
}

// GetHealthChecker returns the health checker for a provider and connection type
func (h *HealthCheckManager) GetHealthChecker(name string, connectionType string) *HealthChecker {
	return h.checkerMap[name+":"+connectionType]
}

// peerInService reports whether another endpoint of c's connection type is in service.
func (h *HealthCheckManager) peerInService(c *HealthChecker) bool {
	return slices.ContainsFunc(h.checkers, func(o *HealthChecker) bool {
		return o != c && o.config.ConnectionType == c.config.ConnectionType && o.IsHealthy()
	})
}

// closeLaggingSessions ends the sessions open on lagging endpoints, which feed
// them stale data, if another endpoint is in service: else they would only come
// back. It runs whenever either may have changed. Other taints say nothing about
// open sessions: a failed check is about a new connection (a provider may refuse
// those while serving the open ones), and a session whose upstream is dead ends
// by its own ping timeout.
func (h *HealthCheckManager) closeLaggingSessions() {
	if h.ChainConflict() {
		return // the path refuses reconnections
	}
	for _, c := range h.checkers {
		if c.onUnhealthy != nil && c.lagging() && h.peerInService(c) {
			c.onUnhealthy()
		}
	}
}

// checkBlockLag taints every endpoint whose latest block is more than
// BlockDiffThreshold behind the reference block of the current check cycle.
//
// The reference is the highest block of the cycle, provided another provider
// confirms it by being within the threshold of it. A leader that is further
// ahead of every other provider can't be told from one reporting a bogus
// block, so with three providers or more it is set aside (neither trusted nor
// tainted) and the highest block of the others is the reference. With two
// providers there is nobody to confirm either side: the highest block wins.
// Providers count when in service (not tainted) or checked in this cycle.
//
// All checks of a path fire together, so an endpoint that answers before the
// leader must be judged again once the leader's block arrives: every fresh
// sample is re-evaluated on every update. Samples older than the freshness
// window (previous cycles, tainted endpoints that skip checks) are ignored.
// When a sample was taken before the top one, the blocks the chain produced
// in between (at the top endpoint's own measured block rate) are allowed, so
// fast chains don't taint an endpoint just for answering first. HTTP and
// WebSocket endpoints of the same provider are judged separately.
func (h *HealthCheckManager) checkBlockLag(now time.Time) {
	h.lagMu.Lock()
	defer h.lagMu.Unlock()

	if h.checkNetworks() {
		return // blocks of different chains can't be compared
	}
	window := h.timeout + time.Second // covers one cycle: the WebSocket stagger + response time
	fresh := make([]*HealthChecker, 0, len(h.checkers))
	samples := make([]blockSample, 0, len(h.checkers))
	providers := make(map[string]struct{}, len(h.checkers))
	for _, c := range h.checkers {
		if c.wrongChain.Load() {
			continue // on another chain: its block can't be compared
		}
		if !c.IsTainted() {
			providers[c.config.Name] = struct{}{} // in service, even if yet to answer this cycle
		}
		s := c.sample.Load()
		if s == nil || now.Sub(s.at) > window {
			continue // stale
		}
		fresh = append(fresh, c)
		samples = append(samples, *s)
		providers[c.config.Name] = struct{}{}
	}
	if len(fresh) == 0 {
		return
	}

	// top returns the highest sample (the earliest of equals) and its provider,
	// leaving out one provider's endpoints.
	top := func(without string) (best blockSample, name string) {
		for i, c := range fresh {
			s := samples[i]
			if c.config.Name == without {
				continue
			}
			if name == "" || s.block > best.block || (s.block == best.block && s.at.Before(best.at)) {
				best, name = s, c.config.Name
			}
		}
		return best, name
	}

	ref, leader := top("")
	if len(providers) >= 3 {
		// Other providers by what they say of the leader's block: within the
		// threshold of it (confirms), known to be behind it, or can't tell yet
		confirmed, undecided := false, false
		behind := make(map[string]struct{}, len(providers))
		for i, c := range fresh {
			if c.config.Name == leader {
				continue
			}
			switch lagging, known, _ := h.lag(ref, samples[i]); {
			case !known:
				undecided = true
			case lagging:
				behind[c.config.Name] = struct{}{}
			default:
				confirmed = true
			}
		}
		if !confirmed {
			// Warn once, and only when it is settled: two providers or more
			// behind and none left to hear. The first answer of every cycle
			// is unconfirmed for a moment, which is not worth a log line
			if !undecided && len(behind) >= 2 && h.unconfirmedLeader != leader {
				h.unconfirmedLeader = leader
				h.logger.Warn("provider ahead of all others by more than the threshold: its block is not used as the reference",
					"path", h.path, "name", leader, "block", ref.block)
			}
			ref, _ = top(leader)
		} else if h.unconfirmedLeader == leader {
			h.unconfirmedLeader = "" // its lead is confirmed now
		}
	}
	// A provider set aside earlier that is back among the others
	if flagged := h.unconfirmedLeader; flagged != "" && flagged != leader {
		for _, c := range fresh {
			if c.config.Name == flagged {
				h.unconfirmedLeader = ""
				h.logger.Info("provider back in line with the others' blocks", "path", h.path, "name", flagged)
				break
			}
		}
	}

	for i, c := range fresh {
		s := samples[i]
		if lagging, _, allowance := h.lag(ref, s); lagging {
			c.TaintBlockLag(fmt.Sprintf(
				"block lag: block=%d max=%d threshold=%d allowance=%d",
				s.block, ref.block, h.config.BlockDiffThreshold, allowance,
			))
		}
	}
	h.closeLaggingSessions() // once all are tainted: another lagging one is no alternative
}

// lag reports whether s is more than BlockDiffThreshold behind ref, allowing
// for the blocks produced since s when it was taken earlier (allowance, at
// ref's measured block rate). known is false when that rate isn't measured
// yet: lag can't be told from answering earlier.
func (h *HealthCheckManager) lag(ref, s blockSample) (lagging, known bool, allowance uint64) {
	if skew := ref.at.Sub(s.at); skew > 0 {
		if !ref.rateOK {
			return false, false, 0
		}
		allowance = uint64(math.Ceil(ref.rate * skew.Seconds()))
	}
	// Equivalent to: ref - block > threshold + allowance, without underflow
	return ref.block > s.block+h.config.BlockDiffThreshold+allowance, true, allowance
}

// checkNetworks compares the network fingerprints the path's endpoints report
// (chain ID; genesis hash on Solana and Tron), catching a misconfigured URL
// that serves another chain or a testnet. Each provider votes once for each
// network its endpoints report, so a provider with both HTTP and WebSocket
// doesn't outweigh one with HTTP only. Endpoints off the network reported by
// a strict majority of providers are excluded; this is recomputed on every
// update, so an early vote at startup corrects itself as endpoints answer.
// With no majority, rather than guess which is wrong, the path is not served
// until the wrong URL is removed from the config: it returns true then. The
// votes of failing providers still count, or the wrong one would win once the
// right one is down.
// Caller holds lagMu.
func (h *HealthCheckManager) checkNetworks() bool {
	voters := make(map[string]map[string]bool, 2) // network -> providers reporting it
	providers := make(map[string]bool, len(h.checkers))
	for _, c := range h.checkers {
		n := h.network(c)
		if n == "" { // not fetched yet
			continue
		}
		providers[c.config.Name] = true
		if voters[n] == nil {
			voters[n] = make(map[string]bool, len(h.checkers))
		}
		voters[n][c.config.Name] = true
	}
	var majority string
	for n, ps := range voters {
		if len(ps)*2 > len(providers) {
			if majority != "" { // two of them: providers whose own endpoints disagree
				majority = ""
				break
			}
			majority = n
		}
	}
	conflict := majority == "" && len(voters) > 1

	for _, c := range h.checkers {
		n := h.network(c)
		wrong := majority != "" && n != "" && n != majority
		// An endpoint in the minority, or all of them with no majority, re-read
		// their fingerprint on each check, so a one-off wrong answer corrects
		// itself instead of lasting until a restart
		c.verifyNetwork.Store(wrong || conflict)
		if wrong != c.wrongChain.Load() {
			c.wrongChain.Store(wrong)
			if wrong {
				h.logger.Warn("provider on another network excluded: remove its URL from the config",
					"path", h.path, "name", c.config.Name, "conn", c.config.ConnectionType,
					"network", n, "majorityNetwork", majority)
				if c.onUnhealthy != nil {
					c.onUnhealthy()
				}
			} else {
				h.logger.Info("provider back on the path's network", "path", h.path,
					"name", c.config.Name, "conn", c.config.ConnectionType, "network", n)
			}
		}
	}

	if conflict != h.chainConflict.Load() {
		h.chainConflict.Store(conflict)
		if conflict {
			ns := make([]string, 0, len(h.checkers))
			for _, c := range h.checkers {
				if n := h.network(c); n != "" {
					ns = append(ns, fmt.Sprintf("%s/%s=%s", c.config.Name, c.config.ConnectionType, n))
				}
			}
			h.logger.Error("providers report different networks with no majority: not serving this path until the wrong URL is removed from the config",
				"path", h.path, "networks", ns)
		} else {
			h.logger.Info("providers' networks settled: serving this path", "path", h.path)
		}
	}
	return conflict
}

// network returns the endpoint's network fingerprint, or for one that can't
// report its own (Solana WebSocket), its provider's HTTP endpoint's.
func (h *HealthCheckManager) network(c *HealthChecker) string {
	if c.fingerprints() {
		return c.Network()
	}
	if sibling := h.checkerMap[c.config.Name+":http"]; sibling != nil {
		return sibling.Network()
	}
	return ""
}

// ChainConflict reports whether the path's providers disagree on the network
// with no majority.
func (h *HealthCheckManager) ChainConflict() bool {
	return h.chainConflict.Load()
}
