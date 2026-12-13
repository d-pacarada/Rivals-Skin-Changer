//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
)

func hideWindow(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

// picturesDir is the user's Pictures folder (wherever they moved it).
func picturesDir() string {
	if p, err := windows.KnownFolderPath(windows.FOLDERID_Pictures, 0); err == nil && p != "" {
		return p
	}
	return ""
}

// osVersion names the Windows version for the log ("Windows 10.0.26100").
func osVersion() string {
	v := windows.RtlGetVersion()
	return fmt.Sprintf("Windows %d.%d.%d", v.MajorVersion, v.MinorVersion, v.BuildNumber)
}

func openPath(p string) {
	verb, _ := windows.UTF16PtrFromString("open")
	file, _ := windows.UTF16PtrFromString(p)
	_ = windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
}

func gameRunning() bool {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(snap)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		name := strings.ToLower(windows.UTF16ToString(pe.ExeFile[:]))
		if strings.HasPrefix(name, "marvel-win64") || name == "marvelrivals.exe" || name == "marvel.exe" {
			return true
		}
	}
	return false
}

var (
	user32      = windows.NewLazySystemDLL("user32.dll")
	messageBoxW = user32.NewProc("MessageBoxW")
)

func msgBox(text string, flags uintptr) int {
	t, _ := windows.UTF16PtrFromString(text)
	c, _ := windows.UTF16PtrFromString("Rivals Skin Changer")
	r, _, _ := messageBoxW.Call(0, uintptr(unsafe.Pointer(t)), uintptr(unsafe.Pointer(c)), flags)
	return int(r)
}

func fatal(msg string) { msgBox(msg, 0x10) }

func runWindow(url string) {
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		DataPath:  dataDir + `\webview`,
		WindowOptions: webview2.WindowOptions{
			Title:  "Rivals Skin Changer",
			Width:  1320,
			Height: 860,
			Center: true,
			IconId: 1, // the app icon, from rsrc_windows_amd64.syso
		},
	})
	if w == nil {
		// WebView2 runtime missing (rare on Windows 10/11): offer the default browser instead
		if msgBox("Rivals Skin Changer needs the Microsoft Edge WebView2 Runtime, which is missing on this PC.\n\nInstall it from Microsoft (search \"WebView2 Runtime\").\n\nOpen the app in your browser for now?", 0x24) == 6 {
			openPath(url)
			select {}
		}
		return
	}
	defer w.Destroy()
	w.SetSize(1100, 700, webview2.HintMin)
	useCustomTitleBar(w)
	startTray(uintptr(w.Window()))
	defer hideTrayIcon()
	w.Navigate(url)
	w.Run()
}
