package proxy

import (
	"cmp"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	userAgent = "rpc-gateway-health-check"
)

// JSON-RPC response structure
type JSONRPCResponse struct {
	Result any           `json:"result"`
	Error  *JSONRPCError `json:"error,omitempty"`
}

type jsonRPCRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

// call makes a JSON-RPC call over HTTP.
func (h *HealthChecker) call(ctx context.Context, method string, params ...any) (*JSONRPCResponse, error) {
	bodyData, err := jsonv2.Marshal(jsonRPCRequest{"2.0", 1, method, params})
	if err != nil {
		return nil, fmt.Errorf("failed to encode request: %w", err)
	}

	var out JSONRPCResponse
	if err := h.post(ctx, h.config.URL, string(bodyData), &out); err != nil {
		return nil, err
	}
	if err := out.Error.err(); err != nil {
		return nil, err
	}
	return &out, nil
}

// post sends body to url with the provider's headers and decodes the answer into out.
func (h *HealthChecker) post(ctx context.Context, url, body string, out any) error {
	req, err := newPost(ctx, url, body, h.config.Headers)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return statusError(resp) // Close drains the body (Go 1.27), keeping the connection
	}
	if err := jsonv2.UnmarshalRead(resp.Body, out); err != nil {
		return fmt.Errorf("failed to decode response: %w", err)
	}
	return nil
}

// TaintConfig defines the taint behavior parameters
type TaintConfig struct {
	InitialWaitTime   time.Duration
	MaxWaitTime       time.Duration
	ResetWaitDuration time.Duration
	Reason            string
	Detail            string        // optional; logged at INFO when provider is tainted
	Wait              time.Duration // optional provider hint (Retry-After); overrides backoff
	Probe             bool          // on expiry, untaint only if a health probe succeeds
	Recheck           bool          // no timer: lifted only by a passing scheduled check after the wait
	CloseSessions     bool          // block lag: what open sessions receive is stale (see closeLaggingSessions)
}

var (
	// Health check taint configuration
	healthCheckTaintConfig = TaintConfig{
		InitialWaitTime:   time.Second * 30,
		MaxWaitTime:       time.Minute * 20,
		ResetWaitDuration: time.Minute * 5,
		Reason:            "health check failure",
		Recheck:           true,
	}

	// HTTP request taint configuration (faster cycle)
	httpTaintConfig = TaintConfig{
		InitialWaitTime:   time.Second * 10,
		MaxWaitTime:       time.Second * 60,
		ResetWaitDuration: time.Second * 20,
		Reason:            "HTTP error",
	}

	// HTTP 429: most limits are per-second windows, so start short. Recovery is
	// confirmed by a background probe, so live requests never hit a provider that
	// is still limiting; each failed probe doubles the wait.
	rateLimitTaintConfig = TaintConfig{
		InitialWaitTime:   time.Second,
		MaxWaitTime:       2 * time.Minute,
		ResetWaitDuration: 20 * time.Second,
		Reason:            "rate limited",
		Probe:             true,
	}
)

// TaintState represents the current state of a health checker
type TaintState struct {
	ended        map[string]endedTaint // the last one of each kind (Reason), for its backoff
	waitTime     time.Duration
	removalTimer *time.Timer
	cfg          TaintConfig // of the current taint
	until        time.Time   // Recheck taints: earliest scheduled check that may lift it
	gen          uint64      // bumped on every taint change; stale timers compare it
}

type endedTaint struct {
	wait time.Duration
	at   time.Time
}

type HealthCheckerConfig struct {
	Logger         *slog.Logger
	URL            string
	Name           string
	Interval       time.Duration
	Timeout        time.Duration
	Path           string
	ChainType      string
	ConnectionType string
	Headers        map[string]string
	InitialDelay   time.Duration
}

// blockSample is a block number and when it was received.
type blockSample struct {
	block  uint64
	at     time.Time
	rate   float64 // blocks/s from this endpoint's earlier samples, if rateOK
	rateOK bool

	// The rate is measured from base once that is minRateSpan old, which makes
	// this sample the next base; until then from old, the base before it, so
	// the rate always covers the blocks up to this sample.
	baseBlock, oldBlock uint64
	baseAt, oldAt       time.Time
}

