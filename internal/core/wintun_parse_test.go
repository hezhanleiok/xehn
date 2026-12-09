package core

import (
	"errors"
	"reflect"
	"testing"
)

// xmlWrap builds a pnputil document from device fragments, so each case below
// reads as "these devices exist" rather than as escaped angle brackets.
func xmlWrap(devices string) []byte {
	return []byte(`<?xml version="1.0" encoding="utf-8"?>
<PnpUtil Version="10.0.26300" Command="/enum-devices /class Net /format xml">
` + devices + `
</PnpUtil>`)
}

func device(id, status, desc string) string {
	return `<Device InstanceId="` + id + `">` +
		`<DeviceDescription>` + desc + `</DeviceDescription>` +
		`<ClassName>Net</ClassName>` +
		`<Status>` + status + `</Status>` +
		`</Device>`
}

// fakeNames stands in for the registry lookup. The real mapping is
// SWD\Wintun\{GUID} → Control\Network\{class}\{GUID}\Connection\Name, which the
// live probe confirmed; here it is just a table.
func fakeNames(m map[string]string) func(string) string {
	return func(id string) string { return m[id] }
}

// TestParseWintunDevices pins the parsing against the shape a real adapter
// actually produced, not the shape the docs suggest.
//
// The live probe (adapter created as XEHNPROBE) reported DeviceDescription
// "sing-tun Tunnel" — the tunnel type, never the adapter name. An earlier
// version of this code decided ownership from that description and would have
// matched nothing: the cleanup would have found zero orphans and reported
// "already clean" while eighteen adapters stayed. Hence Name comes from the
// registry, and these tests keep Description deliberately useless.
func TestParseWintunDevices(t *testing.T) {
	const (
		probeGUID  = `SWD\Wintun\{BEBC8731-0CCA-478D-AD66-C3B8419FE025}`
		legacyGUID = `SWD\Wintun\{2E0B3207-0000-0000-0000-000000000000}`
		rootID     = `ROOT\WINTUN\0017`
	)

	cases := []struct {
		name     string
		in       []byte
		names    map[string]string
		want     []WintunAdapter
		wantDel  []string
		wantOurs []string
	}{
		{
			name: "stable name, live and orphan, plus a legacy random name",
			in: xmlWrap(
				device(rootID, "Disconnected", "sing-tun Tunnel") +
					device(probeGUID, "Started", "sing-tun Tunnel") +
					device(legacyGUID, "Disconnected", "sing-tun Tunnel"),
			),
			names: map[string]string{
				rootID:     "XEHN",
				probeGUID:  "XEHN",
				legacyGUID: "XEHN-a1b2c3",
			},
			want: []WintunAdapter{
				{InstanceID: rootID, Name: "XEHN", Started: false, Description: "sing-tun Tunnel"},
				{InstanceID: probeGUID, Name: "XEHN", Started: true, Description: "sing-tun Tunnel"},
				{InstanceID: legacyGUID, Name: "XEHN-a1b2c3", Started: false, Description: "sing-tun Tunnel"},
			},
			// The started one is ours but must never be deleted.
			wantDel:  []string{rootID, legacyGUID},
			wantOurs: []string{rootID, probeGUID, legacyGUID},
		},
		{
			name: "non-wintun adapters are ignored",
			in: xmlWrap(
				device(`PCI\VEN_8086&DEV_A0F0`, "Started", "Intel Ethernet") +
					device(`USB\VID_2717&PID_FF80`, "Disconnected", "Remote NDIS Compatible Device"),
			),
			want: nil,
		},
		{
			// The whole point: someone else's wintun is none of our business,
			// and it is described exactly like ours.
			name: "foreign wintun is not ours",
			in: xmlWrap(
				device(`ROOT\WINTUN\0003`, "Disconnected", "sing-tun Tunnel") +
					device(`SWD\Wintun\{064D459D-17D6-EDD6-79BA-F2DB1C685B35}`, "Disconnected", "sing-tun Tunnel"),
			),
			names: map[string]string{
				`ROOT\WINTUN\0003`: "本地连接 5",
				`SWD\Wintun\{064D459D-17D6-EDD6-79BA-F2DB1C685B35}`: "Tailscale",
			},
			want: []WintunAdapter{
				{InstanceID: `ROOT\WINTUN\0003`, Name: "本地连接 5", Started: false, Description: "sing-tun Tunnel"},
				{InstanceID: `SWD\Wintun\{064D459D-17D6-EDD6-79BA-F2DB1C685B35}`, Name: "Tailscale", Started: false, Description: "sing-tun Tunnel"},
			},
			wantDel: nil,
		},
		{
			// A nameless device must not be deleted: without the registry
			// entry there is no way to prove it is ours.
			name: "nameless device is not ours",
			in:   xmlWrap(device(`ROOT\WINTUN\0009`, "Disconnected", "sing-tun Tunnel")),
			want: []WintunAdapter{
				{InstanceID: `ROOT\WINTUN\0009`, Name: "", Started: false, Description: "sing-tun Tunnel"},
			},
			wantDel: nil,
		},
		{
			// Windows reports a present-but-unbound device with a status we
			// did not model. Erring toward "started" keeps the sweep from
			// deleting something a live tunnel might hold.
			name:  "unknown status is treated as live",
			in:    xmlWrap(device(`ROOT\WINTUN\0009`, "Unknown", "sing-tun Tunnel")),
			names: map[string]string{`ROOT\WINTUN\0009`: "XEHN"},
			want: []WintunAdapter{
				{InstanceID: `ROOT\WINTUN\0009`, Name: "XEHN", Started: true, Description: "sing-tun Tunnel"},
			},
			// Ours, but started, so not deletable.
			wantOurs: []string{`ROOT\WINTUN\0009`},
			wantDel:  nil,
		},
		{
			name: "empty output is not an error",
			in:   nil,
		},
		{
			// A truncated or non-XML reply must read as "nothing found", not as
			// a panic and not as "delete everything".
			name: "garbage output yields nothing",
			in:   []byte("不是 XML"),
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := parseWintunDevices(c.in, fakeNames(c.names))
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("parseWintunDevices:\n got %#v\nwant %#v", got, c.want)
			}
			var del, ours []string
			for _, a := range got {
				if a.Ours() {
					ours = append(ours, a.InstanceID)
				}
				if deletable(a) {
					del = append(del, a.InstanceID)
				}
			}
			if !reflect.DeepEqual(del, c.wantDel) {
				t.Fatalf("deletable:\n got %#v\nwant %#v", del, c.wantDel)
			}
			if !reflect.DeepEqual(ours, c.wantOurs) {
				t.Fatalf("ours:\n got %#v\nwant %#v", ours, c.wantOurs)
			}
		})
	}
}

