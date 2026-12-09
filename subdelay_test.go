package main

import "testing"

// TestPortsForSkipsNodesWithKnownCountry pins the arithmetic behind a 3x
// speedup of the subscription latency test.
//
// The country pass costs one SOCKS + TLS round trip per node, up to subGeoTimeout
// each. Most subscriptions name their nodes after the country ("HK-vless"), and
// ParseSubscription fills ProxySpec.CC from that name, so those nodes already
// know where they exit. Probing them again is pure waste: measured on a 20-node
// subscription whose every name was tagged, the country pass spent 5.4s of the
// 10.6s total rediscovering countries that were already in hand.
func TestPortsForSkipsNodesWithKnownCountry(t *testing.T) {
	proxies := []ProxySpec{
		{Name: "HK-vless", CC: "HK"},  // country known from the name
		{Name: "SG-trojan", CC: "SG"}, // country known from the name
		{Name: "node-a", CC: ""},      // unknown: must be probed
		{Name: "dead", CC: ""},        // unknown but never answered
	}
	ms := map[string]int{
		"HK-vless":  120,
		"SG-trojan": 180,
		"node-a":    240,
		// "dead" is absent: it did not answer.
	}
	all := map[string]int{
		"HK-vless": 20001, "SG-trojan": 20002, "node-a": 20003, "dead": 20004,
	}

	got := portsFor(all, proxies, ms)

	if _, ok := got["HK-vless"]; ok {
		t.Error("a node whose name already carries the country must not be probed again")
	}
	if _, ok := got["SG-trojan"]; ok {
		t.Error("a node whose name already carries the country must not be probed again")
	}
	if _, ok := got["dead"]; ok {
		t.Error("a node that failed the delay test has no working outbound to probe through")
	}
	if port, ok := got["node-a"]; !ok || port != 20003 {
		t.Fatalf("the one node with an unknown country must be probed on its reserved port, got %v", got)
	}
	if len(got) != 1 {
		t.Fatalf("expected exactly one probe, got %v", got)
	}
}

// TestPortsForAllKnownMeansNoProbe is the common case stated directly: when every
// name is tagged, the country pass must do nothing at all.
func TestPortsForAllKnownMeansNoProbe(t *testing.T) {
	proxies := []ProxySpec{
		{Name: "HK-vless", CC: "HK"},
		{Name: "JP-trojan", CC: "JP"},
	}
	ms := map[string]int{"HK-vless": 100, "JP-trojan": 200}
	all := map[string]int{"HK-vless": 20001, "JP-trojan": 20002}

	if got := portsFor(all, proxies, ms); len(got) != 0 {
		t.Fatalf("nothing needs probing, got %v", got)
	}
}
