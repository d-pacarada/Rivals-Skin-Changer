//go:build !windows

package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
)

// oodleDecompress is only available on Windows, where the game's Oodle DLL runs.
// For development elsewhere, RSC_OODLE_PY can name a helper script that decompresses
// stdin to stdout (raw length as its argument).
func oodleDecompress(src []byte, rawLen int) ([]byte, error) {
	if oodleHook != nil {
		return oodleHook(src, rawLen)
	}
	if py := os.Getenv("RSC_OODLE_PY"); py != "" {
		cmd := exec.Command("python3", py, strconv.Itoa(rawLen))
		cmd.Stdin = bytes.NewReader(src)
		return cmd.Output()
	}
	return nil, errors.New("Oodle is only available on Windows")
}

func oodleCompress(raw []byte) ([]byte, error) {
	if oodleCompressHook != nil {
		return oodleCompressHook(raw)
	}
	return nil, errors.New("Oodle is only available on Windows")
}
