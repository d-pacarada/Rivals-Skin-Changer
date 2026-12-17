package main

// When a swap fails its check (it loads a file that exists nowhere), the log says why: which
// of the swap's files carries the broken reference, and what it points at. A reference retoc
// can't resolve while it unpacks a skin stays in the file, pointed at /Engine/UnknownPackage (a
// file that doesn't exist); that name is what the check then reports. retoc prints a note for
// each, but only into its progress display, which stays silent when the app runs it, so the app
// finds them itself: it reads the original of each such file (from the mod, or the game) and
// checks everything it points at against the game and the mods. The usual cause is a mod made for
// an older version of the game, pointing at something a game update renamed or removed.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const unknownPackage = "/Engine/UnknownPackage"

// unresolvedNotes keeps retoc's notes by the folder a conversion wrote to, until a swap's
// check asks for them.
var unresolvedNotes = struct {
	sync.Mutex
	m map[string][]string
}{m: map[string][]string{}}

var unresolvedRe = regexp.MustCompile(`Failed to resolve import map object \S+ \(index \d+\) for package (\S+): (.*)$`)

// noteUnresolved keeps the notes of a to-legacy run that wrote to out.
func noteUnresolved(out string, lines []string) {
	var keep []string
	for _, l := range lines {
		if unresolvedRe.MatchString(strings.TrimSpace(l)) {
			keep = append(keep, strings.TrimSpace(l))
		}
	}
	key := filepath.Clean(out)
	unresolvedNotes.Lock()
	defer unresolvedNotes.Unlock()
	if len(keep) == 0 {
		delete(unresolvedNotes.m, key)
		return
	}
	if len(unresolvedNotes.m) > 64 { // conversions no swap asked about (previews and the like)
		unresolvedNotes.m = map[string][]string{}
	}
	unresolvedNotes.m[key] = keep
}

// takeUnresolved returns and forgets the notes of the conversions written under root.
func takeUnresolved(root string) []string {
	root = filepath.Clean(root) + string(filepath.Separator)
	unresolvedNotes.Lock()
	defer unresolvedNotes.Unlock()
	var out []string
	for k, v := range unresolvedNotes.m {
		if strings.HasPrefix(k+string(filepath.Separator), root) {
			out = append(out, v...)
			delete(unresolvedNotes.m, k)
		}
	}
	sort.Strings(out)
	return out
}

// unresolvedReason says in plain words what a retoc note means.
func unresolvedReason(r string) string {
	switch {
	case strings.Contains(r, "Failed to find Package Store Entry"):
		return "it points at a file that isn't in the game or any enabled mod"
	case strings.Contains(r, "on any of the imported packages"):
		return "it points at something inside a game file that the file no longer has (renamed or removed, usually by a game update)"
	case strings.Contains(r, "script object"):
		return "it points at a part of the game's code that this game version doesn't have"
	}
	return "retoc: " + r
}

// filesWithUnknown lists the staged files (as game paths) that point at /Engine/UnknownPackage.
func filesWithUnknown(stage string) []string {
	var out []string
	_ = filepath.Walk(stage, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || !strings.EqualFold(filepath.Ext(p), ".uasset") {
			return nil
		}
		if pointsAtUnknown(p) {
			rel, _ := filepath.Rel(stage, p)
			rel = strings.TrimSuffix(filepath.ToSlash(rel), filepath.Ext(rel))
			if i := strings.Index(strings.ToLower(rel), "/content/"); i >= 0 {
				rel = "/Game/" + rel[i+len("/content/"):]
			}
			out = append(out, rel)
		}
		return nil
	})
	sort.Strings(out)
	return out
}

// pointsAtUnknown says whether a staged legacy file has an import of /Engine/UnknownPackage
// (its name can stay in the name map after clearPlaceholders, so the text alone doesn't say).
func pointsAtUnknown(p string) bool {
	ua, err := os.ReadFile(p)
	if err != nil || !bytes.Contains(ua, []byte(unknownPackage)) {
		return false
	}
	ue, err := os.ReadFile(strings.TrimSuffix(p, filepath.Ext(p)) + ".uexp")
	if err != nil {
		return true
	}
	a, err := parseLegacy(ua, ue)
	if err != nil {
		return true
	}
	for _, im := range a.Imports {
		if a.Str(im.Name) == unknownPackage {
			return true
		}
	}
	return false
}

