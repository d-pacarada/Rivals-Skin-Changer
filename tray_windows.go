//go:build windows

package main

// Out of the way while the game runs: when Marvel Rivals starts, the window hides to an icon
// in the notification area (or minimizes, or stays, as Settings says) and comes back when the
// game closes. The app keeps working while hidden (changes waiting for the game to close,
// Nexus checks). Clicking the icon opens the window; its menu has Open and Quit.

import (
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	shell32              = windows.NewLazySystemDLL("shell32.dll")
	shellNotifyIconW     = shell32.NewProc("Shell_NotifyIconW")
	getModuleHandleW     = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetModuleHandleW")
	loadImageW           = user32.NewProc("LoadImageW")
	createPopupMenu      = user32.NewProc("CreatePopupMenu")
	appendMenuW          = user32.NewProc("AppendMenuW")
	trackPopupMenu       = user32.NewProc("TrackPopupMenu")
	destroyMenu          = user32.NewProc("DestroyMenu")
	getCursorPos         = user32.NewProc("GetCursorPos")
	registerWindowMsgW   = user32.NewProc("RegisterWindowMessageW")
	taskbarCreatedMsg, _ = registerMsg("TaskbarCreated")
)

const (
	wmNull         = 0x0000
	wmLButtonUp    = 0x0202
	wmRButtonUp    = 0x0205
	wmContextMenu  = 0x007B
	wmTray         = 0x8000 + 1 // WM_APP+1: the icon's mouse messages
	wmGameStarted  = 0x8000 + 2
	wmGameStopped  = 0x8000 + 3
	wmTrayOpen     = 0x8000 + 4 // from another thread: open the window from the icon
	swHide         = 0
	swShowNoActive = 4
	swShow         = 5
	nimAdd         = 0
	nimModify      = 1
	nimDelete      = 2
	nifMessage     = 0x01
	nifIcon        = 0x02
	nifTip         = 0x04
	nifInfo        = 0x10
	niifInfo       = 0x01
	niifNoSound    = 0x10
	trayOpen       = 1
	trayQuit       = 2
)

// notifyIconData is NOTIFYICONDATAW (976 bytes on 64-bit Windows).
type notifyIconData struct {
	CbSize           uint32
	HWnd             uintptr
	UID              uint32
	UFlags           uint32
	UCallbackMessage uint32
	HIcon            uintptr
	SzTip            [128]uint16
	DwState          uint32
	DwStateMask      uint32
	SzInfo           [256]uint16
	UVersion         uint32
	SzInfoTitle      [64]uint16
	DwInfoFlags      uint32
	GuidItem         windows.GUID
	HBalloonIcon     uintptr
}

var tray struct {
	hwnd    uintptr
	shown   bool   // the icon is in the notification area
	forGame string // why the window is out of the way: "tray", "min" or ""
}

func registerMsg(name string) (uintptr, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	r, _, _ := registerWindowMsgW.Call(uintptr(unsafe.Pointer(p)))
	return r, nil
}

func trayData(flags uint32) *notifyIconData {
	d := &notifyIconData{HWnd: tray.hwnd, UID: 1, UFlags: flags, UCallbackMessage: wmTray}
	d.CbSize = uint32(unsafe.Sizeof(*d))
	return d
}

func copyUTF16(dst []uint16, s string) {
	u, _ := windows.UTF16FromString(s)
	if len(u) > len(dst) {
		u = append(u[:len(dst)-1], 0)
	}
	copy(dst, u)
}

// showTrayIcon puts the app's icon in the notification area, with a note the first time.
func showTrayIcon(note string) {
	if tray.shown {
		return
	}
	d := trayData(nifMessage | nifIcon | nifTip)
	inst, _, _ := getModuleHandleW.Call(0)
	const imageIcon, lrShared, smCxSmIcon, smCySmIcon = 1, 0x8000, 49, 50
	cx, _, _ := getSystemMetrics.Call(smCxSmIcon)
	cy, _, _ := getSystemMetrics.Call(smCySmIcon)
	d.HIcon, _, _ = loadImageW.Call(inst, 1, imageIcon, cx, cy, lrShared) // resource 1: the app icon
	copyUTF16(d.SzTip[:], "Rivals Skin Changer (click to open)")
	if note != "" {
		d.UFlags |= nifInfo
		d.DwInfoFlags = niifInfo | niifNoSound
		copyUTF16(d.SzInfoTitle[:], "Rivals Skin Changer")
		copyUTF16(d.SzInfo[:], note)
	}
	if r, _, _ := shellNotifyIconW.Call(nimAdd, uintptr(unsafe.Pointer(d))); r != 0 {
		tray.shown = true
	}
}