// TestParseWintunDevicesNoLookup covers the case where the registry read fails
// entirely. Everything becomes nameless, so nothing may be deleted.
func TestParseWintunDevicesNoLookup(t *testing.T) {
	in := xmlWrap(device(`ROOT\WINTUN\0000`, "Disconnected", "sing-tun Tunnel"))
	got := parseWintunDevices(in, nil)
	if len(got) != 1 {
		t.Fatalf("expected the device to still be listed: %#v", got)
	}
	if deletable(got[0]) {
		t.Fatal("a device with no resolvable name must never be deleted")
	}
}

// TestParseWintunDevicesDeduplicates guards the case where an adapter shows up
// twice. Removing the same instance twice makes the second pnputil call fail
// and turns a clean run into a scary non-zero exit.
func TestParseWintunDevicesDeduplicates(t *testing.T) {
	in := xmlWrap(
		device(`ROOT\WINTUN\0005`, "Disconnected", "sing-tun Tunnel") +
			device(`ROOT\WINTUN\0005`, "Disconnected", "sing-tun Tunnel") +
			device(`root\wintun\0005`, "Disconnected", "sing-tun Tunnel") +
			device(`ROOT\WINTUN\0006`, "Disconnected", "sing-tun Tunnel"),
	)
	names := fakeNames(map[string]string{
		`ROOT\WINTUN\0005`: "XEHN",
		`ROOT\WINTUN\0006`: "XEHN-abcdef",
	})

	got := parseWintunDevices(in, names)
	want := []WintunAdapter{
		{InstanceID: `ROOT\WINTUN\0005`, Name: "XEHN", Started: false, Description: "sing-tun Tunnel"},
		{InstanceID: `ROOT\WINTUN\0006`, Name: "XEHN-abcdef", Started: false, Description: "sing-tun Tunnel"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("duplicates not collapsed (case-insensitively): got %#v, want %#v", got, want)
	}
}

// TestSanitizePnputilXMLKeepsDocument covers the banner line pnputil can print
// before the document. Without the trim, xml.Unmarshal fails and the sweep
// reports "already clean" while the adapters stay.
func TestSanitizePnputilXMLKeepsDocument(t *testing.T) {
	banner := []byte("Microsoft PnP 工具\r\n" + string(xmlWrap(device(`ROOT\WINTUN\0000`, "Disconnected", "sing-tun Tunnel"))))
	got := parseWintunDevices(banner, fakeNames(map[string]string{`ROOT\WINTUN\0000`: "XEHN"}))
	if len(got) != 1 {
		t.Fatalf("banner line broke parsing: got %#v", got)
	}
	if got[0].InstanceID != `ROOT\WINTUN\0000` {
		t.Fatalf("wrong device parsed: %#v", got[0])
	}
}

// TestOursName pins the ownership rule itself, because it is the one thing
// standing between a cleanup and collateral damage.
func TestOursName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"XEHN", true},        // stable name, current builds
		{"xehn", true},        // case-insensitive
		{"  XEHN  ", true},    // trimmed
		{"XEHN-a1b2c3", true}, // legacy per-session name
		{"XEHNPROBE", false},  // probe: prefix alone is not enough, the
		{"本地连接 5", false},     // separator matters
		{"Tailscale", false},
		{"Wintun Userspace Tunnel", false},
		{"", false},
	}
	for _, c := range cases {
		if got := oursName(c.name); got != c.want {
			t.Fatalf("oursName(%q) = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCleanStaleWintunRemovesOnlyOrphans runs the real rule against fabricated
// devices and a fake remover, so the pass/fail counts and the skip decisions are
// verified without deleting anything on this machine.
func TestCleanStaleWintunRemovesOnlyOrphans(t *testing.T) {
	adapters := []WintunAdapter{
		{InstanceID: "live-ours", Name: "XEHN", Started: true},
		{InstanceID: "orphan-stable", Name: "XEHN", Started: false},
		{InstanceID: "orphan-legacy", Name: "XEHN-9f8e7d", Started: false},
		{InstanceID: "foreign", Name: "Tailscale", Started: false},
		{InstanceID: "nameless", Name: "", Started: false},
	}
	var removedIDs []string
	removed, err := cleanStaleWintun(
		func() ([]WintunAdapter, error) { return adapters, nil },
		func(id string) error { removedIDs = append(removedIDs, id); return nil },
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}
	if want := []string{"orphan-stable", "orphan-legacy"}; !reflect.DeepEqual(removedIDs, want) {
		t.Fatalf("removed the wrong devices:\n got %#v\nwant %#v", removedIDs, want)
	}
}

// TestCleanStaleWintunReportsPartialFailure covers a sweep where pnputil refuses
// one device (still in use). The count must reflect what was actually deleted,
// and the error must not hide the successes.
func TestCleanStaleWintunReportsPartialFailure(t *testing.T) {
	adapters := []WintunAdapter{
		{InstanceID: "a", Name: "XEHN", Started: false},
		{InstanceID: "b", Name: "XEHN", Started: false},
	}
	boom := errors.New("拒绝访问")
	removed, err := cleanStaleWintun(
		func() ([]WintunAdapter, error) { return adapters, nil },
		func(id string) error {
			if id == "b" {
				return boom
			}
			return nil
		},
	)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if !errors.Is(err, boom) {
		t.Fatalf("first failure not reported: %v", err)
	}
}

// TestCleanStaleWintunEnumerationError makes sure an enumeration failure is
// reported instead of looking like "nothing to do".
func TestCleanStaleWintunEnumerationError(t *testing.T) {
	boom := errors.New("pnputil missing")
	removed, err := cleanStaleWintun(
		func() ([]WintunAdapter, error) { return nil, boom },
		func(string) error { return nil },
	)
	if removed != 0 || !errors.Is(err, boom) {
		t.Fatalf("removed = %d, err = %v; want 0 and the enumeration error", removed, err)
	}
}
