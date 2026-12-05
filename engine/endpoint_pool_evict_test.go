package engine

import (
	"slices"
	"testing"
)

func TestForgetVerifiedEndpointEvictsOnlyTargetAndPersists(t *testing.T) {
	dir := t.TempDir()
	b := newWarpBackend(dir)

	b.rememberEndpoint("awg", "8.35.211.104:2408")
	b.rememberEndpoint("wg", "162.159.193.1:2408")

	b.rememberVerified("awg", "8.35.211.104:2408", 5000)
	b.rememberVerified("awg", "162.159.193.10:2408", 4000)
	b.rememberVerified("wg", "8.35.211.104:2408", 3000)

	// Non-matching lastGood must remain untouched; matching one must be cleared.
	b.forgetEndpointIf("awg", "162.159.193.10:2408")
	if got := b.preferEndpoint("awg"); got != "8.35.211.104:2408" {
		t.Fatalf("mismatched forgetEndpointIf should keep lastGood, got %q", got)
	}
	b.forgetEndpointIf("awg", "8.35.211.104:2408")
	if got := b.preferEndpoint("awg"); got != "" {
		t.Fatalf("matching forgetEndpointIf should clear awg lastGood, got %q", got)
	}
	if got := b.preferEndpoint("wg"); got != "162.159.193.1:2408" {
		t.Fatalf("wg lastGood should remain intact, got %q", got)
	}

	b.forgetVerifiedEndpoint("awg", "8.35.211.104:2408")

	awgPool := b.loadVerified("awg", 8)
	if !slices.Equal(awgPool, []string{"162.159.193.10:2408"}) {
		t.Fatalf("expected only healthy awg endpoint preserved, got %v", awgPool)
	}
	wgPool := b.loadVerified("wg", 8)
	if !slices.Equal(wgPool, []string{"8.35.211.104:2408"}) {
		t.Fatalf("wg endpoint pool must remain untouched, got %v", wgPool)
	}

	// Reload from disk to confirm eviction persisted to endpoint-pool.json and last-endpoint.json.
	bReloaded := newWarpBackend(dir)
	if got := bReloaded.preferEndpoint("awg"); got != "" {
		t.Fatalf("reloaded awg lastGood should be empty, got %q", got)
	}
	if got := bReloaded.loadVerified("awg", 8); !slices.Equal(got, []string{"162.159.193.10:2408"}) {
		t.Fatalf("reloaded awg verified pool=%v, want [162.159.193.10:2408]", got)
	}
	if got := bReloaded.loadVerified("wg", 8); !slices.Equal(got, []string{"8.35.211.104:2408"}) {
		t.Fatalf("reloaded wg verified pool=%v, want [8.35.211.104:2408]", got)
	}
}
