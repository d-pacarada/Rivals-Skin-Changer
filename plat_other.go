//go:build !windows

package main

import (
	"fmt"
	"os/exec"
)

func hideWindow(c *exec.Cmd) {}
func openPath(p string)      { fmt.Println("open:", p) }
func picturesDir() string    { return "" }
func gameRunning() bool      { return false }
func fatal(msg string)       { fmt.Println("FATAL:", msg) }
func runWindow(url string) {
	fmt.Println("UI at", url)
	select {}
}
