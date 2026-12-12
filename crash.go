package main

// The crash helper: when the game crashes, Unreal writes a report folder under
// %LOCALAPPDATA%\Marvel\Saved\Crashes (UECC-Windows-…) whose CrashContext.runtime-xml
// holds the error. Errors loading a file name its package (/Game/…); the mod or swap that
// ships that package is the likely cause.

import (
	"html"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	crashMsgRe = regexp.MustCompile(`(?s)<ErrorMessage>(.*?)</ErrorMessage>`)
	crashPkgRe = regexp.MustCompile(`/Game/[^\s()\[\].:,;"'<>]+`)
)

// CrashInfo is the newest crash report and the mods it points at.
type CrashInfo struct {
	ID       string         `json:"id"` // its folder and time: what "seen" remembers
	Time     time.Time      `json:"time"`
	Message  string         `json:"message"`
	Packages []string       `json:"packages"`
	Suspects []CrashSuspect `json:"suspects"`
}

type CrashSuspect struct {
	Key     string `json:"key"`
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	SwapID  string `json:"swapId,omitempty"`
	Since   bool   `json:"since,omitempty"` // rebuilt or updated after the crash: likely fixed
}

func crashesDir() string {
	if d := os.Getenv("RSC_CRASHES"); d != "" {
		return d
	}
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		return ""
	}
	return filepath.Join(base, "Marvel", "Saved", "Crashes")
}

// gamePackages turns a mod's file paths (../../../Marvel/Content/Marvel/X.uasset) into
// the packages the game names (/Game/Marvel/X).
func gamePackages(paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		p = filepath.ToSlash(p)
		i := strings.Index(p, "Marvel/Content/")
		if i < 0 || !strings.HasSuffix(p, ".uasset") && !strings.HasSuffix(p, ".umap") {
			continue
		}
		pk := "/Game/" + strings.TrimSuffix(p[i+len("Marvel/Content/"):], path.Ext(p))
		if !seen[pk] {
			seen[pk] = true
			out = append(out, pk)
		}
	}
	return out
}

var crashCache struct {
	sync.Mutex
	stamp string // newest report's path and time
	info  *CrashInfo
}

// latestCrash reads the newest crash report, or nil.
func latestCrash() *CrashInfo {
	dir := crashesDir()
	if dir == "" {
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var best string
	var bestT time.Time
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		f := filepath.Join(dir, e.Name(), "CrashContext.runtime-xml")
		if fi, err := os.Stat(f); err == nil && fi.ModTime().After(bestT) {
			best, bestT = f, fi.ModTime()
		}
	}
	if best == "" {
		return nil
	}
	stamp := best + "|" + bestT.UTC().Format(time.RFC3339)
	crashCache.Lock()
	if crashCache.stamp == stamp {
		ci := crashCache.info
		crashCache.Unlock()
		return ci
	}
	crashCache.Unlock()
	b, err := os.ReadFile(best)
	if err != nil {
		return nil
	}
	ci := parseCrash(b)
	ci.ID, ci.Time = filepath.Base(filepath.Dir(best))+"|"+bestT.UTC().Format(time.RFC3339), bestT
	crashCache.Lock()
	crashCache.stamp, crashCache.info = stamp, ci
	crashCache.Unlock()
	return ci
}

// parseCrash reads a crash report's error and the packages it names.
func parseCrash(b []byte) *CrashInfo {
	ci := &CrashInfo{}
	if m := crashMsgRe.FindSubmatch(b); m != nil {
		ci.Message = strings.TrimSpace(html.UnescapeString(string(m[1])))
	}
	seen := map[string]bool{}
	for _, p := range crashPkgRe.FindAllString(ci.Message, -1) {
		if !seen[p] {
			seen[p] = true
			ci.Packages = append(ci.Packages, p)
		}
	}
	return ci
}

// crashSuspects lists the mods that ship a package the crash names, enabled ones first.
func crashSuspects(ci *CrashInfo, mods []*Mod, swaps []Swap) []CrashSuspect {
	if ci == nil || len(ci.Packages) == 0 {
		return nil
	}
	want := map[string]bool{}
	for _, p := range ci.Packages {
		want[strings.ToLower(p)] = true
	}
	var out []CrashSuspect
	for _, m := range mods {
		for _, p := range m.pkgs {
			if want[strings.ToLower(p)] {
				s := CrashSuspect{Key: m.Key, Name: m.Name, Enabled: m.Enabled}
				for _, sw := range swaps {
					if sw.ModStem == m.Key {
						s.SwapID = sw.ID
						s.Since = sw.BuiltAt > ci.Time.Unix()
					}
				}
				if s.SwapID == "" && m.utoc != "" {
					if fi, err := os.Stat(m.utoc); err == nil && fi.ModTime().After(ci.Time) {
						s.Since = true // a newer copy of the mod
					}
				}
				out = append(out, s)
				break
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Enabled && !out[j].Enabled })
	return out
}
