// Copyright 2010 The Walk Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build windows
// +build windows

package walk

import (
	"unsafe"

	"github.com/lxn/win"
)

const customWidgetWindowClass = `\o/ Walk_CustomWidget_Class \o/`

func init() {
	AppendToWalkInit(func() {
		MustRegisterWindowClass(customWidgetWindowClass)
	})
}

// PaintFunc paints custom widget content. updateBounds is specified in 1/96" or native pixels.
type PaintFunc func(canvas *Canvas, updateBounds Rectangle) error

type PaintMode int

const (
	PaintNormal   PaintMode = iota // erase background before PaintFunc
	PaintNoErase                   // PaintFunc clears background, single buffered
	PaintBuffered                  // PaintFunc clears background, double buffered
)

type CustomWidget struct {
	WidgetBase
	paint               PaintFunc // in 1/96" units
	paintPixels         PaintFunc // in native pixels
	invalidatesOnResize bool
	paintMode           PaintMode
	charFunc            func(rune)

	// Cached double-buffer surface: a compatible DC and its bitmap, rebuilt
	// only when the widget's size changes. See bufferedPaint.
	bufDC      win.HDC
	bufBMP     win.HBITMAP
	bufW, bufH int32
}

// SetCharFunc installs a handler for WM_CHAR: the translated character stream
// a custom-drawn text field needs. KeyDown alone cannot type — it carries virtual
// key codes, not the composed rune (and no IME result at all). This is a local
// patch to the vendored walk; the upstream widget has no text input story.
func (cw *CustomWidget) SetCharFunc(f func(rune)) { cw.charFunc = f }

// NewCustomWidget creates and initializes a new custom draw widget.
//
// Deprecated: PaintFunc is taking updateBounds parameter at 96dpi for backward compatibility with
// clients. On high-DPI displays this is too sparse and may incur a thin unpainted edge around
// control due to rounding errors. Newer applications should use NewCustomWidgetPixels.
func NewCustomWidget(parent Container, style uint, paint PaintFunc) (*CustomWidget, error) {
	cw := &CustomWidget{paint: paint}
	err := cw.init(parent, style)
	if err != nil {
		return nil, err
	}

	return cw, nil
}

// NewCustomWidgetPixels creates and initializes a new custom draw widget.
func NewCustomWidgetPixels(parent Container, style uint, paintPixels PaintFunc) (*CustomWidget, error) {
	cw := &CustomWidget{paintPixels: paintPixels}
	err := cw.init(parent, style)
	if err != nil {
		return nil, err
	}

	return cw, nil
}

func (cw *CustomWidget) init(parent Container, style uint) error {
	if err := InitWidget(
		cw,
		parent,
		customWidgetWindowClass,
		win.WS_VISIBLE|uint32(style),
		0); err != nil {
		return err
	}

	return nil
}

// deprecated, use PaintMode
func (cw *CustomWidget) ClearsBackground() bool {
	return cw.paintMode != PaintNormal
}

// deprecated, use SetPaintMode
func (cw *CustomWidget) SetClearsBackground(value bool) {
	if value != cw.ClearsBackground() {
		if value {
			cw.paintMode = PaintNormal
		} else {
			cw.paintMode = PaintNoErase
		}
	}
}

func (cw *CustomWidget) InvalidatesOnResize() bool {
	return cw.invalidatesOnResize
}

func (cw *CustomWidget) SetInvalidatesOnResize(value bool) {
	cw.invalidatesOnResize = value
}

func (cw *CustomWidget) PaintMode() PaintMode {
	return cw.paintMode
}

func (cw *CustomWidget) SetPaintMode(value PaintMode) {
	cw.paintMode = value
}

func (cw *CustomWidget) WndProc(hwnd win.HWND, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case win.WM_PAINT:
		if cw.paint == nil && cw.paintPixels == nil {
			newError("paint(Pixels) func is nil")
			break
		}

		var ps win.PAINTSTRUCT

		var hdc win.HDC
		if wParam == 0 {
			hdc = win.BeginPaint(cw.hWnd, &ps)
		} else {
			hdc = win.HDC(wParam)
		}
		if hdc == 0 {
			newError("BeginPaint failed")
			break
		}
		defer func() {
			if wParam == 0 {
				win.EndPaint(cw.hWnd, &ps)
			}
		}()

		canvas, err := newCanvasFromHDC(hdc)
		if err != nil {
			newError("newCanvasFromHDC failed")
			break
		}
		defer canvas.Dispose()

		bounds := rectangleFromRECT(ps.RcPaint)
		if cw.paintMode == PaintBuffered {
			err = cw.bufferedPaint(canvas, bounds)
		} else if cw.paintPixels != nil {
			err = cw.paintPixels(canvas, bounds)
		} else {
			err = cw.paint(canvas, RectangleTo96DPI(bounds, cw.DPI()))
		}

		if err != nil {
			newError("paint failed")
			break
		}

		return 0

	case win.WM_ERASEBKGND:
		if cw.paintMode != PaintNormal {
			return 1
		}

	case win.WM_DESTROY:
		cw.releaseBuffer()

	case win.WM_PRINTCLIENT:
		win.SendMessage(hwnd, win.WM_PAINT, wParam, lParam)

	case win.WM_WINDOWPOSCHANGED:
		wp := (*win.WINDOWPOS)(unsafe.Pointer(lParam))

		if wp.Flags&win.SWP_NOSIZE != 0 {
			break
		}

		if cw.invalidatesOnResize {
			cw.Invalidate()
		}

	case win.WM_CHAR:
		if cw.charFunc != nil {
			if r := rune(wParam); r >= 32 && r != 127 {
				cw.charFunc(r)
				return 0
			}
		}

	case win.WM_GETDLGCODE:
		// Claim every key. The main loop calls IsDialogMessage, which otherwise
		// steals Tab / Enter / Esc for focus navigation and for the dialog's own
		// default button — the exact keys a self-drawn modal needs to handle.
		if cw.charFunc != nil {
			return win.DLGC_WANTALLKEYS
		}
	}

	return cw.WidgetBase.WndProc(hwnd, msg, wParam, lParam)
}

