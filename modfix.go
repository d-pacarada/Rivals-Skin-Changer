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
	"image"
	"math"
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
	FP    string            `json:"fp"`              // the game version it was checked against
	Moves map[string]string `json:"moves,omitempty"` // its file -> where the game has it now
	Lost  []string          `json:"lost,omitempty"`  // its files the game no longer has, no new place found
	// its files whose new place the game shares between skins: they stay where they are,
	// and the skin's own materials are pointed at them (Patched: file -> those materials)
	Shared  map[string]string   `json:"shared,omitempty"`
	Patched map[string][]string `json:"patched,omitempty"`
	// lost bump and shading maps (_N, _AO): the model still looks right without them
	Optional []string `json:"optional,omitempty"`
	// its files that look the same as the game's: nothing to fix there
	Same []string `json:"same,omitempty"`
	// the user undid its updated copy: left as it is until the game changes again
	Undone  bool                `json:"undone,omitempty"`
	cands   map[string][]string // a lost file -> the game files that could be its new place
	Updated string              `json:"updated,omitempty"` // the key of its updated copy
	From    string              `json:"from,omitempty"`    // (an updated copy) the mod it was made from
	Covered string              `json:"covered,omitempty"` // another mod already replaces the moved files
	Notes   []string            `json:"notes,omitempty"`   // what making the updated copy had to choose
	Err     string              `json:"err,omitempty"`
	Skel    []SkelIssue         `json:"skel,omitempty"` // what the skeleton check found (skelcheck.go)
	V       int                 `json:"v,omitempty"`    // the check's version (modCheckVersion)
}

// modCheckVersion: checks made before the skeleton check (1), and before skin-precise fixes
// and look-alike checks (2), are made again once.
const modCheckVersion = 3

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
	m  map[string]map[string]bool     // fp|skin -> packages
	by map[string]map[string][]string // fp|skin -> its package -> what that one uses
}{m: map[string]map[string]bool{}, by: map[string]map[string][]string{}}

var skinImports = readSkinImports

// skinUsers lists the materials in a skin's folder that use pkg.
var skinUsers = readSkinUsers