// explainFailedCheck logs, after a failed check, which of the swap's files point at
// /Engine/UnknownPackage and what retoc couldn't resolve while reading the skins (work: the
// build's folder; mods: the installed mods the swap was built from, to name where a file came from).
func explainFailedCheck(in BuildInput, work, stage string, log Logger) {
	mods := append(append([]string(nil), in.ChainMods...), in.HelperMods...)
	notes := takeUnresolved(work)
	bad := filesWithUnknown(stage)
	if len(notes) == 0 && len(bad) == 0 {
		return
	}
	src := newPackageSource(in.Paks, in.Retoc.AES, mods)
	for i, f := range bad {
		if i == 6 {
			log("  ✗ … and %d more", len(bad)-6)
			break
		}
		log("  ✗ %s points at %s (the swap's copy of a file whose reference couldn't be found)", f, unknownPackage)
		orig, from, d := src.original(f, in.Swap.Src, in.Swap.Dst)
		if d == nil {
			continue
		}
		found := brokenReferences(src, d)
		if len(found) == 0 {
			log("    its original, %s (%s), points only at things that exist: the broken reference came from unpacking it", orig, from)
			continue
		}
		log("    Why: its original, %s (%s), points at:", orig, from)
		for k, w := range found {
			if k == 6 {
				log("      … and %d more", len(found)-6)
				break
			}
			log("      %s", w)
		}
	}
	var owners map[uint64]string
	if len(mods) > 0 {
		names := make([]string, len(mods))
		for i, m := range mods {
			names[i] = strings.TrimSuffix(filepath.Base(m), filepath.Ext(m))
		}
		owners = packageOwners(mods, names)
	}
	if len(bad) > 0 {
		return // the files' own check above says it more exactly than retoc's notes
	}
	type why struct{ pkg, reason, from string }
	var list []why
	seen := map[string]bool{}
	for _, n := range notes {
		m := unresolvedRe.FindStringSubmatch(n)
		if m == nil {
			continue
		}
		w := why{pkg: m[1], reason: unresolvedReason(m[2]), from: "the game's own file"}
		if o := owners[packageID(m[1])]; o != "" {
			w.from = "from the mod " + o
		}
		if k := w.pkg + "|" + w.reason; !seen[k] {
			seen[k] = true
			list = append(list, w)
		}
	}
	// the mods' files first: a game file's leftover reference is usually harmless
	sort.SliceStable(list, func(i, j int) bool {
		return strings.HasPrefix(list[i].from, "from the mod") && !strings.HasPrefix(list[j].from, "from the mod")
	})
	if len(list) > 0 {
		log("  Why: while reading the skins, these files pointed at something that couldn't be found:")
	}
	for i, w := range list {
		if i == 8 {
			log("    … and %d more", len(list)-8)
			break
		}
		log("    %s (%s): %s", w.pkg, w.from, w.reason)
	}
}

// packageSource reads packages (zen) the way the build saw them: an enabled mod's version
// (the last mod listed wins), else the game's.
type packageSource struct {
	paks, aes string
	mods      []*ioContainer
	names     []string
}

func newPackageSource(paks, aes string, mods []string) *packageSource {
	s := &packageSource{paks: paks, aes: aes}
	for _, m := range mods {
		if c, err := openContainer(m); err == nil {
			s.mods = append(s.mods, c)
			s.names = append(s.names, strings.TrimSuffix(filepath.Base(m), filepath.Ext(m)))
		}
	}
	return s
}

// read returns a package and where it came from ("" and nil when nothing has it).
func (s *packageSource) read(pkg string) ([]byte, string) {
	id := packageID(pkg)
	for i := len(s.mods) - 1; i >= 0; i-- {
		if e := s.mods[i].find(id, ioChunkExportBundleData); e >= 0 {
			if d, err := s.mods[i].chunk(e); err == nil && d != nil {
				return d, "from the mod " + s.names[i]
			}
		}
	}
	if d, err := gamePackage(s.paks, s.aes, pkg); err == nil {
		return d, "the game's own file"
	}
	return nil, ""
}

// original finds the file a swap file was made from: the source skin's (the swap renames
// its files to the target's), else the file itself (a file the target keeps).
func (s *packageSource) original(swapFile, src, dst string) (string, string, []byte) {
	var tries []string
	if src != "" && dst != "" {
		tries = append(tries, strings.ReplaceAll(swapFile, dst, src))
	}
	tries = append(tries, swapFile)
	for _, p := range tries {
		if d, from := s.read(p); d != nil {
			return p, from, d
		}
	}
	return "", "", nil
}

