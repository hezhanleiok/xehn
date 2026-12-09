package main

import (
	"testing"
	"time"
)

// TestProbeAttemptBudget pins the rule that fixed the false "握手超时" verdicts.
//
// The old code let one attempt consume the node's whole remaining budget, so a
// relay whose first SYN was lost had no second try and was reported exactly like
// one that never answered — which is why 2/3 of the pool looked unusable while
// the nodes that did get measured were healthy (median 534 KB/s).
func TestProbeAttemptBudget(t *testing.T) {
	const (
		cap   = 9 * time.Second
		floor = 3 * time.Second
	)
	cases := []struct {
		name string
		left time.Duration
		want time.Duration
	}{
		{"whole budget", 30 * time.Second, cap},
		{"exactly two caps", 18 * time.Second, cap},
		{"just under two caps halves", 17 * time.Second, 8500 * time.Millisecond},
		{"two floors", 6 * time.Second, floor},
		{"between floor and two floors", 5 * time.Second, floor},
		{"exactly the floor", 3 * time.Second, 3 * time.Second},
		{"below the floor", 2 * time.Second, 2 * time.Second},
		{"almost nothing", 200 * time.Millisecond, 200 * time.Millisecond},
	}
	for _, c := range cases {
		got := probeAttemptBudget(c.left, cap, floor)
		if got != c.want {
			t.Fatalf("%s: left=%v got %v, want %v", c.name, c.left, got, c.want)
		}
		if got > c.left {
			t.Fatalf("%s: attempt %v exceeds remaining budget %v", c.name, got, c.left)
		}
	}
}

// TestProbeAttemptBudgetLeavesRoomForARetry is the property that matters, stated
// directly: whenever a second attempt could link at all, the first one must not
// be able to eat the whole window.
func TestProbeAttemptBudgetLeavesRoomForARetry(t *testing.T) {
	const (
		cap   = 9 * time.Second
		floor = 3 * time.Second
	)
	for left := floor * 2; left <= 40*time.Second; left += 250 * time.Millisecond {
		first := probeAttemptBudget(left, cap, floor)
		rest := left - first
		if rest < floor {
			t.Fatalf("left=%v: first attempt %v leaves only %v, which cannot link (floor %v)",
				left, first, rest, floor)
		}
	}
}