// minRateSpan is the least history an endpoint's block rate is measured over.
const minRateSpan = 5 * time.Second

// recordSample stores s with the endpoint's block rate (see blockSample). The
// rate is kept if s is behind the sample it is measured from: a load-balanced
// provider may answer from a node a block behind.
func (h *HealthChecker) recordSample(s blockSample) {
	s.baseBlock, s.baseAt, s.oldBlock, s.oldAt = s.block, s.at, s.block, s.at
	if prev := h.sample.Load(); prev != nil {
		s.rate, s.rateOK = prev.rate, prev.rateOK
		s.oldBlock, s.oldAt = prev.baseBlock, prev.baseAt
		if s.at.Sub(prev.baseAt) < minRateSpan {
			s.baseBlock, s.baseAt, s.oldBlock, s.oldAt = prev.baseBlock, prev.baseAt, prev.oldBlock, prev.oldAt
		}
		if span := s.at.Sub(s.oldAt); span >= minRateSpan && s.block >= s.oldBlock {
			s.rate, s.rateOK = float64(s.block-s.oldBlock)/span.Seconds(), true
		}
	}
	h.sample.Store(&s)
}

type HealthChecker struct {
	config              HealthCheckerConfig
	httpClient          *http.Client
	sample              atomic.Pointer[blockSample] // latest block number; nil until the first check
	network             atomic.Pointer[string]      // network fingerprint, fetched once; nil = not yet (see Network)
	ethCallCheckCounter atomic.Uint32
	mu                  sync.Mutex // Only for taint state
	isTainted           atomic.Bool
	wrongChain          atomic.Bool // chain ID differs from the path's majority: excluded, set by the manager
	verifyNetwork       atomic.Bool // the path's endpoints disagree on the network: re-read it, set by the manager

	// Taint state
	taint TaintState

	// Called after each successful block number update; set before Start
	onBlockNumberUpdate func()
	// Called when what the endpoint serves is judged wrong (block lag or
	// wrong chain), to end sessions open on it; set before Start
	onUnhealthy func()
	// Whether another endpoint of the path and connection type is in service;
	// set by the manager
	peerInService func() bool
	// Called after a taint is lifted; set by the manager
	onTaintLifted func()
	// Consecutive live requests that timed out or got a 5xx; see Proxy.handleProviderFailure
	suspectFailures atomic.Uint32
	answers         atomic.Uint32 // to live requests, whatever their status
}

func NewHealthChecker(config HealthCheckerConfig) *HealthChecker {
	config.ChainType = cmp.Or(config.ChainType, "evm")
	config.ConnectionType = cmp.Or(config.ConnectionType, "http")

	// User requests to the provider use the same connection pool
	httpClient := CreateOptimizedHTTPClient(config.Path+" "+config.Name, config.Timeout)

	h := &HealthChecker{
		config:        config,
		httpClient:    httpClient,
		peerInService: func() bool { return true },
		taint: TaintState{
			waitTime: healthCheckTaintConfig.InitialWaitTime,
		},
	}
	h.config.Logger.Debug("Health checker created",
		"provider", config.Name,
		"url", config.URL,
		"path", config.Path,
		"chainType", config.ChainType,
		"connectionType", config.ConnectionType,
		"headers_count", len(config.Headers))
	return h
}

// checkSolanaSlotViaWebSocket performs Solana slot subscription via WebSocket
func (h *HealthChecker) checkSolanaSlotViaWebSocket(conn *websocket.Conn) (blockSample, error) {
	if err := conn.WriteJSON(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "slotSubscribe", "params": []any{},
	}); err != nil {
		return blockSample{}, fmt.Errorf("slotSubscribe failed: %w", err)
	}

	var subResp struct {
		Result any
		Error  *JSONRPCError
	}
	if err := conn.ReadJSON(&subResp); err != nil {
		return blockSample{}, fmt.Errorf("subscription response failed: %w", err)
	}
	if err := subResp.Error.err(); err != nil {
		return blockSample{}, fmt.Errorf("slotSubscribe: %w", err)
	}
	subID := subResp.Result

	var msg struct {
		Method string
		Params struct{ Result struct{ Slot *uint64 } }
	}
	if err := conn.ReadJSON(&msg); err != nil {
		return blockSample{}, fmt.Errorf("slot notification failed: %w", err)
	}
	slot := msg.Params.Result.Slot
	if msg.Method != "slotNotification" || slot == nil {
		return blockSample{}, fmt.Errorf("unexpected slot notification: method %q", msg.Method)
	}

	sample := blockSample{block: *slot, at: time.Now()}

	// Unsubscribe
	_ = conn.WriteJSON(map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "slotUnsubscribe", "params": []any{subID},
	})
	_ = conn.ReadJSON(&map[string]any{}) // discard response

	return sample, nil
}

