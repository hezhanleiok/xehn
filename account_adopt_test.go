package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// writeTestAccount lays down a parseable account file; the adopt path refuses
// anything it cannot unmarshal, so a fixture that is just bytes would pass the
// copy and fail the point of the test.
func writeTestAccount(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	a := account{ID: "test-device", PrivateKey: "priv", PeerPublicKey: "peer"}
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// isolateConfigDir points %APPDATA% (os.UserConfigDir on Windows) at a temp dir
// so the backup location is per-test and never touches the real profile.
func isolateConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("APPDATA", dir)
	t.Setenv("WARP_CLIENT_HOME", "")
	return dir
}

func TestAdoptAccountFromBackup(t *testing.T) {
	cfg := isolateConfigDir(t)
	backup := filepath.Join(cfg, appName, defaultAccount)
	writeTestAccount(t, backup)

	live := filepath.Join(t.TempDir(), "XEHN", defaultAccount)
	src := adoptAccount(live)
	if src != backup {
		t.Fatalf("adopted from %q, want the backup %q", src, backup)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live account not restored: %v", err)
	}
}

func TestAdoptAccountKeepsExistingFile(t *testing.T) {
	cfg := isolateConfigDir(t)
	writeTestAccount(t, filepath.Join(cfg, appName, defaultAccount))

	live := filepath.Join(t.TempDir(), "XEHN", defaultAccount)
	writeTestAccount(t, live)
	before, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}

	if src := adoptAccount(live); src != "" {
		t.Fatalf("adopted %q over an existing account", src)
	}
	after, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("existing account was overwritten")
	}
}

func TestAdoptAccountFromSiblingInstall(t *testing.T) {
	cfg := isolateConfigDir(t)
	if _, err := os.Stat(filepath.Join(cfg, appName, defaultAccount)); err == nil {
		t.Fatal("backup unexpectedly present")
	}

	downloads := t.TempDir()
	old := filepath.Join(downloads, "XEHN.1.1.38", "XEHN", defaultAccount)
	writeTestAccount(t, old)

	live := filepath.Join(downloads, "XEHN.1.1.39", "XEHN", defaultAccount)
	src := adoptAccount(live)
	if src != old {
		t.Fatalf("adopted from %q, want the sibling %q", src, old)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("live account not restored: %v", err)
	}
}

// A truncated account file is worse than none: copying it would turn "not
// registered" into "incomplete account" and point the user at the wrong fix.
func TestAdoptAccountSkipsCorruptBackup(t *testing.T) {
	cfg := isolateConfigDir(t)
	bad := filepath.Join(cfg, appName, defaultAccount)
	if err := os.MkdirAll(filepath.Dir(bad), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte(`{"id":"x"`), 0o600); err != nil {
		t.Fatal(err)
	}

	live := filepath.Join(t.TempDir(), "XEHN", defaultAccount)
	if src := adoptAccount(live); src != "" {
		t.Fatalf("adopted a corrupt account from %q", src)
	}
	if _, err := os.Stat(live); err == nil {
		t.Fatal("a corrupt account was written to the live path")
	}
}

// In a non-portable install the backup path and the live path are the same
// file. Adopting must not try to copy it onto itself.
func TestAdoptAccountNoSelfCopy(t *testing.T) {
	cfg := isolateConfigDir(t)
	t.Setenv("WARP_CLIENT_HOME", filepath.Join(cfg, appName))
	live := filepath.Join(cfg, appName, defaultAccount)
	writeTestAccount(t, live)

	if src := adoptAccount(live); src != "" {
		t.Fatalf("copied the account onto itself from %q", src)
	}
	if got, want := accountBackupPath(), live; !samePath(got, want) {
		t.Fatalf("backup path %q, want it to equal the live path %q", got, want)
	}
}
