package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// A disabled exit switch used to swallow clicks outright: rowToggle only
// published a hit area when enabled was true, so pressing the Psiphon/OpenVPN
// row under a chained protocol did nothing at all and the muted sub line was the
// only clue. These tests pin the three parts that make the press answerable.

// TestRowTogglePublishesDisabledSpot scans the painter: the addSpot call must
// not sit behind an `if enabled` guard any more.
func TestRowTogglePublishesDisabledSpot(t *testing.T) {
	src := readSourceFile(t, "gui_draw_windows.go")
	body := funcBody(src, "func (u *natUI) rowToggle(")
	if body == "" {
		t.Fatal("rowToggle not found in gui_draw_windows.go")
	}
	if regexp.MustCompile(`if\s+enabled\s*\{`).MatchString(body) {
		t.Fatal("rowToggle still guards addSpot with `if enabled`: a disabled exit switch cannot receive the click that should explain it")
	}
	if !regexp.MustCompile(`addSpot\(id,`).MatchString(body) {
		t.Fatal("rowToggle no longer publishes a spot at all")
	}
}

// TestOnDownRoutesDisabledExitToggle scans the click dispatcher: the enabled
// branch must not be the only path that reaches action().
func TestOnDownRoutesDisabledExitToggle(t *testing.T) {
	src := readSourceFile(t, "gui_native_windows.go")
	body := funcBody(src, "func (u *natUI) onDown(")
	if body == "" {
		t.Fatal("onDown not found in gui_native_windows.go")
	}
	if !regexp.MustCompile(`!s\.enabled\s*&&\s*exitToggleID\(s\.id\)`).MatchString(body) {
		t.Fatal("onDown drops clicks on disabled rows: a disabled exit toggle must still reach action() so the reason can be shown")
	}
}

// TestExitToggleHandlersReportReason scans the two action branches: each must
// consult the shared reason helper and log before returning.
func TestExitToggleHandlersReportReason(t *testing.T) {
	src := readSourceFile(t, "gui_native_windows.go")
	for _, id := range []string{"psiphon", "openvpn"} {
		body := switchCaseBody(src, `case id == "`+id+`":`)
		if body == "" {
			t.Fatalf("action branch %q not found", id)
		}
		if !regexp.MustCompile(`exitBlockReason\("` + id + `"\)`).MatchString(body) {
			t.Fatalf("%q branch never asks why it is unavailable", id)
		}
		if !regexp.MustCompile(`addLog\(`).MatchString(body) {
			t.Fatalf("%q branch returns without telling the user anything", id)
		}
	}
}

// TestExitBlockReasonCoversBothExits keeps the painter and the handler on one
// implementation: the settings page calls exitBlockReason for its sub line.
func TestExitBlockReasonCoversBothExits(t *testing.T) {
	src := readSourceFile(t, "gui_native_windows.go")
	body := funcBody(src, "func (u *natUI) exitBlockReason(")
	if body == "" {
		t.Fatal("exitBlockReason not found")
	}
	for _, needle := range []string{"exitV6OK()", "exitOK()", `"openvpn"`} {
		if !strings.Contains(body, needle) {
			t.Fatalf("exitBlockReason does not consider %s", needle)
		}
	}
	// Pseudocode branches on isOVPN; the Psiphon wording is the else side, so
	// assert the label rather than the literal id.
	if !strings.Contains(body, "Psiphon") {
		t.Fatal("exitBlockReason has no Psiphon wording")
	}
	page := readSourceFile(t, "gui_page_settings_windows.go")
	for _, id := range []string{"psiphon", "openvpn"} {
		if !strings.Contains(page, `exitBlockReason("`+id+`")`) {
			t.Fatalf("the settings page computes the %q sub line separately again; it must reuse exitBlockReason", id)
		}
	}
}

// switchCaseBody returns one case arm of a switch, up to the next case or the
// closing brace of the switch.
func switchCaseBody(src, marker string) string {
	i := strings.Index(src, marker)
	if i < 0 {
		return ""
	}
	rest := src[i+len(marker):]
	if j := strings.Index(rest, "\n\tcase "); j >= 0 {
		return rest[:j]
	}
	if j := strings.Index(rest, "\n\t}"); j >= 0 {
		return rest[:j]
	}
	return rest
}

func readSourceFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}
