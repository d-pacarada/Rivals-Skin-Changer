//go:build windows

package main

import (
	"os"
	"strings"

	"golang.org/x/sys/windows/registry"
)

var (
	allowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
	setForegroundWindow      = user32.NewProc("SetForegroundWindow")
	isIconic                 = user32.NewProc("IsIconic")
)

// allowForeground lets the running app (pid) come to the front when a link is handed to it.
func allowForeground(pid int) {
	if pid > 0 {
		allowSetForegroundWindow.Call(uintptr(pid))
	}
}

// focusWindow brings the app's window to the front (restored if minimised).
func focusWindow() {
	if tbHwnd == 0 {
		return
	}
	if tray.shown { // hidden while the game runs
		postMessageW.Call(tbHwnd, wmTrayOpen, 0, 0)
		return
	}
	if r, _, _ := isIconic.Call(tbHwnd); r != 0 {
		showWindow.Call(tbHwnd, 9) // SW_RESTORE
	}
	setForegroundWindow.Call(tbHwnd)
}

const nxmKey = `Software\Classes\nxm`

func nxmCommand() string {
	exe, _ := os.Executable()
	return `"` + exe + `" "%1"`
}

// nxmHandler says who opens nxm:// links: "on" (this app), "other" (with its command) or
// "" (nobody).
func nxmHandler() (string, string) {
	k, err := registry.OpenKey(registry.CURRENT_USER, nxmKey+`\shell\open\command`, registry.QUERY_VALUE)
	if err != nil {
		return "", ""
	}
	defer k.Close()
	v, _, err := k.GetStringValue("")
	if err != nil || strings.TrimSpace(v) == "" {
		return "", ""
	}
	if strings.EqualFold(v, nxmCommand()) {
		return "on", v
	}
	return "other", v
}

// setNXMHandler makes this app open nxm:// links (for the user only), or gives them back to
// the command that had them before (restore), or to nobody.
func setNXMHandler(on bool, restore string) error {
	cmd := restore
	if on {
		cmd = nxmCommand()
	}
	if cmd == "" {
		for _, p := range []string{`\shell\open\command`, `\shell\open`, `\shell`, `\DefaultIcon`, ``} {
			if err := registry.DeleteKey(registry.CURRENT_USER, nxmKey+p); err != nil && err != registry.ErrNotExist && !strings.Contains(err.Error(), "cannot find") {
				return err
			}
		}
		return nil
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, nxmKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	_ = k.SetStringValue("", "URL:NXM Protocol")
	_ = k.SetStringValue("URL Protocol", "")
	k.Close()
	c, _, err := registry.CreateKey(registry.CURRENT_USER, nxmKey+`\shell\open\command`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer c.Close()
	return c.SetStringValue("", cmd)
}
