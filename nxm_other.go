//go:build !windows

package main

import "errors"

func allowForeground(pid int)          {}
func focusWindow()                     {}
func nxmHandler() (string, string)     { return "", "" }
func setNXMHandler(bool, string) error { return errors.New("only on Windows") }
