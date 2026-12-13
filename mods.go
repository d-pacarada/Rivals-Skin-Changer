package main

// Mod manager: scan ~mods and the disabled folder, turn mods on/off, delete, profiles,
// conflict detection from each mod's file list, and installing downloaded mods.

import (
	"archive/zip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var modExts = []string{".pak", ".utoc", ".ucas", ".sig", ".bak_repak"}

type Mod struct {
	Key        string   `json:"key"` // path stem relative to the mods root, "/" separated
	Stem       string   `json:"stem"`
	Name       string   `json:"name"`
	Notes      string   `json:"notes"`
	Enabled    bool     `json:"enabled"`
	Format     string   `json:"format"` // "current" (.utoc/.ucas) or "old" (.pak only)
	Size       int64    `json:"size"`
	IsSwap     bool     `json:"isSwap"`
	SwapKind   string   `json:"swapKind,omitempty"` // the app's swaps: "skin", "emote", "mvp" or "show" (lobby looks)
	Skins      []string `json:"skins"`              // skin IDs it changes
	ChainSkins []string `json:"chainSkins"`         // skins whose swappable parts (not just textures/materials) it changes
	Conflicts  []string `json:"conflicts"`          // other mod keys that change the same files
	Listed     bool     `json:"listed"`
	Load       string   `json:"load"`                 // "" loads, "fix" companion .pak needs rewriting, "repack" can't be fixed here
	GalactaOff bool     `json:"galactaOff"`           // Project Galacta converted it and turned this copy off (.bak_repak)
	Kind       string   `json:"kind"`                 // "", "galacta" (Project Galacta itself) or "galactaSkin" (a Galacta-converted skin)
	GalactaFor []string `json:"galactaFor"`           // skins a Galacta-converted mod is listed under in Galacta's in-game menu
	Encrypted  bool     `json:"encrypted"`            // encrypted .utoc: Season 11 anti-cheat reports these
	Risk       []string `json:"risk,omitempty"`       // why the game may treat it as cheating (banrisk.go)
	RiskSample []string `json:"riskSample,omitempty"` // a few of those files
	Sound      bool     `json:"sound"`                // a mod with sound banks (they load only with Galacta)
	SoundSkins []string `json:"soundSkins"`           // skins whose effect/lobby sound banks it changes (bnk_sfx_1048001 -> 1048001)
	soundPak   string   // the .pak with its sound banks
	SoundVoice bool     `json:"soundVoice"` // ... voice lines
	SoundHeavy bool     `json:"soundHeavy"` // ... with a bank far bigger than the game's: it stalls the game
	What       []string `json:"what"`       // what it changes, for its tags: Model, Textures, Emote...
	// files of it the last game update also changed (they may need the mod updated)
	PatchCount  int      `json:"patchCount,omitempty"`
	PatchSample []string `json:"patchSample,omitempty"`
	// what the last check against this game version found (modfix.go)
	Check *ModCheck `json:"check,omitempty"`
	// its Nexus page and what Nexus last said about it (nexus.go)
	Nexus *NexusView `json:"nexus,omitempty"`
	utoc  string
	files []string
	pkgs  []string // its packages (/Game/...), when listed
}

var listCache = struct {
	sync.Mutex
	m map[string][]string // utoc path|size|mtime -> package paths
}{m: map[string][]string{}}

func listCachePath() string { return filepath.Join(dataDir, "cache", "modlists.json") }

func loadListCache() {
	listCache.Lock()
	defer listCache.Unlock()
	if b, err := os.ReadFile(listCachePath()); err == nil {
		_ = json.Unmarshal(b, &listCache.m)
	}
}

func saveListCacheLocked() {
	b, _ := json.Marshal(listCache.m)
	_ = os.WriteFile(listCachePath(), b, 0o644)
}

func cacheKey(p string) string {
	info, err := os.Stat(p)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%d", strings.ToLower(filepath.Base(p)), info.Size(), info.ModTime().Unix())
}

// modPaths returns (and caches) the package paths inside a mod's .utoc.
func modPaths(r Retoc, utoc string) ([]string, bool) {
	k := cacheKey(utoc)
	if k == "" {
		return nil, false
	}
	listCache.Lock()
	v, ok := listCache.m[k]
	listCache.Unlock()
	if ok {
		return v, true
	}
	paths, err := r.List(utoc)
	if err != nil {
		return nil, false
	}
	listCache.Lock()
	listCache.m[k] = paths
	saveListCacheLocked()
	listCache.Unlock()
	return paths, true
}

var skinPathRe = regexp.MustCompile(`Characters/(\d{4})/(\d{7})/`)
var galactaSkinRe = regexp.MustCompile(`ProjectGalacta/Meshes/(\d{4})/(\d{7})/`)

func shortEmote(id string) string {
	if n, ok := nameOf(id); ok {
		return n
	}
	return id
}

func shortSkin(id string) string {
	if n, ok := nameOf(id); ok {
		return n
	}
	if strings.HasSuffix(id, "001") {
		return "Default" // a new hero's, before the game names it
	}
	return id
}

func scanRoot(root string, enabled bool, into map[string]*Mod) {
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		ok := false
		for _, e := range modExts {
			if ext == e {
				ok = true
			}
		}
		if !ok {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		key := filepath.ToSlash(strings.TrimSuffix(rel, filepath.Ext(rel)))
		if swapSoundsRe.MatchString(filepath.Base(key)) {
			key = strings.Replace(key, "_Sounds_9999999_P", "_9999999_P", 1) // part of its swap
		}
		m := into[key]
		if m == nil {
			m = &Mod{Key: key, Stem: filepath.Base(key), Enabled: enabled}
			into[key] = m
		}
		if m.Enabled != enabled {
			// same mod in both places: treat the enabled copy as the real one
			m.Enabled = true
		}
		m.files = append(m.files, p)
		m.Size += info.Size()
		if ext == ".utoc" {
			m.utoc = p
		}
		return nil
	})
}

