package core

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// tunGatewayIPv4 is the peer address of the TUN adapter's /30 — NOT the
// adapter's own address. mihomo assigns 198.18.0.1/30 to the wintun device and
// the core log states it on every start:
// `[TUN] Tun adapter listening at: XEHN([198.18.0.1/30],[])`.
//
// 198.18.0.2 and not 198.18.0.1: Windows treats a packet addressed to a local
// interface address as loopback and delivers it to itself, so a resolver
// pointed at .1 is answered by the kernel and never reaches the userspace
// stack. .2 is inside the /30 (on-link, so the route can only be the TUN) but
// is not owned by this host, so the packet is handed to the wintun device,
// where mihomo's dns-hijack (any:53) picks it up.
//
// This is the ONLY address that reliably drags the host's DNS into the tunnel.
//
// The previous pair (223.5.5.5 / 119.29.29.29) was chosen because it is
// "public, so it goes out the default route into the tunnel". That reasoning
// holds for TCP and for sockets the proxy stack owns, and it is wrong for the
// Windows DNS client: for a UDP/53 query it binds the socket to the adapter
// that owns the resolver (IP_UNICAST_IF), so the packet's source address is the
// WLAN's, route lookup then picks the physical interface, and the query leaves
// the machine without ever entering the TUN. The ISP's transparent :53 hijack
// answers it — measured on 1.1.55: ipspot.org reported China Telecom
// 123.161.62.177 for a session whose exit was Singapore, while the same session
// also showed Cloudflare/Google resolvers for the queries that DID go through
// (TCP DoH). Mixed results in one report is the signature of this split.
//
// Pointing the adapter into the TUN's own /30 fixes it by construction: there
// is no other route the packet could take, the source address belongs to the
// TUN, and mihomo answers it. It also removes the 2-second retry storm seen in
// the core log — Windows 11 auto-upgrades a *known public* resolver to DoH, and
// 223.5.5.5:443 was REJECTed by dnsGuardDoHBlockRules forever. A benchmark-net
// gateway is never a DoH candidate, so that loop cannot start.
var tunGatewayIPv4 = "198.18.0.2"

// Both ends of the TUN's /30 are listed. Windows 10+ queries a resolver list in
// parallel, so a dead entry costs nothing and the pair covers both possible
// behaviours of the userspace stack: .2 is "on-link but not local" (always
// forwarded into the wintun device), .1 is the interface's own address (some
// builds of the stack answer it, some let the kernel loop it back). Whichever
// one mihomo actually picks up, the query is answered through the tunnel.
var dnsGuardResolvers = []string{tunGatewayIPv4, "198.18.0.1"}

// tunGatewayIPv6 is the peer of the TUN's IPv6 /126, chosen the same way and
// for the same reason as tunGatewayIPv4: the interface owns fdfe:dcba:9876::1,
// so ::2 is on-link but not local — the kernel cannot loop it back, and the
// only route to it is the wintun device.
var tunGatewayIPv6 = "fdfe:dcba:9876::2"

// tunGatewayIPv6Prefix is the TUN's /126 (client.go pins the same prefix as
// tunPrefixIPv6). Kept as a string so LeakyIPv6Resolvers can classify a live
// resolver list without a parse at every call site.
const tunGatewayIPv6Prefix = "fdfe:dcba:9876::/126"

// dnsGuardResolversV6 is the IPv6 twin of dnsGuardResolvers, and it has to be a
// TUN-scoped address for the same reason. It used to be the public pair
// 2400:3200::1 / 2402:4e00:: (AliDNS), which is a leak: those are globally
// routed, so a query to them left the adapter and the ISP answered it.
//
// The dual-stack case used to be handled by *clearing* the adapters' IPv6
// resolvers instead, which is the second half of the same leak:
//
//	netsh interface ipv6 set dnsservers name=WLAN source=static address=none
//
// That command exits 0, prints nothing, and changes nothing. Measured on
// Windows 11 26200 with a router-advertised fe80::5: the resolver list still
// contained fe80::5 immediately afterwards. The guard therefore reported
// success while the machine kept a working resolver that answered from inside
// the LAN — ipspot showed China Telecom 219.150.188.225 / .153 for a WARP
// session whose exit was Cloudflare, and the same /24 for a subscription
// session on a Hong Kong node, in both cases beside the resolvers that had
// correctly gone through the tunnel.
//
// Pointing IPv6 at the TUN's /126 peer fixes it by construction, exactly like
// the v4 pair: fdfe:dcba:9876::2 is on-link to the wintun device and is not
// this host's own address, so the packet can only be handed to the tunnel,
// where dns-hijack (any:53) answers it. Verified end to end: with the adapter
// pointed here and the TUN up, both A and AAAA records resolve.
//
// This depends on the TUN having an IPv6 address at all (tunPrefixIPv6 in
// client.go) — without it the /126 route does not exist and the resolver is
// unreachable. The two constants are pinned together by tun_ipv6_test.go.
var dnsGuardResolversV6 = []string{tunGatewayIPv6}

