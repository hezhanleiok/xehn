package main

import (
	"fmt"
	"testing"
	"time"
)

// TestUnionVPNGateNodesKeepsBothTransportsOfOneAddress is the rule the pool is
// keyed by: IP + protocol + port. One volunteer commonly serves TCP 443 and
// UDP 1194 at the same time, so de-duplicating on the address alone would throw
// one of the two away — and with it the only transport that gets through some
// networks.
func TestUnionVPNGateNodesKeepsBothTransportsOfOneAddress(t *testing.T) {
	tcp := vpnGateNode{CountryShort: "JP", IP: "10.0.0.1", Port: 443, Proto: "tcp", Profile: "tcp-profile"}
	udp := vpnGateNode{CountryShort: "JP", IP: "10.0.0.1", Port: 1194, Proto: "udp", Profile: "udp-profile"}
	got := unionVPNGateNodes([]vpnGateNode{tcp}, []vpnGateNode{udp})
	if len(got) != 2 {
		t.Fatalf("union = %d, want 2 (same IP, different transport): %+v", len(got), got)
	}
}

// TestUnionVPNGateNodesDedupesTheSameRelay: the same relay reported by two
// sources is one row, and the copy that knows more wins on every field.
func TestUnionVPNGateNodesDedupesTheSameRelay(t *testing.T) {
	a := vpnGateNode{CountryShort: "JP", IP: "10.0.0.2", Port: 443, Proto: "tcp", Score: 10, Profile: "p"}
	b := vpnGateNode{CountryShort: "JP", IP: "10.0.0.2", Port: 443, Proto: "tcp", Score: 90, CountryLong: "Japan", Operator: "op", PingMS: 30}
	got := unionVPNGateNodes([]vpnGateNode{a}, []vpnGateNode{b})
	if len(got) != 1 {
		t.Fatalf("union = %d, want 1: %+v", len(got), got)
	}
	n := got[0]
	if n.Score != 90 {
		t.Fatalf("score = %d, want the better copy's 90", n.Score)
	}
	if n.CountryLong != "Japan" || n.Operator != "op" || n.PingMS != 30 {
		t.Fatalf("missing fields were not filled in: %+v", n)
	}
	if n.Profile != "p" {
		t.Fatalf("profile = %q, must not be overwritten by an empty value", n.Profile)
	}
}

// TestUnionVPNGateNodesKeepsFirstOrder: the caller's preferred source leads the
// list, so its ordering survives the merge.
func TestUnionVPNGateNodesKeepsFirstOrder(t *testing.T) {
	first := []vpnGateNode{
		{IP: "10.0.1.1", Port: 443, Proto: "tcp"},
		{IP: "10.0.1.2", Port: 443, Proto: "tcp"},
	}
	second := []vpnGateNode{
		{IP: "10.0.1.3", Port: 443, Proto: "tcp"},
		{IP: "10.0.1.1", Port: 443, Proto: "tcp"},
	}
	got := unionVPNGateNodes(first, second)
	if len(got) != 3 {
		t.Fatalf("union = %d, want 3", len(got))
	}
	if got[0].IP != "10.0.1.1" || got[1].IP != "10.0.1.2" || got[2].IP != "10.0.1.3" {
		t.Fatalf("order not preserved: %v %v %v", got[0].IP, got[1].IP, got[2].IP)
	}
}

// TestVPNGatePortTier: 443 first, standard-looking alternates next, random high
// ports after them, and UDP last because this core cannot dial it at all.
func TestVPNGatePortTier(t *testing.T) {
	cases := []struct {
		node vpnGateNode
		want int
	}{
		{vpnGateNode{Port: 443, Proto: "tcp"}, 0},
		{vpnGateNode{Port: 995, Proto: "tcp"}, 1},
		{vpnGateNode{Port: 80, Proto: "tcp"}, 1},
		{vpnGateNode{Port: 15823, Proto: "tcp"}, 2},
		{vpnGateNode{Port: 1194, Proto: "udp"}, 3},
		{vpnGateNode{Port: 53, Proto: "udp"}, 3},
		{vpnGateNode{Port: 34191, Proto: "udp"}, 4},
	}
	for _, c := range cases {
		if got := vpnGatePortTier(c.node); got != c.want {
			t.Fatalf("port %d/%s → tier %d, want %d", c.node.Port, c.node.Proto, got, c.want)
		}
	}
}

