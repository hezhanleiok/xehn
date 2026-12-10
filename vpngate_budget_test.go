package main

import (
	"testing"
	"time"
)

// The subscription fetch has to move a fixed payload over a slow relay, so its
// budget is arithmetic, not taste. Measured 1.1.61 against the live API:
//
//	payload          1,280,260 bytes  (server ignores Accept-Encoding — there is
//	                                  no gzip variant to ask for)
//	throughput       50 KB/s worst case through a residential relay
//	name resolution  2.5s (two DoH servers, each dialled through the node)
//
// At 6s every front timed out and the pool silently stopped refreshing in
// subscription mode: three fronts, 18.6s, zero relays. This test pins the
// budget to the measurement so a future "tighten the timeout" cleanup cannot
// quietly bring that back.
func TestProxyFetchBudgetCoversThePayload(t *testing.T) {
	// 1,280,260 bytes at the slowest measured 50 KB/s is ~25s of transfer.
	// Name resolution rides on top of that, which is why the race — not a
	// longer single-front window — is what keeps the user's wait short.
	const measuredWorst = 25 * time.Second
	if vpnGateProxyFetchTimeout < measuredWorst {
		t.Fatalf("vpnGateProxyFetchTimeout is %v but the measured 1.28 MB payload needs %v at 50 KB/s; a shorter window times out on every front and the pool never refreshes in subscription mode",
			vpnGateProxyFetchTimeout, measuredWorst)
	}
	// The direct fetch must stay short: on a blocked network it can only fail,
	// and every extra second is pure wait before the route that works.
	if vpnGateFetchTimeout > 8*time.Second {
		t.Fatalf("vpnGateFetchTimeout grew to %v; the direct attempt must fail fast", vpnGateFetchTimeout)
	}
	// Enrichment is a tie-break nicety and must not eat the transfer budget.
	if vpnGateEnrichTimeout >= vpnGateProxyFetchTimeout/2 {
		t.Fatalf("vpnGateEnrichTimeout is %v against a %v fetch budget; class lookups must stay a small slice",
			vpnGateEnrichTimeout, vpnGateProxyFetchTimeout)
	}
}

// Racing is what keeps the user from waiting through the slowest front: the
// active node is often the slow one (the 1.1.61 report came from a 69 KB/s
// relay), so a single-front fetch inherits its timeout in full.
func TestSubscriptionFetchRacesMoreThanOneFront(t *testing.T) {
	if vpnGateSubFronts < 2 {
		t.Fatalf("vpnGateSubFronts is %d; one slow front would then cost the whole refresh", vpnGateSubFronts)
	}
}