// Network returns the endpoint's network fingerprint: the chain ID on EVM, the
// genesis hash on Solana, the hash of block 0 on Tron; "" until fetched.
func (h *HealthChecker) Network() string {
	if n := h.network.Load(); n != nil {
		return *n
	}
	return ""
}

func (h *HealthChecker) setNetwork(n string) {
	h.network.Store(&n)
}

// fingerprints reports whether the endpoint can report its own network.
// Solana's WebSocket endpoint serves subscriptions only (no getGenesisHash):
// for the network vote it takes its provider's HTTP endpoint's fingerprint.
func (h *HealthChecker) fingerprints() bool {
	return h.config.ChainType != "solana" || h.config.ConnectionType != "websocket"
}

// wsCallString sends one JSON-RPC request without params on conn and returns
// its string result, which must not be empty.
func wsCallString(conn *websocket.Conn, id int, method string) (string, error) {
	if err := conn.WriteJSON(jsonRPCRequest{"2.0", id, method, []any{}}); err != nil {
		return "", fmt.Errorf("%s request failed: %w", method, err)
	}
	var resp struct {
		Result string        `json:"result"`
		Error  *JSONRPCError `json:"error"`
	}
	if err := conn.ReadJSON(&resp); err != nil {
		return "", fmt.Errorf("%s response failed: %w", method, err)
	}
	if err := resp.Error.err(); err != nil {
		return "", fmt.Errorf("%s: %w", method, err)
	}
	if resp.Result == "" {
		return "", fmt.Errorf("%s: empty result", method)
	}
	return resp.Result, nil
}

// wsCall is wsCallString for a hex quantity result.
func wsCall(conn *websocket.Conn, id int, method string) (uint64, error) {
	result, err := wsCallString(conn, id, method)
	if err != nil {
		return 0, err
	}
	v, err := parseHex(result)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid result %q: %w", method, result, err)
	}
	return v, nil
}

// checkEVMBlockNumberViaWebSocket fetches the block number, and the chain ID
// on the same connection when asked
func (h *HealthChecker) checkEVMBlockNumberViaWebSocket(conn *websocket.Conn, withNetwork bool) (blockSample, error) {
	block, err := wsCall(conn, 1, "eth_blockNumber")
	if err != nil {
		return blockSample{}, err
	}
	at := time.Now()
	if withNetwork {
		id, err := wsCall(conn, 2, "eth_chainId")
		if err != nil {
			return blockSample{}, err
		}
		h.setNetwork(strconv.FormatUint(id, 10))
	}
	return blockSample{block: block, at: at}, nil
}

// fetchHexResult makes an HTTP JSON-RPC call without params and parses its hex result.
func (h *HealthChecker) fetchHexResult(ctx context.Context, method string) (uint64, error) {
	rpcResp, err := h.call(ctx, method)
	if err != nil {
		return 0, err
	}
	result, ok := rpcResp.Result.(string)
	if !ok {
		return 0, errors.New("invalid result type")
	}
	v, err := parseHex(result)
	if err != nil {
		return 0, fmt.Errorf("invalid result %q: %w", result, err)
	}
	return v, nil
}

// blockCheckMethod names the request checkBlockNumber makes, for logs.
func (h *HealthChecker) blockCheckMethod() string {
	switch {
	case h.config.ChainType == "solana" && h.config.ConnectionType == "websocket":
		return "slotSubscribe"
	case h.config.ChainType == "solana":
		return "getSlot"
	case h.config.ChainType == "tron":
		return "wallet/getblock"
	}
	return "eth_blockNumber"
}