func hideTrayIcon() {
	if !tray.shown {
		return
	}
	shellNotifyIconW.Call(nimDelete, uintptr(unsafe.Pointer(trayData(0))))
	tray.shown = false
}

// toTray hides the window behind the icon.
func toTray(note string) {
	showTrayIcon(note)
	if tray.shown {
		showWindow.Call(tray.hwnd, swHide)
	} else {
		showWindow.Call(tray.hwnd, swMinimize) // no notification area (rare): minimize instead
	}
}

// fromTray shows the window again; activate brings it to the front.
func fromTray(activate bool) {
	hideTrayIcon()
	if activate {
		showWindow.Call(tray.hwnd, swShow)
		if r, _, _ := isIconic.Call(tray.hwnd); r != 0 {
			showWindow.Call(tray.hwnd, swRestore)
		}
		setForegroundWindow.Call(tray.hwnd)
	} else {
		showWindow.Call(tray.hwnd, swShowNoActive)
	}
	tray.forGame = ""
}

func trayMenu() {
	m, _, _ := createPopupMenu.Call()
	if m == 0 {
		return
	}
	defer destroyMenu.Call(m)
	open, _ := windows.UTF16PtrFromString("Open Rivals Skin Changer")
	quit, _ := windows.UTF16PtrFromString("Quit")
	const mfString, mfSeparator = 0x0, 0x800
	appendMenuW.Call(m, mfString, trayOpen, uintptr(unsafe.Pointer(open)))
	appendMenuW.Call(m, mfSeparator, 0, 0)
	appendMenuW.Call(m, mfString, trayQuit, uintptr(unsafe.Pointer(quit)))
	var pt struct{ X, Y int32 }
	getCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	setForegroundWindow.Call(tray.hwnd) // or the menu won't close when clicking elsewhere
	const tpmRightButton, tpmBottomAlign, tpmReturnCmd = 0x2, 0x20, 0x100
	cmd, _, _ := trackPopupMenu.Call(m, tpmRightButton|tpmBottomAlign|tpmReturnCmd, uintptr(pt.X), uintptr(pt.Y), 0, tray.hwnd, 0)
	postMessageW.Call(tray.hwnd, wmNull, 0, 0)
	switch cmd {
	case trayOpen:
		fromTray(true)
	case trayQuit:
		hideTrayIcon()
		postMessageW.Call(tray.hwnd, wmClose, 0, 0)
	}
}

// trayProc handles the icon's and the game watcher's messages (from the window's own proc).
func trayProc(msg, wparam, lparam uintptr) bool {
	switch {
	case msg == wmTray:
		switch lparam & 0xFFFF {
		case wmLButtonUp:
			fromTray(true)
		case wmRButtonUp, wmContextMenu:
			trayMenu()
		}
		return true
	case msg == wmGameStarted:
		s := snapshot()
		switch s.OnGameStart {
		case "none":
		case "minimize":
			showWindow.Call(tray.hwnd, swMinimize)
			tray.forGame = "min"
			logf("Game started: the app minimized")
		default:
			note := ""
			if !s.TrayTold {
				note = "Rivals Skin Changer is here while you play and keeps working. Click the icon to open it."
				withState(func(s *State) { s.TrayTold = true })
			}
			toTray(note)
			tray.forGame = "tray"
			logf("Game started: the app went to the notification area")
		}
		return true
	case msg == wmTrayOpen:
		fromTray(true)
		return true
	case msg == wmGameStopped:
		if tray.forGame != "" {
			fromTray(false)
			logf("Game closed: the app is back")
		}
		return true
	case taskbarCreatedMsg != 0 && msg == taskbarCreatedMsg:
		if tray.shown { // Explorer restarted: put the icon back
			tray.shown = false
			showTrayIcon("")
		}
		return false
	}
	return false
}

// watchGame tells the window when the game starts and stops.
func watchGame(hwnd uintptr) {
	was := gameRunning()
	for {
		time.Sleep(3 * time.Second)
		now := gameRunning()
		if now == was {
			continue
		}
		was = now
		if now {
			postMessageW.Call(hwnd, wmGameStarted, 0, 0)
		} else {
			postMessageW.Call(hwnd, wmGameStopped, 0, 0)
		}
	}
}

// startTray sets the window up for the icon and starts watching the game.
func startTray(hwnd uintptr) {
	tray.hwnd = hwnd
	go watchGame(hwnd)
}
