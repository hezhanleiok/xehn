package main

import (
	"context"
	"os"
	"testing"
	"time"
)

// Live reproduction for "订阅模式无法更新 OpenVPN 节点". Not part of the normal
// suite: it starts real cores and dials the user's own subscription nodes.
// Run with:
//
//	WARP_CLIENT_HOME=<app dir> XEHN_LIVE_SUB=1 go test -run TestLiveSubscriptionPoolFetch -v -timeout 180s
func TestLiveSubscriptionPoolFetch(t *testing.T) {
	if os.Getenv("XEHN_LIVE_SUB") == "" {
		t.Skip("set XEHN_LIVE_SUB=1 to run against the configured subscription")
	}
	s := loadSettings()
	t.Logf("connMode=%q proxies=%d active=%q", s.ConnMode, len(s.CustomProxies), s.ActiveProxy)
	if len(s.CustomProxies) == 0 {
		t.Fatal("no subscription proxies loaded — check WARP_CLIENT_HOME")
	}
	fronts := subscriptionFronts(s)
	t.Logf("fronts=%v", fronts)
	if len(fronts) == 0 {
		t.Fatal("subscriptionFronts returned nothing")
	}
	start := time.Now()
	nodes, label, err := fetchVPNGateViaSubscriptionRace(context.Background(), s.CustomProxies, fronts)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("race failed after %.1fs: %v", took.Seconds(), err)
	}
	t.Logf("race returned %d relays via %q in %.1fs", len(nodes), label, took.Seconds())
	if len(nodes) < 20 {
		t.Fatalf("only %d relays — the API returns ~99, so this looks truncated", len(nodes))
	}
}