// checkBlockNumber fetches the endpoint's latest block. On EVM the sample
// carries the endpoint's chain ID, which is a constant: it is requested only
// when withNetwork is set or it is not known yet, to spare rate limits. The
// same goes for the other chains' network fingerprint (see Network).
func (h *HealthChecker) checkBlockNumber(ctx context.Context, withNetwork bool) (blockSample, error) {
	withNetwork = (withNetwork || h.Network() == "") && h.fingerprints()
	var sample blockSample
	var err error
	switch {
	case h.config.ConnectionType == "websocket":
		sample, err = h.checkWebSocketBlock(ctx, withNetwork)
	case h.config.ChainType == "solana":
		sample, err = h.checkSolanaBlock(ctx, withNetwork)
	case h.config.ChainType == "tron":
		sample, err = h.checkTronBlock(ctx, withNetwork)
	default:
		sample, err = h.checkEVMBlock(ctx, withNetwork)
	}
	if err != nil {
		return blockSample{}, err
	}

	// Common debug log
	h.config.Logger.Debug("block number fetched",
		"connectionType", h.config.ConnectionType,
		"provider", h.config.Name,
		"blockNumber", sample.block,
		"network", h.Network(),
		"path", h.config.Path)

	return sample, nil
}

// checkWebSocketBlock is checkBlockNumber for a WebSocket endpoint.
func (h *HealthChecker) checkWebSocketBlock(ctx context.Context, withNetwork bool) (blockSample, error) {
	conn, err := dialWebSocket(ctx, h.config.URL, h.config.Timeout)
	if err != nil {
		return blockSample{}, err
	}
	defer conn.Close()

	// Set deadline based on context timeout
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(h.config.Timeout)
	}
	_ = conn.SetReadDeadline(deadline)

	if h.config.ChainType == "solana" {
		return h.checkSolanaSlotViaWebSocket(conn)
	}
	return h.checkEVMBlockNumberViaWebSocket(conn, withNetwork)
}

// checkSolanaBlock is checkBlockNumber for Solana over HTTP.
func (h *HealthChecker) checkSolanaBlock(ctx context.Context, withNetwork bool) (blockSample, error) {
	rpcResp, err := h.call(ctx, "getSlot", map[string]string{"commitment": "processed"})
	if err != nil {
		return blockSample{}, err
	}

	// Parse result to uint64
	result, ok := rpcResp.Result.(float64)
	if !ok {
		return blockSample{}, fmt.Errorf("invalid result type for getSlot")
	}
	sample := blockSample{block: uint64(result), at: time.Now()}
	if withNetwork {
		rpcResp, err := h.call(ctx, "getGenesisHash")
		if err != nil {
			return blockSample{}, fmt.Errorf("getGenesisHash: %w", err)
		}
		genesis, _ := rpcResp.Result.(string)
		if genesis == "" {
			return blockSample{}, errors.New("invalid result for getGenesisHash")
		}
		h.setNetwork(genesis)
	}
	return sample, nil
}

// checkTronBlock is checkBlockNumber for Tron.
func (h *HealthChecker) checkTronBlock(ctx context.Context, withNetwork bool) (blockSample, error) {
	var response struct {
		BlockHeader struct {
			RawData struct {
				Number uint64 `json:"number"`
			} `json:"raw_data"`
		} `json:"block_header"`
	}

	// Latest block header only: getnowblock returns the whole block with
	// its transactions (~275 KB), slow enough to time out over long paths
	if err := h.post(ctx, appendPath(h.config.URL, "/wallet/getblock"), `{"detail":false}`, &response); err != nil {
		return blockSample{}, err
	}

	// A node that doesn't know the request may answer {}: no block, not block 0
	if response.BlockHeader.RawData.Number == 0 {
		return blockSample{}, errors.New("no block number in response")
	}
	sample := blockSample{block: response.BlockHeader.RawData.Number, at: time.Now()}
	if withNetwork {
		genesis, err := h.tronGenesisHash(ctx)
		if err != nil {
			return blockSample{}, err
		}
		h.setNetwork(genesis)
	}
	return sample, nil
}