func readSkinUsers(r Retoc, paks, work, hero, skin, pkg string) []string {
	if _, err := skinImports(r, paks, work, hero, skin); err != nil {
		return nil
	}
	skinImportCache.Lock()
	defer skinImportCache.Unlock()
	var out []string
	for p, uses := range skinImportCache.by[gameFingerprint(paks)+"|"+skin] {
		b := path.Base(p)
		if !strings.HasPrefix(b, "MI_") && !strings.HasPrefix(b, "M_") {
			continue
		}
		for _, u := range uses {
			if u == pkg {
				out = append(out, p)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// legacyPackage is the /Game path of a file extracted under dir ("" when it isn't one).
func legacyPackage(dir, file string) string {
	rel, err := filepath.Rel(dir, file)
	if err != nil {
		return ""
	}
	rel = filepath.ToSlash(strings.TrimSuffix(rel, filepath.Ext(rel)))
	i := strings.Index(rel, "Content/")
	if i < 0 {
		return ""
	}
	return "/Game/" + rel[i+len("Content/"):]
}

func readSkinImports(r Retoc, paks, work, hero, skin string) (map[string]bool, error) {
	key := gameFingerprint(paks) + "|" + skin
	skinImportCache.Lock()
	defer skinImportCache.Unlock()
	if m, ok := skinImportCache.m[key]; ok {
		return m, nil
	}
	by := map[string][]string{}
	dir := filepath.Join(work, "skin-"+skin)
	_ = os.RemoveAll(dir)
	defer os.RemoveAll(dir)
	game, cleanup, err := stackDir(paks, work, "skin-game-"+skin, nil, nil) // the game's own files, no mods
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := r.ToLegacy(game, dir, "/Content/Marvel/Characters/"+hero+"/"+skin+"/"); err != nil {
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
		me := legacyPackage(dir, p)
		for _, pkg := range imps {
			if strings.HasPrefix(pkg, "/Game/") {
				out[pkg] = true
				if me != "" {
					by[me] = append(by[me], pkg)
				}
			}
		}
		return nil
	})
	skinImportCache.m[key] = out
	skinImportCache.by[key] = by
	return out, nil
}

// newPlace finds where the game has a file of a skin now: the one package the skin's
// assets use that fills the same role. "" when none or more than one do.
func newPlace(r Retoc, paks, work, gone string, ids map[uint64]bool) string {
	if c := newPlaces(r, paks, work, gone, ids); len(c) == 1 {
		return c[0]
	}
	return ""
}

// newPlaces lists the packages the skin's assets use that fill the role gone had.
func newPlaces(r Retoc, paks, work, gone string, ids map[uint64]bool) []string {
	sm := skinPkgRe.FindStringSubmatch(gone)
	if sm == nil {
		return nil
	}
	prefix, role, ok := roleOf(path.Base(gone))
	if !ok {
		return nil
	}
	uses, err := skinImports(r, paks, work, sm[1], sm[2])
	if err != nil {
		return nil
	}
	var found []string
	for p := range uses {
		if p != gone && ids[packageID(p)] && fillsRole(path.Base(p), prefix, role) {
			found = append(found, p)
		}
	}
	sort.Strings(found)
	return found
}

// sharedPlace says whether a skin's file moved to one the game shares between skins (its
// name no longer has the skin's ID: T_1048311_Body_D -> T_Common_Body_D_1048_312).
func sharedPlace(from, to string) bool {
	sm := skinPkgRe.FindStringSubmatch(from)
	return sm != nil && !strings.Contains(path.Base(to), sm[2])
}

// optionalRole says whether a file is a bump or shading map (_N, _AO): without them a
// model keeps its look, a little flatter.
func optionalRole(p string) bool {
	_, role, ok := roleOf(path.Base(p))
	if !ok {
		return false
	}
	t := strings.Split(role, "_")
	last := strings.ToUpper(t[len(t)-1])
	return last == "N" || last == "AO"
}

// planModFix works out what of a mod the game moved. uses: the packages the mod's own
// files use, with the files using them; avail: packages other enabled mods add; prev: the
// game's packages before the update, when known.
func planModFix(r Retoc, paks, work string, m *Mod, ids map[uint64]bool, uses map[string]map[string]bool, avail, prev map[uint64]bool) ModCheck {
	c := ModCheck{Moves: map[string]string{}, cands: map[string][]string{}}
	look := func(p string) {
		cands := newPlaces(r, paks, work, p, ids)
		if len(cands) == 1 {
			c.Moves[p] = cands[0]
			return
		}
		c.Lost = append(c.Lost, p)
		if len(cands) > 1 {
			c.cands[p] = cands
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
	// a file of the mod's whose new place the game shares between skins: moving it there
	// would show it on every skin sharing it, so the skin's own materials are pointed at it
	// where it is instead (a material another mod has stays as that mod made it)
	for from, to := range c.Moves {
		if !contains(m.pkgs, from) || !sharedPlace(from, to) {
			continue
		}
		sm := skinPkgRe.FindStringSubmatch(from)
		var mats []string
		for _, u := range skinUsers(r, paks, work, sm[1], sm[2], to) {
			if !avail[packageID(u)] {
				mats = append(mats, u)
			}
		}
		if len(mats) == 0 {
			c.Notes = append(c.Notes, fmt.Sprintf("the game now shares %s between skins and skin %s has no material of its own using it, so the fix shows on every skin sharing it", path.Base(to), sm[2]))
			continue
		}
		if c.Shared == nil {
			c.Shared, c.Patched = map[string]string{}, map[string][]string{}
		}
		c.Shared[from], c.Patched[from] = to, mats
		delete(c.Moves, from)
	}
	// lost bump and shading maps don't break the look
	lost := c.Lost[:0]
	for _, p := range c.Lost {
		if optionalRole(p) {
			c.Optional = append(c.Optional, p)
		} else {
			lost = append(lost, p)
		}
	}
	c.Lost = lost
	sort.Strings(c.Lost)
	sort.Strings(c.Optional)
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

// patchMaterials reads the game materials a check points at the mod's files (patched:
// the mod's file -> materials; shared: the mod's file -> the shared one they use now).
var patchMaterials = readPatchMaterials

func readPatchMaterials(paks, aesHex string, patched map[string][]string, shared map[string]string) ([]patchPkg, error) {
	ren := map[string]map[string]string{} // material -> shared file -> the mod's
	for file, mats := range patched {
		for _, mi := range mats {
			if ren[mi] == nil {
				ren[mi] = map[string]string{}
			}
			ren[mi][shared[file]] = file
		}
	}
	var mis []string
	for mi := range ren {
		mis = append(mis, mi)
	}
	sort.Strings(mis)
	var out []patchPkg
	for _, mi := range mis {
		d, err := gamePackage(paks, aesHex, mi)
		if err != nil {
			return nil, err
		}
		imps, shaders, err := gameStoreEntry(paks, aesHex, mi)
		if err != nil {
			return nil, err
		}
		d, imps, err = pointMaterial(d, imps, ren[mi])
		if err != nil {
			return nil, fmt.Errorf("%s: %v", path.Base(mi), err)
		}
		out = append(out, patchPkg{path: mi, data: d, imports: imps, shaders: shaders})
	}
	return out, nil
}

// buildModCopy writes a mod's updated copy (its container with what moved at the new
// places and the game materials pointed at its files, and its .pak) as stem in dir,
// compressed like the game's.
func buildModCopy(m *Mod, moves map[string]string, extra []patchPkg, dir, stem string) ([]string, []string, error) {
	utoc := filepath.Join(dir, stem+".utoc")
	pak := filepath.Join(dir, stem+".pak")
	notes, err := moveInContainer(m.utoc, moves, utoc, stem, extra...)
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
// made against this game version are kept unless all is set. only, when given, limits the
// check to those mods, made again whatever was found before.
func checkMods(paks string, prev map[string]ModCheck, all bool, log Logger, only ...string) (map[string]ModCheck, error) {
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
	// updated copies to make again from their original: ones with game materials in them
	// (those materials change with the game), and ones an older check made by moving files
	// onto a place the game shares between skins (now fixed for the one skin)
	redo := map[string]string{} // original key -> its copy's key
	for _, m := range mods {
		was := prev[m.Key]
		if was.From == "" || !m.Enabled || !m.Listed {
			continue
		}
		stale := len(was.Patched) > 0 && was.FP != fp
		if was.V < 3 {
			for from, to := range was.Moves {
				stale = stale || sharedPlace(from, to)
			}
		}
		if stale {
			redo[was.From] = m.Key
		}
	}
	gameSkel := map[string][]byte{} // game packages read for the skeleton check, this run
	work := filepath.Join(workDir(paks), "modfix")
	defer os.RemoveAll(work)
	defer os.Remove(workDir(paks))
	out := map[string]ModCheck{}
	isCopy := map[string]bool{}
	for _, k := range redo {
		isCopy[k] = true
	}
	for _, m := range mods {
		again := redo[m.Key] != ""
		asked := contains(only, m.Key)
		if len(only) > 0 && !asked {
			continue
		}
		if !(m.Enabled || again) || m.IsSwap || !m.Listed || m.Kind != "" || m.Format != "current" || m.utoc == "" || isCopy[m.Key] {
			continue
		}
		if w := prev[m.Key]; w.Undone && w.FP == fp && !asked {
			continue // its fix was undone: not made again until the game changes
		}
		gone := 0
		for _, p := range m.pkgs {
			if strings.HasPrefix(p, "/Game/") && !ids[packageID(p)] {
				gone++
			}
		}
		was := prev[m.Key]
		if was.FP == fp && was.V == modCheckVersion && !all && !again && !asked {
			continue // checked against this version already
		}
		skel := modSkeletonCheck(paks, snapshot().AES, m, gameSkel)
		if gone == 0 && m.PatchCount == 0 && !again && !asked {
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
		// another mod already replacing every place its files went: nothing to make
		if n := len(c.Moves) + len(c.Shared); n > 0 {
			var covered []string
			for from, to := range c.Moves {
				if who, ok := replaced[to]; ok && contains(m.pkgs, from) && who != m.Name {
					covered = append(covered, who)
				}
			}
			for _, to := range c.Shared {
				if who, ok := replaced[to]; ok && who != m.Name {
					covered = append(covered, who)
				}
			}
			if len(covered) == n {
				c.Covered = covered[0]
			}
		}
		// files that look the same as the game's need nothing done
		pairs := map[string][]string{}
		if c.Covered == "" { // covered: nothing to compare
			for from, to := range c.Moves {
				if contains(m.pkgs, from) {
					pairs[from] = []string{to}
				}
			}
			for from, to := range c.Shared {
				pairs[from] = []string{to}
			}
			for p, cs := range c.cands {
				if contains(m.pkgs, p) {
					pairs[p] = cs
				}
			}
		}
		if same := sameAsGame(r, paks, mw, m, pairs, log); len(same) > 0 {
			drop := func(list []string) []string {
				var keep []string
				for _, p := range list {
					if !same[p] {
						keep = append(keep, p)
					}
				}
				return keep
			}
			for p := range same {
				delete(c.Moves, p)
				delete(c.Shared, p)
				delete(c.Patched, p)
				c.Same = append(c.Same, p)
			}
			c.Lost, c.Optional = drop(c.Lost), drop(c.Optional)
			sort.Strings(c.Same)
		}
		if c.Covered == "" && (len(c.Moves) > 0 || len(c.Patched) > 0) {
			{
				own := updatedStem(m.Stem) == m.Stem // an updated copy is updated where it is
				dir := modsDir(paks)
				if own {
					dir = filepath.Dir(m.utoc)
				}
				var notes []string
				extra, err := patchMaterials(paks, snapshot().AES, c.Patched, c.Shared)
				var fixed []string
				if err == nil {
					fixed, notes, err = buildModCopy(m, c.Moves, extra, dir, updatedStem(m.Stem))
				}
				c.Notes = append(c.Notes, notes...)
				switch {
				case err != nil:
					c.Err = "couldn't make its updated copy: " + err.Error()
				case own:
					c.Updated = ""
				default:
					c.Updated = strings.TrimSuffix(filepath.ToSlash(mustRel(modsDir(paks), fixed[0])), ".utoc")
					if m.Enabled {
						if err := SetModEnabled(paks, m.Key, false); err != nil {
							c.Err = "updated copy installed, but the original couldn't be turned off: " + err.Error()
						}
					}
					if again {
						log("Made %s again: %s", c.Updated, "fixed for its own skin only")
					}
					out[c.Updated] = ModCheck{FP: fp, From: m.Key, Moves: c.Moves, Shared: c.Shared, Patched: c.Patched, Same: c.Same, Notes: c.Notes, V: modCheckVersion}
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

// The game's container headers, read once per game version: what each package imports and
// its shader maps (for a game material copied into a mod, modfix's skin-precise fixes).
var gameHeaderCache struct {
	sync.Mutex
	fp string
	m  map[int]*ioHeader
}

// gameStoreEntry is what the game's container header says of a package: the packages it
// imports, and its shader map hashes as stored.
func gameStoreEntry(paks, aesHex, pkg string) ([]uint64, []byte, error) {
	if _, err := gamePackageIDs(paks); err != nil {
		return nil, nil, err
	}
	id := packageID(pkg)
	gameIDCache.Lock()
	loc, ok := gameIDCache.where[id]
	var utoc string
	if ok {
		utoc = gameIDCache.utocs[loc.utoc]
	}
	fp := gameIDCache.fp
	gameIDCache.Unlock()
	if !ok {
		return nil, nil, fmt.Errorf("the game has no %s", path.Base(pkg))
	}
	h, err := gameHeader(fp, loc.utoc, utoc, aesHex)
	if err != nil {
		return nil, nil, err
	}
	for k, x := range h.ids {
		if x == id {
			return h.imports[k], h.shaders[k], nil
		}
	}
	return nil, nil, fmt.Errorf("%s isn't in its container's header", path.Base(pkg))
}

func gameHeader(fp string, n int, utoc, aesHex string) (*ioHeader, error) {
	gameHeaderCache.Lock()
	defer gameHeaderCache.Unlock()
	if gameHeaderCache.fp != fp {
		gameHeaderCache.fp, gameHeaderCache.m = fp, map[int]*ioHeader{}
	}
	if h := gameHeaderCache.m[n]; h != nil {
		return h, nil
	}
	toc, err := os.ReadFile(utoc)
	if err != nil {
		return nil, err
	}
	l, err := parseTocLayout(toc)
	if err != nil {
		return nil, err
	}
	for i := 0; i < l.entries; i++ {
		if toc[tocHeaderSize+12*i+11] != ioChunkContainerHeader {
			continue
		}
		b, err := readTocChunk(utoc, toc, l, aesHex, i)
		if err != nil {
			return nil, err
		}
		h, err := parseIoHeader(b)
		if err != nil {
			return nil, err
		}
		gameHeaderCache.m[n] = h
		return h, nil
	}
	return nil, fmt.Errorf("%s has no container header", filepath.Base(utoc))
}

// sameAsGame says which of a mod's files look the same as a game file they could stand for
// (pairs: the mod's file -> game files): a mod that packs unchanged copies of the game's
// textures needs nothing fixed for them.
var sameAsGame = readSameAsGame

func readSameAsGame(r Retoc, paks, work string, m *Mod, pairs map[string][]string, log Logger) map[string]bool {
	if len(pairs) == 0 {
		return nil
	}
	var mine, games []string
	seen := map[string]bool{}
	for p, gs := range pairs {
		mine = append(mine, p)
		for _, g := range gs {
			if !seen[g] {
				seen[g] = true
				games = append(games, g)
			}
		}
	}
	stack, cleanup, err := stackDir(paks, work, "same-stack", []string{m.utoc}, log)
	if err != nil {
		return nil
	}
	defer cleanup()
	mdir, gdir := filepath.Join(work, "same-mod"), filepath.Join(work, "same-game")
	defer os.RemoveAll(mdir)
	defer os.RemoveAll(gdir)
	filters := func(pkgs []string) []string {
		var f []string
		for _, p := range pkgs {
			f = append(f, nameFilter(p))
		}
		return f
	}
	game, gclean, err := stackDir(paks, work, "same-game", nil, log) // the game's own files: no mod stands in for them
	if err != nil {
		return nil
	}
	defer gclean()
	if r.ToLegacy(stack, mdir, filters(mine)...) != nil || r.ToLegacy(game, gdir, filters(games)...) != nil {
		return nil
	}
	load := func(dir, pkg string) image.Image {
		var base string
		_ = filepath.Walk(dir, func(f string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && strings.HasSuffix(f, ".uasset") && isPackage(dir, f, []string{pkg}) {
				base = strings.TrimSuffix(f, ".uasset")
			}
			return nil
		})
		if base == "" {
			return nil
		}
		img, _, err := LoadTexture(base)
		if err != nil {
			return nil
		}
		return img
	}
	out := map[string]bool{}
	for p, gs := range pairs {
		a := load(mdir, p)
		if a == nil {
			continue
		}
		for _, g := range gs {
			if b := load(gdir, g); b != nil && looksSame(a, b) {
				out[p] = true
				break
			}
		}
	}
	return out
}

// looksSame compares two textures at 32x32: the same picture, whatever its size or how it
// was compressed.
func looksSame(a, b image.Image) bool {
	const n = 32
	small := func(img image.Image) [n * n * 4]float64 {
		var out [n * n * 4]float64
		var cnt [n * n]float64
		r := img.Bounds()
		w, h := r.Dx(), r.Dy()
		if w == 0 || h == 0 {
			return out
		}
		step := 1
		if w*h > 512*512 { // a sample is plenty
			step = int(math.Sqrt(float64(w*h) / (512 * 512)))
		}
		for y := 0; y < h; y += step {
			for x := 0; x < w; x += step {
				cr, cg, cb, ca := img.At(r.Min.X+x, r.Min.Y+y).RGBA()
				k := (y*n/h)*n + x*n/w
				out[4*k] += float64(cr >> 8)
				out[4*k+1] += float64(cg >> 8)
				out[4*k+2] += float64(cb >> 8)
				out[4*k+3] += float64(ca >> 8)
				cnt[k]++
			}
		}
		for k := range cnt {
			if cnt[k] > 0 {
				for c := 0; c < 4; c++ {
					out[4*k+c] /= cnt[k]
				}
			}
		}
		return out
	}
	sa, sb := small(a), small(b)
	diff := 0.0
	for i := range sa {
		diff += math.Abs(sa[i] - sb[i])
	}
	return diff/float64(len(sa)) < 4 // average difference under 4 of 255
}
