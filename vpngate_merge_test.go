package main

import (
	"fmt"
	"testing"
	"time"
)

// TestMergeVPNGateCacheKeepsTheUnion is the actual answer to "why do I only ever
// have ~30 usable relays". The API is not truncated: it returns the whole
// aggregate list, and that list rotates by the hour. Replacing the cache with
// each snapshot threw away every relay that happened to be missing that round,
// so the pool could never exceed one fetch. Merging keeps the union.
func TestMergeVPNGateCacheKeepsTheUnion(t *testing.T) {
	now := time.Now()
	old := now.Add(-2 * time.Hour)
	cached := []vpnGateNode{
		{CountryShort: "JP", IP: "10.0.0.1", Port: 443, Proto: "tcp", SeenAt: &old},
		{CountryShort: "JP", IP: "10.0.0.2", Port: 443, Proto: "udp", SeenAt: &old},
	}
	fresh := []vpnGateNode{
		{CountryShort: "JP", IP: "10.0.0.3", Port: 443, Proto: "tcp"},
		// A relay that is back in the list: the fresh copy must win, and its
		// SeenAt must be refreshed rather than kept at the cached value.
		{CountryShort: "JP", IP: "10.0.0.1", Port: 443, Proto: "tcp", Score: 9999},
	}
	got := mergeVPNGateCache(fresh, cached, now)

	if len(got) != 3 {
		t.Fatalf("merged = %d nodes, want 3 (union): %+v", len(got), got)
	}
	byID := map[string]vpnGateNode{}
	for _, n := range got {
		byID[n.id()] = n
	}
	if n, ok := byID["jp-10.0.0.3-443"]; !ok || n.SeenAt == nil || !n.SeenAt.Equal(now) {
		t.Fatalf("fresh-only relay missing or unstamped: %+v", n)
	}
	if n := byID["jp-10.0.0.2-443"]; n.SeenAt == nil || !n.SeenAt.Equal(old) {
		t.Fatalf("carried-over relay must keep its original SeenAt, got %+v", n.SeenAt)
	}
	if n := byID["jp-10.0.0.1-443"]; n.Score != 9999 {
		t.Fatalf("the fresh copy must win on every field, score = %d", n.Score)
	}
	if n := byID["jp-10.0.0.1-443"]; n.SeenAt == nil || !n.SeenAt.Equal(now) {
		t.Fatalf("a relay seen again must have SeenAt refreshed: %+v", n.SeenAt)
	}
}

// TestMergeVPNGateCacheDropsStaleRelays keeps the union from becoming a
// graveyard: a relay that has not appeared in a fetch for longer than
// vpnGateStaleTTL is gone, however good its last measurement was.
func TestMergeVPNGateCacheDropsStaleRelays(t *testing.T) {
	now := time.Now()
	stale := now.Add(-vpnGateStaleTTL - time.Minute)
	freshish := now.Add(-vpnGateStaleTTL + time.Minute)
	cached := []vpnGateNode{
		{CountryShort: "JP", IP: "10.0.1.1", Port: 443, Proto: "tcp", SeenAt: &stale},
		{CountryShort: "JP", IP: "10.0.1.2", Port: 443, Proto: "tcp", SeenAt: &freshish},
	}
	fresh := []vpnGateNode{{CountryShort: "JP", IP: "10.0.1.3", Port: 443, Proto: "tcp"}}
	got := mergeVPNGateCache(fresh, cached, now)

	for _, n := range got {
		if n.IP == "10.0.1.1" {
			t.Fatalf("relay unseen for %v must be dropped", now.Sub(stale))
		}
	}
	if len(got) != 2 {
		t.Fatalf("merged = %d, want 2 (fresh + the one still inside the window): %+v", len(got), got)
	}
}

// TestMergeVPNGateCacheAdoptsLegacyEntries: caches written before SeenAt
// existed have no timestamp. Dropping them would empty the pool for every
// existing install the first time this code runs, so they are adopted as
// just-seen and age out from there.
func TestMergeVPNGateCacheAdoptsLegacyEntries(t *testing.T) {
	now := time.Now()
	cached := []vpnGateNode{
		{CountryShort: "JP", IP: "10.0.2.1", Port: 443, Proto: "tcp"},
	}
	got := mergeVPNGateCache(nil, cached, now)
	if len(got) != 1 {
		t.Fatalf("legacy cache = %d nodes, want 1", len(got))
	}
	if got[0].SeenAt == nil || !got[0].SeenAt.Equal(now) {
		t.Fatalf("a legacy entry must be stamped now, got %+v", got[0].SeenAt)
	}
}

// TestMergeVPNGateCacheEmptyFresh keeps a failed refresh from wiping the pool:
// an empty fetch result must return the cache untouched.
func TestMergeVPNGateCacheEmptyFresh(t *testing.T) {
	now := time.Now()
	cached := []vpnGateNode{
		{CountryShort: "KR", IP: "10.0.3.1", Port: 443, Proto: "tcp", SeenAt: &now},
	}
	got := mergeVPNGateCache(nil, cached, now)
	if len(got) != 1 || got[0].IP != "10.0.3.1" {
		t.Fatalf("empty fresh wiped the pool: %+v", got)
	}
	if got := mergeVPNGateCache(nil, nil, now); len(got) != 0 {
		t.Fatalf("empty+empty = %d, want 0", len(got))
	}
}

// TestMergeVPNGateCacheRespectsCap: the cap is applied after ordering, so it
// evicts the worst relay rather than whatever happened to be appended last.
func TestMergeVPNGateCacheRespectsCap(t *testing.T) {
	now := time.Now()
	fresh := make([]vpnGateNode, 0, vpnGateMaxNodes+50)
	for i := 0; i < vpnGateMaxNodes+50; i++ {
		fresh = append(fresh, vpnGateNode{
			CountryShort: "JP",
			IP:           fmt.Sprintf("10.1.%d.%d", i/250, i%250),
			Port:         443,
			Proto:        "tcp",
			LatencyMS:    int64(i),
		})
	}
	got := mergeVPNGateCache(fresh, nil, now)
	if len(got) > vpnGateMaxNodes {
		t.Fatalf("merged = %d, want <= %d", len(got), vpnGateMaxNodes)
	}
}
