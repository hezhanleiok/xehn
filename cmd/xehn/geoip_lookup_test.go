package main

import (
	"os"
	"testing"
)

func TestLookupCountryMMDBLiveFile(t *testing.T) {
	// Skip cleanly if bundled geoip.metadb is not present in workspace core/.
	const path = `core\geoip.metadb`
	if _, err := os.Stat(path); err != nil {
		t.Skip("core/geoip.metadb not present in test workspace")
	}
	db, err := openMMDB(path)
	if err != nil {
		t.Fatalf("openMMDB(%s): %v", path, err)
	}
	cases := []struct {
		ip   string
		want string
	}{
		{"172.237.81.248", "SG"},
		{"8.39.125.110", "US"},
		{"121.178.234.19", "KR"},
	}
	for _, c := range cases {
		got := db.lookupCountry(c.ip)
		t.Logf("lookup %s -> %q", c.ip, got)
		if got == "" {
			t.Fatalf("lookup(%s) returned empty country", c.ip)
		}
	}
	if got := db.lookupCountry("172.237.81.248"); got != "SG" {
		t.Fatalf("lookup(172.237.81.248) = %q, want SG", got)
	}
	if got := db.lookupCountry("121.178.234.19"); got != "KR" {
		t.Fatalf("lookup(121.178.234.19) = %q, want KR", got)
	}
}
