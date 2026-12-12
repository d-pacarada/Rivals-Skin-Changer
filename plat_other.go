//go:build !windows

package main

import (
	"fmt"
	"os/exec"
	"runtime"
)

func hideWindow(c *exec.Cmd) {}
func openPath(p string)      { fmt.Println("open:", p) }
func picturesDir() string    { return "" }
func gameRunning() bool      { return false }
func osVersion() string      { return runtime.GOOS }
func fatal(msg string)       { fmt.Println("FATAL:", msg) }
func runWindow(url string) {
	fmt.Println("UI at", url)
	select {}
}
