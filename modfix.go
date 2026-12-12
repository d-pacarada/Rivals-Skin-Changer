package main

// Fixing downloaded mods after a game update. An update can move, rename or merge the
// game's files: the Dec 2026 one merged identical body textures of several skins
// (T_<skin>_Body_D) into one shared T_Common_Body_D_<hero>_<n>, so a mod replacing the
// old files changed nothing any more.
//
// After an update the app checks every installed mod against the game's packages:
//   - a mod file the game no longer has, that nothing in the mod itself uses, replaced a
//     game file that moved: its new place is what the skin's own assets load in the same
//     role now (e.g. the "Body_D" texture the skin's own materials use);
//   - a mod file that uses a game file that moved is pointed at its new place.
// When every such file has exactly one new place, the app builds "<mod> (updated)" (the
// mod's files, moved and re-pointed, through the same extract/repack as swaps), installs it
// and turns the original off. What it can't place is reported, not guessed.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// ModCheck is what the last check against the game found for a mod.
type ModCheck struct {
	FP      string            `json:"fp"`                // the game version it was checked against
	Moves   map[string]string `json:"moves,omitempty"`   // its file -> where the game has it now
	Lost    []string          `json:"lost,omitempty"`    // its files the game no longer has, no new place found
	Updated string            `json:"updated,omitempty"` // the key of its updated copy
	From    string            `json:"from,omitempty"`    // (an updated copy) the mod it was made from
	Covered string            `json:"covered,omitempty"` // another mod already replaces the moved files
	Notes   []string          `json:"notes,omitempty"`   // what making the updated copy had to choose
	Err     string            `json:"err,omitempty"`
	Skel    []SkelIssue       `json:"skel,omitempty"` // what the skeleton check found (skelcheck.go)
	V       int               `json:"v,omitempty"`    // the check's version (modCheckVersion)
}

// modCheckVersion: checks made before the skeleton check (1) are made again once.
const modCheckVersion = 2

// gamePackageIDs are the packages in the game's own containers (their export data chunks),
// read from the containers' tables of contents.
var gameIDCache struct {
	sync.Mutex
	fp    string
	ids   map[uint64]bool
	where map[uint64]chunkLoc
	utocs []string
}

