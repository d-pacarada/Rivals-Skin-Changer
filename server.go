package main

// Local API for the app window, background jobs, and startup.

import (
	"crypto/sha1"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed assets/ui/index.html
var indexHTML string

//go:embed assets/data/skins.json
var skinsJSON string

//go:embed assets/data/chromas.json
var chromasJSON string

//go:embed assets/retoc/retoc.exe
var retocExe []byte

//go:embed assets/retoc/LICENSE
var retocLicense string

var apiToken = newToken()

// uiLogBudget caps how many window errors one run writes to the log.
var uiLogBudget = func() *atomic.Int64 { var n atomic.Int64; n.Store(200); return &n }()

// ---- jobs ----

var job = struct {
	sync.Mutex
	running bool
	title   string
	lines   []string
	ok      bool
	seq     int
}{}

func jlog(f string, a ...any) {
	line := fmt.Sprintf(f, a...)
	job.Lock()
	job.lines = append(job.lines, line)
	job.Unlock()
	logf("    %s", line)
}

// jlogBlock adds lines to the task's log in one piece (other builds' lines don't get between).
func jlogBlock(lines []string) {
	if len(lines) == 0 {
		return
	}
	job.Lock()
	job.lines = append(job.lines, lines...)
	job.Unlock()
	logf("    %s", strings.Join(lines, "\n    "))
}

func startJob(title string, fn func() error) error {
	job.Lock()
	if job.running {
		t := job.title
		job.Unlock()
		return fmt.Errorf("Another task is still running (%s). It's at the bottom of the app; try again once it's done", t)
	}
	job.running, job.title, job.lines, job.ok = true, title, nil, false
	job.seq++
	job.Unlock()
	logf("▶ %s", title)
	go func() {
		start := time.Now()
		err := runJob(title, fn)
		took := time.Since(start).Round(100 * time.Millisecond)
		if err != nil {
			logf("✗ Failed after %s: %s: %v", took, title, err)
		} else {
			logf("✓ Done in %s: %s", took, title)
		}
		job.Lock()
		if err != nil {
			job.lines = append(job.lines, "✗ "+err.Error())
		}
		job.running, job.ok = false, err == nil
		job.Unlock()
	}()
	return nil
}

// runJob runs a task's work; a bug that panics fails the task (logged with its stack)
// instead of closing the app.
func runJob(title string, fn func() error) (err error) {
	defer func() {
		if e := recover(); e != nil {
			logPanic(title, e)
			err = fmt.Errorf("something went wrong inside the app (%v). Details are in the log: Settings > Logs", e)
		}
	}()
	return fn()
}

// errRecorder notes an error reply (status 400 and up) so it can go in the log.
type errRecorder struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (e *errRecorder) WriteHeader(code int) {
	e.status = code
	e.ResponseWriter.WriteHeader(code)
}

func (e *errRecorder) Write(b []byte) (int, error) {
	if e.status >= 400 && len(e.body) < 2000 {
		e.body = append(e.body, b...)
	}
	return e.ResponseWriter.Write(b)
}

func (e *errRecorder) Unwrap() http.ResponseWriter { return e.ResponseWriter }

// Flush passes through for replies that stream.
func (e *errRecorder) Flush() {
	if f, ok := e.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func retoc() Retoc {
	s := snapshot()
	exe := filepath.Join(dataDir, "bin", "retoc.exe")
	if e := os.Getenv("RSC_RETOC"); e != "" {
		exe = e
	}
	return Retoc{Exe: exe, AES: s.AES, Log: jlog}
}

func installRetoc() error {
	p := filepath.Join(dataDir, "bin", "retoc.exe")
	if info, err := os.Stat(p); err == nil && info.Size() == int64(len(retocExe)) {
		return nil
	}
	_ = os.WriteFile(filepath.Join(dataDir, "bin", "RETOC_LICENSE.txt"), []byte(retocLicense), 0o644)
	return os.WriteFile(p, retocExe, 0o755)
}

func requireGame() (string, error) {
	s := snapshot()
	if !validPaks(s.Paks) {
		return "", errors.New("the game folder isn't set. Open Settings and press Find game")
	}
	if gameRunning() {
		return "", errors.New("Marvel Rivals is running. Close the game first, then try again")
	}
	if u := gameUpdate(s.Paks); u != "" {
		return "", errors.New(u + ". Wait until it's done, then try again")
	}
	return s.Paks, nil
}

// buildOne builds a swap and installs it, replacing any older build of the same pair.
// rebuildSwapsNow rebuilds the swaps (all with no ids) and says how many failed.
func rebuildSwapsNow(paks string, ids []string) int {
	var list []Swap
	for _, sw := range snapshot().Swaps {
		if len(ids) == 0 || contains(ids, sw.ID) {
			list = append(list, sw)
		}
	}
	failed, _ := buildSwaps(paks, list, nil)
	return failed
}

// buildLimit is how many swaps build at once: reading the game's files and compressing
// keep a core or two busy each.
var buildLimit = func() int {
	return max(1, min(3, runtime.NumCPU()/3))
}

// buildSwaps builds swaps several at a time: skin swaps first, then emote swaps, then MVP
// swaps (whose tables carry the skin swaps' versions). Each one's log comes out in one
// piece when it's done. stop, checked before each one starts, leaves the rest unbuilt
// (stopped: how many).
func buildSwaps(paks string, list []Swap, stop func() bool) (failed, stopped int) {
	order := map[string]int{"": 0, "emote": 1, "mvp": 2}
	var groups [3][]Swap
	for _, sw := range list {
		groups[order[sw.Kind]] = append(groups[order[sw.Kind]], sw)
	}
	var mu sync.Mutex
	for _, g := range groups {
		if len(g) == 0 {
			continue
		}
		limit := min(buildLimit(), len(g))
		if limit > 1 {
			jlog("")
			jlog("Building %d at a time…", limit)
		}
		sem := make(chan struct{}, limit)
		var wg sync.WaitGroup
		for _, sw := range g {
			if stop != nil && stop() {
				mu.Lock()
				stopped++
				mu.Unlock()
				continue
			}
			sem <- struct{}{}
			wg.Add(1)
			go func(sw Swap) {
				defer func() { <-sem; wg.Done() }()
				log := Logger(jlog)
				var buf []string
				if limit > 1 {
					jlog("  … %s", swapName(sw))
					log = func(f string, a ...any) {
						mu.Lock()
						buf = append(buf, fmt.Sprintf(f, a...))
						mu.Unlock()
					}
				}
				built, err := buildSwapFn(paks, sw, log)
				if err != nil {
					log("  ✗ %v", err)
				}
				mu.Lock()
				if err != nil {
					failed++
				}
				lines := buf
				mu.Unlock()
				jlogBlock(lines) // a build's lines stay together
				withState(func(s *State) {
					for i := range s.Swaps {
						if s.Swaps[i].ID == built.ID {
							if err != nil {
								s.Swaps[i].Report = built.Report
							} else {
								s.Swaps[i] = built
							}
						}
					}
				})
			}(sw)
		}
		wg.Wait()
	}
	return failed, stopped
}

func buildOne(paks string, sw Swap) (Swap, error) { return buildOneLog(paks, sw, jlog) }

// buildSwapFn is buildOneLog, swappable in tests.
var buildSwapFn = buildOneLog

func buildOneLog(paks string, sw Swap, jlog Logger) (Swap, error) {
	r := retoc().Recording()
	r.Log = jlog
	jlog("")
	mods := ScanMods(paks, r, true)
	known := swapKnown(paks, r.AES, mods) // what the built swap may load from outside itself (swapcheck.go)
	var res BuildResult
	var err error
	var chain []string
	if sw.Kind == "mvp" {
		jlog("▶ MVP %s → %s (%s)", emoteLabel(sw.Src), emoteLabel(sw.Dst), heroLabel(sw.Dst[:4]))
		var edits []emoteEdit
		all := snapshot().Swaps
		for _, o := range otherEmoteSwaps(all, sw) {
			edits = append(edits, emoteEdit{Src: o.Src, Dst: o.Dst})
		}
		res, err = BuildMVPSwap(BuildInput{
			Swap: sw, Paks: paks, WorkDir: workDir(paks), OutDir: filepath.Join(dataDir, "built"),
			Retoc: r, Log: jlog, EmoteEdits: edits, ShownSkins: shownSkins(all), SkinPairs: showPairs(all),
			Known: known,
		})
	} else if sw.Kind == "emote" {
		hero := sw.EmoteHero()
		jlog("▶ Emote %s → %s (%s)", emoteLabel(sw.Src), emoteLabel(sw.Dst), heroLabel(hero))
		var files, srcFiles, skins []string
		var edits []emoteEdit
		if g, gerr := LoadGameIndex(paks, r, true); gerr == nil && g != nil {
			files, srcFiles, skins = g.Emotes[hero], g.Emotes[sw.Src[:4]], g.Skins[hero]
			for _, o := range otherEmoteSwaps(snapshot().Swaps, sw) {
				e := emoteEdit{Src: o.Src, Dst: o.Dst}
				if o.Src[:4] != hero && o.Src[:4] != "9999" {
					if e.Montage = emoteMontage(g.Emotes[o.Src[:4]], o.Src); e.Montage == "" {
						continue
					}
				}
				edits = append(edits, e)
			}
		}
		chain = emoteChain(mods, r, sw.Src, hero, true)
		res, err = BuildEmoteSwap(BuildInput{
			Swap: sw, Paks: paks, WorkDir: workDir(paks), OutDir: filepath.Join(dataDir, "built"),
			ChainMods: chain, Retoc: r, Log: jlog, EmoteFiles: files, HeroSkins: skins, SrcEmoteFiles: srcFiles,
			EmoteEdits: edits, Known: known,
		})
	} else {
		jlog("▶ %s → %s", skinLabel(sw.Src), skinLabel(sw.Dst))
		chain = chainFrom(mods, sw.Src)
		res, err = BuildSwap(BuildInput{
			Swap: sw, Paks: paks, WorkDir: workDir(paks), OutDir: filepath.Join(dataDir, "built"),
			ChainMods: chain, HelperMods: helperMods(mods, chain, paks), Retoc: r, Log: jlog, Known: known,
			ChainFor: func(skin string) []string { return chainFrom(mods, skin) },
		})
	}
	_ = os.Remove(workDir(paks)) // only removed when empty
	if err != nil {
		sw.Report = "Failed: " + err.Error()
		return sw, err
	}
	// remove the old copy wherever it is, then install into ~mods (or disabled if off)
	_ = removeSwapFiles(paks, res.Stem)
	if old := sw.ModStem; old != "" && old != res.Stem {
		_ = removeSwapFiles(paks, old) // built by an older version under the old name
		withState(func(s *State) {
			if meta, ok := s.ModMeta[old]; ok {
				s.ModMeta[res.Stem] = meta
				delete(s.ModMeta, old)
			}
			for i := range s.Profiles {
				for j, k := range s.Profiles[i].Mods {
					if k == old {
						s.Profiles[i].Mods[j] = res.Stem
					}
				}
			}
		})
	}
	target := modsDir(paks)
	if !sw.Enabled {
		target = disabledDir(paks)
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return sw, err
	}
	for _, f := range res.Files {
		if err := copyFile(f, filepath.Join(target, filepath.Base(f))); err != nil {
			return sw, err
		}
	}
	sw.ModStem = res.Stem
	sw.BuiltAt = time.Now().Unix()
	sw.GameFP = gameFingerprint(paks)
	sw.Inputs = r.Inputs()
	sw.Report = res.Summary
	sw.Chained = nil
	sw.Base = res.Base
	chain = append(chain, res.BaseChain...)
	if sw.Kind != "emote" && sw.Parts.Sounds {
		chain = append(chain, soundBase(mods, sw.Dst)...) // the sound mods its banks build on
	}
	sw.ChainFP = chainFP(chain) + emoteSetFP(snapshot().Swaps, sw) + swapFormat(sw)
	for _, c := range chain {
		sw.Chained = append(sw.Chained, prettyStem(strings.TrimSuffix(filepath.Base(c), filepath.Ext(c))))
	}
	jlog("  ✓ Built and installed")
	return sw, nil
}

func removeSwapFiles(paks, stem string) error {
	for _, root := range []string{modsDir(paks), disabledDir(paks)} {
		for _, e := range []string{".utoc", ".ucas", ".pak", ".bak_repak"} {
			_ = os.Remove(filepath.Join(root, stem+e))
		}
		_ = os.Remove(filepath.Join(root, swapSoundsStem(stem)+".pak"))
	}
	return nil
}

var (
	skinNames  = map[string]string{} // built-in list
	gameNameMu sync.RWMutex
	gameNames  = map[string]string{} // read from the game, for skins the list doesn't name
)

// useGameNames lets log lines and mod descriptions name skins the built-in list lacks.
func useGameNames(g *GameIndex) {
	// indexes read before the game's other way of naming default emotes was known
	for hero := range g.Emotes {
		for _, id := range []string{hero + "001201", hero + "001301"} { // default emote, default MVP
			if g.EmoteNames != nil && g.EmoteNames[id] == "" {
				g.EmoteNames[id] = "Default"
			}
		}
	}
	m := map[string]string{}
	for id, n := range g.Names {
		m[id] = n
	}
	for id, c := range g.Chromas {
		m[id] = c[0]
	}
	for id, n := range g.EmoteNames {
		m[id] = n
	}
	gameNameMu.Lock()
	gameNames = m
	gameNameMu.Unlock()
}

// nameOf returns a skin's name from the built-in list, else from the game.
func nameOf(id string) (string, bool) {
	if n, ok := skinNames[id]; ok {
		return n, true
	}
	gameNameMu.RLock()
	defer gameNameMu.RUnlock()
	n, ok := gameNames[id]
	return n, ok
}

func loadSkinNames() {
	var heroes []struct {
		ID string     `json:"id"`
		N  string     `json:"n"`
		S  [][]string `json:"s"`
	}
	_ = json.Unmarshal([]byte(skinsJSON), &heroes)
	var chromas [][]string
	_ = json.Unmarshal([]byte(chromasJSON), &chromas)
	for _, c := range chromas {
		if len(c) >= 2 {
			skinNames[c[0]] = c[1]
		}
	}
	for _, h := range heroes {
		for _, s := range h.S {
			if len(s) == 2 && !strings.HasPrefix(s[1], "Skin_") {
				skinNames[s[0]] = s[1]
			}
		}
	}
}

// shownSkins lists, per hero, the skins its skin swaps that are on show.
func shownSkins(swaps []Swap) map[string][]string {
	out := map[string][]string{}
	for _, o := range swaps {
		if o.Kind == "" && o.Enabled && o.BuiltAt > 0 && len(o.Dst) == 7 {
			out[o.Dst[:4]] = append(out[o.Dst[:4]], o.Src)
		}
	}
	return out
}

// otherEmoteSwaps lists the hero's other emote swaps that are on: their changes to the
// hero's emote tables go into every one of its emote swaps' mods.
//
// MVP swaps all change the one MVP table every hero shares: there, every other one.
func otherEmoteSwaps(swaps []Swap, sw Swap) []Swap {
	var out []Swap
	if sw.Kind != "emote" && sw.Kind != "mvp" {
		return nil
	}
	for _, o := range swaps {
		if o.Kind == sw.Kind && o.ID != sw.ID && o.Enabled && o.BuiltAt > 0 && (sw.Kind == "mvp" || o.EmoteHero() == sw.EmoteHero()) {
			out = append(out, o)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// emoteSetFP identifies which of the hero's emote swaps an emote swap's tables carry, so it
// is rebuilt when one is added, turned off or deleted. Empty when it is the only one.
func emoteSetFP(swaps []Swap, sw Swap) string {
	others := otherEmoteSwaps(swaps, sw)
	ver := ""
	if sw.Kind == "mvp" {
		// the MVP table carries the skin swaps' MVP versions too
		ver = mvpFormat
		for _, p := range showPairs(swaps) {
			ver += "|" + p[0] + ">" + p[1]
		}
	}
	if len(others) == 0 {
		return ver
	}
	parts := []string{sw.Src + ">" + sw.Dst}
	for _, o := range others {
		parts = append(parts, o.Src+">"+o.Dst)
	}
	sort.Strings(parts)
	return ver + "|emotes:" + strings.Join(parts, ",")
}

// swapFormat marks a swap built the current way for its kind, where that changed in a way
// that needs a rebuild (another hero's emotes: their hero-screen montage too).
func swapFormat(sw Swap) string {
	if crossEmote(sw) {
		return crossEmoteFormat
	}
	if sw.Kind == "" && sw.Parts.FX {
		return fxFormat
	}
	return ""
}

// fxFormat marks skin swaps whose effects only repoint the Default cues' assets. Older ones
// could swap a Default cue for another class, which crashes the game when another skin's
// cue built on it loads; they ask for a rebuild.
const fxFormat = "|fx-2"

// mvpFormat marks MVP swaps built the current way (with the played MVP's stage; ending in
// colour where its painting would be another skin's); older ones ask for a rebuild.
const mvpFormat = "|mvp-7"

// validEmoteHero fills in an emote swap's hero (the used emote's, unless that is one
// every hero has) and says whether the hero and used emote go together.
func validEmoteHero(dst string, hero *string) bool {
	if *hero == "" && !strings.HasPrefix(dst, "9999") {
		*hero = dst[:4]
	}
	h := *hero
	return len(h) == 4 && h != "9999" && (strings.HasPrefix(dst, h) || strings.HasPrefix(dst, "9999"))
}

// heroLabel names a hero for log lines.
func heroLabel(hero string) string {
	if n, ok := heroNames()[hero]; ok {
		return n
	}
	return hero
}

// heroNames lists hero names: the built-in list, then the game's.
func heroNames() map[string]string {
	out := map[string]string{}
	var heroes []struct {
		ID string `json:"id"`
		N  string `json:"n"`
	}
	_ = json.Unmarshal([]byte(skinsJSON), &heroes)
	for _, h := range heroes {
		out[h.ID] = h.N
	}
	gidxMu.Lock()
	if gidx != nil {
		for id, n := range gidx.Heroes {
			if _, ok := out[id]; !ok {
				out[id] = n
			}
		}
	}
	gidxMu.Unlock()
	return out
}

func skinLabel(id string) string {
	if n, ok := nameOf(id); ok {
		return n + " " + id
	}
	return id
}

// ---- HTTP ----

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(400)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func readBody(r *http.Request, v any) error {
	return json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v)
}

func modByKey(mods []*Mod, key string) *Mod {
	for _, m := range mods {
		if m.Key == key {
			return m
		}
	}
	return nil
}

// repairSwapPaks rewrites the companion .pak of swaps built by older versions, which the
// game skips since its September 2026 update. Copies Galacta turned off are left alone.
func repairSwapPaks() {
	s := snapshot()
	if !validPaks(s.Paks) || s.AES == "" {
		return
	}
	for _, sw := range s.Swaps {
		if sw.ModStem == "" {
			continue
		}
		for _, root := range []string{modsDir(s.Paks), disabledDir(s.Paks)} {
			p := filepath.Join(root, sw.ModStem+".pak")
			if CheckCompanionPak(p, s.AES).State == "old" {
				if err := WriteCompanionPak(p, s.AES); err != nil {
					logf("✗ Could not update the .pak of %s: %v", sw.ModStem, err)
				} else {
					logf("Updated the .pak of %s to the kind the game loads", sw.ModStem)
				}
			}
		}
	}
}

// compressSwaps compresses swaps built before the app compressed its mods.
func compressSwaps() {
	s := snapshot()
	if !validPaks(s.Paks) {
		return
	}
	for _, sw := range s.Swaps {
		if sw.ModStem == "" {
			continue
		}
		for _, root := range []string{modsDir(s.Paks), disabledDir(s.Paks)} {
			utoc := filepath.Join(root, sw.ModStem+".utoc")
			if _, err := os.Stat(utoc); err != nil {
				continue
			}
			if gameRunning() {
				return // the game reads mods while it starts; try again next time
			}
			if fixed, err := repairContainerHeader(utoc); fixed {
				jlog("Repaired %s (its index was compressed, which crashes the game)", sw.ModStem)
			} else if err != nil {
				jlog("Could not check %s: %v", sw.ModStem, err)
			}
			if containerCompressed(utoc) {
				continue
			}
			if before, after, err := compressContainer(utoc); err == nil {
				jlog("Compressed %s: %s to %s", sw.ModStem, mb(before), mb(after))
			}
		}
	}
}

func statusPayload() map[string]any {
	s := snapshot()
	paks := s.Paks
	found := validPaks(paks)
	fp := ""
	var bypass BypassInfo
	if found {
		fp = gameFingerprint(paks)
		bypass = checkBypass(paks)
	}
	rebuild := 0
	var mods []*Mod
	if found {
		mods = ScanMods(paks, retoc(), false)
	}
	for i := range s.Swaps {
		if m := modByKey(mods, s.Swaps[i].ModStem); m != nil && s.Swaps[i].BuiltAt > 0 {
			s.Swaps[i].Enabled = m.Enabled // where the files are is what the game sees
		}
	}
	for i := range s.Swaps {
		sw := &s.Swaps[i]
		sw.Stale = ""
		if sw.BuiltAt == 0 {
			continue
		}
		m := modByKey(mods, sw.ModStem)
		if found && m == nil {
			sw.Stale = "missing" // its mod files were deleted outside the app
		} else if m != nil && m.Load != "" {
			sw.Stale = "format"
		} else if sw.Kind == "" && sw.Parts.FX && !strings.Contains(sw.ChainFP, fxFormat) {
			sw.Stale = "unsafe"
		} else if sw.GameFP != "" && fp != "" && sw.GameFP != fp {
			sw.Stale = "game"
		} else if sw.Kind == "mvp" && !strings.Contains(sw.ChainFP, mvpFormat) {
			sw.Stale = "app"
		} else if crossEmote(*sw) && !strings.Contains(sw.ChainFP, crossEmoteFormat) {
			sw.Stale = "app"
		} else if found && chainFP(swapChain(mods, *sw))+emoteSetFP(s.Swaps, *sw)+swapFormat(*sw) != sw.ChainFP {
			sw.Stale = "mods"
		}
		if sw.Stale != "" {
			rebuild++
		}
	}
	if s.Swaps == nil {
		s.Swaps = []Swap{}
	}
	if found {
		for i := range s.Swaps {
			if sw := &s.Swaps[i]; sw.Kind == "" && sw.Parts.Model {
				sw.AlsoOn = sharedModelSkins(paks, sw.Dst)
			}
		}
	}
	h := sha1.New()
	for _, m := range mods {
		fmt.Fprintf(h, "%s|%v|%d|%s|%v\n", m.Key, m.Enabled, m.Size, m.Load, m.GalactaOff)
	}
	modsFP := hex.EncodeToString(h.Sum(nil))[:16]
	// what swaps are built from (not the swaps' own mods): a rebuild that leaves a swap out
	// of step doesn't start another until one of these changes
	hi := sha1.New()
	for _, m := range mods {
		if !m.IsSwap {
			fmt.Fprintf(hi, "%s|%v|%d|%v\n", m.Key, m.Enabled, m.Size, m.GalactaOff)
		}
	}
	inputs := fp + "|" + hex.EncodeToString(hi.Sum(nil))[:16]
	if s.Profiles == nil {
		s.Profiles = []Profile{}
	}
	note, noteSeq := heldNote()
	checkPatch(paks)
	maybeReconcile(s, found, inputs)
	job.Lock()
	jobNow := map[string]any{"running": job.running, "title": job.title, "seq": job.seq}
	job.Unlock()
	// a game crash not yet seen, with the mods it points at
	var crash *CrashInfo
	if ci := latestCrash(); ci != nil && ci.ID != s.CrashSeen && time.Since(ci.Time) < 7*24*time.Hour {
		c := *ci
		var deps map[string][]string
		if found {
			deps = crashBuildsOn(ci, paks, retoc())
		}
		c.Suspects = crashSuspects(ci, mods, s.Swaps, deps)
		crash = &c
	}
	for i := range s.Profiles {
		if s.Profiles[i].Mods == nil {
			s.Profiles[i].Mods = []string{}
		}
	}
	return map[string]any{
		"portraits": portraitStatus(),
		"paks":      paks, "found": found, "aes": s.AES, "running": gameRunning(), "updating": gameUpdating(), "bypass": bypass,
		"fp": fp, "rebuild": rebuild, "swaps": s.Swaps, "profiles": s.Profiles, "modsFP": modsFP,
		"dataDir": dataDir, "held": heldList(), "heldNote": note, "heldSeq": noteSeq, "crash": crash, "patch": s.Patch,
		"job": jobNow, "nexus": nexusStatus(s), "app": appUpdateStatus(s), "onGameStart": s.OnGameStart,
		"modsChecked": map[string]any{"fp": s.ModsCheckedFP, "at": s.ModsCheckedAt},
	}
}

// nexusStatus is the Settings line on Nexus: whose key, when last checked (never the key).
func nexusStatus(s State) map[string]any {
	maybeCheckNexus(s)
	nexusRun.Lock()
	defer nexusRun.Unlock()
	h, _ := nxmHandler()
	out := map[string]any{"hasKey": s.NexusKey != "", "user": s.NexusUser, "checked": s.NexusChecked, "running": nexusRun.running, "last": nexusRun.last, "handler": h, "hadOther": s.NexusPrevHandler != ""}
	nexusPick.Lock()
	if nexusPick.Token != "" && time.Since(nexusPick.at) < time.Hour {
		out["pick"] = map[string]any{"token": nexusPick.Token, "sets": nexusPick.Sets, "name": nexusPick.Name, "seq": nexusPick.Seq}
	}
	nexusPick.Unlock()
	return out
}

func routes() *http.ServeMux {
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Token") != apiToken && r.URL.Query().Get("t") != apiToken {
				http.Error(w, "forbidden", 403)
				return
			}
			// a bug in a handler shows as an error message, not a dropped connection
			rec := &errRecorder{ResponseWriter: w}
			defer func() {
				if e := recover(); e != nil {
					logPanic(r.URL.Path, e)
					fail(w, fmt.Errorf("internal error in %s: %v", r.URL.Path, e))
				}
			}()
			h(rec, r)
			if rec.status >= 400 && rec.status != 404 { // 404: a portrait or texture not there yet
				msg := strings.TrimSpace(string(rec.body))
				var j struct{ Error string }
				if json.Unmarshal(rec.body, &j) == nil && j.Error != "" {
					msg = j.Error
				}
				logf("✗ %s: %s", r.URL.Path, msg)
			}
		}
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || r.URL.Query().Get("t") != apiToken {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		html := strings.Replace(indexHTML, "__SKINS__", skinsJSON, 1)
		html = strings.Replace(html, "__TOKEN__", apiToken, 1)
		html = strings.Replace(html, "__CHROMAS__", chromasJSON, 1)
		io.WriteString(w, html)
	})
	mux.HandleFunc("/api/status", auth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, statusPayload()) }))
	mux.HandleFunc("/api/config", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Paks, AES string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		in.Paks = strings.Trim(strings.TrimSpace(in.Paks), `"`)
		if in.Paks != "" && !validPaks(in.Paks) {
			fail(w, errors.New("that folder has no game files. It should end in MarvelGame\\Marvel\\Content\\Paks"))
			return
		}
		withState(func(s *State) { s.Paks, s.AES = in.Paks, strings.TrimSpace(in.AES) })
		if in.Paks != "" {
			go PrefetchPortraits(in.Paks, retoc())
		}
		writeJSON(w, statusPayload())
	}))
	mux.HandleFunc("/api/detect", auth(func(w http.ResponseWriter, r *http.Request) {
		p := detectPaks()
		if p == "" {
			fail(w, errors.New("couldn't find Marvel Rivals automatically. Paste the Paks folder path"))
			return
		}
		withState(func(s *State) { s.Paks = p })
		writeJSON(w, statusPayload())
	}))
	mux.HandleFunc("/api/gameskins", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		if !validPaks(s.Paks) {
			writeJSON(w, map[string]any{"skins": map[string][]string{}})
			return
		}
		g, err := LoadGameIndex(s.Paks, retoc(), r.URL.Query().Get("build") == "1")
		if err != nil || g == nil {
			writeJSON(w, map[string]any{"skins": map[string][]string{}, "pending": true})
			return
		}
		writeJSON(w, map[string]any{"skins": g.Skins, "names": g.Names, "heroes": g.Heroes, "chromas": g.Chromas})
	}))
	mux.HandleFunc("/api/emotes", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		if !validPaks(s.Paks) {
			fail(w, errors.New("the game folder isn't set. Open Settings and press Find game"))
			return
		}
		// reading the game's file list takes minutes the first time: it runs in the
		// background and the page asks again
		pending := func() {
			if e, _ := gidxErr.Load().(string); e != "" && !gidxBuilding.Load() {
				gidxErr.Store("")
				fail(w, fmt.Errorf("could not read the game's file list: %s", e))
				return
			}
			go buildGameIndex(s.Paks)
			writeJSON(w, map[string]any{"pending": true})
		}
		if !gidxMu.TryLock() {
			pending() // being built
			return
		}
		gidxMu.Unlock()
		g, err := LoadGameIndex(s.Paks, retoc(), false)
		if err != nil || g == nil || g.Ver < gameIndexVer {
			pending()
			return
		}
		type emote struct {
			ID     string   `json:"id"`
			Name   string   `json:"name"`
			Bodies []string `json:"bodies"`
			Lobby  bool     `json:"lobby"`
		}
		heroes := map[string][]emote{}
		for hero, files := range g.Emotes {
			for id, fs := range heroEmotes(files) {
				e := emote{ID: id, Name: g.EmoteNames[id]}
				bodies := map[string]bool{}
				for _, f := range fs {
					bodies[f.Body] = true
					e.Lobby = e.Lobby || strings.HasPrefix(f.Kind, "_Lobby")
				}
				for b := range bodies {
					e.Bodies = append(e.Bodies, b)
				}
				sort.Strings(e.Bodies)
				heroes[hero] = append(heroes[hero], e)
			}
			sort.Slice(heroes[hero], func(i, j int) bool { return heroes[hero][i].ID < heroes[hero][j].ID })
		}
		writeJSON(w, map[string]any{"heroes": heroes, "heroNames": heroNames()})
	}))
	mux.HandleFunc("/api/mvps", auth(func(w http.ResponseWriter, r *http.Request) {
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		rt := retoc()
		if err := os.MkdirAll(workDir(paks), 0o755); err != nil {
			fail(w, err)
			return
		}
		rows, err := gameMVPs(rt, paks, workDir(paks))
		if err != nil {
			fail(w, err)
			return
		}
		var g *GameIndex
		if gidxMu.TryLock() { // not while the index is being built: names are only nicer
			gidxMu.Unlock()
			g, _ = LoadGameIndex(paks, rt, false)
		}
		name := func(id string) string {
			if g != nil {
				if n := g.EmoteNames[id]; n != "" {
					return n
				}
			}
			if id[4:] == "001301" {
				return "Default"
			}
			return ""
		}
		lists := mvpLists(rows, name)
		names := map[string]string{}
		// the MVPs that come with each skin (suggested for skin swaps that show it)
		forSkin := map[string][]string{}
		for h := range lists {
			names[h] = heroLabel(h)
			skins := map[string]string{}
			for k := range rows[mvpDefault(h)].skins {
				skins[k] = ""
			}
			if g != nil {
				for _, k := range g.Skins[h] {
					skins[k] = ""
				}
				for k, c := range g.Chromas {
					if strings.HasPrefix(k, h) && len(k) == 7 {
						skins[k] = c[1]
					}
				}
			}
			for k, base := range skins {
				if l := skinMVPs(rows, k, base); len(l) > 0 {
					forSkin[k] = l
				}
			}
		}
		writeJSON(w, map[string]any{"heroes": lists, "heroNames": names, "forSkin": forSkin})
	}))
	mux.HandleFunc("/api/emotes/details", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		hero := r.URL.Query().Get("hero")
		if !validPaks(s.Paks) || len(hero) != 4 || !gidxMu.TryLock() {
			writeJSON(w, map[string]any{"pending": true})
			return
		}
		g := gidx
		gidxMu.Unlock()
		if g == nil {
			writeJSON(w, map[string]any{"pending": true})
			return
		}
		d := heroEmoteDetails(s.Paks, hero, g.Emotes[hero])
		if d == nil {
			writeJSON(w, map[string]any{"pending": true})
			return
		}
		writeJSON(w, map[string]any{"details": d})
	}))
	mux.HandleFunc("/api/portrait", auth(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if !skinIDRe.MatchString(id) || len(id) != 7 {
			http.NotFound(w, r)
			return
		}
		ok := RequestPortrait(id, func() (string, Retoc) { return snapshot().Paks, retoc() })
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "max-age=86400")
		http.ServeFile(w, r, portraitFile(id))
	}))
	mux.HandleFunc("/api/portrait/candidates", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		g, err := LoadGameIndex(s.Paks, retoc(), true)
		if err != nil || g == nil {
			fail(w, errors.New("game index not ready"))
			return
		}
		writeJSON(w, map[string]any{"candidates": portraitCandidates(g, r.URL.Query().Get("id")), "uiCount": len(g.UI)})
	}))
	mux.HandleFunc("/api/portrait/test", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		lines, err := TestPortraits(s.Paks, retoc(), r.URL.Query().Get("id"))
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]any{"lines": lines})
	}))
	mux.HandleFunc("/api/portrait/retry", auth(func(w http.ResponseWriter, r *http.Request) {
		ents, _ := os.ReadDir(filepath.Join(dataDir, "cache", "portraits"))
		for _, e := range ents {
			if strings.HasSuffix(e.Name(), ".none") {
				os.Remove(filepath.Join(dataDir, "cache", "portraits", e.Name()))
			}
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/swaps/add", auth(guard("/api/swaps/add", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Kind     string
			Src, Dst string
			Hero     string // emote swaps: the hero (the used emote can be one every hero has)
			Parts    Parts
			Fit      string // another hero's emote or MVP: "" or "anim" (see Swap.Fit)
		}
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		emote, mvp := in.Kind == "emote", in.Kind == "mvp"
		switch {
		case mvp && (len(in.Src) != 10 || len(in.Dst) != 10 || in.Src == in.Dst):
			fail(w, errors.New("pick two different MVPs"))
			return
		case emote && (len(in.Src) != 10 || len(in.Dst) != 10 || in.Src == in.Dst):
			fail(w, errors.New("pick two different emotes"))
			return
		case emote && !validEmoteHero(in.Dst, &in.Hero):
			fail(w, errors.New("pick the hero, then an emote of that hero to use"))
			return
		case !emote && !mvp && (len(in.Src) != 7 || len(in.Dst) != 7 || in.Src[:4] != in.Dst[:4] || in.Src == in.Dst):
			fail(w, errors.New("pick two different skins of the same hero"))
			return
		}
		label := skinLabel
		switch {
		case emote:
			label = emoteLabel
			in.Kind, in.Parts = "emote", Parts{}
		case mvp:
			label = emoteLabel
			in.Parts, in.Hero = Parts{}, ""
		default:
			in.Kind = ""
		}
		s := snapshot()
		for _, sw := range s.Swaps {
			if sw.Kind == in.Kind && sw.Dst == in.Dst && sw.Src != in.Src && (!emote || sw.EmoteHero() == in.Hero) {
				fail(w, fmt.Errorf("%s is already replaced by %s. Delete that swap first", label(in.Dst), label(sw.Src)))
				return
			}
		}
		id := in.Src + "-" + in.Dst
		if mvp {
			id = "M" + id
		} else if emote {
			id = "E" + id
			if strings.HasPrefix(in.Dst, "9999") {
				id += "-" + in.Hero
			}
		} else if !mvp {
			in.Hero = ""
		}
		cross := (emote && in.Src[:4] != in.Hero && in.Src[:4] != "9999") || (mvp && in.Src[:4] != in.Dst[:4])
		if !cross || in.Fit != "anim" {
			in.Fit = ""
		}
		sw := Swap{Kind: in.Kind, ID: id, Src: in.Src, Dst: in.Dst, Parts: in.Parts, Enabled: true, Hero: in.Hero, Fit: in.Fit}
		err = startJob("Building swap", func() error {
			built, err := buildOne(paks, sw)
			withState(func(s *State) {
				for i := range s.Swaps {
					if s.Swaps[i].ID == built.ID {
						s.Swaps = append(s.Swaps[:i], s.Swaps[i+1:]...)
						break
					}
				}
				if err == nil || built.BuiltAt > 0 {
					s.Swaps = append(s.Swaps, built)
				}
			})
			if err == nil {
				// the hero's other emote swaps' mods hold its emote tables too: add this one's change
				for _, o := range otherEmoteSwaps(snapshot().Swaps, built) {
					jlog("")
					jlog("Updating %s on %s so the two don't undo each other", emoteLabel(o.Src), emoteLabel(o.Dst))
					if ob, oerr := buildOne(paks, o); oerr == nil {
						withState(func(s *State) {
							for i := range s.Swaps {
								if s.Swaps[i].ID == ob.ID {
									s.Swaps[i] = ob
								}
							}
						})
					} else {
						jlog("  ✗ %v", oerr)
					}
				}
			}
			return err
		})
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"started": true})
	})))
	rebuild := func(ids []string) error {
		paks, err := requireGame()
		if err != nil {
			return err
		}
		// MVP swaps share the game's one MVP table: rebuilding one rebuilds them all
		if len(ids) > 0 {
			for _, o := range snapshot().Swaps {
				if o.Kind != "mvp" || contains(ids, o.ID) || !o.Enabled || o.BuiltAt == 0 {
					continue
				}
				for _, id := range ids {
					if strings.HasPrefix(id, "M") {
						ids = append(ids, o.ID)
						break
					}
				}
			}
		}
		return startJob("Rebuilding swaps", func() error {
			failed := rebuildSwapsNow(paks, ids)
			if failed > 0 {
				return fmt.Errorf("%d swap(s) could not be rebuilt", failed)
			}
			jlog("")
			jlog("Done.")
			return nil
		})
	}
	watchHeld(rebuild)
	mux.HandleFunc("/api/patch/dismiss", auth(func(w http.ResponseWriter, r *http.Request) {
		withState(func(s *State) {
			if s.Patch != nil {
				s.Patch.Seen = true
			}
		})
		writeJSON(w, statusPayload())
	}))
	mux.HandleFunc("/api/crash/dismiss", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ID string }
		_ = readBody(r, &in)
		withState(func(s *State) { s.CrashSeen = in.ID })
		writeJSON(w, statusPayload())
	}))
	mux.HandleFunc("/api/held/cancel", auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]int{"cancelled": cancelHeld()})
	}))
	mux.HandleFunc("/api/swaps/rebuild", auth(guard("/api/swaps/rebuild", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ IDs []string }
		_ = readBody(r, &in)
		if err := rebuild(in.IDs); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"started": true})
	})))
	mux.HandleFunc("/api/swaps/toggle", auth(guard("/api/swaps/toggle", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID string
			On bool
		}
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		var stem string
		withState(func(s *State) {
			for i := range s.Swaps {
				if s.Swaps[i].ID == in.ID {
					s.Swaps[i].Enabled = in.On
					stem = s.Swaps[i].ModStem
				}
			}
		})
		if stem != "" {
			if err := SetModEnabled(paks, stem, in.On); err != nil {
				fail(w, err)
				return
			}
		}
		logf("Swap %s turned %s", firstNonEmpty(stem, in.ID), onOff(in.On))
		writeJSON(w, statusPayload())
	})))
	mux.HandleFunc("/api/swaps/delete", auth(guard("/api/swaps/delete", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ ID string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		gone := in.ID
		withState(func(s *State) {
			for i := range s.Swaps {
				if s.Swaps[i].ID == in.ID {
					if s.Swaps[i].ModStem != "" {
						gone = s.Swaps[i].ModStem
						_ = removeSwapFiles(paks, s.Swaps[i].ModStem)
					}
					s.Swaps = append(s.Swaps[:i], s.Swaps[i+1:]...)
					break
				}
			}
		})
		logf("Swap %s deleted", gone)
		writeJSON(w, statusPayload())
	})))
	mux.HandleFunc("/api/mods", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		mods := ScanMods(s.Paks, retoc(), r.URL.Query().Get("list") == "1")
		writeJSON(w, map[string]any{"mods": mods, "modsDir": modsDir(s.Paks), "disabledDir": disabledDir(s.Paks)})
	}))
	mux.HandleFunc("/api/mods/toggle", auth(guard("/api/mods/toggle", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Key string
			On  bool
		}
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err == nil {
			err = SetModEnabled(paks, in.Key, in.On)
		}
		if err == nil {
			withState(func(s *State) {
				for i := range s.Swaps {
					if s.Swaps[i].ModStem == in.Key {
						s.Swaps[i].Enabled = in.On
					}
				}
			})
		}
		if err != nil {
			fail(w, err)
			return
		}
		logf("Mod %s turned %s", in.Key, onOff(in.On))
		writeJSON(w, map[string]bool{"ok": true})
	})))
	mux.HandleFunc("/api/mods/delete", auth(guard("/api/mods/delete", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Key string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err == nil {
			err = DeleteMod(paks, in.Key)
		}
		if err != nil {
			fail(w, err)
			return
		}
		logf("Mod %s deleted", in.Key)
		withState(func(s *State) {
			delete(s.ModMeta, in.Key)
			for i := range s.Swaps {
				if s.Swaps[i].ModStem == in.Key {
					s.Swaps = append(s.Swaps[:i], s.Swaps[i+1:]...)
					break
				}
			}
		})
		writeJSON(w, map[string]bool{"ok": true})
	})))
	mux.HandleFunc("/api/mods/repair", auth(guard("/api/mods/repair", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Key string
			All bool
		}
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		aes := snapshot().AES
		if in.All {
			n, bad := 0, 0
			for _, m := range ScanMods(paks, retoc(), false) {
				if m.Load == "fix" && !m.GalactaOff {
					if RepairMod(paks, m.Key, aes) == nil {
						n++
					} else {
						bad++
					}
				}
			}
			writeJSON(w, map[string]int{"fixed": n, "failed": bad})
			return
		}
		if err := RepairMod(paks, in.Key, aes); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]int{"fixed": 1})
	})))
	// the Fixer tab: fix one mod again, or undo a fix (its updated copy)
	mux.HandleFunc("/api/mods/fix", auth(guard("/api/mods/fix", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Key string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		key := in.Key
		if from := snapshot().ModChecks[key].From; from != "" {
			key = from // an updated copy: made again from its original
		}
		gfp := gameFingerprint(paks)
		if err := startJob("Fixing "+prettyStem(filepath.Base(filepath.FromSlash(key))), func() error {
			checkModsNow(paks, gfp, snapshot().ModsCheckedFor, true, key)
			return nil
		}); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"started": true})
	})))
	mux.HandleFunc("/api/mods/undo-fix", auth(guard("/api/mods/undo-fix", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Key string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		orig, err := undoModFix(paks, in.Key)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]string{"original": orig})
	})))
	mux.HandleFunc("/api/mods/check", auth(guard("/api/mods/check", func(w http.ResponseWriter, r *http.Request) {
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		gfp := gameFingerprint(paks)
		if err := startJob("Checking your mods against this game version", func() error {
			checkModsNow(paks, gfp, snapshot().ModsCheckedFor, true)
			return nil
		}); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"started": true})
	})))
	mux.HandleFunc("/api/mods/meta", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Key, Name, Notes string
			Nexus            *string // a Nexus link or mod ID; "" takes it off
		}
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		var ref *NexusRef
		if in.Nexus != nil && strings.TrimSpace(*in.Nexus) != "" {
			id, ok := parseNexusLink(*in.Nexus)
			if !ok {
				fail(w, errors.New("that isn't a Nexus Mods link for Marvel Rivals (nexusmods.com/marvelrivals/mods/…) or a mod number"))
				return
			}
			ref = &NexusRef{ID: id, From: "you"}
		}
		withState(func(s *State) {
			was := s.ModMeta[in.Key]
			meta := ModMeta{Name: strings.TrimSpace(in.Name), Notes: strings.TrimSpace(in.Notes), Nexus: was.Nexus}
			if in.Nexus != nil {
				meta.Nexus = ref
				if ref != nil && was.Nexus != nil && was.Nexus.ID == ref.ID {
					meta.Nexus = was.Nexus // the same page: keep the version it knows
				}
			}
			s.ModMeta[in.Key] = meta
		})
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/mods/remove-all", auth(guard("/api/mods/remove-all", func(w http.ResponseWriter, r *http.Request) {
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		n := 0
		for _, m := range ScanMods(paks, retoc(), false) {
			if m.Enabled {
				if err := SetModEnabled(paks, m.Key, false); err == nil {
					n++
				}
			}
		}
		withState(func(s *State) {
			for i := range s.Swaps {
				s.Swaps[i].Enabled = false
			}
		})
		writeJSON(w, map[string]int{"moved": n})
	})))
	mux.HandleFunc("/api/mods/upload", auth(func(w http.ResponseWriter, r *http.Request) {
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		if err := r.ParseMultipartForm(64 << 20); err != nil {
			fail(w, err)
			return
		}
		tmp, err := os.MkdirTemp(filepath.Join(dataDir, "work"), "upload-")
		if err != nil {
			fail(w, err)
			return
		}
		defer os.RemoveAll(tmp)
		files := map[string]string{}
		for _, fh := range r.MultipartForm.File["files"] {
			name := filepath.Base(fh.Filename)
			src, err := fh.Open()
			if err != nil {
				fail(w, err)
				return
			}
			p := filepath.Join(tmp, name)
			out, err := os.Create(p)
			if err == nil {
				_, err = io.Copy(out, src)
				out.Close()
			}
			src.Close()
			if err != nil {
				fail(w, err)
				return
			}
			files[name] = p
		}
		tok, sets, err := PrepareInstall(paks, files)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]any{"token": tok, "sets": sets})
	}))
	mux.HandleFunc("/api/mods/install", auth(guard("/api/mods/install", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token string
			Keys  []string
		}
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		n, err := FinishInstall(paks, in.Token, in.Keys, snapshot().AES)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]any{"installed": n, "notes": installNotes})
	})))
	mux.HandleFunc("/api/mods/sound", auth(guard("/api/mods/sound", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Key string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		msg, err := OptimizeSoundMod(paks, in.Key, snapshot().AES)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]string{"message": msg})
	})))
	mux.HandleFunc("/api/profiles/save", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name string }
		if err := readBody(r, &in); err != nil || strings.TrimSpace(in.Name) == "" {
			fail(w, errors.New("give the profile a name"))
			return
		}
		s := snapshot()
		var on []string
		for _, m := range ScanMods(s.Paks, retoc(), false) {
			if m.Enabled {
				on = append(on, m.Key)
			}
		}
		sort.Strings(on)
		name := strings.TrimSpace(in.Name)
		withState(func(s *State) {
			for i := range s.Profiles {
				if strings.EqualFold(s.Profiles[i].Name, name) {
					s.Profiles[i].Mods = on
					return
				}
			}
			s.Profiles = append(s.Profiles, Profile{Name: name, Mods: on})
		})
		writeJSON(w, statusPayload())
	}))
	mux.HandleFunc("/api/profiles/apply", auth(guard("/api/profiles/apply", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		paks, err := requireGame()
		if err != nil {
			fail(w, err)
			return
		}
		s := snapshot()
		var prof *Profile
		for i := range s.Profiles {
			if s.Profiles[i].Name == in.Name {
				prof = &s.Profiles[i]
			}
		}
		if prof == nil {
			fail(w, errors.New("profile not found"))
			return
		}
		missing := 0
		for _, m := range ScanMods(paks, retoc(), false) {
			want := contains(prof.Mods, m.Key)
			if m.Enabled != want {
				if err := SetModEnabled(paks, m.Key, want); err != nil {
					fail(w, err)
					return
				}
			}
		}
		all := map[string]bool{}
		for _, m := range ScanMods(paks, retoc(), false) {
			all[m.Key] = true
		}
		for _, k := range prof.Mods {
			if !all[k] {
				missing++
			}
		}
		withState(func(s *State) {
			for i := range s.Swaps {
				s.Swaps[i].Enabled = contains(prof.Mods, s.Swaps[i].ModStem)
			}
		})
		writeJSON(w, map[string]int{"missing": missing})
	})))
	mux.HandleFunc("/api/profiles/delete", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name string }
		_ = readBody(r, &in)
		withState(func(s *State) {
			for i := range s.Profiles {
				if s.Profiles[i].Name == in.Name {
					s.Profiles = append(s.Profiles[:i], s.Profiles[i+1:]...)
					return
				}
			}
		})
		writeJSON(w, statusPayload())
	}))
	mux.HandleFunc("/api/job", auth(func(w http.ResponseWriter, r *http.Request) {
		var since int
		fmt.Sscan(r.URL.Query().Get("since"), &since)
		job.Lock()
		defer job.Unlock()
		if since < 0 || since > len(job.lines) {
			since = 0
		}
		writeJSON(w, map[string]any{"running": job.running, "title": job.title, "ok": job.ok, "lines": job.lines[since:], "next": len(job.lines), "seq": job.seq})
	}))
	mux.HandleFunc("/api/open", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		p := map[string]string{"mods": modsDir(s.Paks), "disabled": disabledDir(s.Paks), "data": dataDir, "built": filepath.Join(dataDir, "built"), "shots": shotsDir(), "logs": logsDir()}[r.URL.Query().Get("what")]
		if p != "" {
			_ = os.MkdirAll(p, 0o755)
			openPath(p)
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/nexus/key", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Key string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		key := strings.TrimSpace(in.Key)
		setLogSecrets(key, snapshot().NexusKey)
		user := ""
		if key != "" {
			var err error
			if user, err = nexusValidate(key); err != nil {
				fail(w, err)
				return
			}
		}
		withState(func(s *State) {
			s.NexusKey, s.NexusUser = key, user
			if key != "" {
				s.NexusChecked = 0 // check with it now
			}
		})
		setLogSecrets(key)
		if key != "" {
			go func() { _, _ = checkNexus(false) }()
		}
		writeJSON(w, map[string]string{"user": user})
	}))
	// what the window does when the game starts (tray_windows.go)
	mux.HandleFunc("/api/settings/game-start", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Value string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		switch in.Value {
		case "", "minimize", "none":
		default:
			fail(w, fmt.Errorf("unknown choice %q", in.Value))
			return
		}
		withState(func(s *State) { s.OnGameStart = in.Value })
		writeJSON(w, map[string]bool{"ok": true})
	}))
	// updating the app itself (updater.go)
	mux.HandleFunc("/api/update/check", auth(func(w http.ResponseWriter, r *http.Request) {
		refreshAppUpdate()
		appUpdate.Lock()
		e := appUpdate.err
		appUpdate.Unlock()
		out := appUpdateStatus(State{}) // a version skipped earlier still shows when asked
		out["error"] = e
		writeJSON(w, out)
	}))
	mux.HandleFunc("/api/update/skip", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Version string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		withState(func(s *State) { s.SkipUpdate = in.Version })
		logf("Update to version %s skipped", in.Version)
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/update/install", auth(func(w http.ResponseWriter, r *http.Request) {
		appUpdate.Lock()
		u := appUpdate.found
		appUpdate.Unlock()
		if u == nil {
			fail(w, errors.New("there's no update to install"))
			return
		}
		err := startJob("Updating Rivals Skin Changer to version "+u.Version, func() error {
			exe, err := installAppUpdate(u)
			if err != nil {
				return err
			}
			jlog("Version %s is in place. Restarting…", u.Version)
			go restartInto(exe)
			return nil
		})
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	// the newest log, for Settings > Logs > Copy log
	// the skins that wear a skin's model (a model swap onto it shows on them too)
	mux.HandleFunc("/api/skins/shares", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		out := []string{}
		if id := r.URL.Query().Get("skin"); validPaks(s.Paks) && skinIDRe.MatchString(id) && len(id) == 7 {
			if l := sharedModelSkins(s.Paks, id); l != nil {
				out = l
			}
		}
		writeJSON(w, map[string]any{"skins": out})
	}))
	mux.HandleFunc("/api/logs", auth(func(w http.ResponseWriter, r *http.Request) {
		text, path := recentLog(2 << 20)
		writeJSON(w, map[string]string{"text": text, "path": path})
	}))
	// errors in the window's own script
	mux.HandleFunc("/api/log", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Msg string }
		if err := readBody(r, &in); err == nil && in.Msg != "" && uiLogBudget.Add(-1) >= 0 {
			if len(in.Msg) > 2000 {
				in.Msg = in.Msg[:2000] + "…"
			}
			logf("✗ window: %s", in.Msg)
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/preview", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		if !validPaks(s.Paks) {
			fail(w, errors.New("set the game folder first"))
			return
		}
		mods := "all"
		switch r.URL.Query().Get("mods") {
		case "0":
			mods = "none"
		case "swaps":
			mods = "swaps"
		}
		m, err := previewFor(s.Paks, r.URL.Query().Get("skin"), r.URL.Query().Get("lobby") == "1", mods)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, m)
	}))
	mux.HandleFunc("/api/preview/anim", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		if !validPaks(s.Paks) {
			fail(w, errors.New("set the game folder first"))
			return
		}
		q := r.URL.Query()
		skin, emote := q.Get("skin"), q.Get("emote")
		if len(skin) != 7 {
			fail(w, errors.New("bad skin"))
			return
		}
		hero, body := skin[:4], q.Get("body")
		var files []string
		var swap *Swap
		if emote != "" {
			// the hero's emote files, from the game index (read when the Emotes page opened)
			if !gidxMu.TryLock() {
				fail(w, errors.New("the game's emotes are still being read"))
				return
			}
			gidxMu.Unlock()
			g, _ := LoadGameIndex(s.Paks, retoc(), false)
			if g == nil {
				fail(w, errors.New("the game's emotes haven't been read yet: open the Emotes page once"))
				return
			}
			files = g.Emotes[hero]
			// with mods: what an emote swap plays instead
			if q.Get("mods") == "1" {
				if sw := emoteSwapFor(s.Swaps, hero, emote); sw != nil {
					swap = sw
					if other := sw.Src[:4]; other != hero && other != "9999" {
						// another hero's emote: its files, its first figure
						files = g.Emotes[other]
						body = firstEmoteBody(files, sw.Src)
					}
				}
			}
		}
		played := emote
		if swap != nil {
			played = swap.Src
		}
		a, err := previewAnimFor(s.Paks, skin, body, played, files)
		if err != nil {
			fail(w, err)
			return
		}
		if swap != nil {
			c := *a
			c.From = swap.Src
			if other := swap.Src[:4]; other != hero && other != "9999" {
				c.Fit = "fit"
				if swap.Fit == "anim" {
					c.Fit = "follow"
				}
				c.Rest = b64f(a.rest)
			}
			a = &c
		}
		writeJSON(w, a)
	}))
	mux.HandleFunc("/api/preview/shot", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name, PNG string }
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(&in); err != nil { // a picture: bigger than other requests
			fail(w, err)
			return
		}
		p, err := saveShot(in.Name, in.PNG)
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]string{"path": p})
	}))
	mux.HandleFunc("/api/preview/warm", auth(func(w http.ResponseWriter, r *http.Request) {
		s := snapshot()
		if skin := r.URL.Query().Get("skin"); validPaks(s.Paks) && len(skin) == 7 {
			warmPreview(s.Paks, skin)
		}
		writeJSON(w, map[string]any{})
	}))
	mux.HandleFunc("/api/preview/tex", auth(func(w http.ResponseWriter, r *http.Request) {
		b, ok := previewTexture(r.URL.Query().Get("k"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(b)
	}))
	mux.HandleFunc("/api/nexus/nxm", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Link string }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		if err := startNexusInstall(in.Link); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/nexus/pick-done", auth(func(w http.ResponseWriter, r *http.Request) {
		nexusPick.Lock()
		nexusPick.Token = ""
		nexusPick.Unlock()
		writeJSON(w, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/api/nexus/handler", auth(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ On bool }
		if err := readBody(r, &in); err != nil {
			fail(w, err)
			return
		}
		who, cmd := nxmHandler()
		prev := snapshot().NexusPrevHandler
		if in.On && who == "other" {
			prev = cmd // given back when it's turned off
		}
		if err := setNXMHandler(in.On, map[bool]string{true: "", false: prev}[in.On]); err != nil {
			fail(w, fmt.Errorf("Windows didn't let the app change it: %v", err))
			return
		}
		withState(func(s *State) {
			if in.On {
				s.NexusPrevHandler = prev
			} else {
				s.NexusPrevHandler = ""
			}
		})
		h, _ := nxmHandler()
		writeJSON(w, map[string]string{"handler": h})
	}))
	mux.HandleFunc("/api/nexus/check", auth(func(w http.ResponseWriter, r *http.Request) {
		msg, err := checkNexus(true)
		if err != nil && msg == "" {
			fail(w, err)
			return
		}
		out := map[string]string{"message": msg}
		if err != nil {
			out["warning"] = err.Error()
		}
		writeJSON(w, out)
	}))
	mux.HandleFunc("/api/link", auth(func(w http.ResponseWriter, r *http.Request) {
		u := r.URL.Query().Get("u")
		if strings.HasPrefix(u, "https://") {
			openPath(u)
		}
		writeJSON(w, map[string]bool{"ok": true})
	}))
	return mux
}

