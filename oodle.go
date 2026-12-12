package main

// oodleDirs are the folders searched for oo2core_9_win64.dll (retoc downloads it
// next to retoc.exe the first time it needs it).
var oodleDirs []string

// Tests can stand in for Oodle with these.
var (
	oodleHook         func(src []byte, rawLen int) ([]byte, error)
	oodleCompressHook func(raw []byte) ([]byte, error)
)
