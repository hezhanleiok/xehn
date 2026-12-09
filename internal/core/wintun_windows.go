//go:build windows

package core

import (
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// This file is the Windows half of the wintun cleanup: enumerate devices,
// resolve their connection names from the registry, and delete the orphans. The
// rules themselves (ownership, status) live in wintun_common.go so they can be
// tested without a machine full of leftover adapters.
//
// The defect that prompted all of this: the "Network Connections" folder filled
// up with eighteen 本地连接 N entries, all described as "Wintun Userspace
// Tunnel". The mechanism is that a crashed session leaves its adapter installed,
// the next session asks for a different name, and nothing ever opens or deletes
// the abandoned one again.

// networkClassKey is the Control\Network class key for network adapters.
//
// The adapter NAME lives under its device GUID here, not in the device instance:
// pnputil reports every wintun as "sing-tun Tunnel" (the tunnelType argument),
// so the instance data alone cannot tell whose adapter it is. Verified on a live
// probe that created an adapter named XEHNPROBE and read back:
//
//	pnputil    → SWD\Wintun\{BEBC8731-...}  Desc="sing-tun Tunnel"
//	registry   → ...\Network\{class}\{BEBC8731-...}\Connection\Name="XEHNPROBE"
//
// Without this lookup the ownership test can only see "sing-tun Tunnel" and
// would have to guess — and guessing is how a cleanup becomes collateral damage
// on someone else's tunnel.
const networkClassKey = `SYSTEM\CurrentControlSet\Control\Network\{4d36e972-e325-11ce-bfc1-08002be10318}`

// WintunAdapters returns every wintun adapter pnputil can see, with the
// connection name and status that decide whether it is safe to remove.
func WintunAdapters() ([]WintunAdapter, error) {
	raw, err := runPnputil("/enum-devices", "/class", "Net", "/format", "xml")
	if err != nil {
		return nil, err
	}
	return parseWintunDevices(raw, adapterConnectionName), nil
}

// WintunTunnelDevices returns the instance IDs of every wintun adapter, live or
// orphaned. Kept separate because the diagnosis path only wants to count.
func WintunTunnelDevices() ([]string, error) {
	adapters, err := WintunAdapters()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(adapters))
	for _, a := range adapters {
		ids = append(ids, a.InstanceID)
	}
	return ids, nil
}

// adapterConnectionName resolves a wintun instance ID to its connection name.
//
// The mapping is instance ID → device GUID → Connection\Name. For
// SWD\Wintun\{GUID} the GUID is already in the ID; for ROOT\WINTUN\NNNN it has
// to be searched for by PnpInstanceID, because that ID carries no GUID.
//
// Returns "" when the entry is missing, which makes the adapter nameless and
// therefore not ours: a device whose name cannot be established must not be
// deleted.
func adapterConnectionName(instanceID string) string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, networkClassKey,
		registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer key.Close()

	// Fast path: the GUID is embedded in the instance ID.
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(instanceID)), swdWintunPrefix) {
		if i := strings.LastIndex(instanceID, `\`); i >= 0 && i+1 < len(instanceID) {
			if name, _ := readConnection(key, instanceID[i+1:]); name != "" {
				return name
			}
		}
	}

	// Slow path: scan the class key for a Connection whose PnpInstanceID
	// points back at this device.
	subkeys, err := key.ReadSubKeyNames(-1)
	if err != nil {
		return ""
	}
	want := strings.ToUpper(strings.TrimSpace(instanceID))
	for _, sub := range subkeys {
		if !strings.HasPrefix(sub, "{") {
			continue
		}
		name, pnp := readConnection(key, sub)
		if name == "" {
			continue
		}
		if strings.ToUpper(strings.TrimSpace(pnp)) == want {
			return name
		}
	}
	return ""
}

// readConnection returns the connection Name and PnpInstanceID for one device
// GUID under the network class key.
func readConnection(classKey registry.Key, guid string) (name, pnpInstanceID string) {
	conn, err := registry.OpenKey(classKey, guid+`\Connection`, registry.QUERY_VALUE)
	if err != nil {
		return "", ""
	}
	defer conn.Close()
	name, _, _ = conn.GetStringValue("Name")
	pnpInstanceID, _, _ = conn.GetStringValue("PnpInstanceID")
	return name, pnpInstanceID
}

// runPnputil runs pnputil and returns stdout.
//
// The console window is hidden on purpose. This runs on every connect and every
// disconnect (creating and reaping the wintun device), and an unhidden console
// child flashes a black window over the screen each time — which is exactly the
// "屏幕闪烁 on 启动/断开" report in TUN mode. pnputil writes nothing the user
// needs to see; its output is captured, and failures surface as an error.
func runPnputil(args ...string) ([]byte, error) {
	cmd := exec.Command("pnputil", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
	return cmd.Output()
}

// RemoveWintunDevice deletes one wintun device node.
//
// pnputil needs an elevated console: an unprivileged call fails with "拒绝访问"
// and a non-zero exit. The caller counts what it actually removed instead of
// pretending, because a partial sweep reported as success is how the pile grew
// unnoticed in the first place.
func RemoveWintunDevice(instanceID string) error {
	if strings.TrimSpace(instanceID) == "" {
		return nil
	}
	// runPnputil, NOT exec.Command: this is the delete half of the sweep and it
	// runs on every connect (stale orphan) and every disconnect (our own
	// adapter), so an unhidden child here is the black console window that
	// flashes over the screen on each click. The enumeration half already used
	// runPnputil; this one was left on the bare exec and was the whole report.
	_, err := runPnputil("/remove-device", instanceID)
	return err
}

// CleanStaleWintun removes orphaned adapters of ours and reports how many went,
// plus the first failure.
//
// Ownership rules, in order (deletable):
//
//   - Started devices are skipped, always. Something holds them open; if it is
//     our own tunnel the caller should not have got here, and if it is another
//     client's tunnel, removing it would break that client.
//   - Disconnected devices named XEHN or XEHN-* are ours by construction, so
//     they are crash orphans and are removed.
//   - Any other disconnected wintun (Tailscale, WireGuard for Windows, a mihomo
//     left behind by someone else) is left alone on purpose. That is stated
//     here so the next reader does not "fix" it into deleting everything.
func CleanStaleWintun() (int, error) {
	return cleanStaleWintun(WintunAdapters, RemoveWintunDevice)
}

// TunDeviceBlocked reports whether an adapter with this connection name is
// still installed, which means that name cannot be reused for a new tunnel.
//
// This is the fallback signal for the connect path: when the sweep cannot clear
// the name, minting a fresh one is still better than failing to connect, even
// though a fresh name is exactly the pattern that piled adapters up. The pile is
// cosmetic; a tunnel that will not start is not.
func TunDeviceBlocked(name string) bool {
	adapters, err := WintunAdapters()
	if err != nil {
		// Cannot enumerate means cannot prove it is free. Say "blocked" so the
		// caller takes the fallback that is known to connect.
		return true
	}
	want := strings.ToUpper(strings.TrimSpace(name))
	for _, a := range adapters {
		if strings.ToUpper(strings.TrimSpace(a.Name)) == want {
			return true
		}
	}
	return false
}
