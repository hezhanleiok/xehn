//go:build windows

package main

import (
	"testing"

	"github.com/xhwarp/warp-client/internal/core"
)

// preserveProxyOnCleanup is the contract every test in this file must honour:
// the machine proxy belongs to whoever was using it before the test ran, and a
// defer that writes a zero snapshot silently disables it. That is not a test
// side effect, it is the exact bug these tests exist to prevent — and it was
// committed here once, turning a developer's v2rayN off.
//
// Capture with core.ReadProxySnapshot() *before* the test writes anything, and
// hand the captured value back through this helper.
func preserveProxyOnCleanup(t *testing.T) func() {
	t.Helper()
	before := core.ReadProxySnapshot()
	return func() {
		if before == nil {
			return
		}
		_ = core.UnsetSystemProxy(before)
	}
}

// TestSnapshotPreservesForeignProxyEnabled is the "another client was already
// running" contract, and it is the exact state a user hits when xehn is tried
// next to v2rayN / Clash Verge.
//
// The sequence that matters:
//
//  1. another client owns the host proxy: Enable=1, Server=127.0.0.1:<their port>
//  2. xehn connects and takes the proxy over
//  3. xehn disconnects and must put THEIR proxy back, still enabled
//
// If the snapshot records Enable=0, step 3 silently turns their proxy off. The
// browser then goes direct while their client still shows "running" — the
// "closed the app and now nothing loads" report, except the app that closed was
// not ours.
func TestSnapshotPreservesForeignProxyEnabled(t *testing.T) {
	const foreignPort = 18081
	const ourPort = 18082

	restore := preserveProxyOnCleanup(t)
	defer restore()

	baseline := &core.ProxySnapshot{
		Server:   "127.0.0.1:18081",
		Override: "<local>",
		Enable:   1,
	}
	if err := core.UnsetSystemProxy(baseline); err != nil {
		t.Skipf("cannot write the system proxy on this machine: %v", err)
	}

	if !core.SystemProxyEnabledAt(foreignPort) {
		t.Skip("the foreign proxy write did not take effect (blocked by security software)")
	}

	snap, err := core.SetSystemProxy(ourPort)
	if err != nil {
		t.Skipf("cannot take the proxy over on this machine: %v", err)
	}
	if snap == nil {
		t.Fatal("SetSystemProxy returned no snapshot, so the foreign proxy cannot be restored")
	}
	if snap.Server != "127.0.0.1:18081" {
		t.Fatalf("snapshot recorded server %q, want the foreign 127.0.0.1:18081", snap.Server)
	}
	if snap.Enable != 1 {
		t.Fatalf("snapshot recorded enable=%d, but the foreign proxy was enabled; "+
			"restoring this turns their proxy off on disconnect", snap.Enable)
	}

	if err := core.UnsetSystemProxy(snap); err != nil {
		t.Fatalf("restore the foreign proxy: %v", err)
	}
	if !core.SystemProxyEnabledAt(foreignPort) {
		t.Fatal("after disconnect the foreign proxy is not enabled any more: " +
			"the user's other client was switched off by our restore")
	}
}