// checkEVMBlock is checkBlockNumber for EVM chains over HTTP.
func (h *HealthChecker) checkEVMBlock(ctx context.Context, withNetwork bool) (blockSample, error) {
	block, err := h.fetchHexResult(ctx, "eth_blockNumber")
	if err != nil {
		return blockSample{}, err
	}
	at := time.Now()
	if withNetwork {
		id, err := h.fetchHexResult(ctx, "eth_chainId")
		if err != nil {
			return blockSample{}, fmt.Errorf("eth_chainId: %w", err)
		}
		h.setNetwork(strconv.FormatUint(id, 10))
	}
	return blockSample{block: block, at: at}, nil
}

// tronGenesisHash returns the hash of block 0, which tells Tron mainnet from
// its testnets (Nile, Shasta).
func (h *HealthChecker) tronGenesisHash(ctx context.Context) (string, error) {
	var block struct {
		BlockID string `json:"blockID"`
	}
	if err := h.post(ctx, appendPath(h.config.URL, "/wallet/getblockbynum"), `{"num":0}`, &block); err != nil {
		return "", fmt.Errorf("getblockbynum 0: %w", err)
	}
	if block.BlockID == "" {
		return "", errors.New("getblockbynum 0: no blockID in response")
	}
	return block.BlockID, nil
}

// checkEthCall performs an `eth_call` against the SHA-256 precompile (0x02) to
// verify the node executes EVM logic, as blockNumber can be either cached or
// routed to a different service on the RPC provider's side.
func (h *HealthChecker) checkEthCall(c context.Context) error {
	// Skip eth_call check for non-EVM chains or WebSocket connections
	if h.config.ChainType != "evm" || h.config.ConnectionType == "websocket" {
		return nil
	}

	if err := h.callSHA256(c); err != nil {
		h.config.Logger.Error("eth_call health check failed",
			"connectionType", h.config.ConnectionType,
			"error", err,
			"provider", h.config.Name,
			"path", h.config.Path)
		return err
	}
	h.config.Logger.Debug("eth_call health check ok",
		"connectionType", h.config.ConnectionType,
		"provider", h.config.Name,
		"path", h.config.Path)
	return nil
}

// Check runs the health checks once, without tainting, and returns the latest
// block and the network fingerprint ("" if the endpoint can't report it).
func (h *HealthChecker) Check() (block uint64, network string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), h.config.Timeout)
	defer cancel()
	sample, err := h.checkBlockNumber(ctx, true)
	if err != nil {
		return 0, h.Network(), fmt.Errorf("%s: %w", h.blockCheckMethod(), err)
	}
	// With its own timeout, as in checkAndSetEthCallHealth
	ctx, cancel = context.WithTimeout(context.Background(), h.config.Timeout)
	defer cancel()
	return sample.block, h.Network(), h.checkEthCall(ctx)
}

// CheckAndSetHealth makes the following calls
//   - `eth_blockNumber` - latest block, judged by the manager's gates; on EVM
//     its network fingerprint too (chain ID; genesis hash on Solana and
//     Tron), but only on the first check, when recovering, and while the
//     path's endpoints disagree on it
//   - `eth_call` - SHA-256 precompile probe (runs sequentially after block number check)
//
// And sets the health status based on the responses.
//
// A health-check taint is lifted only here, by a passing check once its backoff
// has elapsed, so a recovering endpoint is judged on the shared schedule
// alongside its peers instead of coming back unverified when a timer expires.
// Endpoints under a short HTTP taint are still checked, so a dead one gets the
// long health-check taint; rate-limited ones skip checks and recover by probe.
//
// With no other endpoint of the path in service, the backoff is waived: its
// aim is to spare a failing endpoint while others serve.
func (h *HealthChecker) CheckAndSetHealth() {
	if !h.peerInService() {
		h.waiveBackoff()
	}
	if h.skipCheck(time.Now()) {
		return
	}
	recovering := h.IsTainted()

	// Run block number check first, then eth_call check sequentially
	// This reduces concurrent load and prevents wasting requests if block number fails
	if !h.checkAndSetBlockNumberHealth(recovering) || h.skipCheck(time.Now()) {
		return // failed, or a gate (block lag, chain ID) tainted it
	}
	if !h.checkAndSetEthCallHealth(recovering) {
		return
	}
	if recovering && h.awaitsRecheck() {
		// Until its peers have answered too, the lag gate can't tell that it is
		// behind: it re-arms the taint then
		time.Sleep(h.config.Timeout + webSocketStagger)
	}
	h.liftRecheckTaint()
}

