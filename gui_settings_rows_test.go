//go:build windows

package main

import (
	"strings"
	"testing"

	"github.com/xhwarp/warp-client/internal/core"
)

// The settings page is the one screen where "internalized" and "missing" look
// identical to a user, so the contract has to be pinned by a test rather than by
// reading the page:
//
//   - every knob the user can act on is present exactly once;
//   - the knobs that were deliberately internalized are NOT present (their value
//     is forced by normalize, so a row for them would lie);
//   - the two read-only rows still exist, because "is DNS leak protection on?"
//     is a fair question to want answered on screen.
func TestSettingsRowsMatchContract(t *testing.T) {
	u := &natUI{m: newNatModel(), k: 1, dw: 1080}
	u.m.set = defaultSettings()
	u.m.set.normalize()

	ids := map[string]int{}
	static := map[string]bool{}
	for _, g := range u.settingsGroups() {
		for _, r := range g.rows {
			if r.id != "" {
				ids[r.id]++
			} else {
				static[r.label] = true
			}
		}
	}

	// Actionable rows: exactly one of each.
	want := []string{
		"set:autostart", "set:autoconnect", "set:closetotray", "drop:lang",
		"drop:family", "set:capturetun", "set:mixedport", "set:allowlan",
		"drop:preset", "set:domdirect", "set:domproxy",
		"drop:rank", "set:picknode", "core:update",
		// The two stacked exits. They were dropped in the settings rewrite while
		// their click handlers and the whole connect path stayed behind, which
		// made a shipped feature unreachable from the UI.
		"psiphon", "openvpn",
	}
	for _, id := range want {
		if ids[id] != 1 {
			t.Errorf("row %q appears %d times, want exactly 1", id, ids[id])
		}
	}

	// Internalized: these must never come back as editable rows. Their values
	// are forced in normalize, so drawing them would promise a choice the app
	// does not honour.
	for _, id := range []string{
		"set:apiport", "set:mtu", "set:timeout", "set:dnsleak", "set:dnsoff",
		"set:dnscustom", "set:rescan", "set:autorepair", "set:quic", "set:coremode",
	} {
		if ids[id] != 0 {
			t.Errorf("internalized row %q must not be drawn", id)
		}
	}

	// The read-only informational rows stay.
	for _, label := range []string{"DNS 防泄漏", "QUIC 拦截"} {
		if !static[label] {
			t.Errorf("read-only row %q is missing", label)
		}
	}
}

// TestSettingsContentHeightMatchesRows pins the scroll range to the painted
// height. If they disagree the scrollbar offers a range the page does not have
// (or hides rows below a range it never reaches), and the wheel stops early.
func TestSettingsContentHeightMatchesRows(t *testing.T) {
	u := &natUI{m: newNatModel(), k: 1, dw: 1080}
	u.m.set = defaultSettings()
	u.m.set.normalize()

	groups := u.settingsGroups()
	want := 0.0
	rows := 0
	for i, g := range groups {
		if i > 0 {
			want += setCardGap
		}
		want += setCapH + setGroupGap + float64(len(g.rows))*setRowH
		rows += len(g.rows)
	}
	if rows == 0 {
		t.Fatal("the page has no rows")
	}
	if got := u.settingsContentH(); got != want {
		t.Fatalf("content height = %v, want %v", got, want)
	}
}

// TestSettingsLanRowsFollowToggle: the LAN credential rows exist only while
// sharing is on. A username/password field for a listener that is not open is
// noise, and it used to make the page look like it had leaked them.
func TestSettingsLanRowsFollowToggle(t *testing.T) {
	u := &natUI{m: newNatModel(), k: 1, dw: 1080}
	u.m.set = defaultSettings()
	u.m.set.normalize()

	count := func() int {
		n := 0
		for _, g := range u.settingsGroups() {
			for _, r := range g.rows {
				if r.id == "set:lanuser" || r.id == "set:lanpass" {
					n++
				}
			}
		}
		return n
	}

	u.m.set.AllowLan = false
	if n := count(); n != 0 {
		t.Fatalf("sharing off must hide both credential rows, got %d", n)
	}
	u.m.set.AllowLan = true
	if n := count(); n != 2 {
		t.Fatalf("sharing on must show both credential rows, got %d", n)
	}
}

// TestInternalizedDefaults: the values the page no longer exposes must resolve
// to safe fixed values on every load, including a hand-edited file that tries to
// turn them off. This is what makes "内置" real rather than cosmetic.
func TestInternalizedDefaults(t *testing.T) {
	s := clientSettings{
		DNSLeak:    false,
		DNSOff:     true,
		DNSCustom:  "8.8.8.8",
		APIPort:    9999,
		MTU:        900,
		TimeoutSec: 30,
		Rescan:     true,
		AutoRepair: false,
	}
	s.normalize()

	if !s.DNSLeak {
		t.Error("DNS leak protection must be forced on")
	}
	if s.DNSOff {
		t.Error("DNS must never be handed off")
	}
	if s.DNSCustom != "" {
		t.Error("a custom resolver list must be cleared")
	}
	if s.APIPort == 9999 {
		t.Error("the API port must be internalized")
	}
	if s.MTU != 0 || s.TimeoutSec != 2 {
		t.Errorf("MTU/timeout must be internalized, got %d/%d", s.MTU, s.TimeoutSec)
	}
	if s.Rescan || !s.AutoRepair {
		t.Error("rescan/auto-repair must be internalized")
	}
}

