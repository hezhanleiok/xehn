package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/xhwarp/warp-client/internal/core"
)

// dnsGuardPath is where the pre-connect resolver configuration is parked while a
// TUN session is up.
//
// The file is the repair record, not a cache: if the client is killed mid-session
// the adapters are still pointed at our guard resolvers, and the next start has
// to put them back without asking the user to remember what they were.
func dnsGuardPath() string {
	d, err := appDir()
	if err != nil {
		return ""
	}
	return filepath.Join(d, "dns-guard.json")
}

// guardHostDNS points the physical adapters at a resolver that leaves through the
// tunnel, and restores them on disconnect.
//
// Without this the machine has two resolvers: the tunnel's (answered by mihomo)
// and the router's (answered by the ISP). Windows asks both and takes whichever
// answers first, and a LAN resolver a few milliseconds away always beats a DoH
// round trip through Singapore — which is exactly the "DNS leak" a test reports,
// and why the domestic resolvers in the config did not fix it: they were never
// the ones being asked.
func guardHostDNS(tunName string) {
	path := dnsGuardPath()
	if path == "" {
		return
	}
	// Changing an adapter's resolvers needs elevation, and so does putting them
	// back. A run without it can only ever half-commit: it leaves the host
	// pointing at the guard addresses and then fails to restore them on exit
	// ("cannot restore the host resolvers: WLAN: exit status 1: 请求的操作需要提升"),
	// stranding every future session on public resolvers until someone happens
	// to start the client elevated. Skip the whole thing instead — the leak it
	// guards against is less bad than a machine left in a state this process
	// cannot undo.
	if !core.IsElevated() {
		log.Printf("dns guard: skipped, changing the host resolvers needs administrator rights (restart as administrator to enable it)")
		return
	}
	// A previous session that died without cleanup would otherwise record its
	// own guard addresses as "the user's configuration" and restore those.
	restoreHostDNS()
	if err := core.GuardSystemDNS(tunName, path); err != nil {
		log.Printf("dns guard: cannot point the host resolvers at the tunnel: %v", err)
		return
	}
	// The guard now points every adapter at the TUN's peer address, which is only
	// answerable while the tunnel is actually up. Prove it answers before
	// declaring success: a resolver that is unreachable is worse than a leaky
	// one, because it looks like "the client broke my internet". On failure the
	// snapshot is restored, so the machine keeps working (with the leak the test
	// reports) instead of losing DNS entirely.
	if err := verifyGuardedDNS(); err != nil {
		log.Printf("dns guard: tunnel resolver did not answer (%v); restoring the host resolvers", err)
		restoreHostDNS()
		return
	}
	// Success above only proves the v4 path. An IPv6 resolver that survived (or
	// came back over RDNSS) is invisible to that check and leaks silently, which
	// is how the 1.1.63 report still showed the ISP's resolvers.
	if leak := core.LeakyIPv6Resolvers(tunName); len(leak) > 0 {
		log.Printf("dns guard: these IPv6 resolvers are still outside the tunnel and will answer behind its back: %v", leak)
	}
	log.Printf("dns guard: host resolvers now leave through the tunnel (backup in %s)", filepath.Base(path))
}

// verifyGuardedDNS resolves a mainland name through whatever the host now uses.
// A short timeout on purpose: this runs on the connect path and must not add
// seconds to a session that is otherwise ready.
func verifyGuardedDNS() error {
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	var r net.Resolver
	_, err := r.LookupHost(ctx, "www.baidu.com")
	return err
}

// restoreHostDNS is idempotent: every teardown path calls it, and so does
// startup, because "no internet after quitting" from a stranded resolver is a
// worse failure than the leak it was guarding against.
func restoreHostDNS() {
	path := dnsGuardPath()
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	if err := core.RestoreSystemDNS(path); err != nil {
		// Changing (and un-changing) adapter DNS needs elevation. A session
		// guarded by an elevated run can therefore be left behind by a client
		// started normally — and failing silently here is what keeps the
		// machine pointed at a tunnel that no longer exists. Ask for the one
		// elevation prompt and finish the job through the helper, same as the
		// proxy path does.
		if proxyHelperAllowed() && core.RestoreSystemDNSElevated(path) == nil {
			log.Printf("dns guard: host resolvers restored through the elevated helper")
			return
		}
		log.Printf("dns guard: cannot restore the host resolvers: %v", err)
		return
	}
	log.Printf("dns guard: host resolvers restored")
}

// dnsGuardSummary is what goes into the connect log line, so a later "DNS still
// leaks" report can be checked against what the session actually did.
func dnsGuardSummary() string {
	path := dnsGuardPath()
	if path == "" {
		return "off"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "off"
	}
	var snap core.DNSGuardSnapshot
	if json.Unmarshal(data, &snap) != nil || len(snap.Adapters) == 0 {
		return "off"
	}
	return fmt.Sprintf("on(%d adapters -> %s)", len(snap.Adapters), core.DNSGuardResolvers()[0])
}