func startServer() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	go http.Serve(ln, routes())
	writeInstance("http://" + ln.Addr().String())
	return "http://" + ln.Addr().String() + "/?t=" + apiToken, nil
}

func main() {
	if err := initDataDir(); err != nil {
		fatal("Rivals Skin Changer couldn't create its data folder: " + err.Error())
		return
	}
	loadState()
	// opened by a Nexus Mod Manager Download link: the app already running takes it
	link := nxmArg()
	if link != "" && handOff(link) {
		return
	}
	initLog() // from here a crash anywhere also lands in the log
	removeOldExe()
	go watchAppUpdates()
	loadListCache()
	loadSkinNames()
	resetPortraitCacheIfOld()
	if err := installRetoc(); err != nil {
		fatal("Rivals Skin Changer couldn't unpack its tools: " + err.Error())
		return
	}
	oodleDirs = []string{filepath.Join(dataDir, "bin")}
	if e := os.Getenv("RSC_RETOC"); e != "" {
		oodleDirs = append(oodleDirs, filepath.Dir(e))
	}
	if !gameRunning() {
		go func() {
			// swaps built under the older file names get their readable ones (with the game's
			// names read first), then the older builds' fixes
			if s := snapshot(); validPaks(s.Paks) {
				_, _ = LoadGameIndex(s.Paks, retoc(), false)
				renameSwapMods(s.Paks)
			}
			repairSwapPaks()
			compressSwaps()
		}()
	}
	go func() {
		// read every skin portrait in one pass in the background
		for i := 0; i < 600; i++ {
			s := snapshot()
			if validPaks(s.Paks) {
				PrefetchPortraits(s.Paks, retoc())
				return
			}
			time.Sleep(2 * time.Second)
		}
	}()
	url, err := startServer()
	if err != nil {
		fatal("Rivals Skin Changer couldn't start: " + err.Error())
		return
	}
	if link != "" {
		go func() {
			time.Sleep(2 * time.Second) // the window first
			if err := startNexusInstall(link); err != nil {
				fatal("Nexus download: " + err.Error())
			}
		}()
	}
	runWindow(url)
}
