package main

import (
	"strings"
	"testing"
)

// guardHostDNS used to run unconditionally. Changing an adapter's resolvers
// needs elevation, and so does restoring them, so an unelevated run could only
// half-commit: it pointed the host at the guard addresses, then failed to put
// them back on exit —
//
//	dns guard: cannot restore the host resolvers: WLAN: exit status 1: 请求的操作需要提升
//
// — leaving the machine on public resolvers until someone happened to start the
// client elevated. Observed for real on 2026-12-08 after a headless
// `xehn connect` run. The guard must decline before it touches anything.
func TestDNSGuardRequiresElevation(t *testing.T) {
	src := readSourceFile(t, "dns_guard_windows.go")
	body := funcBody(src, "func guardHostDNS(")
	if body == "" {
		t.Fatal("guardHostDNS not found")
	}
	i := strings.Index(body, "core.IsElevated()")
	if i < 0 {
		t.Fatal("guardHostDNS must check core.IsElevated() before rewriting the host resolvers")
	}
	// The check has to come before the first side effect, not after it.
	guard := strings.Index(body, "core.GuardSystemDNS(")
	if guard < 0 {
		t.Fatal("guardHostDNS no longer calls GuardSystemDNS")
	}
	if i > guard {
		t.Fatal("the elevation check runs after GuardSystemDNS: the adapter is already rewritten by then")
	}
}

// A skipped guard must say so: "DNS still leaks" reports are otherwise
// unanswerable from the log.
func TestDNSGuardSkipIsLogged(t *testing.T) {
	src := readSourceFile(t, "dns_guard_windows.go")
	body := funcBody(src, "func guardHostDNS(")
	i := strings.Index(body, "core.IsElevated()")
	if i < 0 {
		t.Skip("no elevation branch")
	}
	tail := body[i:]
	if !strings.Contains(tail, "log.Printf(") {
		t.Fatal("the elevation skip must log why the guard did not run")
	}
	if !strings.Contains(tail, "administrator") {
		t.Fatal("the skip message must name the missing right (administrator)")
	}
}
