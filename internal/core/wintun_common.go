package core

import (
	"encoding/xml"
	"strings"
)

// This file holds the wintun cleanup rules that do not depend on Windows API
// calls: parsing, ownership, and which devices are safe to delete. Keeping them
// platform-independent is what lets the tests exercise the rules with plain
// data, instead of needing a machine with eighteen leftover adapters.

// pnpDevice is one <Device> element from `pnputil /enum-devices /format xml`.
//
// XML is used instead of the default text output because the text labels are
// localized ("实例 ID:" vs "Instance ID:") while the attribute names are not,
// and because Status is what tells a live adapter from an orphan.
type pnpDevice struct {
	InstanceID  string `xml:"InstanceId,attr"`
	Status      string `xml:"Status"`
	Description string `xml:"DeviceDescription"`
}

type pnpEnumeration struct {
	Devices []pnpDevice `xml:"Device"`
}

// The two instance-ID shapes that belong to the wintun family.
//
//	ROOT\WINTUN\0017              an installed adapter
//	SWD\Wintun\{2E0B3207-...}     a device node, present even with no connection
//
// Verified on a live probe: creating an adapter named XEHNPROBE produced
// exactly one SWD\Wintun\{GUID} node whose Control\Network Connection\Name was
// "XEHNPROBE", and whose pnputil DeviceDescription was "sing-tun Tunnel".
const (
	rootWintunPrefix = `ROOT\WINTUN\`
	swdWintunPrefix  = `SWD\WINTUN\`
)

// WintunAdapter is one wintun device as the cleanup needs to see it.
type WintunAdapter struct {
	InstanceID string
	// Name is the connection name shown in Network Connections, e.g. "XEHN"
	// or "本地连接 5". Empty when the registry entry is gone.
	Name string
	// Started is true when the device is bound and up. Windows reports a
	// live adapter as "Started" and an orphan as "Disconnected".
	Started bool
	// Description is the device description pnputil reports. For every
	// wintun adapter this is the tunnel type, "sing-tun Tunnel" — never the
	// adapter name, which is why Name is resolved separately.
	Description string
}

// oursName reports whether a connection name belongs to this client.
//
// Two generations are ours:
//
//	XEHN          the stable name current builds use
//	XEHN-xxxxxx   the random per-session name older builds minted
//
// The second pattern is why the sweep still has to match it: without that, the
// pile a user already has would never be cleaned, and the fix would look like it
// did nothing.
func oursName(name string) bool {
	n := strings.ToUpper(strings.TrimSpace(name))
	return n == "XEHN" || strings.HasPrefix(n, "XEHN-")
}

// Ours reports whether this adapter is one a session of ours left behind.
//
// Decided by the connection name only. "Is wintun" is not the question:
// Tailscale, WireGuard for Windows and any mihomo instance create wintun
// adapters, and deleting one of those breaks a tunnel that is not our business.
func (a WintunAdapter) Ours() bool {
	return oursName(a.Name)
}

// deletable is the whole ownership rule as one predicate, so the sweep and its
// tests cannot drift apart.
//
// A started device is skipped even when it is ours: something holds it open, and
// if that something is our own tunnel the caller should never have got here.
func deletable(a WintunAdapter) bool {
	return !a.Started && a.Ours()
}

// isWintunInstanceID matches on the ID prefix, never on the localized label.
func isWintunInstanceID(id string) bool {
	upper := strings.ToUpper(strings.TrimSpace(id))
	return strings.HasPrefix(upper, rootWintunPrefix) || strings.HasPrefix(upper, swdWintunPrefix)
}

// sanitizePnputilXML trims everything before the XML declaration.
//
// pnputil can print a banner line to stdout before the document, and a leading
// byte would make xml.Unmarshal fail — which the caller would then report as
// "no devices found", i.e. the cleanup would silently do nothing.
func sanitizePnputilXML(b []byte) []byte {
	s := string(b)
	if i := strings.Index(s, "<?xml"); i > 0 {
		s = s[i:]
	}
	return []byte(strings.TrimSpace(s))
}

// parseWintunDevices extracts the wintun entries from pnputil's XML, asking
// lookup for each one's connection name.
//
// Anything but an explicit "Disconnected" is treated as started, because
// refusing to delete is the safe default: removing a device that a live tunnel
// holds open tears that tunnel's interface out from under it.
//
// lookup may be nil (no names resolvable), in which case every adapter is
// nameless and therefore not ours — the sweep then does nothing rather than
// guessing.
func parseWintunDevices(raw []byte, lookup func(instanceID string) string) []WintunAdapter {
	raw = sanitizePnputilXML(raw)
	if len(raw) == 0 {
		return nil
	}
	var doc pnpEnumeration
	if err := xml.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	var out []WintunAdapter
	seen := map[string]bool{}
	for _, d := range doc.Devices {
		if !isWintunInstanceID(d.InstanceID) {
			continue
		}
		key := strings.ToUpper(strings.TrimSpace(d.InstanceID))
		if seen[key] {
			continue
		}
		seen[key] = true
		id := strings.TrimSpace(d.InstanceID)
		name := ""
		if lookup != nil {
			name = lookup(id)
		}
		out = append(out, WintunAdapter{
			InstanceID:  id,
			Name:        name,
			Started:     !strings.EqualFold(strings.TrimSpace(d.Status), "Disconnected"),
			Description: strings.TrimSpace(d.Description),
		})
	}
	return out
}

// cleanStaleWintun applies the rule to whatever list returns, removing through
// remove. Split from the Windows entry point so the rule can be tested against
// fabricated devices without deleting anything real.
func cleanStaleWintun(list func() ([]WintunAdapter, error), remove func(string) error) (removed int, firstErr error) {
	adapters, err := list()
	if err != nil {
		return 0, err
	}
	for _, a := range adapters {
		if !deletable(a) {
			continue
		}
		if err := remove(a.InstanceID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed++
	}
	return removed, firstErr
}
