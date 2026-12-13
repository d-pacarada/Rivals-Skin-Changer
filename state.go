package main

// App state, settings, game detection, game-update fingerprint and bypass check.

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
)

type ModMeta struct {
	Name  string    `json:"name"`
	Notes string    `json:"notes"`
	Nexus *NexusRef `json:"nexus,omitempty"` // its Nexus page (nexus.go)
}

type Profile struct {
	Name string   `json:"name"`
	Mods []string `json:"mods"` // mod keys that are on in this profile
}

type State struct {
	Paks     string             `json:"paks"`
	AES      string             `json:"aes"`
	Swaps    []Swap             `json:"swaps"`
	ModMeta  map[string]ModMeta `json:"modMeta"`
	Profiles []Profile          `json:"profiles"`
	SeenFP   string             `json:"seenFp"`
	// the app version whose update pop-up the user chose to skip
	SkipUpdate string `json:"skipUpdate,omitempty"`
	// what the window does when the game starts: "" (to the notification area), "minimize" or "none"
	OnGameStart string `json:"onGameStart,omitempty"`
	TrayTold    bool   `json:"trayTold,omitempty"` // the note on the icon was shown once
	// the last game crash the user has seen (its report's folder and time)
	CrashSeen string `json:"crashSeen,omitempty"`
	// the game's containers when last looked (a change is a game update), and that update
	SeenPaks map[string]string `json:"seenPaks,omitempty"`
	// the game's .pak archives then (sound banks): what an update changed in them
	SeenPakFiles map[string]string `json:"seenPakFiles,omitempty"`
	Patch        *PatchInfo        `json:"patch,omitempty"`
	// downloaded mods checked against the game (modfix.go): mod key -> what was found
	ModChecks      map[string]ModCheck `json:"modChecks,omitempty"`
	ModsCheckedFP  string              `json:"modsCheckedFp,omitempty"`  // the game version they were checked against
	ModsCheckedFor string              `json:"modsCheckedFor,omitempty"` // ... and the mods there were then
	ModsCheckedAt  int64               `json:"modsCheckedAt,omitempty"`  // ... and when
	// Nexus Mods: the user's personal API key (kept only here), whose it is, and what Nexus
	// last said about the mods' pages
	NexusKey         string           `json:"nexusKey,omitempty"`
	NexusUser        string           `json:"nexusUser,omitempty"`
	NexusMods        map[int]NexusMod `json:"nexusMods,omitempty"`
	NexusChecked     int64            `json:"nexusChecked,omitempty"`
	NexusPrevHandler string           `json:"nexusPrevHandler,omitempty"` // what opened nxm:// links before this app did
	ShowFP           string           `json:"showFP,omitempty"`           // what the show actors mod holds (showactors.go)
}

var (
	dataDir   string
	statePath string
	stMu      sync.Mutex
	st        State
)

const defaultAES = "0x0C263D8C22DCB085894899C3A3796383E9BF9DE0CBFB08C9BF2DEF2E84F29D74"

func initDataDir() error {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base, _ = os.UserConfigDir()
	}
	if base == "" {
		base = os.TempDir()
	}
	dataDir = filepath.Join(base, "RivalsSkinChanger")
	statePath = filepath.Join(dataDir, "state.json")
	for _, d := range []string{"", "bin", "cache", "cache/portraits", "built", "work"} {
		if err := os.MkdirAll(filepath.Join(dataDir, d), 0o755); err != nil {
			return err
		}
	}
	// a full copy of Project Galacta kept by the loader-only mode of December 2026,
	// since removed (Galacta was back to full when it went)
	_ = os.RemoveAll(filepath.Join(dataDir, "backups", "galacta-full"))
	return nil
}

func loadState() {
	stMu.Lock()
	defer stMu.Unlock()
	st = State{AES: defaultAES, ModMeta: map[string]ModMeta{}}
	if b, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	if st.ModMeta == nil {
		st.ModMeta = map[string]ModMeta{}
	}
	if st.AES == "" {
		st.AES = defaultAES
	}
	if st.Paks == "" {
		st.Paks = detectPaks()
	}
}

// saveStateLocked writes the state; the caller holds stMu.
func saveStateLocked() {
	b, _ := json.MarshalIndent(st, "", "  ")
	tmp := statePath + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		_ = os.Rename(tmp, statePath)
	}
}