// DNSGuardResolvers exposes the pair for the connect log line.
func DNSGuardResolvers() []string { return dnsGuardResolvers }

// DNSGuardResolversV6 exposes the IPv6 list so a test in the main package can
// assert it actually lives inside the prefix the TUN is configured with — the
// two are pinned in different files and a mismatch means an unreachable
// resolver, which looks exactly like "the client broke my internet".
func DNSGuardResolversV6() []string { return dnsGuardResolversV6 }

// DNSGuardAdapter is one interface's resolver configuration as it was before the
// session, plus enough to put it back.
type DNSGuardAdapter struct {
	Alias     string   `json:"alias"`
	Static    bool     `json:"static"` // configured by hand rather than by DHCP
	Servers   []string `json:"servers"`
	V6Guarded bool     `json:"v6_guarded,omitempty"`
	V6Static  bool     `json:"v6_static,omitempty"`
	V6Servers []string `json:"v6_servers,omitempty"`
}

// DNSGuardSnapshot is the repair record written before the first adapter is
// touched.
type DNSGuardSnapshot struct {
	Adapters []DNSGuardAdapter `json:"adapters"`
}

// GuardSystemDNS snapshots the physical adapters' resolvers, writes the record,
// then points every one of them at dnsGuardResolvers (and clears or guards
// IPv6 resolvers so RA/RDNSS or native IPv6 DNS cannot bypass the tunnel).
func GuardSystemDNS(tunName, statePath string) error {
	adapters, err := listUpAdapters()
	if err != nil {
		return fmt.Errorf("enumerate adapters: %w", err)
	}
	snap := DNSGuardSnapshot{}
	for _, a := range adapters {
		if a.Alias == tunName || strings.HasPrefix(a.Alias, "XEHN-") {
			continue // our own tunnel is not a resolver to guard
		}
		servers, static := readAdapterDNS(a.GUID)
		v6Servers, v6Static := readAdapterDNSv6State(a.GUID, a.V6Servers)
		if len(servers) == 0 && len(v6Servers) == 0 {
			// No resolver to replace: DHCP/RA handed this adapter none, so there
			// is nothing here that could answer behind the tunnel's back.
			continue
		}
		snap.Adapters = append(snap.Adapters, DNSGuardAdapter{
			Alias:     a.Alias,
			Static:    static,
			Servers:   servers,
			V6Guarded: len(v6Servers) > 0,
			V6Static:  v6Static,
			V6Servers: v6Servers,
		})
	}
	if len(snap.Adapters) == 0 {
		return nil
	}
	// The record goes down first: a crash between here and the last netsh call
	// still leaves the next start able to undo the change.
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(statePath, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", statePath, err)
	}

	var firstErr error
	recordErr := func(alias string, err error) {
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s: %w", alias, err)
		}
	}
	for _, a := range snap.Adapters {
		if len(a.Servers) > 0 {
			recordErr(a.Alias, setAdapterDNS(a.Alias, a.Servers, dnsGuardResolvers))
		}
		if a.V6Guarded {
			// Always replace, never clear. `address=none` is a no-op on this
			// platform (see dnsGuardResolversV6), and an adapter left holding
			// the router's link-local resolver is the leak.
			recordErr(a.Alias+" (IPv6)", setAdapterDNSv6(a.Alias, a.V6Servers, dnsGuardResolversV6))
		}
	}
	flushDNS()
	return firstErr
}

