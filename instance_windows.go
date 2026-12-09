//go:build windows

package main

import (
	"time"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

// One client per desktop. The window hides into the tray instead of exiting, so
// launching the exe again must raise that window rather than start a second
// instance — two clients share one mixed port and one health-owner claim, and
// the second one always loses in ways that look like a broken program.
const instanceMutexName = "xehn-single-instance"

// successorWait is how long a relaunched copy waits for its predecessor to let
// go of the single-instance mutex. The predecessor holds the handle for the rest
// of its life, so the only way it frees it is by exiting — and its exit path
// runs a disconnect cleanup that can take seconds. Without this wait the
// elevated copy was born into a mutex its own predecessor still held, concluded
// "already running", and exited: the TUN elevation handoff failed every time.
// See docs/pitfalls.md §60.
const successorWait = 20 * time.Second

// instanceMutex is the handle this process owns. Non-zero means we are the
// single instance; the handle is deliberately kept for the process lifetime so
// a second launch can detect us.
var instanceMutex windows.Handle

// successorPID is the pid the predecessor asked us to replace (-successor-pid).
// Zero for a normal double-click.
var successorPID int

// setSuccessorPID records the predecessor's pid from the command line.
func setSuccessorPID(pid int) { successorPID = pid }

// claimSingleInstance reports whether this process may run the GUI. A false
// return means another instance owns the mutex and has been asked to show
// itself.
//
// A relaunched successor (-successor-pid) is the opposite case: the instance it
// finds is the very process that asked it to take over, and it is on its way
// out. There the mutex is not "someone else is running", it is "my predecessor
// has not finished dying yet", so waiting is the whole handoff.
func claimSingleInstance() bool {
	name, err := windows.UTF16PtrFromString(instanceMutexName)
	if err != nil {
		return true
	}
	deadline := time.Now().Add(successorWait)
	for {
		h, cerr := windows.CreateMutex(nil, false, name)
		if cerr == nil {
			instanceMutex = h
			return true
		}
		if cerr != windows.ERROR_ALREADY_EXISTS {
			// Without a usable mutex the safe choice is to start: refusing
			// would make the program unlaunchable for a reason the user cannot
			// see.
			return true
		}
		// The handle is valid but owned by somebody else.
		if h != 0 {
			windows.CloseHandle(h)
		}
		if !waitForPredecessor(deadline) {
			focusExistingWindow()
			return false
		}
	}
}

// waitForPredecessor blocks until the previous instance is gone. It returns
// true when the caller should retry the mutex claim, and false when this launch
// is not a handoff and must raise the existing window instead.
func waitForPredecessor(deadline time.Time) bool {
	pid := successorPID
	if pid <= 0 {
		// A plain double-click: raising the existing window is the right
		// answer, and waiting 20s for a client the user did not ask to replace
		// would look like a hang.
		return false
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		// The predecessor is already gone; its mutex handle died with it, so
		// retrying immediately succeeds.
		return true
	}
	defer windows.CloseHandle(h)
	for {
		event, werr := windows.WaitForSingleObject(h, 100)
		if werr == nil && event == windows.WAIT_OBJECT_0 {
			// Predecessor exited: give the kernel a moment to retire the
			// object, then retry the claim.
			time.Sleep(150 * time.Millisecond)
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// releaseSingleInstance drops our claim before the exit-time disconnect
// cleanup. A successor cannot claim the mutex while we still hold it, and that
// cleanup can take the full 10s timeout — releasing first is what lets the
// elevated copy take over promptly instead of concluding "already running".
//
// The mutex is released when its last handle closes, so CloseHandle is the
// whole operation.
func releaseSingleInstance() {
	if instanceMutex == 0 {
		return
	}
	windows.CloseHandle(instanceMutex)
	instanceMutex = 0
}

// focusExistingWindow brings the running client to the front. It finds the
// window by title; if that fails (a different build, a renamed window) it says
// so instead of exiting silently, which would look like the program refusing to
// start.
func focusExistingWindow() {
	title, _ := windows.UTF16PtrFromString("XEHN VPN Client")
	if hwnd := win.FindWindow(nil, title); hwnd != 0 {
		win.ShowWindow(hwnd, win.SW_RESTORE)
		win.SetForegroundWindow(hwnd)
		return
	}
	text, _ := windows.UTF16PtrFromString("XEHN 已在运行（可能在系统托盘中）。\r\n请在托盘图标上点左键打开窗口。")
	caption, _ := windows.UTF16PtrFromString(productName)
	win.MessageBox(0, text, caption, win.MB_OK|win.MB_ICONINFORMATION)
}
