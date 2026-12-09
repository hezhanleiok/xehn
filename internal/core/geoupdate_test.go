package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestGeoAutoCheckDue pins the interval rule the user asked for: roughly every
// two to three days, and — the part that is easy to get wrong — "never checked"
// must mean "check now" rather than "wait an interval". A fresh install and
// every install upgraded into this feature have no state file at all, and they
// are exactly the ones that need one refreshed set.
func TestGeoAutoCheckDue(t *testing.T) {
	dir := t.TempDir()

	if !GeoAutoCheckDue(dir) {
		t.Fatal("a directory with no state file must be due")
	}

	// A corrupt state file is treated the same as a missing one: it cannot
	// prove a recent check happened, so the safe answer is to check again.
	if err := os.WriteFile(filepath.Join(dir, geoAutoStateName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !GeoAutoCheckDue(dir) {
		t.Fatal("an unreadable state file must be due")
	}

	write := func(at time.Time) {
		raw, _ := json.Marshal(geoRemoteRev{ETag: `"x"`, CheckedAt: at})
		if err := os.WriteFile(filepath.Join(dir, geoAutoStateName), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(time.Now().Add(-time.Hour))
	if GeoAutoCheckDue(dir) {
		t.Fatal("a check one hour ago must not be due again")
	}

	write(time.Now().Add(-GeoAutoCheckInterval + time.Minute))
	if GeoAutoCheckDue(dir) {
		t.Fatal("just inside the interval must not be due")
	}

	write(time.Now().Add(-GeoAutoCheckInterval - time.Minute))
	if !GeoAutoCheckDue(dir) {
		t.Fatal("past the interval must be due")
	}

	// The interval has to be a multi-day window, not a daily one: the point is
	// that the check stays off the user's path.
	if GeoAutoCheckInterval < 48*time.Hour || GeoAutoCheckInterval > 4*24*time.Hour {
		t.Fatalf("GeoAutoCheckInterval = %v, want 2-3 days", GeoAutoCheckInterval)
	}
}

// TestGeoAutoStateRoundTrip checks the state file survives a write/read cycle
// with its validators intact — the compare that avoids a needless 13 MB
// download is only as good as what it reads back.
func TestGeoAutoStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if _, err := loadGeoAutoState(dir); err == nil {
		t.Fatal("missing state file must be an error, not an empty revision")
	}

	want := geoRemoteRev{
		ETag:         `"0x8DF541434BE3A02"`,
		LastModified: "Mon, 07 Dec 2026 03:43:07 GMT",
		CheckedAt:    time.Now().Truncate(time.Second),
		Version:      map[string]int64{"geosite.dat": 4372649, "geoip.metadb": 8426776},
	}
	if err := saveGeoAutoState(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadGeoAutoState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.ETag != want.ETag || got.LastModified != want.LastModified {
		t.Fatalf("validators = %q/%q, want %q/%q", got.ETag, got.LastModified, want.ETag, want.LastModified)
	}
	if !got.CheckedAt.Equal(want.CheckedAt) {
		t.Fatalf("checked_at = %v, want %v", got.CheckedAt, want.CheckedAt)
	}
	if len(got.Version) != 2 || got.Version["geosite.dat"] != 4372649 {
		t.Fatalf("version = %v", got.Version)
	}
}

// TestGeoSetVersionReadsOnlyRealFiles keeps the recorded version honest: a file
// that is not on disk must not appear with a zero size, because a zero-size
// entry would look like a successful install of an empty database.
func TestGeoSetVersionReadsOnlyRealFiles(t *testing.T) {
	dir := t.TempDir()
	if v := geoSetVersion(dir); len(v) != 0 {
		t.Fatalf("empty dir version = %v, want empty", v)
	}
	name := geoAssets[0].Name
	if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := geoSetVersion(dir)
	if v[name] != 1 {
		t.Fatalf("version[%s] = %d, want 1", name, v[name])
	}
	if _, ok := v[geoAssets[1].Name]; ok {
		t.Fatalf("absent file %s must not be recorded", geoAssets[1].Name)
	}
}
