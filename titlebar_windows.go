//go:build windows

package main

// A custom title bar: the window keeps its normal frame (resizing at the edges, snapping,
// shadow, rounded corners) but Windows no longer draws the caption. The app's header takes
// its place: the page calls rscWin to drag, resize from the top edge, and for the
// minimize, maximize and close buttons.

import (
	"syscall"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

var (
	dwmapi                 = windows.NewLazySystemDLL("dwmapi.dll")
	dwmSetWindowAttribute  = dwmapi.NewProc("DwmSetWindowAttribute")
	setWindowLongPtrW      = user32.NewProc("SetWindowLongPtrW")
	callWindowProcW        = user32.NewProc("CallWindowProcW")
	setWindowPos           = user32.NewProc("SetWindowPos")
	isZoomed               = user32.NewProc("IsZoomed")
	showWindow             = user32.NewProc("ShowWindow")
	postMessageW           = user32.NewProc("PostMessageW")
	releaseCapture         = user32.NewProc("ReleaseCapture")
	getDpiForWindow        = user32.NewProc("GetDpiForWindow")
	getSystemMetricsForDpi = user32.NewProc("GetSystemMetricsForDpi")
	getSystemMetrics       = user32.NewProc("GetSystemMetrics")
)

const (
	wmSize        = 0x0005
	wmClose       = 0x0010
	wmNcCalcSize  = 0x0083
	wmNcLButtonDn = 0x00A1
	htCaption     = 2
	htTop         = 12
	htTopLeft     = 13
	htTopRight    = 14
	sizeRestored  = 0
	sizeMaximized = 2
	swMaximize    = 3
	swMinimize    = 6
	swRestore     = 9
	gwlpWndProc   = ^uintptr(3) // -4
)

type rect struct{ Left, Top, Right, Bottom int32 }

type ncCalcSizeParams struct {
	Rgrc  [3]rect
	Lppos uintptr
}

var (
	tbHwnd      uintptr
	tbOrigProc  uintptr
	tbView      webview2.WebView
	tbMaximized = -1
)

func zoomed(hwnd uintptr) bool {
	r, _, _ := isZoomed.Call(hwnd)
	return r != 0
}

// frameHeight is the resize frame Windows puts above a maximized window's client area,
// off the top of the screen.
func frameHeight(hwnd uintptr) int32 {
	const smCyFrame, smCxPaddedBorder = 33, 92
	if getDpiForWindow.Find() == nil && getSystemMetricsForDpi.Find() == nil {
		dpi, _, _ := getDpiForWindow.Call(hwnd)
		f, _, _ := getSystemMetricsForDpi.Call(smCyFrame, dpi)
		p, _, _ := getSystemMetricsForDpi.Call(smCxPaddedBorder, dpi)
		return int32(f + p)
	}
	f, _, _ := getSystemMetrics.Call(smCyFrame)
	p, _, _ := getSystemMetrics.Call(smCxPaddedBorder)
	return int32(f + p)
}

func titleBarProc(hwnd, msg, wparam, lparam uintptr) uintptr {
	if trayProc(msg, wparam, lparam) {
		return 0
	}
	switch msg {
	case wmNcCalcSize:
		if wparam != 0 {
			// let Windows work out the frame, then give the caption's space to the page
			p := *(**ncCalcSizeParams)(unsafe.Pointer(&lparam))
			top := p.Rgrc[0].Top
			callWindowProcW.Call(tbOrigProc, hwnd, msg, wparam, lparam)
			p.Rgrc[0].Top = top
			if zoomed(hwnd) {
				p.Rgrc[0].Top += frameHeight(hwnd)
			}
			return 0
		}
	case wmSize:
		r, _, _ := callWindowProcW.Call(tbOrigProc, hwnd, msg, wparam, lparam)
		if wparam == sizeMaximized || wparam == sizeRestored {
			m := 0
			if wparam == sizeMaximized {
				m = 1
			}
			if m != tbMaximized && tbView != nil {
				tbMaximized = m
				state := "false"
				if m == 1 {
					state = "true"
				}
				tbView.Eval("window.__rscWin && window.__rscWin(" + state + ")")
			}
		}
		return r
	}
	r, _, _ := callWindowProcW.Call(tbOrigProc, hwnd, msg, wparam, lparam)
	return r
}

// useCustomTitleBar hides the Windows caption and lets the page act as the title bar.
func useCustomTitleBar(w webview2.WebView) {
	hwnd := uintptr(w.Window())
	if hwnd == 0 {
		return
	}
	tbHwnd, tbView = hwnd, w
	// a quiet border and dark system menus instead of the Windows accent colour
	if dwmSetWindowAttribute.Find() == nil {
		const dwmwaUseImmersiveDarkMode, dwmwaBorderColor = 20, 34
		on := uint32(1)
		dwmSetWindowAttribute.Call(hwnd, dwmwaUseImmersiveDarkMode, uintptr(unsafe.Pointer(&on)), 4)
		border := uint32(0x00333333) // COLORREF, #333333
		dwmSetWindowAttribute.Call(hwnd, dwmwaBorderColor, uintptr(unsafe.Pointer(&border)), 4)
	}
	tbOrigProc, _, _ = setWindowLongPtrW.Call(hwnd, gwlpWndProc, syscall.NewCallback(titleBarProc))
	const swpNoSize, swpNoMove, swpNoZOrder, swpFrameChanged = 0x1, 0x2, 0x4, 0x20
	setWindowPos.Call(hwnd, 0, 0, 0, 0, 0, swpNoSize|swpNoMove|swpNoZOrder|swpFrameChanged)

	_ = w.Bind("rscWin", func(action string) bool {
		switch action {
		case "drag", "resize:top", "resize:topleft", "resize:topright":
			hit := uintptr(htCaption)
			switch action {
			case "resize:top":
				hit = htTop
			case "resize:topleft":
				hit = htTopLeft
			case "resize:topright":
				hit = htTopRight
			}
			if hit != htCaption && zoomed(hwnd) {
				break
			}
			releaseCapture.Call()
			postMessageW.Call(hwnd, wmNcLButtonDn, hit, 0)
		case "min":
			showWindow.Call(hwnd, swMinimize)
		case "max":
			if zoomed(hwnd) {
				showWindow.Call(hwnd, swRestore)
			} else {
				showWindow.Call(hwnd, swMaximize)
			}
		case "close":
			postMessageW.Call(hwnd, wmClose, 0, 0)
		}
		return zoomed(hwnd)
	})
}