// awaitsRecheck reports whether only a passing check lifts the current taint.
func (h *HealthChecker) awaitsRecheck() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.isTainted.Load() && h.taint.cfg.Recheck
}

// waiveBackoff makes a recheck taint due now, and its backoff start over: these
// more frequent checks would soon grow it to the maximum, which the endpoint
// would have to wait out once a peer is back.
func (h *HealthChecker) waiveBackoff() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.isTainted.Load() && h.taint.cfg.Recheck {
		h.taint.until, h.taint.waitTime = time.Now(), 0
	}
}

// skipCheck reports whether the scheduled check is skipped: a probing taint
// recovers on its own, and a recheck taint first waits out its backoff.
func (h *HealthChecker) skipCheck(now time.Time) bool {
	if !h.isTainted.Load() {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.isTainted.Load() && (h.taint.cfg.Probe || (h.taint.cfg.Recheck && now.Before(h.taint.until)))
}

// liftRecheckTaint removes a recheck taint whose backoff has elapsed; called
// after a passing check (a failed one re-arms the taint into the future).
func (h *HealthChecker) liftRecheckTaint() {
	h.mu.Lock()
	if !h.isTainted.Load() || !h.taint.cfg.Recheck || time.Now().Before(h.taint.until) {
		h.mu.Unlock()
		return
	}
	h.removeTaintLocked()
	h.mu.Unlock()
	h.logRemoved()
}

// checkAndSetBlockNumberHealth records a new block sample and runs the
// manager's gates on it; false if the block number could not be fetched.
// A recovering endpoint re-reads its chain ID, in case its URL now serves another
// chain; so does every endpoint of a path whose endpoints disagree on it.
func (h *HealthChecker) checkAndSetBlockNumberHealth(recovering bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), h.config.Timeout)
	defer cancel()

	sample, err := h.checkBlockNumber(ctx, recovering || h.verifyNetwork.Load())
	if err != nil {
		h.taintCheckFailure(fmt.Sprintf("%s: %v", h.blockCheckMethod(), err), err)
		return false
	}

	h.recordSample(sample)

	if h.onBlockNumberUpdate != nil {
		h.onBlockNumberUpdate()
	}
	return true
}

// checkAndSetEthCallHealth runs the eth_call probe every second cycle, and
// always for a recovering endpoint; false if it failed.
func (h *HealthChecker) checkAndSetEthCallHealth(force bool) bool {
	// Run eth_call check only on every second health cycle, starting from the second one.
	// Sequence per provider: 1st call -> skip, 2nd -> run, 3rd -> skip, 4th -> run, ...
	if h.ethCallCheckCounter.Add(1)%2 != 0 && !force {
		return true
	}

	ctx, cancel := context.WithTimeout(context.Background(), h.config.Timeout)
	defer cancel()

	if err := h.checkEthCall(ctx); err != nil {
		h.taintCheckFailure(fmt.Sprintf("eth_call sha256: %v", err), err)
		return false
	}
	return true
}

// Start starts the check loop, with the schedule counted from now.
func (h *HealthChecker) Start(c context.Context) {
	h.startAt(c, time.Now())
}

// startAt starts the check loop on a schedule counted from epoch. Checkers of
// one path share an epoch so their checks stay in the same cycle.
func (h *HealthChecker) startAt(c context.Context, epoch time.Time) {
	h.config.Logger.Debug("starting health checker with initial delay",
		"initialDelayMs", h.config.InitialDelay.Milliseconds(),
		"connectionType", h.config.ConnectionType,
		"provider", h.config.Name,
		"path", h.config.Path)

	// Start the health checker in a separate goroutine to avoid blocking
	go h.runHealthChecker(c, epoch.Add(h.config.InitialDelay))
}

// checkTime is when check k (from 0) is due. The schedule is fixed, not
// restarted after each check, so endpoints with slower checks don't drift out
// of the cycle their peers are judged in. The second check comes after
// twice minRateSpan rather than a whole interval, so every endpoint has a block
// rate early, even if its first answer was slower (TLS handshake), and the lag
// gate can judge early answers from the second cycle on.
func checkTime(first time.Time, interval time.Duration, k int) time.Time {
	if k == 0 {
		return first
	}
	boot := min(2*minRateSpan, interval)
	return first.Add(boot + time.Duration(k-1)*interval)
}

