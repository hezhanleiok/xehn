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

// The resolvers the host is pointed at while a TUN session is up.
//
// They have to be non-LAN addresses, because that is the whole point: a LAN
// resolver (the router) is reached over its own /24 route, which is more
// specific than the tunnel's default route, so those queries never enter the
// tunnel and mihomo's dns-hijack cannot answer them. A public address goes out
// the default route, into the tunnel, and is answered by mihomo like any other
// hijacked query.
//
// They also have to be real resolvers, so a client that dies before restoring
// leaves a working machine instead of a broken one.
var dnsGuardResolvers = []string{"223.5.5.5", "119.29.29.29"}

// dnsGuardResolversV6 is only installed when an adapter is IPv6-only (no IPv4
// resolvers to carry DNS into the tunnel); dual-stack adapters clear IPv6 DNS so
// link-local RDNSS (fe80::...) and native IPv6 bypass cannot leak queries.
var dnsGuardResolversV6 = []string{"2400:3200::1", "2402:4e00::"}

// DNSGuardResolvers exposes the pair for the connect log line.
func DNSGuardResolvers() []string { return dnsGuardResolvers }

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
			if len(a.Servers) > 0 {
				recordErr(a.Alias+" (IPv6)", clearAdapterDNSv6(a.Alias))
			} else {
				recordErr(a.Alias+" (IPv6)", setAdapterDNSv6(a.Alias, a.V6Servers, dnsGuardResolversV6))
			}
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

func clearAdapterDNSv6(alias string) error {
	if out, err := hiddenCmd("netsh", "interface", "ipv6", "set", "dnsservers",
		"name="+alias, "source=static", "address=none", "register=none", "validate=no").CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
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
