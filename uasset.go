package main

// Low-level helpers for legacy (retoc to-legacy) .uasset files: name map, numbered names,
// skeleton references and the self-rename that makes the game load one skin's asset
// in place of another's. Proven on the Human Torch 1017002 -> 1017001 swap (byte-identical
// to the mod confirmed working in game).

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

type nameEntry struct {
	pos   int // offset of the string bytes
	s     string
	ascii bool
}

// summaryNameAt is where a legacy package's summary keeps its package name (an FString):
// after the version fields, which in a versioned package (cooked with every property under
// its name, as many mods are) are followed by its custom versions.
func summaryNameAt(d []byte) (int, error) {
	le := binary.LittleEndian
	if len(d) < 40 || le.Uint32(d) != legacyTag {
		return 0, errors.New("not an Unreal asset")
	}
	legacy := int32(le.Uint32(d[4:]))
	p := 8
	if legacy != -4 {
		p += 4 // UE3 version
	}
	p += 4 // UE4 version
	if legacy <= -8 {
		p += 4 // UE5 version
	}
	p += 4 // licensee version
	cv := int(int32(le.Uint32(d[p:])))
	if cv < 0 || cv > 4096 || p+4+20*cv+8 > len(d) {
		return 0, errors.New("unexpected header (custom versions)")
	}
	return p + 4 + 20*cv + 4, nil // past the custom versions and the total header size
}

func parseNameMap(d []byte) ([]nameEntry, error) {
	at, err := summaryNameAt(d)
	if err != nil {
		return nil, err
	}
	L := int(int32(binary.LittleEndian.Uint32(d[at:])))
	if L <= 0 || at+4+L+12 > len(d) {
		return nil, errors.New("unexpected header (package name)")
	}
	p := at + 4 + L + 4
	cnt := int(int32(binary.LittleEndian.Uint32(d[p:])))
	off := int(int32(binary.LittleEndian.Uint32(d[p+4:])))
	if cnt <= 0 || cnt > 500000 || off <= 0 || off >= len(d) {
		return nil, errors.New("unexpected header (name map)")
	}
	out := make([]nameEntry, 0, cnt)
	q := off
	for i := 0; i < cnt; i++ {
		if q+4 > len(d) {
			return nil, errors.New("name map runs past end of file")
		}
		n := int(int32(binary.LittleEndian.Uint32(d[q:])))
		switch {
		case n > 0:
			if q+4+n+4 > len(d) {
				return nil, errors.New("bad name entry")
			}
			out = append(out, nameEntry{q + 4, string(d[q+4 : q+4+n-1]), true})
			q += 4 + n + 4
		case n < 0:
			b := -n * 2
			if q+4+b+4 > len(d) {
				return nil, errors.New("bad name entry")
			}
			r := make([]rune, 0, -n)
			for k := 0; k < b-2; k += 2 {
				r = append(r, rune(binary.LittleEndian.Uint16(d[q+4+k:])))
			}
			out = append(out, nameEntry{q + 4, string(r), false})
			q += 4 + b + 4
		default:
			return nil, errors.New("empty name entry")
		}
	}
	return out, nil
}

var skelRe = regexp.MustCompile(`/Game/[A-Za-z0-9_/]+_Skeleton`)

func skeletons(d []byte) []string {
	set := map[string]bool{}
	for _, m := range skelRe.FindAll(d, -1) {
		set[string(m)] = true
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// splitNumber mimics Unreal's FName number suffix rule: "SK_1017_1017002" -> ("SK_1017", 1017002).
func splitNumber(s string) (string, int, bool) {
	i := strings.LastIndex(s, "_")
	if i <= 0 || i == len(s)-1 {
		return s, 0, false
	}
	digits := s[i+1:]
	for _, c := range digits {
		if c < '0' || c > '9' {
			return s, 0, false
		}
	}
	if len(digits) > 1 && digits[0] == '0' {
		return s, 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n > 2147483646 {
		return s, 0, false
	}
	return s[:i], n, true
}

func pair(a, b int) []byte {
	buf := make([]byte, 8)
	binary.LittleEndian.PutUint32(buf, uint32(int32(a)))
	binary.LittleEndian.PutUint32(buf[4:], uint32(int32(b)))
	return buf
}

// renameResult holds the rewritten bytes of one package.
type renameResult struct {
	uasset, uexp []byte
	changed      int
}

// renamePackage rewrites the self-references of one package from skin src to skin dst.
// rel is the path inside the skin folder without extension, e.g. "Meshes/SK_1017_1017002".
// Only names that refer to this package itself are changed; imports of other packages
// (materials, textures, effects of the source skin) keep pointing at the source skin, which
// the game still has.
func renamePackage(uasset, uexp []byte, rel, hero, src, dst string) (renameResult, error) {
	d := append([]byte(nil), uasset...)
	var x []byte
	if uexp != nil {
		x = append([]byte(nil), uexp...)
	}
	if len(src) != len(dst) {
		return renameResult{}, errors.New("skin IDs must be the same length")
	}
	at, err := summaryNameAt(d)
	if err != nil {
		return renameResult{}, err
	}
	L := int(int32(binary.LittleEndian.Uint32(d[at:])))
	if L <= 0 || at+4+L > len(d) {
		return renameResult{}, errors.New("unexpected header")
	}
	copy(d[at+4:at+4+L], bytes.ReplaceAll(d[at+4:at+4+L], []byte(src), []byte(dst)))

	names, err := parseNameMap(d)
	if err != nil {
		return renameResult{}, err
	}
	dirPart := ""
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		dirPart = rel[:i+1]
	}
	base := rel[len(dirPart):]
	pkgDir := "/Game/Marvel/Characters/" + hero + "/" + src + "/" + dirPart
	prefix, num, numbered := splitNumber(base)
	_, newNum, _ := splitNumber(strings.ReplaceAll(base, src, dst))

	// Names that imports use as object names refer to other packages (a physics asset
	// called SK_..._Physics, say): renaming those breaks the reference.
	imported := map[int]bool{}
	if la, err := parseLegacy(d, x); err == nil {
		for _, im := range la.Imports {
			imported[int(im.Name.Idx)] = true
		}
	}
	idxPrefix, idxPkgPrefix := -1, -1
	changed := 0
	for i, e := range names {
		if !e.ascii {
			continue
		}
		self := e.s == pkgDir+base ||
			(strings.Contains(base, src) && (e.s == base || strings.HasPrefix(e.s, base+"_") || strings.HasPrefix(e.s, "Default__"+base)))
		if numbered && e.s == pkgDir+prefix {
			self = true
			idxPkgPrefix = i
		}
		if numbered && e.s == prefix {
			idxPrefix = i
		}
		if self && strings.Contains(e.s, src) && !imported[i] {
			ns := strings.ReplaceAll(e.s, src, dst)
			copy(d[e.pos:e.pos+len(ns)], ns)
			changed++
		}
	}
	if numbered && num != newNum {
		for _, idx := range []int{idxPrefix, idxPkgPrefix} {
			if idx < 0 {
				continue
			}
			oldP, newP := pair(idx, num+1), pair(idx, newNum+1)
			changed += bytes.Count(d, oldP)
			d = bytes.ReplaceAll(d, oldP, newP)
			if x != nil {
				changed += bytes.Count(x, oldP)
				x = bytes.ReplaceAll(x, oldP, newP)
			}
		}
	}
	if changed == 0 {
		return renameResult{}, fmt.Errorf("no internal names to rename in %s", base)
	}
	return renameResult{uasset: d, uexp: x, changed: changed}, nil
}