// runHealthChecker runs the main health checking loop in a separate goroutine
func (h *HealthChecker) runHealthChecker(c context.Context, first time.Time) {
	timer := time.NewTimer(time.Until(first))
	defer timer.Stop()

	for k := 0; ; {
		select {
		case <-c.Done():
			h.config.Logger.Info("health checker shutting down gracefully",
				"provider", h.config.Name,
				"path", h.config.Path)
			return
		case <-timer.C:
			h.CheckAndSetHealth()
			// Next slot still ahead; one missed by a check that overran is skipped
			k++
			for now := time.Now(); h.config.Interval > 0 && !checkTime(first, h.config.Interval, k).After(now); {
				k++
			}
			timer.Reset(time.Until(checkTime(first, h.config.Interval, k)))
		}
	}
}

// Stop cancels a pending taint removal. The check loop itself ends with Start's context.
func (h *HealthChecker) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cancelRemovalLocked()
}

// IsHealthy reports whether the endpoint may serve: not tainted, and on the
// path's chain.
func (h *HealthChecker) IsHealthy() bool {
	return !h.IsTainted() && !h.wrongChain.Load()
}

func (h *HealthChecker) IsTainted() bool {
	return h.isTainted.Load()
}

// Taint marks the provider as tainted with backoff.
//
// An endpoint that is already tainted is left alone, except that a recheck
// (health-check) taint takes over a timer taint, and re-arms a recheck taint
// whose recheck just failed. The wait doubles when a taint repeats, or
// follows one of its kind that ended recently, whatever came in between.
func (h *HealthChecker) Taint(cfg TaintConfig) {
	// Fast path: repeated live-request failures while tainted, no lock
	if !cfg.Recheck && h.isTainted.Load() {
		return
	}

	now := time.Now()
	h.mu.Lock()
	tainted := h.isTainted.Load()
	if tainted && (!cfg.Recheck || (h.taint.cfg.Recheck && now.Before(h.taint.until))) {
		h.mu.Unlock()
		return
	}
	if tainted {
		h.endTaintLocked(now) // taken over, or re-armed
	}
	wait := cfg.InitialWaitTime
	if last := h.taint.ended[cfg.Reason]; now.Sub(last.at) <= cfg.ResetWaitDuration {
		wait = min(max(last.wait*2, cfg.InitialWaitTime), cfg.MaxWaitTime)
	}
	if cfg.Wait > 0 {
		wait = min(max(cfg.Wait, cfg.InitialWaitTime), cfg.MaxWaitTime)
	}

	h.cancelRemovalLocked()
	if cfg.Recheck {
		h.taint.until = now.Add(wait)
	} else {
		gen := h.taint.gen
		h.taint.removalTimer = time.AfterFunc(wait, func() { h.expireTaint(cfg, gen) })
	}
	h.taint.cfg = cfg
	h.taint.waitTime = wait
	h.isTainted.Store(true)
	h.mu.Unlock()

	// Logging
	logArgs := []any{
		"conn", h.config.ConnectionType,
		"name", h.config.Name,
		"path", h.config.Path,
		"reason", cfg.Reason,
		"retry_sec", wait.Seconds(),
	}
	if cfg.Detail != "" {
		logArgs = append(logArgs, "detail", cfg.Detail)
	}
	h.config.Logger.Info("provider tainted", logArgs...)
}

// expireTaint ends a timer taint, or for probing configs keeps it (doubling
// the wait) until a health probe succeeds. gen identifies the taint it was
// armed for; a superseded or stopped taint is left alone.
//
// A probe only shows that the limit has lifted. Its block isn't judged: outside
// a check cycle the peers' samples are stale, so the next scheduled check does.
func (h *HealthChecker) expireTaint(cfg TaintConfig, gen uint64) {
	if cfg.Probe {
		ctx, cancel := context.WithTimeout(context.Background(), h.config.Timeout)
		_, err := h.checkBlockNumber(ctx, false)
		cancel()
		if err != nil {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.taint.gen != gen {
				return
			}
			h.taint.waitTime = min(h.taint.waitTime*2, cfg.MaxWaitTime)
			h.taint.removalTimer = time.AfterFunc(h.taint.waitTime, func() { h.expireTaint(cfg, gen) })
			h.config.Logger.Debug("still rate limited",
				"name", h.config.Name, "path", h.config.Path,
				"error", err, "retry_sec", h.taint.waitTime.Seconds())
			return
		}
	}
	h.mu.Lock()
	if h.taint.gen != gen {
		h.mu.Unlock()
		return
	}
	h.removeTaintLocked()
	h.mu.Unlock()
	h.logRemoved()
}

