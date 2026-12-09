package core

import "testing"

func TestSplitResolvers(t *testing.T) {
	cases := map[string]int{
		"192.168.5.1":             1,
		"192.168.5.1,223.5.5.5":   2,
		"192.168.5.1 223.5.5.5":   2,
		"fe80::5%12":              1,
		"2400:3200::1,fe80::5%12": 2,
		"":                        0,
		"not-an-ip":               0,
		"192.168.5.1,not-an-ip":   1,
	}
	for in, want := range cases {
		if got := len(splitResolvers(in)); got != want {
			t.Errorf("splitResolvers(%q) = %d entries, want %d", in, got, want)
		}
	}
}

func TestReadAdapterDNSv6StateMergesLiveRDNSS(t *testing.T) {
	servers, static := readAdapterDNSv6State("", []string{"fe80::5", "2400:3200::1", "fe80::5"})
	if static {
		t.Fatal("live RDNSS fallback must not be marked static")
	}
	if len(servers) != 2 || servers[0] != "fe80::5" || servers[1] != "2400:3200::1" {
		t.Fatalf("got %v, want deduplicated [fe80::5 2400:3200::1]", servers)
	}
}

// Reads the real machine: enumeration and the registry lookup are read-only, so
// this is safe without elevation and is the only way to prove the GUID mapping
// actually lands on an adapter's resolvers.
func TestListUpAdaptersLive(t *testing.T) {
	adapters, err := listUpAdapters()
	if err != nil {
		t.Fatalf("listUpAdapters: %v", err)
	}
	if len(adapters) == 0 {
		t.Skip("no connected adapters")
	}
	for _, a := range adapters {
		servers, static := readAdapterDNS(a.GUID)
		v6, v6Static := readAdapterDNSv6State(a.GUID, a.V6Servers)
		t.Logf("%-28s guid=%s dns=%v static=%v v6=%v v6static=%v", a.Alias, a.GUID, servers, static, v6, v6Static)
	}
}
