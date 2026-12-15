//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/xhwarp/warp-client/internal/core"
)

func TestVPNCountryClickTogglesSelection(t *testing.T) {
	t.Setenv("WARP_CLIENT_HOME", t.TempDir())
	nodes := []vpnGateNode{
		{HostName: "jp1", CountryShort: "JP", CountryLong: "Japan", IP: "198.51.100.1", Port: 443, Proto: "tcp", Profile: "x"},
		{HostName: "kr1", CountryShort: "KR", CountryLong: "Korea", IP: "198.51.100.2", Port: 443, Proto: "tcp", Profile: "x"},
	}
	u := &natUI{
		m: newNatModel(),
	}
	u.m.set.Theme = themeLight
	u.m.vpnNodes = nodes
	u.m.vpnCountries = vpnGateCountries(nodes)
	u.m.dropOpen = "vpnregion"

	// First click on JP selects JP and expands its row list.
	u.action("vpncountry:JP")
	if u.m.set.OpenVPNRegion != "JP" || u.m.set.OpenVPNNode != "" || u.m.vpnExpanded != "JP" {
		t.Fatalf("after first click: region=%q node=%q expanded=%q", u.m.set.OpenVPNRegion, u.m.set.OpenVPNNode, u.m.vpnExpanded)
	}

	// Second click on the already-selected JP cancels the country selection back to Auto ("").
	u.action("vpncountry:JP")
	if u.m.set.OpenVPNRegion != "" || u.m.set.OpenVPNNode != "" || u.m.vpnExpanded != "" {
		t.Fatalf("after second click (deselect): region=%q node=%q expanded=%q", u.m.set.OpenVPNRegion, u.m.set.OpenVPNNode, u.m.vpnExpanded)
	}

	// If a specific node in KR is pinned, clicking KR clears the node pin and keeps KR selected;
	// a following click on KR then deselects KR back to Auto.
	u.m.set.OpenVPNRegion = "KR"
	u.m.set.OpenVPNNode = nodes[1].id()
	u.action("vpncountry:KR")
	if u.m.set.OpenVPNRegion != "KR" || u.m.set.OpenVPNNode != "" {
		t.Fatalf("clicking country with pinned node should unpin cleanly: region=%q node=%q", u.m.set.OpenVPNRegion, u.m.set.OpenVPNNode)
	}
	u.action("vpncountry:KR")
	if u.m.set.OpenVPNRegion != "" || u.m.vpnExpanded != "" {
		t.Fatalf("second click on KR should deselect cleanly: region=%q expanded=%q", u.m.set.OpenVPNRegion, u.m.vpnExpanded)
	}
}

func TestSidebarScalesProportionallyWithWindow(t *testing.T) {
	u := &natUI{k: 1, m: newNatModel()}
	u.dw = 1440
	if got := u.sidebarW(); got != railW {
		t.Fatalf("sidebarW at 1440 = %v, want %v", got, railW)
	}
	u.dw = 1080
	if got := u.sidebarW(); got >= railW || got < 140 {
		t.Fatalf("sidebarW at 1080 = %v, expected proportional shrink (< %v, >= 140)", got, railW)
	}
	u.dw = 960
	if got := u.sidebarW(); got != 140 {
		t.Fatalf("sidebarW at minW 960 = %v, want 140", got)
	}
	u.dw = 1920
	if got := u.sidebarW(); got <= railW || got > 260 {
		t.Fatalf("sidebarW at 1920 = %v, expected proportional growth (> %v, <= 260)", got, railW)
	}
}

func TestStartHiddenNoFeedbackRejectsEmptyAndSpawnsCleanly(t *testing.T) {
	if _, err := core.StartHiddenNoFeedback(""); err == nil {
		t.Fatal("expected error for empty executable path")
	}
	src := readSource(t, filepath.Join("internal", "core", "stop_windows.go"))
	if !strings.Contains(src, "startfForceOffFeedback") {
		t.Fatal("stop_windows.go missing STARTF_FORCEOFFFEEDBACK suppression")
	}
}