// RestoreSystemDNS puts every recorded adapter back and removes the record. A
// missing record is not an error: that is the normal state of a machine that
// never ran a guarded session.
func RestoreSystemDNS(statePath string) error {
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var snap DNSGuardSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		// An unreadable record cannot be acted on, but leaving it in place would
		// re-trigger this every start.
		_ = os.Remove(statePath)
		return fmt.Errorf("parse %s: %w", statePath, err)
	}
	var firstErr error
	for _, a := range snap.Adapters {
		if len(a.Servers) > 0 || a.Static || !a.V6Guarded {
			var err error
			if a.Static {
				err = setAdapterDNS(a.Alias, dnsGuardResolvers, a.Servers)
			} else {
				err = resetAdapterDNS(a.Alias)
			}
			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", a.Alias, err)
			}
		}
		if a.V6Guarded {
			var err error
			if a.V6Static && len(a.V6Servers) > 0 {
				err = setAdapterDNSv6(a.Alias, dnsGuardResolversV6, a.V6Servers)
			} else {
				err = resetAdapterDNSv6(a.Alias)
			}
			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("%s (IPv6): %w", a.Alias, err)
			}
		}
	}
	flushDNS()
	if firstErr == nil {
		_ = os.Remove(statePath)
	}
	return firstErr
}

type adapterRef struct {
	Alias     string
	GUID      string
	V6Servers []string
}

// listUpAdapters returns the connected, non-loopback interfaces by friendly name.
func listUpAdapters() ([]adapterRef, error) {
	var size uint32
	const family = 0 // AF_UNSPEC: both families, so a v6-only adapter is seen too
	err := windows.GetAdaptersAddresses(family, 0, 0, nil, &size)
	if err != nil && err != windows.ERROR_BUFFER_OVERFLOW {
		return nil, err
	}
	if size == 0 {
		return nil, nil
	}
	buf := make([]byte, size)
	aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
	if err := windows.GetAdaptersAddresses(family, 0, 0, aa, &size); err != nil {
		return nil, err
	}
	const (
		ifOperStatusUp        = 1
		ifTypeSoftwareLoopbak = 24
	)
	var out []adapterRef
	for p := aa; p != nil; p = p.Next {
		if p.OperStatus != ifOperStatusUp || p.IfType == ifTypeSoftwareLoopbak {
			continue
		}
		alias := windows.UTF16PtrToString(p.FriendlyName)
		if alias == "" {
			continue
		}
		var v6 []string
		for d := p.FirstDnsServerAddress; d != nil; d = d.Next {
			ip := d.Address.IP()
			if ip == nil || ip.To4() != nil {
				continue
			}
			addr, ok := netip.AddrFromSlice(ip.To16())
			if !ok {
				continue
			}
			addr = addr.Unmap().WithZone("")
			if !addr.IsValid() || addr.IsUnspecified() || strings.HasPrefix(addr.String(), "fec0:0:0:ffff:") {
				continue
			}
			s := addr.String()
			if !containsString(v6, s) {
				v6 = append(v6, s)
			}
		}
		out = append(out, adapterRef{Alias: alias, GUID: windows.BytePtrToString(p.AdapterName), V6Servers: v6})
	}
	return out, nil
}

// readAdapterDNS reads an interface's resolvers from the registry, which is
// locale-independent — parsing `netsh`/`ipconfig` output is not.
//
// NameServer non-empty means the list was set by hand; otherwise the DHCP value
// is what the machine is actually using, and restoring it means handing the
// adapter back to DHCP rather than freezing a copy of it.
func readAdapterDNS(guid string) (servers []string, static bool) {
	return readRegistryDNS("Tcpip", guid)
}

