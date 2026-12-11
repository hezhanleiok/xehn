// Copyright 2019 The Walk Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// +build windows,!walk_use_cgo

package walk

// Local patch: a nested message pump.
//
// A self-drawn modal lives inside the main window instead of being its own
// window, so the code that opens it ("show this dialog and give me the answer")
// has to keep the main window's message queue flowing while it waits. Blocking
// on a channel would freeze the GUI thread and the dialog could never be
// dismissed — the modal would appear and the app would wedge.
//
// PumpUntil runs the same three steps the outer loop runs per message
// (handleKeyDown -> IsDialogMessage -> Translate/Dispatch, then queued
// synchronization callbacks), so painting, input and mw.Synchronize workers all
// behave exactly as they do outside a modal. It returns as soon as stop says so.

import (
	"unsafe"

	"github.com/lxn/win"
)

// PumpUntil dispatches messages on the calling (GUI) thread until stop returns
// true. It must be called from the goroutine that owns the window's message
// queue. Nested calls are fine: this is how a modal is implemented.
func (mw *MainWindow) PumpUntil(stop func() bool) {
	fb := &mw.FormBase
	msg := (*win.MSG)(unsafe.Pointer(win.GlobalAlloc(0, unsafe.Sizeof(win.MSG{}))))
	if msg == nil {
		return
	}
	defer win.GlobalFree(win.HGLOBAL(unsafe.Pointer(msg)))

	for fb.hWnd != 0 {
		if stop() {
			return
		}
		// Drain what is queued right now. PeekMessage returns FALSE on an empty
		// queue, which is the moment to hand control back to the caller's own
		// timing (a caret blink, a 10ms nap) instead of blocking forever.
		if !win.PeekMessage(msg, 0, 0, 0, win.PM_REMOVE) {
			fb.group.RunSynchronized()
			return
		}
		if msg.Message == win.WM_QUIT {
			return
		}
		switch msg.Message {
		case win.WM_KEYDOWN:
			if fb.handleKeyDown(msg) {
				fb.group.RunSynchronized()
				continue
			}
		}
		if !win.IsDialogMessage(fb.hWnd, msg) {
			win.TranslateMessage(msg)
			win.DispatchMessage(msg)
		}
		fb.group.RunSynchronized()
	}
}
