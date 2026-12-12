package main

// After a game patch: the game's containers change (new Patch_… files, replaced chunks).
// Once the update is done, the app works out which game files it changed (the packages in
// the new or changed containers, the files in changed .pak archives), keeps that as a
// record from the old game fingerprint to the new one, and flags downloaded mods that
// replace any of them (they are what tends to break). The swaps then come up to date on
// their own (maybeReconcile): those built from files the update changed are rebuilt, the
// others are kept (updateTouches).

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PatchInfo is the last game update the app noticed.
type PatchInfo struct {
	At    time.Time           `json:"at"`
	Files int                 `json:"files"` // game files it changed
	Swaps int                 `json:"swaps"` // swaps queued to rebuild
	Mods  map[string]PatchHit `json:"mods"`  // mod key -> its files the update also changed
	Seen  bool                `json:"seen"`
}

// PatchHit is a mod's files that a game update also changed.
type PatchHit struct {
	Count  int      `json:"count"`
	Sample []string `json:"sample"`
	Stamp  string   `json:"stamp"` // the mod's .utoc then: a newer copy of the mod clears it
}

var patchBusy sync.Mutex

// listUtoc lists a container's packages (swappable in tests).
var listUtoc = func(r Retoc, utoc string) ([]string, error) { return r.List(utoc) }

