package main

// The skeleton check: a mod with a model or a skeleton, against the game as it is now.
// A model moves through its skeleton's bones: bones of a model that its skeleton (the
// mod's own, else the game's) doesn't have don't move with the animations. A mod's own
// skeleton replaces the game's: bones the game's skeleton has now that the mod's lacks
// (an update added them, like Black Widow's lobby skeleton's 35 in Dec 2026) are left
// still by every animation that uses them.
//
// Bones are read straight from the zen packages: the reference skeleton (FMeshBoneInfo:
// name, parent) that skeletons and skeletal meshes both keep, found by its shape (a
// count, then name/parent entries whose first is the root and every other's parent comes
// before it).

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// zenExportData lists a zen package's exports: name and serialized data.
func zenExportData(d []byte) (names []string, exps []struct {
	Name string
	Data []byte
}, err error) {
	z := &zenPkg{d: d}
	if err := z.check(); err != nil {
		return nil, nil, err
	}
	at, _ := zenNamesAt(d) // check() above read it already
	nm, err := readZenNameBatch(d, at)
	if err != nil {
		return nil, nil, err
	}
	le := binary.LittleEndian
	hs := z.u32(zenHeaderSize)
	from, to := z.u32(zenExportsAt), z.u32(zenExportsAt+4)
	for e := from; e+zenExportSize <= to; e += zenExportSize {
		off, size := int(le.Uint64(d[e:])), int(le.Uint64(d[e+8:]))
		ni := int(le.Uint32(d[e+zenExportNameAt:]) & 0x3fffffff)
		if off < 0 || size < 0 || hs+off+size > len(d) || ni >= len(nm.names) {
			return nil, nil, errors.New("export outside the package")
		}
		exps = append(exps, struct {
			Name string
			Data []byte
		}{fullFName(nm.names[ni], le.Uint32(d[e+zenExportNameAt+4:])), d[hs+off : hs+off+size]})
	}
	return nm.names, exps, nil
}

// refBones finds a reference skeleton's bones in export data: at least min of them.
func refBones(data []byte, names []string, min int) []string {
	le := binary.LittleEndian
search:
	for q := 0; q+4+12*min <= len(data); q++ {
		m := int(int32(le.Uint32(data[q:])))
		if m < min || m > 10000 || q+4+12*m > len(data) {
			continue
		}
		e := q + 4
		bones := make([]string, 0, m)
		for i := 0; i < m; i++ {
			idx, num, parent := int32(le.Uint32(data[e:])), int32(le.Uint32(data[e+4:])), int32(le.Uint32(data[e+8:]))
			if idx < 0 || int(idx) >= len(names) || names[idx] == "" || num < 0 || num > 1000 || (i == 0 && parent != -1) || (i > 0 && (parent < 0 || int(parent) >= i)) {
				continue search
			}
			bones = append(bones, fullFName(names[idx], uint32(num)))
			e += 12
		}
		return bones
	}
	return nil
}

// zenBones reads the bones of a zen package's skeleton or skeletal mesh (pkg: its path):
// from its main export (named like the package).
func zenBones(d []byte, pkg string) ([]string, error) {
	names, exps, err := zenExportData(d)
	if err != nil {
		return nil, err
	}
	for _, e := range exps {
		if strings.EqualFold(e.Name, path.Base(pkg)) {
			if b := refBones(e.Data, names, 3); b != nil {
				return b, nil
			}
		}
	}
	return nil, errors.New("no bones found")
}

// isSkeletonPkg / isMeshPkg tell a package's kind by its name (the game's convention).
func isSkeletonPkg(p string) bool { return strings.HasSuffix(p, "_Skeleton") }
func isMeshPkg(p string) bool {
	b := path.Base(p)
	return strings.HasPrefix(b, "SK_") && !isSkeletonPkg(p) && !strings.HasSuffix(b, "_PhysicsAsset") && !strings.Contains(b, "_PA")
}

// SkelIssue is what the skeleton check found wrong with a mod's model or skeleton.
type SkelIssue struct {
	Pkg   string   `json:"pkg"`   // the mod's file
	Kind  string   `json:"kind"`  // "old skeleton" or "bones"
	Bones []string `json:"bones"` // the bones (a few)
	Count int      `json:"count"` // how many
	Skel  string   `json:"skel"`  // the skeleton compared with
}

// diffBones lists what a has and b doesn't.
func diffBones(a, b []string) []string {
	has := map[string]bool{}
	for _, x := range b {
		has[strings.ToLower(x)] = true
	}
	var out []string
	for _, x := range a {
		if !has[strings.ToLower(x)] {
			out = append(out, x)
		}
	}
	return out
}

func issue(pkg, kind, skel string, bones []string) SkelIssue {
	n := len(bones)
	if len(bones) > 8 {
		bones = bones[:8]
	}
	return SkelIssue{Pkg: pkg, Kind: kind, Bones: bones, Count: n, Skel: skel}
}

// skelSource reads bone lists: from the mod's own packages, else the game's.
type skelSource struct {
	mod  func(pkg string) ([]byte, bool) // the mod's package data
	game func(pkg string) ([]byte, bool) // the game's
}

