package main

// Game updates. While Steam (or another launcher) updates the game, its files change under
// the app: a swap built then reads half-updated files, and a file the app has open can make
// Steam's update fail. So, like a running game, an update holds every change to mods and
// swaps, and nothing is rebuilt until it is done; then the swaps it made out of date are
// rebuilt on their own (maybeReconcile).

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// gameSettle: game files changed this recently may still be being written.
const gameSettle = 2 * time.Minute

// Steam's app states (appmanifest StateFlags) while an update waits, runs or is paused.
const steamUpdating = 2 | 256 | 512 | 1024 | 65536 | 131072 | 262144 | 524288 | 1048576 | 2097152 | 4194304 | 8388608

var (
	acfInstallDir = regexp.MustCompile(`(?i)"installdir"\s+"([^"]*)"`)
	acfState      = regexp.MustCompile(`(?i)"StateFlags"\s+"(\d+)"`)
)

// gameUpdate says why the game's files aren't settled: "" when they are.
func gameUpdate(paks string) string {
	if paks == "" {
		return ""
	}
	if steamUpdateState(paks)&steamUpdating != 0 {
		return "Steam is updating Marvel Rivals"
	}
	ents, err := os.ReadDir(paks)
	if err != nil {
		return ""
	}
	now := time.Now()
	for _, e := range ents {
		n := strings.ToLower(e.Name())
		if e.IsDir() || !(strings.HasSuffix(n, ".pak") || strings.HasSuffix(n, ".utoc") || strings.HasSuffix(n, ".ucas") || strings.HasSuffix(n, ".sig")) {
			continue
		}
		if info, err := e.Info(); err == nil {
			if d := now.Sub(info.ModTime()); d >= 0 && d < gameSettle {
				return "The game's files are being updated"
			}
		}
	}
	return ""
}

// steamUpdateState is the StateFlags of the Steam manifest of the game paks is in (0: not
// installed by Steam, or no manifest found).
func steamUpdateState(paks string) int {
	if s := acfState.FindSubmatch(steamManifest(paks)); s != nil {
		n, _ := strconv.Atoi(string(s[1]))
		return n
	}
	return 0
}

var acfBuildID = regexp.MustCompile(`"buildid"\s+"(\d+)"`)

// steamBuildID is the game's Steam build number ("" when not installed by Steam).
func steamBuildID(paks string) string {
	if m := acfBuildID.FindSubmatch(steamManifest(paks)); m != nil {
		return string(m[1])
	}
	return ""
}

// steamManifest is the Steam manifest (appmanifest_*.acf) of the game paks is in.
func steamManifest(paks string) []byte {
	dir, common := filepath.Clean(paks), ""
	for i := 0; i < 10; i++ {
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		if strings.EqualFold(filepath.Base(parent), "common") && strings.EqualFold(filepath.Base(filepath.Dir(parent)), "steamapps") {
			common = filepath.Base(dir)
			dir = filepath.Dir(parent)
			break
		}
		dir = parent
	}
	if common == "" {
		return nil
	}
	acfs, _ := filepath.Glob(filepath.Join(dir, "appmanifest_*.acf"))
	for _, f := range acfs {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if m := acfInstallDir.FindSubmatch(b); m != nil && strings.EqualFold(string(m[1]), common) {
			return b
		}
	}
	return nil
}

// gameUpdating is gameUpdate for the game folder in use, checked at most every 2 s.
var gameUpdating = func() func() string {
	var mu sync.Mutex
	var at time.Time
	var last string
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(at) > 2*time.Second {
			last, at = gameUpdate(snapshot().Paks), time.Now()
		}
		return last
	}
}()
