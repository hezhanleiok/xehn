//go:build windows

package main

import (
	"log"

	"github.com/xhwarp/warp-client/internal/core"
)

// This file is both halves of the wintun cleanup: the sweep at startup and the
// removal at teardown.
//
// The mechanism, measured rather than assumed. A probe created a wintun adapter,
// closed its handle cleanly and exited; the device was still installed
// afterwards with Status=Disconnected. So an adapter is left behind by a
// *normal* session too, not only by a crash — and because older builds minted a
// fresh adapter name per connect to dodge the debris, every session permanently
// added one more 本地连接 N to Network Connections. Eighteen crashes, eighteen
// adapters, exactly the screenshot that prompted this.
//
// The fix needs both halves:
//
//  1. connect uses ONE stable name (tunDeviceName in connect.go), so there is a
//     single device to reuse instead of a new one per session;
//  2. teardown removes it, so the name is free for the next session and nothing
//     is left visible in Network Connections.
//
// Without (2) the adapter pile stops growing but the dead device stays forever;
// without (1) every teardown would delete a device and the next session would
// create a different one anyway. Together they keep exactly one device, reusing
// it, and sweeping whatever the old builds left.
//
// Both are best-effort and silent on failure. Teardown and startup are the two
// paths that must never block or panic over a cosmetic cleanup, and a
// non-elevated process legitimately cannot run pnputil — one log line is enough.

// reapOwnTunAdapters removes the wintun adapter left by the session that just
// ended. Idempotent and quiet when there is nothing to do.
//
// Call only once the tunnel is down and the core is stopped. The Started check
// inside CleanStaleWintun is the backstop if that ordering ever regresses: a
// device a live core holds open reports Started and is skipped, so the worst
// case is "not cleaned this time", never "session torn down".
func reapOwnTunAdapters() {
	if !core.IsElevated() {
		return
	}
	removed, err := core.CleanStaleWintun()
	if removed > 0 {
		log.Printf("tun cleanup: removed %d adapter(s) left by this session", removed)
	}
	if err != nil {
		log.Printf("tun cleanup: %v", err)
	}
}

// reapStaleWintun sweeps the adapters earlier sessions left behind, at startup.
//
// Startup is the right place: the single-instance claim already guarantees no
// session of ours is running, so nothing of ours can hold a device open.
//
// This is the half that fixes a machine which already has a pile — an upgrade
// has to clean up the existing mess, not just stop making it.
func reapStaleWintun() {
	if !core.IsElevated() {
		return
	}
	adapters, err := core.WintunAdapters()
	if err != nil || len(adapters) == 0 {
		return
	}
	removed, firstErr := core.CleanStaleWintun()
	if removed > 0 {
		log.Printf("tun cleanup: removed %d stale wintun adapter(s) from earlier sessions", removed)
	}
	if firstErr != nil {
		log.Printf("tun cleanup: %v (some devices may still be in use)", firstErr)
	}
}
