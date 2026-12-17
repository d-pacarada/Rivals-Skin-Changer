package main

// The crash helper: when the game crashes, Unreal writes a report folder under
// %LOCALAPPDATA%\Marvel\Saved\Crashes (UECC-Windows-…) whose CrashContext.runtime-xml
// holds the error. Errors loading a file name its package (/Game/…); the mod or swap that
// ships that package is the likely cause. When none does, the file is the game's own, and
// the cause is usually a mod that changed something it builds on (such as the effect
// another skin's effect is built on): those packages are read from the game and matched.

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
	Via     string `json:"via,omitempty"`   // the file it changes that the crashing file builds on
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
// When none does, deps (the packages each crash package builds on, crashBuildsOn) point
// at the mods that ship one of those instead.
func crashSuspects(ci *CrashInfo, mods []*Mod, swaps []Swap, deps map[string][]string) []CrashSuspect {
	if ci == nil || len(ci.Packages) == 0 {
		return nil
	}
	want := map[string]bool{}
	for _, p := range ci.Packages {
		want[strings.ToLower(p)] = true
	}
	suspect := func(m *Mod, via string) CrashSuspect {
		s := CrashSuspect{Key: m.Key, Name: m.Name, Enabled: m.Enabled, Via: via}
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
		return s
	}
	var out []CrashSuspect
	for _, m := range mods {
		for _, p := range m.pkgs {
			if want[strings.ToLower(p)] {
				out = append(out, suspect(m, ""))
				break
			}
		}
	}
	if len(out) == 0 {
		base := map[string]bool{}
		for _, p := range ci.Packages {
			for _, d := range deps[strings.ToLower(p)] {
				base[strings.ToLower(d)] = true
			}
		}
		for _, m := range mods {
			for _, p := range m.pkgs {
				if base[strings.ToLower(p)] {
					out = append(out, suspect(m, path.Base(p)))
					break
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Enabled && !out[j].Enabled })
	return out
}

// crashDeps holds the packages each package of the newest crash builds on (its imports, as
// the game ships it), read once per crash in the background.
var crashDeps struct {
	sync.Mutex
	id   string
	busy bool
	deps map[string][]string
}

// crashBuildsOn returns the packages the crash's packages import (lower-case package ->
// imported packages), or nil while they are still being read.
func crashBuildsOn(ci *CrashInfo, paks string, r Retoc) map[string][]string {
	if ci == nil || paks == "" || len(ci.Packages) == 0 {
		return nil
	}
	crashDeps.Lock()
	defer crashDeps.Unlock()
	if crashDeps.id == ci.ID {
		return crashDeps.deps
	}
	if crashDeps.busy {
		return nil
	}
	crashDeps.busy = true
	id, pkgs := ci.ID, append([]string(nil), ci.Packages...)
	go func() {
		deps := readImports(paks, r, pkgs)
		crashDeps.Lock()
		crashDeps.id, crashDeps.deps, crashDeps.busy = id, deps, false
		crashDeps.Unlock()
	}()
	return nil
}

// readImports reads packages from the game (not the mods) and lists what each imports,
// leaving out engine code (/Script/…) and the package itself.
func readImports(paks string, r Retoc, pkgs []string) map[string][]string {
	out := map[string][]string{}
	if len(pkgs) > 4 {
		pkgs = pkgs[:4]
	}
	dir, err := os.MkdirTemp("", "rsc-crash-")
	if err != nil {
		return out
	}
	defer os.RemoveAll(dir)
	var filters []string
	for _, p := range pkgs {
		filters = append(filters, nameFilter(p))
	}
	if r.ToLegacy(paks, dir, filters...) != nil {
		return out
	}
	files := legacyFiles(dir)
	for _, p := range pkgs {
		f := files[strings.ToLower(p)]
		if f == "" {
			continue
		}
		a, err := loadLegacy(f)
		if err != nil {
			continue
		}
		seen := map[string]bool{}
		for i := range a.Imports {
			ip, _ := a.ImportPath(i)
			if ip == "" || strings.HasPrefix(ip, "/Script/") || strings.EqualFold(ip, p) || seen[ip] {
				continue
			}
			seen[ip] = true
			out[strings.ToLower(p)] = append(out[strings.ToLower(p)], ip)
		}
	}
	return out
}
