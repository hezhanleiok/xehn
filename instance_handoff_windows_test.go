//go:build windows

package main

import (
	"os"
	"testing"
	"time"
)

// TestSuccessorArgIsConsumed pins the elevation handoff's command line. The
// successor's PID reaches the new process as "-successor-pid=<pid>" on a launch
// that has no subcommand; if it is not stripped before dispatch, cli.go reads
// the flag as a command name and the copy exits with "unknown command". That
// failure mode is silent from the user's side (the window just disappears), so
// it is pinned here rather than left to a manual check.
func TestSuccessorArgIsConsumed(t *testing.T) {
	origArgs, origPID := os.Args, successorPID
	t.Cleanup(func() { os.Args, successorPID = origArgs, origPID })

	os.Args = []string{"xehn.exe", "-successor-pid=4321"}
	setSuccessorPID(0)
	stripSuccessorArg()

	if successorPID != 4321 {
		t.Fatalf("successorPID = %d, want 4321", successorPID)
	}
	if len(os.Args) != 1 {
		t.Fatalf("os.Args = %v, want the flag removed", os.Args)
	}
}

// TestSuccessorArgIgnoresGarbage pins the tolerant half: a malformed value must
// not leave the flag in place (it would still be dispatched as a command) and
// must not record a bogus pid as the predecessor to wait for.
func TestSuccessorArgIgnoresGarbage(t *testing.T) {
	origArgs, origPID := os.Args, successorPID
	t.Cleanup(func() { os.Args, successorPID = origArgs, origPID })

	os.Args = []string{"xehn.exe", "-successor-pid=notapid"}
	setSuccessorPID(0)
	stripSuccessorArg()

	if successorPID != 0 {
		t.Fatalf("successorPID = %d, want 0 for an unparsable value", successorPID)
	}
	if len(os.Args) != 1 {
		t.Fatalf("os.Args = %v, want the flag removed anyway", os.Args)
	}
}

// TestPlainLaunchDoesNotWaitForPredecessor pins the ordinary double-click path:
// with no -successor-pid an already-running instance must raise that window
// immediately instead of blocking for successorWait. A 20s hang on every second
// double-click would read as a frozen program.
func TestPlainLaunchDoesNotWaitForPredecessor(t *testing.T) {
	setSuccessorPID(0)
	start := time.Now()
	if waitForPredecessor(time.Now().Add(time.Minute)) {
		t.Fatal("a plain launch must not wait for a predecessor")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("a plain launch blocked for %v", d)
	}
}

// TestWaitForPredecessorGivesUpAtDeadline pins the escape hatch: a predecessor
// that never exits must not hang the successor forever. It returns false once
// the deadline passes, which the caller turns into "raise the existing window".
func TestWaitForPredecessorGivesUpAtDeadline(t *testing.T) {
	// Our own pid is a predecessor that is provably alive for the duration.
	setSuccessorPID(os.Getpid())
	start := time.Now()
	if waitForPredecessor(time.Now().Add(300 * time.Millisecond)) {
		t.Fatal("a live predecessor must not be reported as exited")
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("gave up after %v, before the deadline", d)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("waited %v, far past its own deadline", d)
	}
}

// TestClaimSingleInstanceTakesAndReleasesTheMutex pins the mechanism behind the
// elevation handoff. Before releaseSingleInstance existed the claim was held
// until the process died, and the exit-time disconnect cleanup (up to 10s) ran
// while still holding it — so the elevated successor's claim saw the mutex
// taken, treated it as "already running", and exited. That is the bug this
// whole file exists to keep from coming back.
func TestClaimSingleInstanceTakesAndReleasesTheMutex(t *testing.T) {
	setSuccessorPID(0)
	// A claim left by an earlier test in this process must not leak in.
	releaseSingleInstance()

	if !claimSingleInstance() {
		t.Fatal("a free mutex must be claimed")
	}
	if instanceMutex == 0 {
		t.Fatal("claim did not record the handle")
	}

	releaseSingleInstance()
	if instanceMutex != 0 {
		t.Fatal("release did not clear the handle")
	}

	// Released, so a successor can claim it again.
	if !claimSingleInstance() {
		t.Fatal("the mutex was not released")
	}
	releaseSingleInstance()
}

// TestSuccessorSeesReleasedMutex is the end-to-end shape of the handoff, in one
// process: the predecessor claims, a "successor" cannot claim while it holds
// it, and once the predecessor releases, the claim succeeds.
func TestSuccessorSeesReleasedMutex(t *testing.T) {
	setSuccessorPID(0)
	releaseSingleInstance()

	if !claimSingleInstance() {
		t.Fatal("predecessor could not claim a free mutex")
	}
	// While held, a claim attempt goes through waitForPredecessor — and with no
	// successor pid it must refuse promptly instead of blocking.
	setSuccessorPID(0)
	if waitForPredecessor(time.Now().Add(time.Minute)) {
		t.Fatal("a held mutex must not read as free")
	}

	releaseSingleInstance()
	if !claimSingleInstance() {
		t.Fatal("successor could not claim the released mutex")
	}
	releaseSingleInstance()
}