// modWhatOrder is the order a mod's tags are shown in.
var modWhatOrder = []string{"Model", "Textures", "Physics", "Animations", "Emote", "Effects", "Sounds", "Voice lines", "UI", "Map"}

// modWhat says what a mod's files change, from their paths.
func modWhat(paths []string) []string {
	has := map[string]bool{}
	for _, p := range paths {
		low := strings.ToLower(filepath.ToSlash(p))
		base := strings.TrimSuffix(path.Base(low), path.Ext(low))
		switch {
		case strings.HasSuffix(low, ".umap"):
			has["Map"] = true
		case strings.HasSuffix(low, ".bnk") || strings.HasSuffix(low, ".wem") || strings.Contains(low, "/wwiseaudio/"):
			if strings.HasPrefix(base, "vo_") || strings.Contains(low, "/vo_") {
				has["Voice lines"] = true
			} else {
				has["Sounds"] = true
			}
		case strings.Contains(low, "/animations/emotes/") || strings.HasPrefix(base, "emote_"):
			has["Emote"] = true
		case strings.Contains(low, "physics") || strings.HasSuffix(base, "_pa") || strings.Contains(low, "kawaii"):
			has["Physics"] = true
		case strings.Contains(low, "/animations/") || strings.HasPrefix(base, "abp_") || strings.HasPrefix(base, "mvp_"):
			has["Animations"] = true
		case strings.Contains(low, "/vfx/") || strings.Contains(low, "/particles/") || strings.HasPrefix(base, "ns_") || strings.HasPrefix(base, "cue_"):
			has["Effects"] = true
		case strings.Contains(low, "/textures/") || strings.Contains(low, "/texture/") || strings.Contains(low, "/materials/") ||
			strings.Contains(low, "/material/") || strings.HasPrefix(base, "t_") || strings.HasPrefix(base, "mi_") || strings.HasPrefix(base, "m_"):
			has["Textures"] = true
		case strings.Contains(low, "/meshes/") || strings.Contains(low, "/mesh/") || strings.HasPrefix(base, "sk_") || strings.HasPrefix(base, "sm_"):
			has["Model"] = true
		case strings.Contains(low, "/ui/"):
			has["UI"] = true
		}
	}
	var out []string
	for _, w := range modWhatOrder {
		if has[w] {
			out = append(out, w)
		}
	}
	return out
}