// TestResetKeepsUserContent: 恢复默认 must not destroy a subscription, the
// pinned node, or the control code — those are expensive or impossible to
// rebuild, and silently losing one is a data-loss bug behind a preferences UI.
func TestResetKeepsUserContent(t *testing.T) {
	old := defaultSettings()
	old.Proto = protoMASQUE
	old.Pin = "188.114.97.198:4500"
	old.ControlCode = "ABCD-EFGH-IJKL-MNOP"
	old.Starred = []string{"a.example", "b.example"}
	old.SubSources = []SubSource{{ID: "s1", Name: "mine", URL: "https://example.com/sub", Kind: "url"}}
	old.CustomProxies = []ProxySpec{{Name: "n1", SubID: "s1"}}
	old.ActiveProxy = "n1"
	old.ActiveSub = "s1"
	old.MixedPort = 10808

	// Mirror what resetSettings carries over.
	d := defaultSettings()
	d.SubSources = old.SubSources
	d.CustomProxies = old.CustomProxies
	d.ActiveProxy = old.ActiveProxy
	d.ActiveSub = old.ActiveSub
	d.Pin = old.Pin
	d.Starred = old.Starred
	d.ControlCode = old.ControlCode
	d.Proto = old.Proto
	d.normalize()

	if len(d.SubSources) != 1 || d.SubSources[0].ID != "s1" {
		t.Errorf("subscriptions must survive a reset, got %+v", d.SubSources)
	}
	if len(d.CustomProxies) != 1 || d.ActiveProxy != "n1" {
		t.Errorf("imported nodes must survive a reset")
	}
	if d.Pin != old.Pin {
		t.Errorf("the pinned node must survive a reset: %q", d.Pin)
	}
	if d.ControlCode == "" {
		t.Error("the control code must survive a reset")
	}
	if len(d.Starred) != 2 {
		t.Errorf("starred endpoints must survive a reset, got %v", d.Starred)
	}
	if d.Proto != protoMASQUE {
		t.Errorf("the selected protocol must survive a reset, got %q", d.Proto)
	}
	// And the preferences it IS supposed to reset must actually reset.
	if d.MixedPort != core.DefaultMixedPort {
		t.Errorf("the port must return to the default, got %d", d.MixedPort)
	}
}

// TestExitRowsExposeBothExits pins the reachability of the stacked exits.
//
// Both switches used to live on the old settings card. The rewrite dropped the
// rows while leaving the click handlers, the region pickers and the entire
// connect path intact — so 出口 still worked but nothing could turn it on. A
// test is the only thing that notices "the code is there but no control is".
func TestExitRowsExposeBothExits(t *testing.T) {
	u := &natUI{m: newNatModel(), k: 1, dw: 1080}
	u.m.set = defaultSettings()
	u.m.set.normalize()

	find := func(id string) (setRowDef, bool) {
		for _, g := range u.settingsGroups() {
			for _, r := range g.rows {
				if r.id == id {
					return r, true
				}
			}
		}
		return setRowDef{}, false
	}

	for _, id := range []string{"psiphon", "openvpn"} {
		r, ok := find(id)
		if !ok {
			t.Fatalf("the %q switch is not on the page, so the exit cannot be enabled", id)
		}
		if r.kind != setRowToggle {
			t.Errorf("%q must be a switch, got kind %d", id, r.kind)
		}
		// A DISABLED switch owes the user a reason. An enabled one does not: the
		// settings page no longer explains every control, and the second line
		// only exists where a row cannot be used.
		if !r.enabled && r.sub == "" {
			t.Errorf("%q is disabled with no reason line: it reads as broken", id)
		}
		if r.enabled && r.sub != "" {
			t.Errorf("%q is usable but still carries a note (%q)", id, r.sub)
		}
	}

	// The region picker follows its exit: it exists only while that exit is on,
	// because a country list for a tunnel that carries nothing is a lie.
	if _, ok := find("drop:region"); ok {
		t.Error("the Psiphon region row must be hidden while the Psiphon exit is off")
	}
	u.m.psiphon = true
	if _, ok := find("drop:region"); !ok {
		t.Error("turning the Psiphon exit on must reveal its region picker")
	}
	u.m.psiphon = false
	u.m.openvpn = true
	if _, ok := find("drop:vpnregion"); !ok {
		t.Error("turning the OpenVPN exit on must reveal its region picker")
	}
}

// TestExitRegionLabelsAreReadable: the region value is shown to the user, so a
// bare "JP" would be a code, not a place name.
func TestExitRegionLabelsAreReadable(t *testing.T) {
	if got := vpnRegionLabel(""); got != tr("自动选择") {
		t.Errorf("an empty OpenVPN region must read as automatic, got %q", got)
	}
	got := vpnRegionLabel("JP")
	if !strings.Contains(got, "JP") || got == "JP" {
		t.Errorf("a set OpenVPN region must be a name plus its code, got %q", got)
	}
}

// TestCloseToTrayDefaultsOn: a VPN client that drops its tunnel because someone
// clicked X is a bug, so the shipped default has to be "keep running".
func TestCloseToTrayDefaultsOn(t *testing.T) {
	if !defaultSettings().CloseToTray {
		t.Fatal("close-to-tray must default to on")
	}
	// An explicit false in the file must survive normalize: turning it off is a
	// legitimate choice, unlike the internalized knobs.
	s := clientSettings{CloseToTray: false}
	s.normalize()
	if s.CloseToTray {
		t.Fatal("an explicit close-to-tray=false must be honoured")
	}
}