// bufferedPaint draws widget on a memory buffer. updateBounds are in native pixels.
//
// XEHN patch: the DC and its compatible bitmap are CACHED, not rebuilt per
// frame. Creating a 2050x1146 compatible bitmap costs ~9 MB of allocation and
// 20-40 ms of zeroing; doing that on every WM_PAINT is why a single frame was
// logged at 316 ms and why clicks queued behind frames. Both are recreated only
// when the surface size changes, and released by releaseBuffer on WM_DESTROY.
func (cw *CustomWidget) bufferedPaint(canvas *Canvas, updateBounds Rectangle) error {
	w, h := int32(updateBounds.Width), int32(updateBounds.Height)
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	// The cached surface must cover the whole widget, not just this frame's
	// dirty rectangle: a partial-buffer would clip anything drawn outside it.
	full := cw.BoundsPixels()
	fw, fh := int32(full.Width), int32(full.Height)
	if fw < w {
		fw = w
	}
	if fh < h {
		fh = h
	}

	if cw.bufDC == 0 || cw.bufBMP == 0 || cw.bufW != fw || cw.bufH != fh {
		cw.releaseBuffer()
		hdc := win.CreateCompatibleDC(canvas.hdc)
		if hdc == 0 {
			return newError("CreateCompatibleDC failed")
		}
		hbmp := win.CreateCompatibleBitmap(canvas.hdc, fw, fh)
		if hbmp == 0 {
			win.DeleteDC(hdc)
			return lastError("CreateCompatibleBitmap failed")
		}
		cw.bufDC, cw.bufBMP, cw.bufW, cw.bufH = hdc, hbmp, fw, fh
	}

	buffered := Canvas{hdc: cw.bufDC, doNotDispose: true}
	if _, err := buffered.init(); err != nil {
		return err
	}
	// XEHN patch: the buffered canvas is reused each frame, so any metafile
	// MeasureTextPixels lazily creates on it (measureTextMetafile) must be
	// released — one enhanced metafile (GDI handle + memory) per repaint until
	// the process hit its 10000-handle quota and all drawing failed. Dispose
	// releases that metafile; doNotDispose keeps the DC, which is now cached.
	defer buffered.Dispose()

	oldbmp := win.SelectObject(buffered.hdc, win.HGDIOBJ(cw.bufBMP))
	if oldbmp == 0 {
		return newError("SelectObject failed")
	}
	defer win.SelectObject(buffered.hdc, oldbmp)

	win.SetViewportOrgEx(buffered.hdc, -int32(updateBounds.X), -int32(updateBounds.Y), nil)
	win.SetBrushOrgEx(buffered.hdc, -int32(updateBounds.X), -int32(updateBounds.Y), nil)

	var savedDC int32
	if w < fw || h < fh {
		savedDC = win.SaveDC(buffered.hdc)
		win.IntersectClipRect(buffered.hdc, int32(updateBounds.X), int32(updateBounds.Y), int32(updateBounds.X)+w, int32(updateBounds.Y)+h)
	}

	var err error
	if cw.paintPixels != nil {
		err = cw.paintPixels(&buffered, updateBounds)
	} else {
		err = cw.paint(&buffered, RectangleTo96DPI(updateBounds, cw.DPI()))
	}

	if savedDC != 0 {
		win.RestoreDC(buffered.hdc, savedDC)
	}

	if !win.BitBlt(canvas.hdc,
		int32(updateBounds.X), int32(updateBounds.Y), w, h,
		buffered.hdc,
		int32(updateBounds.X), int32(updateBounds.Y), win.SRCCOPY) {
		return lastError("buffered BitBlt failed")
	}

	return err
}

// releaseBuffer frees the cached paint surface. Called on size change (to
// rebuild) and on WM_DESTROY (to return the handles).
func (cw *CustomWidget) releaseBuffer() {
	if cw.bufDC != 0 {
		win.DeleteDC(cw.bufDC)
		cw.bufDC = 0
	}
	if cw.bufBMP != 0 {
		win.DeleteObject(win.HGDIOBJ(cw.bufBMP))
		cw.bufBMP = 0
	}
	cw.bufW, cw.bufH = 0, 0
}

func (*CustomWidget) CreateLayoutItem(ctx *LayoutContext) LayoutItem {
	return NewGreedyLayoutItem()
}