func gamePackageIDs(paks string) (map[uint64]bool, error) {
	fp := gameFingerprint(paks)
	gameIDCache.Lock()
	defer gameIDCache.Unlock()
	if gameIDCache.ids != nil && gameIDCache.fp == fp {
		return gameIDCache.ids, nil
	}
	ids := map[uint64]bool{}
	where := map[uint64]chunkLoc{}
	utocs := gameArchives(paks, ".utoc")
	for i, utoc := range utocs {
		if err := readChunkIDs(utoc, ids, where, i); err != nil {
			return nil, fmt.Errorf("%s: %v", filepath.Base(utoc), err)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("no game packages found")
	}
	gameIDCache.fp, gameIDCache.ids, gameIDCache.where, gameIDCache.utocs = fp, ids, where, utocs
	return ids, nil
}

// chunkLoc is where a game package's export data is: which container, which entry.
type chunkLoc struct {
	utoc  int
	entry int
}

// gamePackage reads a game package's export data (a zen package).
func gamePackage(paks, aesHex, pkg string) ([]byte, error) {
	if _, err := gamePackageIDs(paks); err != nil {
		return nil, err
	}
	gameIDCache.Lock()
	loc, ok := gameIDCache.where[packageID(pkg)]
	var utoc string
	if ok {
		utoc = gameIDCache.utocs[loc.utoc]
	}
	gameIDCache.Unlock()
	if !ok {
		return nil, fmt.Errorf("the game has no %s", path.Base(pkg))
	}
	return readGameChunk(utoc, aesHex, loc.entry)
}

// readChunkIDs adds a container's packages (chunk type 1, export data) to ids, and where
// they are to where (container n).
func readChunkIDs(utoc string, ids map[uint64]bool, where map[uint64]chunkLoc, n0 int) error {
	f, err := os.Open(utoc)
	if err != nil {
		return err
	}
	defer f.Close()
	h := make([]byte, tocHeaderSize)
	if _, err := f.ReadAt(h, 0); err != nil {
		if info, serr := f.Stat(); serr == nil && info.Size() == 0 {
			return nil // an empty container (global.utoc while it's being replaced)
		}
		return err
	}
	if string(h[:16]) != tocMagic {
		return errors.New("not a .utoc file")
	}
	n := int(binary.LittleEndian.Uint32(h[24:]))
	b := make([]byte, 12*n)
	if _, err := f.ReadAt(b, tocHeaderSize); err != nil {
		return err
	}
	for i := 0; i < n; i++ {
		if b[12*i+11] == 1 {
			id := binary.LittleEndian.Uint64(b[12*i:])
			ids[id] = true
			if where != nil {
				where[id] = chunkLoc{n0, i}
			}
		}
	}
	return nil
}

var skinPkgRe = regexp.MustCompile(`^/Game/Marvel/Characters/(\d{4})/(\d{7})/`)

// roleOf splits an asset name around its skin: "T_1048311_Body_D" -> "T", "Body_D". ok is
// false when there's no skin ID in it to tell role from owner.
func roleOf(name string) (prefix, role string, ok bool) {
	t := strings.Split(name, "_")
	for i, x := range t {
		if len(x) == 7 && skinIDRe.MatchString(x) && i > 0 && i < len(t)-1 {
			return t[0], strings.Join(t[i+1:], "_"), true
		}
	}
	return "", "", false
}

// fillsRole says whether an asset name has a role, as whole parts: T_Common_Body_D_1048_312
// fills "Body_D" (prefix "T"), T_Common_Body_DS_1048 doesn't.
func fillsRole(name, prefix, role string) bool {
	t := strings.Split(name, "_")
	r := strings.Split(role, "_")
	if len(t) == 0 || !strings.EqualFold(t[0], prefix) {
		return false
	}
	for i := 1; i+len(r) <= len(t); i++ {
		ok := true
		for j := range r {
			if !strings.EqualFold(t[i+j], r[j]) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// skinImports lists the packages the game's assets in a skin's folder use.
var skinImportCache = struct {
	sync.Mutex
	m map[string]map[string]bool // fp|skin -> packages
}{m: map[string]map[string]bool{}}

var skinImports = readSkinImports

func readSkinImports(r Retoc, paks, work, hero, skin string) (map[string]bool, error) {
	key := gameFingerprint(paks) + "|" + skin
	skinImportCache.Lock()
	defer skinImportCache.Unlock()
	if m, ok := skinImportCache.m[key]; ok {
		return m, nil
	}
	dir := filepath.Join(work, "skin-"+skin)
	_ = os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	if err := r.ToLegacy(paks, dir, "/Content/Marvel/Characters/"+hero+"/"+skin+"/"); err != nil {
		return nil, err
	}
	out := map[string]bool{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".uasset") {
			return nil
		}
		imps, err := readLegacyImports(p)
		if err != nil {
			return nil
		}
		for _, pkg := range imps {
			if strings.HasPrefix(pkg, "/Game/") {
				out[pkg] = true
			}
		}
		return nil
	})
	skinImportCache.m[key] = out
	return out, nil
}

// newPlace finds where the game has a file of a skin now: the one package the skin's
// assets use that fills the same role. "" when none or more than one do.
func newPlace(r Retoc, paks, work, gone string, ids map[uint64]bool) string {
	sm := skinPkgRe.FindStringSubmatch(gone)
	if sm == nil {
		return ""
	}
	prefix, role, ok := roleOf(path.Base(gone))
	if !ok {
		return ""
	}
	uses, err := skinImports(r, paks, work, sm[1], sm[2])
	if err != nil {
		return ""
	}
	var found []string
	for p := range uses {
		if p != gone && ids[packageID(p)] && fillsRole(path.Base(p), prefix, role) {
			found = append(found, p)
		}
	}
	if len(found) != 1 {
		return ""
	}
	return found[0]
}

// planModFix works out what of a mod the game moved. uses: the packages the mod's own
// files use, with the files using them; avail: packages other enabled mods add; prev: the
// game's packages before the update, when known.
func planModFix(r Retoc, paks, work string, m *Mod, ids map[uint64]bool, uses map[string]map[string]bool, avail, prev map[uint64]bool) ModCheck {
	c := ModCheck{Moves: map[string]string{}}
	look := func(p string) {
		if to := newPlace(r, paks, work, p, ids); to != "" {
			c.Moves[p] = to
		} else {
			c.Lost = append(c.Lost, p)
		}
	}
	for _, p := range m.pkgs {
		id := packageID(p)
		if !strings.HasPrefix(p, "/Game/") || ids[id] || len(uses[p]) > 0 || prev != nil && !prev[id] {
			continue // the game has it, or it's a new file of the mod's own
		}
		// a skin's file the game had and doesn't any more: where did it go?
		if skinPkgRe.MatchString(p) {
			if _, _, ok := roleOf(path.Base(p)); ok {
				look(p)
			}
		}
	}
	for p := range uses {
		if id := packageID(p); contains(m.pkgs, p) || ids[id] || avail[id] {
			continue
		}
		look(p)
	}
	sort.Strings(c.Lost)
	return c
}

// extractMod writes a mod's packages, as legacy files, under dir (the game's files under
// it, so its uses of them resolve). It returns them by package path.
func extractMod(r Retoc, paks, work string, m *Mod, log Logger) (string, map[string]string, func(), error) {
	stack, cleanup, err := stackDir(paks, work, "stack", []string{m.utoc}, log)
	if err != nil {
		return "", nil, nil, err
	}
	dir := filepath.Join(work, "mod")
	_ = os.RemoveAll(dir)
	var filters []string
	for _, p := range m.pkgs {
		filters = append(filters, nameFilter(p))
	}
	if err := r.ToLegacy(stack, dir, filters...); err != nil {
		cleanup()
		return "", nil, nil, err
	}
	files := map[string]string{}
	_ = filepath.Walk(dir, func(f string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !(strings.HasSuffix(f, ".uasset") || strings.HasSuffix(f, ".umap")) {
			return nil
		}
		for _, p := range m.pkgs {
			if isPackage(dir, f, []string{p}) {
				files[p] = f
			}
		}
		return nil
	})
	return dir, files, func() { cleanup(); os.RemoveAll(dir) }, nil
}

// modUses lists the packages a mod's extracted files use (imports), by the file using them.
func modUses(files map[string]string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for p, f := range files {
		imps, err := readLegacyImports(f)
		if err != nil {
			continue
		}
		for _, pkg := range imps {
			if strings.HasPrefix(pkg, "/Game/") {
				if out[pkg] == nil {
					out[pkg] = map[string]bool{}
				}
				out[pkg][p] = true
			}
		}
	}
	return out
}

// updatedStem names a mod's updated copy: "<mod> (updated)_9999999_P".
// An updated copy keeps its name.
func updatedStem(stem string) string {
	if strings.Contains(stem, " (updated)") {
		return stem
	}
	if i := strings.LastIndex(stem, "_"); i > 0 {
		if j := strings.LastIndex(stem[:i], "_"); j > 0 && strings.HasSuffix(stem, "_P") {
			return stem[:j] + " (updated)" + stem[j:]
		}
	}
	return stem + " (updated)"
}

// zenModUses lists the packages a mod's files use, by name (with the mod's files using
// them), from what its container keeps. unnamed counts uses of packages it can't name that
// neither the mod nor anything known (the game, other mods) has.
func zenModUses(utoc string, pkgs []string, known func(uint64) bool) (map[string]map[string]bool, int, error) {
	c, err := openContainer(utoc)
	if err != nil {
		return nil, 0, err
	}
	byID := map[uint64]string{}
	for _, p := range pkgs {
		byID[packageID(p)] = p
	}
	names := map[uint64]string{}
	var hdr *ioHeader
	for i := 0; i < c.l.entries; i++ {
		typ := c.toc[tocHeaderSize+12*i+11]
		if typ != ioChunkExportBundleData && typ != ioChunkContainerHeader {
			continue
		}
		d, err := c.chunk(i)
		if err != nil {
			return nil, 0, err
		}
		if typ == ioChunkContainerHeader {
			if hdr, err = parseIoHeader(d); err != nil {
				return nil, 0, err
			}
			continue
		}
		if (&zenPkg{d: d}).check() != nil {
			continue
		}
		if nb, nums, ok := zenImportedNames(d); ok {
			for k, s := range nb.names {
				if s != "" {
					full := fullFName(s, nums[k])
					names[packageID(full)] = full
				}
			}
		}
	}
	if hdr == nil {
		return nil, 0, errors.New("container has no header")
	}
	out := map[string]map[string]bool{}
	unnamed := 0
	for k, id := range hdr.ids {
		user := byID[id]
		for _, imp := range hdr.imports[k] {
			n, ok := byID[imp]
			if !ok {
				n, ok = names[imp]
			}
			if !ok {
				if !known(imp) {
					unnamed++
				}
				continue
			}
			if out[n] == nil {
				out[n] = map[string]bool{}
			}
			out[n][user] = true
		}
	}
	return out, unnamed, nil
}

// buildModCopy writes a mod's updated copy (its container with what moved at the new
// places, and its .pak) as stem in dir, compressed like the game's.
func buildModCopy(m *Mod, moves map[string]string, dir, stem string) ([]string, []string, error) {
	utoc := filepath.Join(dir, stem+".utoc")
	pak := filepath.Join(dir, stem+".pak")
	notes, err := moveInContainer(m.utoc, moves, utoc, stem)
	if err != nil {
		return nil, nil, err
	}
	_, _, _ = compressContainer(utoc)
	src := strings.TrimSuffix(m.utoc, ".utoc") + ".pak"
	if src != pak {
		if _, err := os.Stat(src); err == nil {
			err = copyFile(src, pak) // its own .pak (sound banks and all), as it was
			if err != nil {
				return nil, nil, err
			}
		} else if err := WriteCompanionPak(pak, retoc().AES); err != nil {
			return nil, nil, err
		}
	}
	return []string{utoc, strings.TrimSuffix(utoc, ".utoc") + ".ucas", pak}, notes, nil
}

// The game's packages as of the last check, to tell next time a file the game had (and
// moved or dropped) from a mod's own new one.
func gameIDsPath() string { return filepath.Join(dataDir, "cache", "gamepackages.bin") }

func saveGameIDs(fp string, ids map[uint64]bool) {
	b := make([]byte, 0, 4+len(fp)+8*len(ids))
	b = binary.LittleEndian.AppendUint32(b, uint32(len(fp)))
	b = append(b, fp...)
	for id := range ids {
		b = binary.LittleEndian.AppendUint64(b, id)
	}
	_ = os.WriteFile(gameIDsPath(), b, 0o644)
}

// prevGameIDs is the game's packages before the current version, when known.
func prevGameIDs(fp string) map[uint64]bool {
	b, err := os.ReadFile(gameIDsPath())
	if err != nil || len(b) < 4 {
		return nil
	}
	n := int(binary.LittleEndian.Uint32(b))
	if 4+n > len(b) || string(b[4:4+n]) == fp || (len(b)-4-n)%8 != 0 {
		return nil
	}
	ids := map[uint64]bool{}
	for p := 4 + n; p < len(b); p += 8 {
		ids[binary.LittleEndian.Uint64(b[p:])] = true
	}
	return ids
}

// checkMods checks the installed mods against the game and updates those it can. It
// returns what it found per mod key. prev: the last checks, by mod key; those already
// made against this game version are kept unless all is set.
func checkMods(paks string, prev map[string]ModCheck, all bool, log Logger) (map[string]ModCheck, error) {
	r := retoc()
	r.Log = log
	ids, err := gamePackageIDs(paks)
	if err != nil {
		return nil, err
	}
	fp := gameFingerprint(paks)
	before := prevGameIDs(fp)
	mods := ScanMods(paks, r, true)
	// what the enabled mods add or replace: a moved file another mod already covers is
	// left alone, and a mod using another's new file is fine
	replaced := map[string]string{}
	avail := map[uint64]bool{}
	for _, m := range mods {
		if m.Enabled {
			for _, p := range m.pkgs {
				avail[packageID(p)] = true
				if !m.IsSwap {
					replaced[p] = m.Name
				}
			}
		}
	}
	known := func(id uint64) bool { return ids[id] || avail[id] }
	gameSkel := map[string][]byte{} // game packages read for the skeleton check, this run
	work := filepath.Join(workDir(paks), "modfix")
	defer os.RemoveAll(work)
	defer os.Remove(workDir(paks))
	out := map[string]ModCheck{}
	for _, m := range mods {
		if !m.Enabled || m.IsSwap || !m.Listed || m.Kind != "" || m.Format != "current" || m.utoc == "" {
			continue
		}
		gone := 0
		for _, p := range m.pkgs {
			if strings.HasPrefix(p, "/Game/") && !ids[packageID(p)] {
				gone++
			}
		}
		was := prev[m.Key]
		if was.FP == fp && was.V == modCheckVersion && !all {
			continue // checked against this version already
		}
		skel := modSkeletonCheck(paks, snapshot().AES, m, gameSkel)
		if gone == 0 && m.PatchCount == 0 {
			out[m.Key] = ModCheck{FP: fp, From: was.From, Skel: skel, V: modCheckVersion}
			continue // nothing of it moved, nothing it replaces changed
		}
		uses, unnamed, err := zenModUses(m.utoc, m.pkgs, known)
		mw := filepath.Join(work, fmt.Sprintf("m%d", len(out)))
		if err != nil || unnamed > 0 {
			// what it uses has to be named by reading it with the game's files
			_, files, cleanup, xerr := extractMod(r, paks, mw, m, log)
			if xerr != nil {
				out[m.Key] = ModCheck{FP: fp, From: was.From, Err: "couldn't read it: " + xerr.Error(), Skel: skel, V: modCheckVersion}
				continue
			}
			uses = modUses(files)
			cleanup()
		}
		c := planModFix(r, paks, mw, m, ids, uses, avail, before)
		c.FP, c.From, c.Skel, c.V = fp, was.From, skel, modCheckVersion
		if len(c.Moves) > 0 {
			var covered []string
			for from, to := range c.Moves {
				if who, ok := replaced[to]; ok && contains(m.pkgs, from) && who != m.Name {
					covered = append(covered, who)
				}
			}
			if len(covered) == len(c.Moves) {
				c.Covered = covered[0]
			} else {
				own := updatedStem(m.Stem) == m.Stem // an updated copy is updated where it is
				dir := modsDir(paks)
				if own {
					dir = filepath.Dir(m.utoc)
				}
				fixed, notes, err := buildModCopy(m, c.Moves, dir, updatedStem(m.Stem))
				c.Notes = notes
				switch {
				case err != nil:
					c.Err = "couldn't make its updated copy: " + err.Error()
				case own:
					c.Updated = ""
				default:
					c.Updated = strings.TrimSuffix(filepath.ToSlash(mustRel(modsDir(paks), fixed[0])), ".utoc")
					if err := SetModEnabled(paks, m.Key, false); err != nil {
						c.Err = "updated copy installed, but the original couldn't be turned off: " + err.Error()
					}
					out[c.Updated] = ModCheck{FP: fp, From: m.Key, Moves: c.Moves, Notes: notes, V: modCheckVersion}
				}
			}
		}
		out[m.Key] = c
	}
	saveGameIDs(fp, ids)
	return out, nil
}

func mustRel(base, p string) string {
	r, err := filepath.Rel(base, p)
	if err != nil {
		return filepath.Base(p)
	}
	return r
}
