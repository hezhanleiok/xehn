//go:build windows

package main

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/win"
	"golang.org/x/sys/windows"
)

// SHELLEXECUTEINFOW and ShellExecuteExW. A UAC relaunch needs the child's
// process handle, which plain ShellExecute cannot give, so the Ex form is
// loaded directly instead of pulling the whole shell package in.
const seeMaskNocloseProcess = 0x40

var (
	shell32DLL      = syscall.NewLazyDLL("shell32.dll")
	shellExecuteExW = shell32DLL.NewProc("ShellExecuteExW")
)

type shellExecuteInfoW struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	hInstApp     uintptr
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    uintptr
	dwHotKey     uint32
	hIcon        uintptr
	hProcess     uintptr
}

// relaunchElevated starts a second copy of this program behind a UAC prompt.
// TUN capture is the only feature that needs administrator rights, and asking
// the user to close the window, find the exe and pick "run as administrator"
// is the kind of friction that makes people think the client is broken.
//
// The new copy is told which pid it replaces (-successor-pid): the single
// instance mutex is still held by this process, so without that hint the
// successor concludes "already running" and exits. The caller quits right
// after, and its exit path calls releaseSingleInstance() before the slow
// disconnect cleanup, so the successor's wait is tens of milliseconds, not
// seconds.
//
// A nil error means the successor is confirmed running, and the caller may
// quit. A non-nil error means it never got off the ground (UAC declined, or it
// died during startup) — the caller must STAY ALIVE, because quitting into a
// dismissed prompt leaves the user with no window at all.
func relaunchElevated() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	verb, err := windows.UTF16PtrFromString("runas")
	if err != nil {
		return err
	}
	file, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return err
	}
	params, err := windows.UTF16PtrFromString(fmt.Sprintf("-successor-pid=%d", os.Getpid()))
	if err != nil {
		return err
	}
	sei := shellExecuteInfoW{
		cbSize: uint32(unsafe.Sizeof(shellExecuteInfoW{})),
		// NOCLOSEPROCESS yields the child's process handle: the only way to
		// tell "the elevated copy is running" from "UAC was cancelled and
		// ShellExecute still answered true".
		fMask:        seeMaskNocloseProcess,
		lpVerb:       verb,
		lpFile:       file,
		lpParameters: params,
		nShow:        win.SW_SHOWNORMAL,
	}
	r1, _, callErr := shellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r1 == 0 {
		return fmt.Errorf("UAC 被取消或无法启动: %v", callErr)
	}
	if sei.hProcess == 0 {
		return fmt.Errorf("无法确认提权副本已启动")
	}
	defer windows.CloseHandle(windows.Handle(sei.hProcess))
	// Let it prove it is alive instead of exiting during its own startup
	// (mutex handoff, missing core, instant crash). A process that is still
	// running after this window is the successor we are handing over to.
	event, werr := windows.WaitForSingleObject(windows.Handle(sei.hProcess), uint32((3 * time.Second).Milliseconds()))
	if werr == nil && event == windows.WAIT_OBJECT_0 {
		var code uint32
		_ = windows.GetExitCodeProcess(windows.Handle(sei.hProcess), &code)
		return fmt.Errorf("提权副本启动后立即退出（退出码 %d）", code)
	}
	return nil
}
