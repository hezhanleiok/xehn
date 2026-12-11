//go:build windows

package main

import "testing"

// The About page is a fixed stack: the hero card, then one captioned group per
// section. These tests pin the two properties that used to break silently — the
// stack must fit the body box, and every link row must point at a GitHub address
// rather than a path on this disk.

func TestAboutLayoutFitsBody(t *testing.T) {
	// The mock draws the About page at 1440x900 with overflow:hidden: the hero
	// plus two groups are visible and the rest is clipped, deliberately (the
	// real page scrolls). What must hold here is that the page is not so tall
	// that the hero itself gets clipped, and not so short that it is empty.
	u := &natUI{dh: 900, m: newNatModel()}
	total := u.aboutContentH()
	body := u.bodyH()
	if aboutHeroH > body {
		t.Fatalf("the hero alone (%v) does not fit the body (%v)", aboutHeroH, body)
	}
	if total < body*0.9 {
		t.Fatalf("about content is only %v of a %v body: the page is mostly empty", total, body)
	}
	// The first group must be reachable without scrolling.
	groups := u.aboutGroups()
	if len(groups) == 0 {
		t.Fatal("no groups")
	}
	first := aboutHeroH + aboutGap + aboutCapH + aboutCapGap + float64(len(groups[0].rows))*aboutRowH
	if first > body {
		t.Fatalf("the hero plus the first group ends at %v, past the body %v", first, body)
	}
}

func TestAboutGroupsAreWellFormed(t *testing.T) {
	u := &natUI{m: newNatModel()}
	groups := u.aboutGroups()
	if len(groups) == 0 {
		t.Fatal("no groups")
	}
	seen := map[string]bool{}
	for _, g := range groups {
		if g.caption == "" {
			t.Error("a group has no caption")
		}
		if len(g.rows) == 0 {
			t.Errorf("group %q has no rows", g.caption)
		}
		for _, r := range g.rows {
			if r.label == "" {
				t.Errorf("group %q: a row has no label", g.caption)
			}
			if r.icon == "" {
				t.Errorf("row %q has no icon", r.label)
			}
			// A row is inert only when it has neither a spot id nor an action.
			if r.id == "" && r.actLabel == "" {
				t.Errorf("row %q is not reachable: no id and no action", r.label)
			}
			if r.id != "" {
				if seen[r.id] {
					t.Errorf("duplicate spot id %q", r.id)
				}
				seen[r.id] = true
			}
			// A button and an open-in-new glyph on the same row would overlap.
			if r.actLabel != "" && r.ext {
				t.Errorf("row %q has both an action button and an external glyph", r.label)
			}
		}
	}
}

// TestAboutLinksAreGitHub pins the rule this page was rewritten for: no local
// path, every address a GitHub URL.
func TestAboutLinksAreGitHub(t *testing.T) {
	u := &natUI{m: newNatModel()}
	checked := 0
	for _, g := range u.aboutGroups() {
		for _, r := range g.rows {
			if !r.ext {
				continue
			}
			checked++
			if got := r.sub; len(got) < len("github.com/") || got[:len("github.com/")] != "github.com/" {
				t.Fatalf("row %q: %q is not a github.com address", r.label, got)
			}
		}
	}
	if checked < 4 {
		t.Fatalf("only %d link rows: the project, issues, notices and licence rows must all be reachable", checked)
	}
}

// TestAboutUpdateRowTracksAvailability pins the one stateful row: the button's
// label and id follow whether a newer version was found.
func TestAboutUpdateRowTracksAvailability(t *testing.T) {
	u := &natUI{m: newNatModel()}
	row := u.aboutGroups()[0].rows[0]
	if row.id != "upd:check" {
		t.Fatalf("idle button is %q, want upd:check", row.id)
	}
	u.m.updAvail = "9.9.9"
	row = u.aboutGroups()[0].rows[0]
	if row.id != "upd:install" {
		t.Fatalf("with an update available the button is %q, want upd:install", row.id)
	}
	if row.actLabel == "" || !contains(row.actLabel, "9.9.9") {
		t.Fatalf("button label %q does not name the version", row.actLabel)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
