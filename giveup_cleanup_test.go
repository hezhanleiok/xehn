//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/xhwarp/warp-client/internal/core"
)

// TestGiveUpClearsLeftoverStateNotJustTheProxy pins the two holes found while
// auditing "after the client quit the whole machine has no internet".
//
// giveUp is the end-of-the-road teardown: every cached endpoint failed to
// repair, so the session is ended. It used to restore the WinINET snapshot only,
// and only when the session was not TUN. Two leftovers survived it:
//
//   - the resolver guard, which is a TUN-only mutation — adapters stayed pointed
//     at a tunnel that had just been killed, so the machine resolved nothing;
//   - a host proxy naming our port, which TUN sessions never set but an earlier
//     system-proxy session can leave behind.
//
// Both are the same failure the user feels: the app is gone and nothing loads.
// The isolation here is WARP_CLIENT_HOME, so the real state file is untouched.
func TestGiveUpClearsLeftoverStateNotJustTheProxy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WARP_CLIENT_HOME", home)

	const port = 17996
	before, err := core.SetSystemProxy(port)
	if err != nil {
		t.Skipf("cannot write the system proxy on this machine: %v", err)
	}
	defer func() { _ = core.UnsetSystemProxy(before) }()
	if !core.SystemProxyEnabledAt(port) {
		t.Skip("proxy write did not take effect (blocked by security software)")
	}

	// A TUN session: this is the case the old giveUp skipped entirely, because
	// `!prev.TUN` gated the only proxy branch it had.
	st := clientState{
		Connected: true,
		TUN:       true,
		MixedPort: port,
		CorePID:   0, // no core to kill; the rest of giveUp still has to run
	}
	raw, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(home, "state.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	giveUp(func(string) {})

	if core.SystemProxyEnabledAt(port) {
		t.Fatal("giveUp left the host proxy pointing at a dead mixed port")
	}
}

// TestGiveUpRestoresResolverGuard is the DNS half, stated on its own so a
// regression names the right symptom. A guard record on disk means the physical
// adapters were moved; giveUp must put them back even though it never set them
// (the connect did, in a process that may long be gone).
//
// The record is written with no adapters so the assertion is deterministic and
// needs no elevation: RestoreSystemDNS with an empty list does nothing and then
// removes the record. Seeing the file gone therefore proves giveUp called the
// restore — which is exactly the call that was missing.
func TestGiveUpRestoresResolverGuard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WARP_CLIENT_HOME", home)

	guardPath := filepath.Join(home, "dns-guard.json")
	raw, _ := json.MarshalIndent(core.DNSGuardSnapshot{}, "", "  ")
	if err := os.WriteFile(guardPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st := clientState{Connected: true, TUN: true, MixedPort: 17995}
	stRaw, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(home, "state.json"), stRaw, 0o644); err != nil {
		t.Fatal(err)
	}

	giveUp(func(string) {})

	if _, err := os.Stat(guardPath); !os.IsNotExist(err) {
		t.Fatal("giveUp did not run the resolver-guard restore: the record is still there, " +
			"so the adapters stay pointed at a tunnel that is gone")
	}
}