// brokenReferences lists, in plain words, what a zen package points at that doesn't exist:
// a file nothing has, or an object a file no longer has.
func brokenReferences(s *packageSource, d []byte) []string {
	z, err := parseZenImports(d)
	if err != nil {
		return nil
	}
	nb, nums, ok := zenImportedNames(d)
	if !ok {
		return nil
	}
	exports := map[string]map[uint64]bool{}
	var out []string
	seen := map[string]bool{}
	for _, v := range z.imports {
		if v>>zenObjTypeShift != zenObjPkgImport {
			continue
		}
		pi, hi := int((v&zenObjIndexMask)>>32), int(v&0xffffffff)
		if pi >= len(nb.names) {
			continue
		}
		name := fullFName(nb.names[pi], nums[pi])
		hs, done := exports[name]
		if !done {
			if pd, _ := s.read(name); pd != nil {
				hs = zenExportHashes(pd)
			}
			exports[name] = hs
		}
		var w string
		switch {
		case hs == nil:
			w = name + ", a file that isn't in the game or any enabled mod"
		case hi < len(z.hashes) && !hs[z.hashes[hi]]:
			w = fmt.Sprintf("something inside %s that the file doesn't have any more (renamed or removed, usually by a game update; object %016x)", name, z.hashes[hi])
		}
		if w != "" && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	return out
}

// zenExportHashes are the public export hashes of a zen package's exports.
func zenExportHashes(d []byte) map[uint64]bool {
	z := &zenPkg{d: d}
	if len(d) < zenSummaryEnd {
		return nil
	}
	from, to := z.u32(zenExportsAt), z.u32(zenExportsAt+4)
	if from > to || to > len(d) {
		return nil
	}
	out := map[uint64]bool{}
	for p := from; p+zenExportSize <= to; p += zenExportSize {
		if h := binary.LittleEndian.Uint64(d[p+zenExportHashAt:]); h != 0 {
			out[h] = true
		}
	}
	return out
}

// modLoads lists a mod container's packages and the packages they load (from its header).
func modLoads(utoc string) (own, imports map[uint64]bool, err error) {
	c, err := openContainer(utoc)
	if err != nil {
		return nil, nil, err
	}
	own, imports = map[uint64]bool{}, map[uint64]bool{}
	for i := 0; i < c.l.entries; i++ {
		if c.toc[tocHeaderSize+12*i+11] != ioChunkContainerHeader {
			continue
		}
		d, err := c.chunk(i)
		if err != nil {
			return nil, nil, err
		}
		hdr, err := parseIoHeader(d)
		if err != nil {
			return nil, nil, err
		}
		for _, id := range hdr.ids {
			own[id] = true
		}
		for _, imps := range hdr.imports {
			for _, id := range imps {
				imports[id] = true
			}
		}
	}
	return own, imports, nil
}

// helperMods lists the enabled mods (beyond chain) that hold files the chain's mods load and
// the game doesn't have, e.g. a physics mod whose physics asset a model mod points at. A swap
// reads the skin with them too, so those references resolve.
func helperMods(mods []*Mod, chain []string, paks string) []string {
	if len(chain) == 0 {
		return nil
	}
	game, err := gamePackageIDs(paks)
	if err != nil {
		return nil
	}
	in := map[string]bool{}
	for _, c := range chain {
		in[strings.ToLower(c)] = true
	}
	var out []string
	todo := append([]string(nil), chain...)
	for len(todo) > 0 {
		u := todo[0]
		todo = todo[1:]
		own, imps, err := modLoads(u)
		if err != nil {
			continue
		}
		for _, m := range mods {
			if !m.Enabled || m.IsSwap || m.GalactaOff || m.utoc == "" || in[strings.ToLower(m.utoc)] {
				continue
			}
			for _, p := range m.pkgs {
				id := packageID(p)
				if imps[id] && !own[id] && !game[id] {
					in[strings.ToLower(m.utoc)] = true
					out = append(out, m.utoc)
					todo = append(todo, m.utoc) // and what it loads in turn
					break
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// clearPlaceholders: retoc fills a gap in a package's import map (the app empties repeated
// entries before reading a mod, importfix.go) with a package entry for /Engine/UnknownPackage
// that nothing in the package uses. Packed again, it stays as a load of a file that exists
// nowhere. Such an entry becomes /Script/CoreUObject, which the game always has and which a
// package entry nothing uses packs to nothing. An entry something does use (a reference retoc
// couldn't resolve) is left for the check to report. It returns how many it changed.
func clearPlaceholders(stage string) int {
	n := 0
	_ = filepath.Walk(stage, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || !strings.EqualFold(filepath.Ext(p), ".uasset") {
			return nil
		}
		ua, err := os.ReadFile(p)
		if err != nil || !bytes.Contains(ua, []byte(unknownPackage)) {
			return nil
		}
		uePath := strings.TrimSuffix(p, filepath.Ext(p)) + ".uexp"
		ue, err := os.ReadFile(uePath)
		if err != nil {
			return nil
		}
		a, err := parseLegacy(ua, ue)
		if err != nil {
			return nil
		}
		used := map[int32]bool{}
		for _, im := range a.Imports {
			used[im.Outer] = true
		}
		for _, ex := range a.Exports {
			used[ex.Class], used[ex.Super], used[ex.Template], used[ex.Outer] = true, true, true, true
		}
		changed := 0
		for i, im := range a.Imports {
			if im.Outer != 0 || a.Str(im.Name) != unknownPackage || a.Str(im.ClassName) != "Package" || used[int32(-(i+1))] {
				continue
			}
			a.Imports[i].Name = a.Name("/Script/CoreUObject")
			a.dirty = true
			changed++
		}
		if changed == 0 {
			return nil
		}
		nua, nue := a.Bytes()
		if os.WriteFile(p, nua, 0o644) == nil && os.WriteFile(uePath, nue, 0o644) == nil {
			n += changed
		}
		return nil
	})
	return n
}