// checkSkeletons checks a mod's models and skeletons. pkgs: its packages; uses: per mesh,
// the packages it imports (its skeleton among them).
func checkSkeletons(pkgs []string, uses map[string][]string, src skelSource) []SkelIssue {
	var out []SkelIssue
	bones := func(pkg string, mod bool) []string {
		get := src.game
		if mod {
			get = src.mod
		}
		d, ok := get(pkg)
		if !ok {
			return nil
		}
		b, _ := zenBones(d, pkg)
		return b
	}
	mine := map[string]bool{}
	for _, p := range pkgs {
		mine[p] = true
	}
	sorted := append([]string{}, pkgs...)
	sort.Strings(sorted)
	for _, p := range sorted {
		switch {
		case isSkeletonPkg(p):
			modB, gameB := bones(p, true), bones(p, false)
			if len(modB) == 0 || len(gameB) == 0 {
				continue
			}
			if miss := diffBones(gameB, modB); len(miss) > 0 {
				out = append(out, issue(p, "old skeleton", p, miss))
			}
		case isMeshPkg(p):
			var skel string
			for _, u := range uses[p] {
				if isSkeletonPkg(u) {
					skel = u
					break
				}
			}
			if skel == "" {
				continue
			}
			meshB := bones(p, true)
			skelB := bones(skel, mine[skel])
			if len(meshB) == 0 || len(skelB) == 0 {
				continue
			}
			if extra := diffBones(meshB, skelB); len(extra) > 0 {
				out = append(out, issue(p, "bones", skel, extra))
			}
		}
	}
	return out
}

var skelMeshRe = regexp.MustCompile(`^/Game/Marvel/Characters/(\d{4})/(\d{7})/Mesh(?:es|s)?/(?:\d+/)?SK_(\d{4,5})_(\d{7})`)

// skeletonCandidates are the skeletons a mesh may use, by the game's naming: its skin's,
// its hero's Default's, lobby or not, its body's (Cloak & Dagger have two).
func skeletonCandidates(mesh string) []string {
	m := skelMeshRe.FindStringSubmatch(mesh)
	if m == nil {
		return nil
	}
	hero, body := m[1], m[3]
	var out []string
	for _, s := range []string{m[2], m[4], hero + "001"} {
		for _, lob := range []string{"_Lobby", ""} {
			name := "SK_" + body + "_" + s + lob + "_Skeleton"
			out = append(out, "/Game/Marvel/Characters/"+hero+"/"+s+"/Meshes/"+name, "/Game/Marvel/Characters/"+hero+"/"+s+"/Meshes/"+body+"/"+name)
		}
	}
	return out
}

// modSkeletonCheck runs the skeleton check on an installed mod. game caches the game
// packages read in this run.
func modSkeletonCheck(paks, aesHex string, m *Mod, game map[string][]byte) []SkelIssue {
	any := false
	for _, p := range m.pkgs {
		any = any || isSkeletonPkg(p) || isMeshPkg(p)
	}
	if !any || m.utoc == "" {
		return nil
	}
	c, err := openContainer(m.utoc)
	if err != nil {
		return nil
	}
	chunk := map[uint64]int{}
	var hdr *ioHeader
	for i := 0; i < c.l.entries; i++ {
		e := c.toc[tocHeaderSize+12*i:]
		switch e[11] {
		case ioChunkExportBundleData:
			chunk[binary.LittleEndian.Uint64(e)] = i
		case ioChunkContainerHeader:
			if d, err := c.chunk(i); err == nil {
				hdr, _ = parseIoHeader(d)
			}
		}
	}
	if hdr == nil {
		return nil
	}
	modData := map[string][]byte{}
	src := skelSource{
		mod: func(pkg string) ([]byte, bool) {
			if d, ok := modData[pkg]; ok {
				return d, d != nil
			}
			i, ok := chunk[packageID(pkg)]
			var d []byte
			if ok {
				d, _ = c.chunk(i)
			}
			modData[pkg] = d
			return d, d != nil
		},
		game: func(pkg string) ([]byte, bool) {
			if d, ok := game[pkg]; ok {
				return d, d != nil
			}
			d, err := gamePackage(paks, aesHex, pkg)
			if err != nil {
				d = nil
			}
			game[pkg] = d
			return d, d != nil
		},
	}
	// a mesh's skeleton: one of the skeletons its name points to that it imports
	uses := map[string][]string{}
	for _, p := range m.pkgs {
		if !isMeshPkg(p) {
			continue
		}
		imports := map[uint64]bool{}
		for k, id := range hdr.ids {
			if id == packageID(p) {
				for _, imp := range hdr.imports[k] {
					imports[imp] = true
				}
			}
		}
		for _, s := range skeletonCandidates(p) {
			if imports[packageID(s)] {
				uses[p] = append(uses[p], s)
				break
			}
		}
	}
	return checkSkeletons(m.pkgs, uses, src)
}

// skelNote says an issue in a line, for logs.
func skelNote(i SkelIssue) string {
	if i.Kind == "old skeleton" {
		return fmt.Sprintf("its %s lacks %d bone(s) the game's has now (%s): animations leave those still", path.Base(i.Pkg), i.Count, strings.Join(i.Bones, ", "))
	}
	return fmt.Sprintf("its %s uses %d bone(s) %s doesn't have (%s): those parts won't move", path.Base(i.Pkg), i.Count, path.Base(i.Skel), strings.Join(i.Bones, ", "))
}
