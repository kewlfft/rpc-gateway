package main

import (
	"testing"

	"github.com/kewlfft/rpc-gateway/internal/proxy"
	"github.com/stretchr/testify/assert"
)

func TestMixedPaths(t *testing.T) {
	r := func(path, network string) result {
		return result{HealthCheckerConfig: proxy.HealthCheckerConfig{Path: path}, network: network}
	}
	assert.Equal(t, []string{"b"}, mixedPaths([]result{
		r("a", "1"), r("a", ""), r("a", "1"), r("b", ""), r("b", "1"), r("b", "56"), r("b", "56"), r("c", "56"),
	}))
}