// containersFP is gameFingerprint for the containers stamped by gameContainers: what the
// fingerprint was when they were seen.
func containersFP(c map[string]string) string {
	var parts []string
	for n, st := range c {
		at, size, ok := strings.Cut(st, "|")
		t, err := time.Parse(time.RFC3339, at)
		if !ok || err != nil {
			return ""
		}
		parts = append(parts, strings.ToLower(n)+":"+size+":"+strconv.FormatInt(t.Unix(), 10))
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	h := sha1.Sum([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(h[:8])
}

// gameContainers stamps the game's own .utoc files (name -> size and time).
func gameContainers(paks string) map[string]string {
	ents, err := os.ReadDir(paks)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.EqualFold(filepath.Ext(n), ".utoc") {
			continue
		}
		if info, err := e.Info(); err == nil {
			out[n] = info.ModTime().UTC().Format(time.RFC3339) + "|" + itoa(info.Size())
		}
	}
	return out
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// checkPatch notices a game update (cheap: the containers' sizes and times) and, once it
// is done, looks into it in the background.
func checkPatch(paks string) {
	if !validPaks(paks) || gameUpdate(paks) != "" {
		return // nothing yet, or still being written: look once it's done
	}
	cur := gameContainers(paks)
	if len(cur) == 0 {
		return
	}
	curPak := pakStamps(paks)
	s := snapshot()
	if s.SeenPaks == nil { // first look: nothing to compare with
		withState(func(s *State) { s.SeenPaks, s.SeenPakFiles = cur, curPak })
		return
	}
	var changed []string
	for n, st := range cur {
		if s.SeenPaks[n] != st {
			changed = append(changed, n)
		}
	}
	if len(changed) == 0 && len(cur) == len(s.SeenPaks) {
		if s.SeenPakFiles == nil {
			withState(func(s *State) { s.SeenPakFiles = curPak })
		}
		return
	}
	// the sound archives too (not seen before: all of them may have changed)
	var paksChanged []string
	pakKnown := s.SeenPakFiles != nil
	for n, st := range curPak {
		if s.SeenPakFiles[n] != st {
			paksChanged = append(paksChanged, n)
		}
	}
	if !patchBusy.TryLock() {
		return
	}
	sort.Strings(changed)
	sort.Strings(paksChanged)
	logf("Game update noticed: %d container(s) and %d .pak archive(s) changed (Steam build %s)", len(changed), len(paksChanged), steamBuildID(paks))
	from := containersFP(s.SeenPaks)
	go func() {
		defer patchBusy.Unlock()
		lookIntoPatch(paks, changed, cur, from, paksChanged, pakKnown, curPak)
	}()
}

// patchPending says whether a game update's changes are still being worked out (or not
// yet): the swaps wait for that record, so the ones it didn't touch are kept.
func patchPending(paks string) bool {
	if !patchBusy.TryLock() {
		return true
	}
	patchBusy.Unlock()
	seen := snapshot().SeenPaks
	if seen == nil {
		return false
	}
	cur := gameContainers(paks)
	if len(cur) != len(seen) {
		return true
	}
	for n, st := range cur {
		if seen[n] != st {
			return true
		}
	}
	return false
}

// pakStamps stamps the game's own .pak archives (the sound banks are in them).
func pakStamps(paks string) map[string]string {
	ents, err := os.ReadDir(paks)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.EqualFold(filepath.Ext(n), ".pak") {
			continue
		}
		if info, err := e.Info(); err == nil {
			out[n] = info.ModTime().UTC().Format(time.RFC3339) + "|" + itoa(info.Size())
		}
	}
	return out
}

func lookIntoPatch(paks string, changed []string, cur map[string]string, from string, paksChanged []string, pakKnown bool, curPak map[string]string) {
	r := retoc()
	rec := patchRecord{From: from, To: containersFP(cur), PakUnknown: !pakKnown}
	files := map[string]bool{}
	for _, n := range changed {
		paths, err := listUtoc(r, filepath.Join(paks, n))
		if err != nil {
			rec.Unknown = true // can't tell what it changed: everything counts as changed
			continue
		}
		for _, p := range paths {
			rec.Paths = append(rec.Paths, strings.ToLower(p))
		}
		for _, p := range gamePackages(paths) {
			files[strings.ToLower(p)] = true
		}
	}
	if pakKnown {
		aes := snapshot().AES
		for _, n := range paksChanged {
			a, err := openPakArchive(filepath.Join(paks, n), aes)
			if err != nil {
				rec.PakUnknown = true
				continue
			}
			for _, f := range a.Names() {
				rec.Paks = append(rec.Paks, strings.ToLower(f))
			}
			a.Close()
		}
	}
	if rec.From != "" && rec.To != "" {
		_ = savePatchRecord(rec)
	}
	hits := map[string]PatchHit{}
	for _, m := range ScanMods(paks, r, true) {
		if m.IsSwap || m.Kind == "galacta" {
			continue
		}
		var h PatchHit
		for _, p := range m.pkgs {
			if files[strings.ToLower(p)] {
				h.Count++
				if len(h.Sample) < 5 {
					h.Sample = append(h.Sample, p)
				}
			}
		}
		if h.Count > 0 {
			h.Stamp = cacheKey(m.utoc)
			hits[m.Key] = h
		}
	}
	// every built swap was made from the old files: they're out of step with the game now
	// (Stale "game"); once the update is done they're brought up to date on their own
	// (maybeReconcile), those whose files it didn't change without a rebuild
	var ids []string
	for _, sw := range snapshot().Swaps {
		if sw.BuiltAt > 0 {
			ids = append(ids, sw.ID)
		}
	}
	withState(func(s *State) {
		s.SeenPaks, s.SeenPakFiles = cur, curPak
		s.Patch = &PatchInfo{At: time.Now(), Files: len(files), Swaps: len(ids), Mods: hits}
	})
}

// patchRecord is what a game update changed, from one game fingerprint to the next: the
// packages in the containers it changed and the files in the archives it changed.
type patchRecord struct {
	From       string   `json:"from"`
	To         string   `json:"to"`
	Unknown    bool     `json:"unknown,omitempty"` // a changed container couldn't be listed
	Paths      []string `json:"paths"`             // lower case, "marvel/content/…"
	PakUnknown bool     `json:"pakUnknown,omitempty"`
	Paks       []string `json:"paks,omitempty"` // lower case
}

func patchRecordDir() string { return filepath.Join(dataDir, "cache", "patches") }

func savePatchRecord(rec patchRecord) error {
	if err := os.MkdirAll(patchRecordDir(), 0o755); err != nil {
		return err
	}
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if err := json.NewEncoder(z).Encode(rec); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(patchRecordDir(), rec.From+"_"+rec.To+".json.gz"), b.Bytes(), 0o644)
}

func loadPatchRecord(from string) *patchRecord {
	files, _ := filepath.Glob(filepath.Join(patchRecordDir(), from+"_*.json.gz"))
	sort.Strings(files)
	for _, f := range files {
		fh, err := os.Open(f)
		if err != nil {
			continue
		}
		var rec patchRecord
		z, err := gzip.NewReader(fh)
		if err == nil {
			err = json.NewDecoder(z).Decode(&rec)
		}
		fh.Close()
		if err == nil && rec.From == from {
			return &rec
		}
	}
	return nil
}

// updateTouches says whether the game updates since a swap was built changed what it was
// built from (or can't tell): the records from its game fingerprint to fp, matched against
// the filters its build read the game with, and, for a swap with sounds, the sound archives'
// files naming its skins. recs loads a record by its starting fingerprint.
func updateTouches(sw Swap, fp string, recs func(from string) *patchRecord) bool {
	if len(sw.Inputs) == 0 || contains(sw.Inputs, "*") || sw.GameFP == "" {
		return true
	}
	var filters []string
	for _, f := range sw.Inputs {
		filters = append(filters, strings.ToLower(f))
	}
	var ids []string
	if sw.Kind == "" && sw.Parts.Sounds {
		for _, id := range []string{sw.Src, sw.Dst, sw.Base} {
			if id != "" {
				ids = append(ids, id)
			}
		}
	}
	at := sw.GameFP
	for i := 0; i < 32 && at != fp; i++ {
		rec := recs(at)
		if rec == nil || rec.Unknown || len(ids) > 0 && rec.PakUnknown {
			return true
		}
		for _, p := range rec.Paths {
			for _, f := range filters {
				if strings.Contains(p, f) {
					return true
				}
			}
		}
		for _, p := range rec.Paks {
			for _, id := range ids {
				if strings.Contains(p, id) {
					return true
				}
			}
		}
		at = rec.To
	}
	return at != fp
}

// patchHitFor is what the last game update changed of a mod's files, while the mod is
// the copy that was installed then.
func patchHitFor(m *Mod) *PatchHit {
	p := snapshot().Patch
	if p == nil {
		return nil
	}
	h, ok := p.Mods[m.Key]
	if !ok || h.Stamp != cacheKey(m.utoc) {
		return nil
	}
	return &h
}