func readRegistryDNS(service, guid string) (servers []string, static bool) {
	if guid == "" {
		return nil, false
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\`+service+`\Parameters\Interfaces\`+guid, registry.QUERY_VALUE)
	if err != nil {
		return nil, false
	}
	defer k.Close()
	if v, _, err := k.GetStringValue("NameServer"); err == nil {
		if list := splitResolvers(v); len(list) > 0 {
			return list, true
		}
	}
	if v, _, err := k.GetStringValue("DhcpNameServer"); err == nil {
		return splitResolvers(v), false
	}
	return nil, false
}

// readAdapterDNSv6State merges Tcpip6 registry settings with OS-reported RDNSS/DHCPv6
// resolvers from GetAdaptersAddresses (RA-advertised link-local resolvers like
// fe80::... often do not appear in Tcpip6\DhcpNameServer).
func readAdapterDNSv6State(guid string, liveV6 []string) (servers []string, static bool) {
	regServers, regStatic := readRegistryDNS("Tcpip6", guid)
	if regStatic && len(regServers) > 0 {
		return regServers, true
	}
	for _, s := range append(regServers, liveV6...) {
		if !containsString(servers, s) {
			servers = append(servers, s)
		}
	}
	return servers, false
}

func splitResolvers(v string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		raw, _, _ := strings.Cut(f, "%")
		if _, err := netip.ParseAddr(raw); err == nil {
			out = append(out, f)
		}
	}
	return out
}

// setAdapterDNS moves an adapter from oldServers to newServers without ever
// leaving it without a resolver: the new primary is set first, the rest are
// appended, and only then are the stale entries removed. Deleting up front would
// open a window where the adapter has no DNS at all, and a failure in the middle
// would strand the machine there.
func setAdapterDNS(alias string, oldServers, newServers []string) error {
	return setAdapterDNSFamily("ipv4", alias, oldServers, newServers)
}

func setAdapterDNSv6(alias string, oldServers, newServers []string) error {
	return setAdapterDNSFamily("ipv6", alias, oldServers, newServers)
}

func setAdapterDNSFamily(family, alias string, oldServers, newServers []string) error {
	if len(newServers) == 0 {
		return resetAdapterDNSFamily(family, alias)
	}
	args := []string{"interface", family, "set", "dnsservers",
		"name=" + alias, "source=static", "address=" + newServers[0], "register=primary"}
	if family == "ipv6" {
		args = append(args, "validate=no")
	}
	if out, err := hiddenCmd("netsh", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	for i, s := range newServers[1:] {
		addArgs := []string{"interface", family, "add", "dnsservers",
			"name=" + alias, "address=" + s, fmt.Sprintf("index=%d", i+2)}
		if family == "ipv6" {
			addArgs = append(addArgs, "validate=no")
		}
		if out, err := hiddenCmd("netsh", addArgs...).CombinedOutput(); err != nil {
			return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	// A leftover secondary pointing at the router would keep answering behind
	// the tunnel's back, which is the leak this whole guard exists to close.
	for _, s := range oldServers {
		if containsString(newServers, s) {
			continue
		}
		delArgs := []string{"interface", family, "delete", "dnsservers", "name=" + alias, "address=" + s}
		if family == "ipv6" {
			delArgs = append(delArgs, "validate=no")
		}
		_ = hiddenCmd("netsh", delArgs...).Run()
	}
	return nil
}

// LeakyIPv6Resolvers lists adapters that still hold an IPv6 resolver the tunnel
// does not answer, as "adapter -> address".
//
// The guard removes the resolvers it can see, but a router that keeps
// advertising RDNSS can put a link-local one back after the guard has run, and
// link-local scope is the one case a default route cannot capture: a query to
// fe80::…%<adapter> is delivered on that link no matter what ::/0 says. A
// silent re-leak is exactly the failure this file exists to prevent, so the
// connect path logs whatever this returns instead of assuming success.
func LeakyIPv6Resolvers(tunName string) []string {
	adapters, err := listUpAdapters()
	if err != nil {
		return nil
	}
	guarded, err := netip.ParsePrefix(tunGatewayIPv6Prefix)
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range adapters {
		if a.Alias == tunName || strings.HasPrefix(a.Alias, "XEHN-") {
			continue
		}
		for _, s := range a.V6Servers {
			addr, err := netip.ParseAddr(strings.TrimSuffix(s, "%"))
			if err != nil || guarded.Contains(addr) {
				continue
			}
			out = append(out, a.Alias+" -> "+s)
		}
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func resetAdapterDNS(alias string) error {
	return resetAdapterDNSFamily("ipv4", alias)
}

func resetAdapterDNSv6(alias string) error {
	return resetAdapterDNSFamily("ipv6", alias)
}

func resetAdapterDNSFamily(family, alias string) error {
	args := []string{"interface", family, "set", "dnsservers", "name=" + alias, "source=dhcp"}
	if family == "ipv6" {
		args = append(args, "validate=no")
	}
	if out, err := hiddenCmd("netsh", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// flushDNS drops answers cached against the old resolver, so the change takes
// effect on the next lookup instead of after the TTL.
func flushDNS() {
	_ = hiddenCmd("ipconfig", "/flushdns").Run()
}