// ScanMods lists every mod, with skins changed and conflicts when listings are available.
// If list is true, mods not yet listed are listed with retoc (slow the first time).
func ScanMods(paks string, r Retoc, list bool) []*Mod {
	all := map[string]*Mod{}
	if paks == "" {
		return nil
	}
	scanRoot(modsDir(paks), true, all)
	scanRoot(disabledDir(paks), false, all)
	s := snapshot()
	defer func() { // map and camera files, in old-format paks too
		for _, m := range all {
			if m.utoc != "" || m.Kind == "galacta" {
				continue
			}
			for _, f := range m.files {
				if strings.EqualFold(filepath.Ext(f), ".pak") && strings.TrimSpace(s.AES) != "" {
					m.Risk, m.RiskSample = pakRisk(f, s.AES)
				}
			}
		}
	}()
	gfp := gameFingerprint(paks)
	owner := map[string][]string{}
	for k, m := range all {
		if onlyBackups(m.files) {
			delete(all, k) // a lone .bak_repak left behind by Galacta or Repak: not a mod
			continue
		}
		m.IsSwap = strings.HasPrefix(m.Stem, "zz_RSC")
		if info, ok := parseSwapStem(m.Stem); ok {
			m.SwapKind = info.Kind
		} else if m.Stem == showStem {
			m.SwapKind = "show"
		}
		if m.utoc != "" {
			m.Format = "current"
		} else {
			m.Format = "old"
		}
		meta := s.ModMeta[m.Key]
		m.Name, m.Notes = meta.Name, meta.Notes
		if m.Name == "" {
			m.Name = prettyStem(m.Stem)
			if info, ok := parseSwapStem(m.Stem); ok {
				switch info.Kind {
				case "emote":
					m.Name = "Emote: " + shortEmote(info.Src) + " on " + shortEmote(info.Dst)
				case "mvp":
					m.Name = "MVP: " + shortEmote(info.Src) + " on " + shortEmote(info.Dst)
				default:
					m.Name = shortSkin(info.Src) + " on " + shortSkin(info.Dst)
				}
			}
			if m.Stem == showStem {
				m.Name = "Lobby looks for your skin swaps"
			}
		}
		if meta.Name == "" {
			switch {
			case strings.HasPrefix(m.Stem, "!ProjectGalacta"):
				m.Kind, m.Name = "galacta", "Project Galacta"
			case strings.HasPrefix(m.Stem, "PG_"):
				m.Kind = "galactaSkin"
				inner := strings.TrimPrefix(m.Stem, "PG_")
				m.Name = prettyStem(inner)
				if info, ok := parseSwapStem(inner); ok && info.Kind == "skin" {
					m.Name = shortSkin(info.Src) + " on " + shortSkin(info.Dst)
					if info.Dst == "9999999" { // Galacta-converted swap built under the old file name
						m.Name = shortSkin(info.Src) + " swap"
					}
				}
			}
		}
		if m.utoc == "" {
			for _, f := range m.files {
				if strings.EqualFold(filepath.Ext(f), ".pak") && strings.TrimSpace(s.AES) != "" {
					si := modSoundInfo(f, paks, s.AES)
					m.Sound, m.SoundVoice, m.SoundHeavy = si.Sound, si.Voice, si.Heavy
					if si.Sound {
						m.Skins, m.SoundSkins, m.soundPak = si.Skins, si.BankSkins, f
					}
				}
			}
			continue
		}
		m.checkLoad(s.AES)
		var paths []string
		var ok bool
		if list {
			paths, ok = modPaths(r, m.utoc)
		} else {
			listCache.Lock()
			paths, ok = listCache.m[cacheKey(m.utoc)]
			listCache.Unlock()
		}
		if !ok {
			continue
		}
		m.Listed = true
		m.What = modWhat(paths)
		m.Risk, m.RiskSample = banRisk(paths)
		m.pkgs = gamePackages(paths)
		if h := patchHitFor(m); h != nil {
			m.PatchCount, m.PatchSample = h.Count, h.Sample
		}
		if c, ok := s.ModChecks[m.Key]; ok && c.FP == gfp {
			m.Check = &c
		}
		skins, chain, gal := map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, p := range paths {
			if sm := skinPathRe.FindStringSubmatchIndex(p); sm != nil {
				id := p[sm[4]:sm[5]]
				skins[id] = true
				// textures and materials stay at the source skin's paths, so a swap
				// shows such mods without copying them in
				if category(strings.TrimSuffix(p[sm[1]:], filepath.Ext(p))) != "" {
					chain[id] = true
				}
			}
			if sm := galactaSkinRe.FindStringSubmatch(p); sm != nil {
				gal[sm[2]] = true
			} else if strings.Contains(p, "/ProjectGalacta/UI/") {
				m.Kind = "galacta"
			}
			if m.Enabled {
				owner[p] = append(owner[p], m.Key)
			}
		}
		if info, ok := parseSwapStem(m.Stem); ok && info.Kind == "mvp" {
			skins[info.Dst[:7]] = true // the skin it plays on
		}
		for k := range skins {
			m.Skins = append(m.Skins, k)
		}
		sort.Strings(m.Skins)
		for k := range chain {
			m.ChainSkins = append(m.ChainSkins, k)
		}
		sort.Strings(m.ChainSkins)
		for k := range gal {
			m.GalactaFor = append(m.GalactaFor, k)
		}
		sort.Strings(m.GalactaFor)
		if len(m.GalactaFor) > 0 && m.Kind == "" {
			m.Kind = "galactaSkin"
		}
	}

	for _, m := range all {
		m.Nexus = nexusView(m, &s)
	}
	// a mod whose files are in the game's shared folders (Characters/Common) shows the
	// skins they're for, as known from skin files the game moved there
	byPkg := map[string][]*Mod{}
	for _, m := range all {
		for _, p := range m.pkgs {
			byPkg[p] = append(byPkg[p], m)
		}
	}
	for _, c := range s.ModChecks {
		for from, to := range c.Moves {
			if sm := skinPkgRe.FindStringSubmatch(from); sm != nil {
				for _, m := range byPkg[to] {
					if !contains(m.Skins, sm[2]) {
						m.Skins = append(m.Skins, sm[2])
						sort.Strings(m.Skins)
					}
				}
			}
		}
	}

	// the app's emote swaps share files they all write the same way (a hero's emote table
	// with every swap's change, skeletons set to keep each body's build): not conflicts
	appEmote := func(k string) bool {
		return all[k].IsSwap && (all[k].SwapKind == "emote" || all[k].SwapKind == "mvp")
	}
	for _, keys := range owner {
		if len(keys) < 2 {
			continue
		}
		shared := true
		for _, k := range keys {
			shared = shared && appEmote(k)
		}
		if shared {
			continue
		}
		for _, a := range keys {
			for _, b := range keys {
				if a != b && !contains(all[a].Conflicts, b) {
					all[a].Conflicts = append(all[a].Conflicts, b)
				}
			}
		}
	}
	out := make([]*Mod, 0, len(all))
	for _, m := range all {
		sort.Strings(m.Conflicts)
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// checkLoad looks at the mod's companion .pak and .utoc for things that stop it loading.
func (m *Mod) checkLoad(aes string) {
	base := strings.TrimSuffix(m.utoc, filepath.Ext(m.utoc))
	m.Encrypted = UtocEncrypted(m.utoc)
	c := CheckCompanionPak(base+".pak", aes)
	switch c.State {
	case "missing":
		m.Load = "fix"
		if _, err := os.Stat(base + ".bak_repak"); err == nil {
			m.GalactaOff = true
		}
	case "old":
		m.Load = "fix"
		if !pakRepairable(c.Files) {
			m.Load = "repack"
		}
	case "ok":
		// sound banks beside an IoStore mod (emote mods with their own music): Project
		// Galacta's loader reads them, like old-format sound mods
		if soundCompanion(c.Files) {
			m.Sound, m.soundPak = true, base+".pak"
			seen := map[string]bool{}
			for _, f := range c.Files {
				low := strings.ToLower(f)
				if sm := bankSkinRe.FindStringSubmatch(low); sm != nil && !seen[sm[1]] && !strings.Contains(filepath.Base(low), "bnk_vo_") {
					seen[sm[1]] = true
					m.SoundSkins = append(m.SoundSkins, sm[1])
				}
			}
			sort.Strings(m.SoundSkins)
			break
		}
		// files inside a companion .pak stop the game loading the mod (tested Dec 2026);
		// leftovers like chunknames can simply be dropped
		if len(c.Files) > 0 {
			m.Load = "fix"
			if !pakRepairable(c.Files) {
				m.Load = "repack"
			}
		}
	case "unreadable":
		m.Load = "repack"
	}
}

// soundCompanion reports whether a companion .pak holds sound files (and leftovers) only.
func soundCompanion(files []string) bool {
	sound := false
	for _, f := range files {
		switch {
		case strings.Contains(strings.ToLower(filepath.ToSlash(f)), "wwiseaudio/"):
			sound = true
		case !pakRepairable([]string{f}):
			return false
		}
	}
	return sound
}

// RepairMod rewrites a mod's companion .pak so the game loads it.
func RepairMod(paks, key, aes string) error {
	m := findMod(paks, key)
	if m == nil || m.utoc == "" {
		return errors.New("mod not found")
	}
	m.checkLoad(aes)
	switch m.Load {
	case "":
		return nil
	case "repack":
		return errors.New("this mod's .pak has files inside, so it can't be fixed here. Repack it with Repak Rivals or get an updated version")
	}
	base := strings.TrimSuffix(m.utoc, filepath.Ext(m.utoc))
	if m.GalactaOff && CheckCompanionPak(base+".bak_repak", aes).State == "ok" {
		// put Galacta's backup back
		if err := os.Rename(base+".bak_repak", base+".pak"); err != nil {
			return err
		}
		if len(CheckCompanionPak(base+".pak", aes).Files) == 0 {
			return nil
		}
		// it still lists leftover files (chunknames), which stop the game loading it
	}
	return WriteCompanionPak(base+".pak", aes)
}

func onlyBackups(files []string) bool {
	for _, f := range files {
		if e := strings.ToLower(filepath.Ext(f)); e != ".bak_repak" && e != ".sig" {
			return false
		}
	}
	return true
}

func contains(a []string, s string) bool {
	for _, x := range a {
		if x == s {
			return true
		}
	}
	return false
}

func prettyStem(s string) string {
	s = strings.TrimSuffix(s, "_P")
	s = regexp.MustCompile(`_\d{5,}$`).ReplaceAllString(s, "")
	s = strings.TrimPrefix(s, "z")
	s = strings.ReplaceAll(s, "_", " ")
	if strings.HasPrefix(s, "z RSC ") {
		return "Swap " + strings.TrimPrefix(s, "z RSC ")
	}
	return strings.TrimSpace(s)
}

func findMod(paks, key string) *Mod {
	all := map[string]*Mod{}
	scanRoot(modsDir(paks), true, all)
	scanRoot(disabledDir(paks), false, all)
	return all[key]
}

// SetModEnabled moves a mod's files between ~mods and the disabled folder.
func SetModEnabled(paks, key string, on bool) error {
	m := findMod(paks, key)
	if m == nil {
		return errors.New("mod not found")
	}
	from, to := disabledDir(paks), modsDir(paks)
	if !on {
		from, to = to, from
	}
	for _, f := range m.files {
		rel, err := filepath.Rel(from, f)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue // already where it should be
		}
		dst := filepath.Join(to, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.Rename(f, dst); err != nil {
			return err
		}
	}
	return nil
}

func DeleteMod(paks, key string) error {
	m := findMod(paks, key)
	if m == nil {
		return errors.New("mod not found")
	}
	for _, f := range m.files {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	return nil
}

func chainFrom(mods []*Mod, skin string) []string {
	var out []string
	for _, m := range mods {
		// a copy Galacta turned off doesn't load in game, so its look can't be carried over
		if m.Enabled && !m.IsSwap && !m.GalactaOff && contains(m.ChainSkins, skin) {
			out = append(out, m.utoc)
		}
	}
	sort.Strings(out)
	return out
}

// swapChain lists the installed mods a swap's build takes its look from: those on its
// source skin and, for a recolor source, those on the skin whose models it uses.
func swapChain(mods []*Mod, sw Swap) []string {
	if sw.Kind == "mvp" {
		return nil // the game's own table and sequences
	}
	if sw.Kind == "emote" {
		return emoteChain(mods, Retoc{}, sw.Src, sw.EmoteHero(), false)
	}
	out := chainFrom(mods, sw.Src)
	if sw.Base != "" && sw.Base != sw.Src {
		out = append(out, chainFrom(mods, sw.Base)...)
	}
	if sw.Parts.Sounds {
		out = append(out, soundBase(mods, sw.Dst)...)
	}
	return out
}

// soundBase lists the enabled sound mods that change a skin's sound banks: a swap with
// sounds builds the skin's banks on top of theirs, so it is rebuilt when they change.
func soundBase(mods []*Mod, skin string) []string {
	var out []string
	for _, m := range mods {
		if m.Enabled && !m.IsSwap && !m.GalactaOff && m.soundPak != "" && contains(m.SoundSkins, skin) {
			out = append(out, m.soundPak)
		}
	}
	sort.Strings(out)
	return out
}

// chainFP identifies a set of chained mods and their exact file versions.
func chainFP(utocs []string) string {
	var parts []string
	for _, u := range utocs {
		parts = append(parts, cacheKey(u))
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

// ---- installing downloaded mods ----

type ModSet struct {
	Stem   string   `json:"stem"`
	Files  []string `json:"files"`
	Format string   `json:"format"`
	Exists bool     `json:"exists"`
}

type pendingInstall struct {
	dir     string
	sets    map[string][]string // stem -> absolute files
	sources map[string]string   // stem -> what it came in (a Nexus download's name says its page)
}

var pending = struct {
	sync.Mutex
	m map[string]*pendingInstall
}{m: map[string]*pendingInstall{}}

func newToken() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func unzip(src, dst string) error {
	zr, err := zip.OpenReader(src)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		name := filepath.FromSlash(f.Name)
		target := filepath.Join(dst, name)
		if !strings.HasPrefix(filepath.Clean(target), filepath.Clean(dst)+string(os.PathSeparator)) {
			continue // unsafe path
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(target)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(out, rc)
		rc.Close()
		out.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// extractArchive handles .zip itself and .rar/.7z with Windows' built-in tar.exe.
func extractArchive(src, dst string) error {
	switch strings.ToLower(filepath.Ext(src)) {
	case ".zip":
		return unzip(src, dst)
	case ".rar", ".7z":
		tar := filepath.Join(os.Getenv("SystemRoot"), "System32", "tar.exe")
		if _, err := os.Stat(tar); err != nil {
			tar = "tar"
		}
		cmd := exec.Command(tar, "-xf", src, "-C", dst)
		hideWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("Windows couldn't open this archive (%s). Extract it yourself, then drop the .pak/.utoc/.ucas files here", strings.TrimSpace(string(out)))
		}
		return nil
	}
	return nil
}

// PrepareInstall unpacks uploaded files and groups the mod files they contain.
func PrepareInstall(paks string, uploads map[string]string) (string, []ModSet, error) {
	dir, err := os.MkdirTemp(filepath.Join(dataDir, "work"), "install-")
	if err != nil {
		return "", nil, err
	}
	for name, p := range uploads {
		ext := strings.ToLower(filepath.Ext(name))
		switch ext {
		case ".zip", ".rar", ".7z":
			sub := filepath.Join(dir, strings.TrimSuffix(filepath.Base(name), ext))
			_ = os.MkdirAll(sub, 0o755)
			if err := extractArchive(p, sub); err != nil {
				os.RemoveAll(dir)
				return "", nil, err
			}
		default:
			b, err := os.ReadFile(p)
			if err == nil {
				err = os.WriteFile(filepath.Join(dir, filepath.Base(name)), b, 0o644)
			}
			if err != nil {
				os.RemoveAll(dir)
				return "", nil, err
			}
		}
	}
	sets := map[string][]string{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(p))
		for _, e := range modExts {
			if ext == e {
				stem := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
				// same stem in different folders = variants; keep them apart
				relDir, _ := filepath.Rel(dir, filepath.Dir(p))
				k := filepath.ToSlash(filepath.Join(relDir, stem))
				sets[k] = append(sets[k], p)
			}
		}
		return nil
	})
	if len(sets) == 0 {
		os.RemoveAll(dir)
		return "", nil, errors.New("no mod files (.pak, .utoc, .ucas) were found in what you dropped")
	}
	tok := newToken()
	pending.Lock()
	sources := map[string]string{}
	for k := range sets {
		top := strings.SplitN(k, "/", 2)[0]
		for name := range uploads {
			if strings.TrimSuffix(filepath.Base(name), filepath.Ext(name)) == top {
				sources[k] = name
			}
		}
	}
	pending.m[tok] = &pendingInstall{dir: dir, sets: sets, sources: sources}
	pending.Unlock()
	var out []ModSet
	for k, files := range sets {
		stem := filepath.Base(k)
		ms := ModSet{Stem: k, Format: "old"}
		for _, f := range files {
			ms.Files = append(ms.Files, filepath.Base(f))
			if strings.EqualFold(filepath.Ext(f), ".utoc") {
				ms.Format = "current"
			}
		}
		if _, err := os.Stat(filepath.Join(modsDir(paks), stem+".pak")); err == nil {
			ms.Exists = true
		}
		sort.Strings(ms.Files)
		out = append(out, ms)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Stem < out[j].Stem })
	return tok, out, nil
}

func FinishInstall(paks, tok string, keys []string, aes string) (int, error) {
	pending.Lock()
	pi := pending.m[tok]
	delete(pending.m, tok)
	pending.Unlock()
	if pi == nil {
		return 0, errors.New("this install expired, drop the files again")
	}
	defer os.RemoveAll(pi.dir)
	installNotes = nil
	n := 0
	for _, k := range keys {
		files := pi.sets[k]
		for _, f := range files {
			dst := filepath.Join(modsDir(paks), filepath.Base(f))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return n, err
			}
			if err := copyFile(f, dst); err != nil {
				return n, err
			}
		}
		if len(files) > 0 {
			n++
		}
		fixInstalledCompanion(paks, files, aes)
		optimizeInstalledSound(paks, files, aes)
		nexusFromInstall(pi.sources[k], files)
	}
	return n, nil
}

// fixInstalledCompanion rewrites a just-installed IoStore mod's companion .pak when it is the
// old kind or lists leftover files (chunknames), as Repak Rivals does on install; the game
// skips such mods otherwise. Paks with real files inside are left alone.
func fixInstalledCompanion(paks string, files []string, aes string) {
	if strings.TrimSpace(aes) == "" {
		return
	}
	for _, f := range files {
		if !strings.EqualFold(filepath.Ext(f), ".utoc") {
			continue
		}
		pak := filepath.Join(modsDir(paks), strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))+".pak")
		c := CheckCompanionPak(pak, aes)
		switch {
		case c.State == "missing":
			_ = WriteCompanionPak(pak, aes)
		case (c.State == "old" || c.State == "ok" && len(c.Files) > 0) && pakRepairable(c.Files):
			_ = WriteCompanionPak(pak, aes)
		}
	}
}

// optimizeInstalledSound rebuilds a just-installed old-format sound mod whose banks would
// stall the game (whole sounds packed into the bank), the way the game packs its own.
func optimizeInstalledSound(paks string, files []string, aes string) {
	if strings.TrimSpace(aes) == "" {
		return
	}
	hasUtoc := false
	for _, f := range files {
		hasUtoc = hasUtoc || strings.EqualFold(filepath.Ext(f), ".utoc")
	}
	if hasUtoc {
		return
	}
	for _, f := range files {
		if !strings.EqualFold(filepath.Ext(f), ".pak") {
			continue
		}
		pak := filepath.Join(modsDir(paks), filepath.Base(f))
		if modSoundInfo(pak, paks, aes).Heavy {
			if msg, err := optimizeSoundPak(pak, paks, aes); err == nil {
				installNotes = append(installNotes, filepath.Base(pak)+": "+msg)
			}
		}
	}
}

// installNotes collects what the last install changed, for the reply.
var installNotes []string

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Remove(dst)
	return os.Rename(tmp, dst)
}