func withState(f func(s *State)) {
	stMu.Lock()
	defer stMu.Unlock()
	f(&st)
	saveStateLocked()
}

func snapshot() State {
	stMu.Lock()
	defer stMu.Unlock()
	b, _ := json.Marshal(st)
	var c State
	_ = json.Unmarshal(b, &c)
	return c
}

var vdfPath = regexp.MustCompile(`"path"\s+"([^"]+)"`)

func detectPaks() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	tail := `steamapps\common\MarvelRivals\MarvelGame\Marvel\Content\Paks`
	var cands []string
	for _, vdf := range []string{`C:\Program Files (x86)\Steam\steamapps\libraryfolders.vdf`, `C:\Program Files\Steam\steamapps\libraryfolders.vdf`} {
		if b, err := os.ReadFile(vdf); err == nil {
			for _, m := range vdfPath.FindAllStringSubmatch(string(b), -1) {
				cands = append(cands, filepath.Join(strings.ReplaceAll(m[1], `\\`, `\`), tail))
			}
		}
	}
	for d := 'C'; d <= 'Z'; d++ {
		for _, r := range []string{`SteamLibrary\`, `Program Files (x86)\Steam\`, `Steam\`, `Games\SteamLibrary\`, `Games\Steam\`} {
			cands = append(cands, fmt.Sprintf(`%c:\%s%s`, d, r, tail))
		}
		for _, r := range []string{`Program Files\Epic Games\MarvelRivals`, `Epic Games\MarvelRivals`} {
			cands = append(cands, fmt.Sprintf(`%c:\%s\MarvelGame\Marvel\Content\Paks`, d, r))
		}
	}
	for _, p := range cands {
		if validPaks(p) {
			return p
		}
	}
	return ""
}

func validPaks(p string) bool {
	if p == "" {
		return false
	}
	ents, err := os.ReadDir(p)
	if err != nil {
		return false
	}
	for _, e := range ents {
		if strings.HasSuffix(strings.ToLower(e.Name()), ".utoc") {
			return true
		}
	}
	return false
}

func modsDir(paks string) string     { return filepath.Join(paks, "~mods") }
func disabledDir(paks string) string { return filepath.Join(filepath.Dir(paks), "RSC_DisabledMods") }
func win64Dir(paks string) string {
	// ...\MarvelGame\Marvel\Content\Paks -> ...\MarvelGame\Marvel\Binaries\Win64
	return filepath.Join(filepath.Dir(filepath.Dir(paks)), "Binaries", "Win64")
}

// workDir is scratch space on the game's drive, so hard links into the game folder work.
func workDir(paks string) string {
	return filepath.Join(filepath.Dir(paks), "RSC_Work")
}

// gameFingerprint changes when the game's own containers change (a patch).
func gameFingerprint(paks string) string {
	ents, err := os.ReadDir(paks)
	if err != nil {
		return ""
	}
	var parts []string
	for _, e := range ents {
		n := strings.ToLower(e.Name())
		if e.IsDir() || !strings.HasSuffix(n, ".utoc") {
			continue
		}
		if info, err := e.Info(); err == nil {
			parts = append(parts, fmt.Sprintf("%s:%d:%d", n, info.Size(), info.ModTime().Unix()))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	h := sha1.Sum([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(h[:8])
}

type BypassInfo struct {
	Found bool     `json:"found"`
	Files []string `json:"files"`
}

func checkBypass(paks string) BypassInfo {
	w := win64Dir(paks)
	var files []string
	for _, dll := range []string{"dsound.dll", "winmm.dll", "dinput8.dll", "version.dll", "xinput1_3.dll"} {
		if _, err := os.Stat(filepath.Join(w, dll)); err == nil {
			files = append(files, dll)
		}
	}
	asi := 0
	for _, d := range []string{w, filepath.Join(w, "plugins"), filepath.Join(w, "scripts")} {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			if strings.HasSuffix(strings.ToLower(e.Name()), ".asi") {
				rel, _ := filepath.Rel(w, filepath.Join(d, e.Name()))
				files = append(files, rel)
				asi++
			}
		}
	}
	return BypassInfo{Found: asi > 0, Files: files}
}
