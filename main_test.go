package main

import (
	"os"
	"testing"
)

// TestMain keeps the suite out of the real user profile.
//
// The account is mirrored to %APPDATA%\xehn so an upgrade into a new folder can
// find the device identity again. Without this isolation a test that runs with
// no account on purpose would inherit the developer's own account from that
// mirror, skip the failure it was written to assert, and start a real connect -
// which is exactly what happened before this was added.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "xehn-test-profile-")
	if err != nil {
		panic("cannot create an isolated profile dir: " + err.Error())
	}
	os.Setenv("APPDATA", dir)
	os.Setenv("LOCALAPPDATA", dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