// TaintRateLimited taints after an HTTP 429 or a rate-limit JSON-RPC error; wait is the provider's hint (0 if none).
func (h *HealthChecker) TaintRateLimited(wait time.Duration) {
	cfg := rateLimitTaintConfig
	cfg.Wait = wait
	h.Taint(cfg)
}

// taintCheckFailure taints after a failed health check. A 429 means the
// endpoint is up but over its limit, which health checks count against: it
// gets the short, probed rate-limit taint, not the long health-check backoff.
func (h *HealthChecker) taintCheckFailure(detail string, err error) {
	if rl, ok := errors.AsType[*rateLimitedError](err); ok {
		cfg := rateLimitTaintConfig
		cfg.Wait, cfg.Detail = rl.wait, detail
		h.Taint(cfg)
		return
	}
	h.TaintHealthCheck(detail)
}

// taintLiveFailure taints after a failed live request or WebSocket dial.
func (h *HealthChecker) taintLiveFailure(err error) {
	if rl, ok := errors.AsType[*rateLimitedError](err); ok {
		h.TaintRateLimited(rl.wait)
		return
	}
	h.TaintHTTP()
}

// TaintHTTP is a convenience method that uses the HTTP-specific taint configuration
func (h *HealthChecker) TaintHTTP() {
	h.Taint(httpTaintConfig)
}

// TaintHealthCheck is a convenience method that uses the health check taint configuration.
// An optional detail string is included in the INFO log when the provider is tainted.
func (h *HealthChecker) TaintHealthCheck(detail ...string) {
	cfg := healthCheckTaintConfig
	if len(detail) > 0 && detail[0] != "" {
		cfg.Detail = detail[0]
	}
	h.Taint(cfg)
}

// TaintBlockLag is TaintHealthCheck for an endpoint behind its peers, which
// also ends the sessions open on it (see closeLaggingSessions).
func (h *HealthChecker) TaintBlockLag(detail string) {
	cfg := healthCheckTaintConfig
	cfg.Detail, cfg.CloseSessions = detail, true
	h.Taint(cfg)
}

// cancelRemovalLocked stops the pending taint removal; the new gen invalidates
// one that already fired, or a probe in flight.
func (h *HealthChecker) cancelRemovalLocked() {
	if h.taint.removalTimer != nil {
		h.taint.removalTimer.Stop()
		h.taint.removalTimer = nil
	}
	h.taint.gen++
}

func (h *HealthChecker) removeTaintLocked() {
	h.cancelRemovalLocked()
	h.endTaintLocked(time.Now())
	h.isTainted.Store(false)
}

// endTaintLocked remembers the current taint's wait, which the next one of its
// kind doubles if it comes soon.
func (h *HealthChecker) endTaintLocked(now time.Time) {
	if h.taint.ended == nil {
		h.taint.ended = make(map[string]endedTaint, 3)
	}
	h.taint.ended[h.taint.cfg.Reason] = endedTaint{h.taint.waitTime, now}
}

func (h *HealthChecker) logRemoved() {
	h.mu.Lock()
	nextWait := h.taint.waitTime
	h.mu.Unlock()
	h.config.Logger.Info("taint removed",
		"connectionType", h.config.ConnectionType,
		"path", h.config.Path,
		"name", h.config.Name,
		"nextTaintWait", nextWait.Seconds())
	if h.onTaintLifted != nil {
		h.onTaintLifted()
	}
}

// lagging reports whether the endpoint is tainted for block lag.
func (h *HealthChecker) lagging() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.isTainted.Load() && h.taint.cfg.CloseSessions
}
