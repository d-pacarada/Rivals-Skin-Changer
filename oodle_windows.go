//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	oodleOnce     sync.Once
	oodleProc     *windows.Proc
	oodleCompProc *windows.Proc
	oodleErr      error
)

func loadOodle() {
	dirs := append([]string{}, oodleDirs...)
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	for _, d := range dirs {
		p := filepath.Join(d, "oo2core_9_win64.dll")
		if _, err := os.Stat(p); err != nil {
			continue
		}
		dll, err := windows.LoadDLL(p)
		if err != nil {
			continue
		}
		if oodleProc, err = dll.FindProc("OodleLZ_Decompress"); err == nil {
			oodleCompProc, _ = dll.FindProc("OodleLZ_Compress")
			return
		}
	}
	oodleErr = errors.New("oo2core_9_win64.dll was not found next to retoc.exe; run retoc once so it downloads it")
}

func oodleDecompress(src []byte, rawLen int) ([]byte, error) {
	if oodleHook != nil {
		return oodleHook(src, rawLen)
	}
	oodleOnce.Do(loadOodle)
	if oodleErr != nil {
		return nil, oodleErr
	}
	if len(src) == 0 || rawLen <= 0 {
		return nil, errors.New("empty Oodle block")
	}
	out := make([]byte, rawLen)
	r, _, _ := oodleProc.Call(
		uintptr(unsafe.Pointer(&src[0])), uintptr(len(src)),
		uintptr(unsafe.Pointer(&out[0])), uintptr(rawLen),
		1, 0, 0, // fuzz safe, no CRC check, quiet
		0, 0, 0, 0, 0, 0,
		3, // unthreaded
	)
	if int(r) != rawLen {
		return nil, errors.New("Oodle could not decompress a block")
	}
	return out, nil
}

// oodleCompress compresses with Kraken at level Optimal1, as Unreal packs its own files.
func oodleCompress(raw []byte) ([]byte, error) {
	if oodleCompressHook != nil {
		return oodleCompressHook(raw)
	}
	oodleOnce.Do(loadOodle)
	if oodleErr != nil {
		return nil, oodleErr
	}
	if oodleCompProc == nil {
		return nil, errors.New("this Oodle DLL can't compress")
	}
	if len(raw) == 0 {
		return nil, errors.New("empty block")
	}
	out := make([]byte, len(raw)+len(raw)/8+4096)
	r, _, _ := oodleCompProc.Call(
		8, // Kraken
		uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw)),
		uintptr(unsafe.Pointer(&out[0])),
		5, // Optimal1
		0, 0, 0, 0, 0,
	)
	n := int(int64(r))
	if n <= 0 || n > len(out) {
		return nil, errors.New("Oodle could not compress a block")
	}
	return out[:n], nil
}
