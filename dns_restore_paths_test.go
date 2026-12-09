//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xhwarp/warp-client/internal/core"
)

// TestRestoreHostDNSFallsBackToElevation pins the gap that made "no internet
// after quitting" survive a restart.
//
// guardHostDNS only runs elevated, but the restore needs the same rights. A
// client started normally therefore could not undo a guard an elevated session
// had installed: restoreHostDNS logged a failure, the record stayed on disk, and
// every adapter kept pointing at a tunnel that no longer existed. Nothing in the
// app retried it — the next non-elevated start hit the same wall.
//
// The fallback is proxyHelperAllowed() && RestoreSystemDNSElevated(), the same
// contract the proxy path already uses. This test pins that the DNS path has one
// at all, so a future edit cannot drop it back to "log and give up".
func TestRestoreHostDNSFallsBackToElevation(t *testing.T) {
	// Read the source rather than exercising UAC: the property under test is
	// structural (the fallback exists and is wired to the elevated entry
	// point), and prompting for elevation inside a test would hang CI.
	src := readSourceFile(t, "dns_guard_windows.go")
	for _, want := range []string{
		"core.RestoreSystemDNSElevated(path)",
		"proxyHelperAllowed()",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("restoreHostDNS lost its elevation fallback: %q not found.\n"+
				"Without it a non-elevated start can never undo an elevated session's DNS guard.", want)
		}
	}
}

// TestProxyHelperHandlesDNSRestore pins the other half: the fallback is only
// real if the elevated helper knows the command and the daemon routes it.
func TestProxyHelperHandlesDNSRestore(t *testing.T) {
	src := readSourceFile(t, filepath.Join("internal", "core", "proxy_windows.go"))
	if !strings.Contains(src, `case "dns-restore":`) {
		t.Fatal(`the elevated helper does not accept "dns-restore"; ` +
			"RestoreSystemDNSElevated would send a command nobody handles")
	}
	if !strings.Contains(src, "RestoreSystemDNS(req.Path)") {
		t.Fatal("the helper daemon does not route dns-restore to RestoreSystemDNS")
	}
	if !strings.Contains(src, "func RestoreSystemDNSElevated(") {
		t.Fatal("RestoreSystemDNSElevated is missing: the fallback call cannot compile without it")
	}
}

// TestGiveUpAndReapBothRestoreDNS is the containment check across the teardown
// paths: every place a session can end has to undo the guard, because the
// adapters are machine-wide and a leftover breaks every program, not just the
// browser.
func TestGiveUpAndReapBothRestoreDNS(t *testing.T) {
	if src := readSourceFile(t, "health.go"); !strings.Contains(src, "restoreHostDNS()") {
		t.Fatal("giveUp no longer restores the resolver guard")
	}
	if src := readSourceFile(t, "connect_sub.go"); !strings.Contains(src, "restoreHostDNS()") {
		t.Fatal("reapStaleSession no longer restores the resolver guard")
	}
	// The GUI close path is the one a user actually hits; its 10s timeout can
	// abandon runDisconnectCmd before the DNS half runs.
	if src := readSourceFile(t, "gui_native_windows.go"); !strings.Contains(src, "restoreHostDNS()") {
		t.Fatal("the GUI exit path no longer restores the resolver guard")
	}
}

// TestDNSGuardRecordSurvivesFailedRestore is the other side of the contract: a
// restore that could not run must LEAVE the record, so a later elevated attempt
// still has the baseline. Deleting it on failure would strand every adapter on
// the guard addresses permanently.
func TestDNSGuardRecordSurvivesFailedRestore(t *testing.T) {
	home := t.TempDir()
	t.Setenv("WARP_CLIENT_HOME", home)
	guardPath := filepath.Join(home, "dns-guard.json")

	snap := core.DNSGuardSnapshot{Adapters: []core.DNSGuardAdapter{
		{Alias: "XEHN-no-such-adapter-xyz", Static: true, Servers: []string{"192.0.2.1"}},
	}}
	raw, _ := json.MarshalIndent(snap, "", "  ")
	if err := os.WriteFile(guardPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// netsh cannot act on a nonexistent adapter, so this must fail.
	err := core.RestoreSystemDNS(guardPath)
	if err == nil {
		t.Skip("netsh accepted a nonexistent adapter on this machine; the assertion needs a failure")
	}
	if _, statErr := os.Stat(guardPath); statErr != nil {
		t.Fatal("a failed restore deleted the record, so no later attempt can put the adapters back")
	}
}
