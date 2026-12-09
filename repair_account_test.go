package main

import (
	"os"
	"strings"
	"testing"
)

// funcBody returns the source of a top-level function, from its signature to the
// next top-level declaration.
func funcBody(src, signature string) string {
	i := strings.Index(src, signature)
	if i < 0 {
		return ""
	}
	rest := src[i+len(signature):]
	if j := strings.Index(rest, "\nfunc "); j >= 0 {
		return rest[:j]
	}
	return rest
}

// A repair is often the first thing a process does: the health guard is spawned
// detached, and auto-repair after a restart runs before any connect. Neither has
// a device identity in memory, so the repair has to load one.
//
// repairOpenVPNOnce was missing this while repairOnce had it, and the result was
// every OpenVPN recovery failing with "尚未注册 WARP 账号" on a session that had
// been connected a minute earlier — the guard then declared "no usable VPN Gate
// node" and tore down a tunnel it could have rebuilt.
func TestRepairPathsLoadTheAccount(t *testing.T) {
	data, err := os.ReadFile("health.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	for _, fn := range []string{"func repairOnce(", "func repairOpenVPNOnce("} {
		body := funcBody(src, fn)
		if body == "" {
			t.Fatalf("%s not found in health.go", fn)
		}
		if !strings.Contains(body, "ensureAccount(") {
			t.Errorf("%s never loads the WARP account; a detached guard would fail every repair", fn)
		}
	}
}
