package proxy

import (
	"log/slog"
	"time"
)

type NodeProvider struct {
	config      NodeProviderConfig
	wsProxy     *WebSocketProxy
	httpChecker *HealthChecker
	wsChecker   *HealthChecker
}

// NewNodeProvider creates a provider; a checker is nil if it has no URL of that kind.
func NewNodeProvider(config NodeProviderConfig, timeout time.Duration, logger *slog.Logger, httpChecker, wsChecker *HealthChecker) *NodeProvider {
	var wsProxy *WebSocketProxy
	if config.Connection.WebSocket.URL != "" {
		wsProxy = NewWebSocketProxy(config.Connection.WebSocket.URL, timeout, logger)
	}

	return &NodeProvider{config, wsProxy, httpChecker, wsChecker}
}

// HealthChecker returns the health checker for the given connection type.
func (n *NodeProvider) HealthChecker(connType string) *HealthChecker {
	if connType == "websocket" {
		return n.wsChecker
	}
	return n.httpChecker
}

// IsHealthy returns true if the provider is healthy for the given connection type
func (n *NodeProvider) IsHealthy(connType string) bool {
	hc := n.HealthChecker(connType)
	return hc != nil && hc.IsHealthy()
}

func (n *NodeProvider) Name() string {
	return n.config.Name
}

func (n *NodeProvider) GetWebSocketProxy() *WebSocketProxy {
	return n.wsProxy
}
