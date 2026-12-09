package main

import (
	"context"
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

// TestParseVPNGatePoolRejectsIncompleteRows: the file is served from a CDN, so
// a truncated or malformed copy must degrade to "this route failed", never to a
// pool of rows that cannot be dialled.
func TestParseVPNGatePoolRejectsIncompleteRows(t *testing.T) {
	raw := []byte(`{"at":"2026-12-10T00:00:00Z","nodes":[
		{"ip":"10.0.3.1","port":443,"proto":"tcp","profile":"p","country_short":"JP"},
		{"ip":"","port":443,"profile":"p"},
		{"ip":"10.0.3.2","port":0,"profile":"p"},
		{"ip":"10.0.3.3","port":443,"profile":"   "}
	]}`)
	nodes, at, err := parseVPNGatePool(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(nodes) != 1 || nodes[0].IP != "10.0.3.1" {
		t.Fatalf("kept %d rows, want only the complete one: %+v", len(nodes), nodes)
	}
	if at.IsZero() {
		t.Fatal("snapshot time was dropped")
	}

	if _, _, err := parseVPNGatePool([]byte(`{"nodes":[]}`)); err == nil {
		t.Fatal("an empty pool must be an error, not an empty list")
	}
	if _, _, err := parseVPNGatePool([]byte(`not json`)); err == nil {
		t.Fatal("malformed JSON must be an error")
	}
}

// TestVPNGateCloudPoolIsServable is the end-to-end check that the published
// pool is actually reachable from this network and parses with the real
// consumer. It is skipped under -short because it needs the network, the same
// way the geo-data primary-source test is.
//
// This is the test that proves the point of the whole cloud route: jsDelivr
// serves the pool branch with no github.com in the path, so a mainland
// connection can read it without any tunnel.
func TestVPNGateCloudPoolIsServable(t *testing.T) {
	if testing.Short() {
		t.Skip("network test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	started := time.Now()
	nodes, err := fetchVPNGateCloudPool(ctx)
	if err != nil {
		t.Fatalf("cloud pool unreachable: %v", err)
	}
	took := time.Since(started)

	countries := map[string]bool{}
	for _, n := range nodes {
		if n.IP == "" || n.Port <= 0 || n.Profile == "" {
			t.Fatalf("published row is unusable: %+v", n)
		}
		countries[n.CountryShort] = true
	}
	// A pool below this is evidence the aggregator or the API broke, not that
	// VPN Gate shrank.
	if len(nodes) < 20 {
		t.Fatalf("pool has only %d relays", len(nodes))
	}
	t.Logf("cloud pool: %d relays, %d countries, %v", len(nodes), len(countries), took.Round(time.Millisecond))
}

// TestUnionVPNGateNodesKeepsDisjointVantagePoints reproduces the measurement
// that justified the second-pass fetch: on 2026-12-10 a mainland fetch returned
// 99 relays and a US runner fetch returned 96, with only 10 in common. VPN Gate
// hands out a different subset per source address, so the union of two vantage
// points is nearly double either one — and no single fetch can ever see it.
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

// TestParseVPNGatePoolAcceptsThePublishedShape guards the schema contract with
// tools/vpnpool: the aggregator writes these exact field names, and a rename on
// either side must fail here rather than silently producing an empty pool.
func TestParseVPNGatePoolAcceptsThePublishedShape(t *testing.T) {
	raw := []byte(`{"at":"2026-12-10T04:40:00Z","nodes":[{
		"host_name":"vpn123.opengw.net","ip":"203.0.113.9","port":995,"proto":"tcp",
		"country_long":"Japan","country_short":"JP","score":100,"speed":1000000,
		"ping_ms":30,"sessions":5,"operator":"op","class":"residential",
		"profile":"client\ndev tun\nproto tcp\nremote 203.0.113.9 995\n","seen_at":"2026-12-10T04:40:00Z"
	}]}`)
	nodes, _, err := parseVPNGatePool(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("nodes = %d, want 1", len(nodes))
	}
	n := nodes[0]
	if n.HostName != "vpn123.opengw.net" || n.Port != 995 || n.CountryShort != "JP" ||
		n.Score != 100 || n.PingMS != 30 || n.Class != "residential" {
		t.Fatalf("field mapping drifted from the published schema: %+v", n)
	}
	if n.Profile == "" {
		t.Fatal("profile was lost")
	}
}