// TestSortVPNGateNodesByLatencyPrefers443WithinTier: port survivability is a
// tie-break inside one quality tier, so among unmeasured relays the standard
// port leads, but a relay this client has measured fast is never displaced by an
// unmeasured one.
func TestSortVPNGateNodesByLatencyPrefers443WithinTier(t *testing.T) {
	nodes := []vpnGateNode{
		{IP: "10.0.2.1", Port: 15823, Proto: "tcp"},
		{IP: "10.0.2.2", Port: 443, Proto: "tcp"},
	}
	sortVPNGateNodesByLatency(nodes)
	if nodes[0].Port != 443 {
		t.Fatalf("unmeasured 443 must lead unmeasured 15823, got %d", nodes[0].Port)
	}

	nodes = []vpnGateNode{
		{IP: "10.0.2.3", Port: 15823, Proto: "tcp", MeasuredBps: openvpnMinBps * 4},
		{IP: "10.0.2.4", Port: 443, Proto: "tcp"},
	}
	sortVPNGateNodesByLatency(nodes)
	if nodes[0].Port != 15823 {
		t.Fatalf("a measured-fast relay must outrank an unmeasured 443, got %d", nodes[0].Port)
	}
}

// TestCapVPNGatePoolStampsAndCaps: the pool is a snapshot — every row is
// stamped with this fetch's time, ordered, and bounded.
func TestCapVPNGatePoolStampsAndCaps(t *testing.T) {
	before := time.Now().Add(-time.Second)
	nodes := make([]vpnGateNode, 0, vpnGateMaxNodes+40)
	for i := 0; i < vpnGateMaxNodes+40; i++ {
		nodes = append(nodes, vpnGateNode{
			CountryShort: "JP",
			IP:           fmt.Sprintf("10.1.%d.%d", i/250, i%250),
			Port:         443,
			Proto:        "tcp",
			LatencyMS:    int64(i + 1),
		})
	}
	got := capVPNGatePool(nodes)
	if len(got) != vpnGateMaxNodes {
		t.Fatalf("capped = %d, want %d", len(got), vpnGateMaxNodes)
	}
	if got[0].SeenAt == nil || got[0].SeenAt.Before(before) {
		t.Fatalf("rows must be stamped with this snapshot's time, got %+v", got[0].SeenAt)
	}
	// Ordering happens before the cut, so the cap keeps the fastest relays.
	if got[0].LatencyMS != 1 {
		t.Fatalf("cap kept the wrong end: first latency = %d", got[0].LatencyMS)
	}
}

// TestUnionVPNGateNodesKeepsDisjointVantagePoints verifies the merge helper.
func TestUnionVPNGateNodesKeepsDisjointVantagePoints(t *testing.T) {
	var mine, theirs []vpnGateNode
	for i := 0; i < 99; i++ {
		mine = append(mine, vpnGateNode{IP: fmt.Sprintf("10.10.0.%d", i), Port: 443, Proto: "tcp"})
	}
	// 10 shared, then 86 only the other vantage point sees.
	for i := 0; i < 10; i++ {
		theirs = append(theirs, vpnGateNode{IP: fmt.Sprintf("10.10.0.%d", i), Port: 443, Proto: "tcp"})
	}
	for i := 0; i < 86; i++ {
		theirs = append(theirs, vpnGateNode{IP: fmt.Sprintf("10.20.0.%d", i), Port: 443, Proto: "tcp"})
	}

	got := unionVPNGateNodes(mine, theirs)
	if len(got) != 185 {
		t.Fatalf("union = %d, want 185 (99 + 96 - 10 shared)", len(got))
	}
	// Under the cap, so the second pass must not silently drop what it added.
	if capped := capVPNGatePool(got); len(capped) != 185 {
		t.Fatalf("cap dropped relays: %d of 185 kept (cap %d)", len(capped), vpnGateMaxNodes)
	}
}
