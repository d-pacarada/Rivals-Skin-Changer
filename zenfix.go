package main

// Moving packages inside a mod's own container, for the mod fixer (modfix.go). Working on
// the zen packages directly leaves every file's data exactly as the mod made it, bulk data
// included: only names, the hashes made from them and the container's lists change.
//
// Moving package A to B:
//   - A's name map: its path and its object's name become B's, and the public export
//     hashes (CityHash64 of each export's lowercase path below the package) follow;
//   - A's chunks (export data, bulk data) get B's package ID, and its files in the
//     directory index B's path;
//   - every package of the mod that uses A: its entry in the container header lists B
//     instead, and its imports of A's objects carry their new hashes.
// When several of the mod's packages move to one place (the game merged identical files)
// the first is kept and the others dropped.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

func utf16le(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return b
}

// publicExportHash is a zen export's hash: of its path below the package, lower case.
func publicExportHash(rel string) uint64 {
	return cityHash64(utf16le(strings.ToLower(rel)))
}

// ---- directory index ----

type dirReader struct {
	b   []byte
	p   int
	err error
}

func (r *dirReader) u32() uint32 {
	if r.err != nil || r.p+4 > len(r.b) {
		r.err = errors.New("directory index is cut short")
		return 0
	}
	v := binary.LittleEndian.Uint32(r.b[r.p:])
	r.p += 4
	return v
}

func (r *dirReader) fstring() string {
	n := int(int32(r.u32()))
	if r.err != nil {
		return ""
	}
	if n < 0 {
		n = -n
		if r.p+2*n > len(r.b) {
			r.err = errors.New("directory index is cut short")
			return ""
		}
		u := make([]uint16, n)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(r.b[r.p+2*i:])
		}
		r.p += 2 * n
		return strings.TrimRight(string(utf16Decode(u)), "\x00")
	}
	if r.p+n > len(r.b) {
		r.err = errors.New("directory index is cut short")
		return ""
	}
	s := string(r.b[r.p : r.p+n])
	r.p += n
	return strings.TrimRight(s, "\x00")
}

// parseDirIndex reads a container's directory index: its mount point and its files (path
// below the mount point -> chunk).
func parseDirIndex(b []byte) (string, map[string]uint32, error) {
	r := &dirReader{b: b}
	mount := r.fstring()
	type dir struct{ name, child, sib, file uint32 }
	dirs := make([]dir, r.u32())
	if r.err == nil && len(dirs) > len(b)/16 {
		return "", nil, errors.New("unreadable directory index")
	}
	for i := range dirs {
		dirs[i] = dir{r.u32(), r.u32(), r.u32(), r.u32()}
	}
	type file struct{ name, next, user uint32 }
	files := make([]file, r.u32())
	if r.err == nil && len(files) > len(b)/12 {
		return "", nil, errors.New("unreadable directory index")
	}
	for i := range files {
		files[i] = file{r.u32(), r.u32(), r.u32()}
	}
	strs := make([]string, r.u32())
	if r.err == nil && len(strs) > len(b)/4 {
		return "", nil, errors.New("unreadable directory index")
	}
	for i := range strs {
		strs[i] = r.fstring()
	}
	if r.err != nil {
		return "", nil, r.err
	}
	str := func(i uint32) (string, bool) {
		if int(i) >= len(strs) {
			return "", false
		}
		return strs[i], true
	}
	out := map[string]uint32{}
	bad := false
	var walk func(d uint32, at string, depth int)
	walk = func(d uint32, at string, depth int) {
		if int(d) >= len(dirs) || depth > 64 {
			bad = true
			return
		}
		for f, n := dirs[d].file, 0; f != 0xffffffff; f, n = files[f].next, n+1 {
			if int(f) >= len(files) || n > len(files) {
				bad = true
				return
			}
			name, ok := str(files[f].name)
			if !ok {
				bad = true
				return
			}
			out[at+name] = files[f].user
		}
		for c, n := dirs[d].child, 0; c != 0xffffffff; c, n = dirs[c].sib, n+1 {
			if int(c) >= len(dirs) || n > len(dirs) {
				bad = true
				return
			}
			name, ok := str(dirs[c].name)
			if !ok {
				bad = true
				return
			}
			walk(c, at+name+"/", depth+1)
		}
	}
	if len(dirs) > 0 {
		walk(0, "", 0)
	}
	if bad {
		return "", nil, errors.New("unreadable directory index")
	}
	return mount, out, nil
}

// dirIndex builds an IoStore directory index for files (path below the mount point -> chunk).
func dirIndex(mount string, files map[string]uint32) []byte {
	le := binary.LittleEndian
	type dir struct{ name, child, sib, first uint32 }
	type file struct{ name, next, user uint32 }
	var strs []string
	sidx := map[string]uint32{}
	str := func(s string) uint32 {
		if i, ok := sidx[s]; ok {
			return i
		}
		sidx[s] = uint32(len(strs))
		strs = append(strs, s)
		return sidx[s]
	}
	dirs := []dir{{name: 0xffffffff, child: 0xffffffff, sib: 0xffffffff, first: 0xffffffff}}
	var fs []file
	var paths []string
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		cur := 0
		if d := path.Dir(p); d != "." {
			for _, c := range strings.Split(d, "/") {
				n := str(c)
				found := -1
				for k := dirs[cur].child; k != 0xffffffff; k = dirs[k].sib {
					if dirs[k].name == n {
						found = int(k)
						break
					}
				}
				if found < 0 {
					dirs = append(dirs, dir{name: n, child: 0xffffffff, sib: dirs[cur].child, first: 0xffffffff})
					dirs[cur].child = uint32(len(dirs) - 1)
					found = len(dirs) - 1
				}
				cur = found
			}
		}
		fs = append(fs, file{name: str(path.Base(p)), next: dirs[cur].first, user: files[p]})
		dirs[cur].first = uint32(len(fs) - 1)
	}
	var out bytes.Buffer
	u32 := func(v uint32) {
		var b [4]byte
		le.PutUint32(b[:], v)
		out.Write(b[:])
	}
	fstr := func(s string) {
		u32(uint32(len(s) + 1))
		out.WriteString(s)
		out.WriteByte(0)
	}
	fstr(mount)
	u32(uint32(len(dirs)))
	for _, d := range dirs {
		u32(d.name)
		u32(d.child)
		u32(d.sib)
		u32(d.first)
	}
	u32(uint32(len(fs)))
	for _, f := range fs {
		u32(f.name)
		u32(f.next)
		u32(f.user)
	}
	u32(uint32(len(strs)))
	for _, s := range strs {
		fstr(s)
	}
	return out.Bytes()
}

// ---- container header (version 3 and later) ----

type ioHeader struct {
	head    []byte     // magic, version
	cid     uint64     // container ID
	ids     []uint64   // packages
	imports [][]uint64 // per package: the packages it imports
	shaders [][]byte   // per package: its shader map hashes, as stored
	rest    []byte     // what follows the store entries, as it was
}

func parseIoHeader(b []byte) (*ioHeader, error) {
	le := binary.LittleEndian
	bad := errors.New("unreadable container header")
	if len(b) < 24 || le.Uint32(b) != 0x496f436e {
		return nil, bad
	}
	if v := le.Uint32(b[4:]); v < 3 {
		return nil, fmt.Errorf("container header version %d", v)
	}
	h := &ioHeader{head: append([]byte(nil), b[:8]...), cid: le.Uint64(b[8:])}
	p := 16
	n := int(int32(le.Uint32(b[p:])))
	p += 4
	if n < 0 || p+8*n+4 > len(b) {
		return nil, bad
	}
	for i := 0; i < n; i++ {
		h.ids = append(h.ids, le.Uint64(b[p+8*i:]))
	}
	p += 8 * n
	sz := int(int32(le.Uint32(b[p:])))
	p += 4
	if sz < 16*n || p+sz > len(b) {
		return nil, bad
	}
	store := b[p : p+sz]
	view := func(at, size int) ([]byte, error) {
		cnt, off := int(le.Uint32(store[at:])), int(le.Uint32(store[at+4:]))
		if cnt == 0 {
			return nil, nil
		}
		if at+off < 0 || at+off+cnt*size > len(store) {
			return nil, bad
		}
		return store[at+off : at+off+cnt*size], nil
	}
	for i := 0; i < n; i++ {
		imp, err := view(16*i, 8)
		if err != nil {
			return nil, err
		}
		var ids []uint64
		for k := 0; k+8 <= len(imp); k += 8 {
			ids = append(ids, le.Uint64(imp[k:]))
		}
		sh, err := view(16*i+8, 20)
		if err != nil {
			return nil, err
		}
		h.imports = append(h.imports, ids)
		h.shaders = append(h.shaders, append([]byte(nil), sh...))
	}
	h.rest = append([]byte(nil), b[p+sz:]...)
	return h, nil
}

func (h *ioHeader) bytes() []byte {
	le := binary.LittleEndian
	var out bytes.Buffer
	var b4 [4]byte
	var b8 [8]byte
	out.Write(h.head)
	le.PutUint64(b8[:], h.cid)
	out.Write(b8[:])
	le.PutUint32(b4[:], uint32(len(h.ids)))
	out.Write(b4[:])
	for _, id := range h.ids {
		le.PutUint64(b8[:], id)
		out.Write(b8[:])
	}
	n := len(h.ids)
	store := make([]byte, 16*n)
	for i := 0; i < n; i++ {
		if len(h.imports[i]) > 0 {
			le.PutUint32(store[16*i:], uint32(len(h.imports[i])))
			le.PutUint32(store[16*i+4:], uint32(len(store)-16*i))
			for _, id := range h.imports[i] {
				le.PutUint64(b8[:], id)
				store = append(store, b8[:]...)
			}
		}
		if len(h.shaders[i]) > 0 {
			le.PutUint32(store[16*i+8:], uint32(len(h.shaders[i])/20))
			le.PutUint32(store[16*i+12:], uint32(len(store)-(16*i+8)))
			store = append(store, h.shaders[i]...)
		}
	}
	le.PutUint32(b4[:], uint32(len(store)))
	out.Write(b4[:])
	out.Write(store)
	out.Write(h.rest)
	return out.Bytes()
}

// ---- zen packages ----

// zenNameBatch is a name batch inside a package header: the main name map, or the
// imported package names.
type zenNameBatch struct {
	at, end int      // where it is
	names   []string // narrow names; wide ones are kept as they are
	raw     [][]byte // each name's stored bytes
	hdr     []uint16
	hashes  []uint64
	hv      []byte
}

func readZenNameBatch(d []byte, at int) (*zenNameBatch, error) {
	le := binary.LittleEndian
	bad := errors.New("unreadable name map")
	if at+4 > len(d) {
		return nil, bad
	}
	n := int(le.Uint32(d[at:]))
	z := &zenNameBatch{at: at, end: at + 4}
	if n == 0 {
		return z, nil
	}
	if at+16+10*n > len(d) {
		return nil, bad
	}
	z.hv = append([]byte(nil), d[at+8:at+16]...)
	p := at + 16
	for i := 0; i < n; i++ {
		z.hashes = append(z.hashes, le.Uint64(d[p+8*i:]))
	}
	p += 8 * n
	for i := 0; i < n; i++ {
		z.hdr = append(z.hdr, binary.BigEndian.Uint16(d[p+2*i:]))
	}
	p += 2 * n
	for _, h := range z.hdr {
		l := int(h)
		if h&0x8000 != 0 {
			l = 2 * int(h&0x7fff)
		}
		if p+l > len(d) {
			return nil, bad
		}
		z.raw = append(z.raw, d[p:p+l])
		if h&0x8000 != 0 {
			z.names = append(z.names, "")
		} else {
			z.names = append(z.names, string(d[p:p+l]))
		}
		p += l
	}
	z.end = p
	return z, nil
}

// splitFName splits a name the way Unreal stores it: "T_Common_Body_D_1048_312" is
// "T_Common_Body_D_1048" with number 313 (the suffix plus one); "T_X_01" keeps its suffix.
func splitFName(s string) (string, uint32) {
	i := strings.LastIndexByte(s, '_')
	if i <= 0 || i == len(s)-1 {
		return s, 0
	}
	d := s[i+1:]
	if len(d) > 10 || len(d) > 1 && d[0] == '0' {
		return s, 0
	}
	for _, c := range d {
		if c < '0' || c > '9' {
			return s, 0
		}
	}
	n, err := strconv.ParseUint(d, 10, 32)
	if err != nil || n >= math.MaxInt32 {
		return s, 0
	}
	return s[:i], uint32(n) + 1
}

// fullFName is a stored name with its number: "T_X" and 3 are "T_X_2".
func fullFName(s string, n uint32) string {
	if n == 0 {
		return s
	}
	return fmt.Sprintf("%s_%d", s, n-1)
}

// set gives entry i a new (narrow) name.
func (z *zenNameBatch) set(i int, to string) {
	z.names[i] = to
	z.raw[i] = []byte(to)
	z.hdr[i] = uint16(len(to))
	z.hashes[i] = cityHash64([]byte(strings.ToLower(to)))
}

// rename renames narrow names; it returns which entries it renamed.
func (z *zenNameBatch) rename(ren map[string]string) map[int]bool {
	done := map[int]bool{}
	for i, s := range z.names {
		if to, ok := ren[s]; ok && z.hdr[i]&0x8000 == 0 && to != s {
			z.set(i, to)
			done[i] = true
		}
	}
	return done
}

func (z *zenNameBatch) bytes() []byte {
	le := binary.LittleEndian
	var out bytes.Buffer
	var b4 [4]byte
	var b8 [8]byte
	le.PutUint32(b4[:], uint32(len(z.names)))
	out.Write(b4[:])
	if len(z.names) == 0 {
		return out.Bytes()
	}
	nb := 0
	for _, r := range z.raw {
		nb += len(r)
	}
	le.PutUint32(b4[:], uint32(nb))
	out.Write(b4[:])
	out.Write(z.hv)
	for _, h := range z.hashes {
		le.PutUint64(b8[:], h)
		out.Write(b8[:])
	}
	for _, h := range z.hdr {
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], h)
		out.Write(b[:])
	}
	for _, r := range z.raw {
		out.Write(r)
	}
	return out.Bytes()
}

// zen package summary fields (UE 5.3): header size, then the section offsets that follow
// the name map.
const (
	zenHeaderSize    = 4
	zenHashesAt      = 24
	zenImportsAt     = 28
	zenExportsAt     = 32
	zenPkgNamesAt    = 48
	zenSummaryEnd    = 52
	zenExportSize    = 72
	zenObjTypeShift  = 62
	zenObjIndexMask  = 1<<62 - 1
	zenObjPkgImport  = 2
	zenExportNameAt  = 16
	zenExportOuterAt = 24
	zenExportHashAt  = 56
)

type zenPkg struct {
	d []byte
}

func (z *zenPkg) u32(at int) int { return int(binary.LittleEndian.Uint32(z.d[at:])) }

// zenNamesAt is where a zen package's name map starts: right after the summary, or after the
// versioning info that follows it in a package cooked with versions (a mod cooked that way so
// the game reads its properties by name, like the bunny suit). The versioning info is the zen
// version, the package version (UE4, UE5), the licensee version and the custom versions (a
// count, then a GUID and a version each). Every offset in the summary counts from the start,
// so nothing else about the package moves.
func zenNamesAt(d []byte) (int, error) {
	le := binary.LittleEndian
	if len(d) < zenSummaryEnd {
		return 0, errors.New("package is cut short")
	}
	switch le.Uint32(d) {
	case 0:
		return zenSummaryEnd, nil
	case 1:
	default:
		return 0, errors.New("unexpected package layout")
	}
	p := zenSummaryEnd + 4 + 8 + 4
	if p+4 > len(d) {
		return 0, errors.New("package is cut short")
	}
	n := int(int32(le.Uint32(d[p:])))
	if n < 0 || n > 4096 || p+4+20*n > len(d) {
		return 0, errors.New("unexpected versioning info")
	}
	return p + 4 + 20*n, nil
}

func (z *zenPkg) check() error {
	d := z.d
	names, err := zenNamesAt(d)
	if err != nil {
		return err
	}
	hs := z.u32(zenHeaderSize)
	prev := names
	for at := zenHashesAt; at <= zenPkgNamesAt; at += 4 {
		v := z.u32(at)
		if v < prev || v > hs {
			return errors.New("unexpected package layout")
		}
		prev = v
	}
	if hs > len(d) || (z.u32(zenImportsAt)-z.u32(zenHashesAt))%8 != 0 || (z.u32(zenExportsAt)-z.u32(zenImportsAt))%8 != 0 {
		return errors.New("unexpected package layout")
	}
	return nil
}

// splice replaces d[from:to] with b and moves the header's offsets after it.
func (z *zenPkg) splice(from, to int, b []byte, firstField int) {
	delta := len(b) - (to - from)
	nd := make([]byte, 0, len(z.d)+delta)
	nd = append(nd, z.d[:from]...)
	nd = append(nd, b...)
	nd = append(nd, z.d[to:]...)
	z.d = nd
	if delta == 0 {
		return
	}
	le := binary.LittleEndian
	le.PutUint32(z.d[zenHeaderSize:], uint32(z.u32(zenHeaderSize)+delta))
	for at := firstField; at <= zenPkgNamesAt; at += 4 {
		le.PutUint32(z.d[at:], uint32(z.u32(at)+delta))
	}
}

// exportPaths are the exports' paths below the package ("T_X", "Outer/Inner"), with their
// stored hashes.
func (z *zenPkg) exportPaths(names []string) ([]string, []uint64, error) {
	le := binary.LittleEndian
	from, to := z.u32(zenExportsAt), z.u32(zenExportsAt+4)
	n := (to - from) / zenExportSize
	paths := make([]string, n)
	hashes := make([]uint64, n)
	name := func(x int) (string, error) {
		e := z.d[from+zenExportSize*x:]
		ni := int(le.Uint32(e[zenExportNameAt:]) & 0x3fffffff)
		num := le.Uint32(e[zenExportNameAt+4:])
		if ni >= len(names) || names[ni] == "" {
			return "", errors.New("export name not in the name map")
		}
		return fullFName(names[ni], num), nil
	}
	var get func(x, depth int) (string, error)
	get = func(x, depth int) (string, error) {
		if paths[x] != "" {
			return paths[x], nil
		}
		if depth > n {
			return "", errors.New("export outers loop")
		}
		s, err := name(x)
		if err != nil {
			return "", err
		}
		outer := le.Uint64(z.d[from+zenExportSize*x+zenExportOuterAt:])
		if outer != zenNullImport {
			if outer>>zenObjTypeShift != 0 || int(outer&zenObjIndexMask) >= n {
				return "", errors.New("export outer isn't an export")
			}
			o, err := get(int(outer&zenObjIndexMask), depth+1)
			if err != nil {
				return "", err
			}
			s = o + "/" + s
		}
		paths[x] = s
		return s, nil
	}
	for x := 0; x < n; x++ {
		if _, err := get(x, 0); err != nil {
			return nil, nil, err
		}
		hashes[x] = le.Uint64(z.d[from+zenExportSize*x+zenExportHashAt:])
	}
	return paths, hashes, nil
}

// moveZenPackage gives a package a new path (object renamed to match). It returns the
// package and its public exports' hashes, old -> new. Names are stored the way the
// engine splits them (a trailing number apart), so the package and its object are the
// same names the game's own files use for that path.
func moveZenPackage(d []byte, from, to string) ([]byte, map[uint64]uint64, error) {
	z := &zenPkg{d: append([]byte(nil), d...)}
	if err := z.check(); err != nil {
		return nil, nil, err
	}
	le := binary.LittleEndian
	at, _ := zenNamesAt(z.d) // check() above read it already
	nm, err := readZenNameBatch(z.d, at)
	if err != nil {
		return nil, nil, err
	}
	if nm.end > z.u32(zenHashesAt) {
		return nil, nil, errors.New("unexpected package layout")
	}
	before, _, err := z.exportPaths(nm.names)
	if err != nil {
		return nil, nil, err
	}
	name := func(at int) (int, string, bool) {
		i := int(le.Uint32(z.d[at:]) & 0x3fffffff)
		if i >= len(nm.names) || nm.hdr[i]&0x8000 != 0 {
			return i, "", false
		}
		return i, fullFName(nm.names[i], le.Uint32(z.d[at+4:])), true
	}
	pi, pn, ok := name(8)
	if !ok || !strings.EqualFold(pn, from) {
		return nil, nil, errors.New("package name not in its name map")
	}
	pBase, pNum := splitFName(to)
	oBase, oNum := splitFName(path.Base(to))
	nm.set(pi, pBase)
	le.PutUint32(z.d[12:], pNum)
	var objs []int // exports named like the package
	eAt := z.u32(zenExportsAt)
	for x := range before {
		at := eAt + zenExportSize*x + zenExportNameAt
		if i, n, ok := name(at); ok && strings.EqualFold(n, path.Base(from)) {
			objs = append(objs, x)
			nm.set(i, oBase)
		}
	}
	if len(objs) == 0 {
		return nil, nil, errors.New("its object isn't named like the package")
	}
	z.splice(nm.at, nm.end, nm.bytes(), zenHashesAt)
	eAt = z.u32(zenExportsAt)
	for _, x := range objs {
		le.PutUint32(z.d[eAt+zenExportSize*x+zenExportNameAt+4:], oNum)
	}
	paths, hashes, err := z.exportPaths(nm.names)
	if err != nil {
		return nil, nil, err
	}
	moved := map[uint64]uint64{}
	for x, p := range paths {
		// a public export whose hash is its path's (some mod tools leave others as they
		// were made: those stay as they are)
		if hashes[x] == 0 || hashes[x] != publicExportHash(before[x]) {
			continue
		}
		if h := publicExportHash(p); h != hashes[x] {
			moved[hashes[x]] = h
			le.PutUint64(z.d[eAt+zenExportSize*x+zenExportHashAt:], h)
		}
	}
	return z.d, moved, nil
}

// retargetZenImports points a package's imports of moved packages at their new places.
// slots: the indexes, in the package's imported package list, of moved packages; hashes:
// their exports' hashes, old -> new. Other packages' imports that share a hash keep it.
func retargetZenImports(d []byte, slots map[int]bool, hashes map[uint64]uint64) ([]byte, error) {
	z := &zenPkg{d: append([]byte(nil), d...)}
	if err := z.check(); err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	hAt, iAt, eAt := z.u32(zenHashesAt), z.u32(zenImportsAt), z.u32(zenExportsAt)
	nh := (iAt - hAt) / 8
	moving := map[int]bool{} // hash slots used by imports of moved packages
	other := map[int]bool{}  // ... and by other imports
	for p := iAt; p < eAt; p += 8 {
		v := le.Uint64(z.d[p:])
		if v == zenNullImport || v>>zenObjTypeShift != zenObjPkgImport {
			continue
		}
		pk, hi := int(v>>32&0x3fffffff), int(uint32(v))
		if hi >= nh {
			return nil, errors.New("import hash out of range")
		}
		if slots[pk] {
			moving[hi] = true
		} else {
			other[hi] = true
		}
	}
	shared := map[int]int{} // a shared slot -> its new copy
	for hi := range moving {
		old := le.Uint64(z.d[hAt+8*hi:])
		nw, ok := hashes[old]
		if !ok {
			continue
		}
		if !other[hi] {
			le.PutUint64(z.d[hAt+8*hi:], nw)
			continue
		}
		var b [8]byte
		le.PutUint64(b[:], nw)
		end := z.u32(zenImportsAt)
		z.splice(end, end, b[:], zenImportsAt)
		shared[hi] = nh
		nh++
	}
	if len(shared) > 0 {
		iAt, eAt = z.u32(zenImportsAt), z.u32(zenExportsAt)
		for p := iAt; p < eAt; p += 8 {
			v := le.Uint64(z.d[p:])
			if v == zenNullImport || v>>zenObjTypeShift != zenObjPkgImport || !slots[int(v>>32&0x3fffffff)] {
				continue
			}
			if n, ok := shared[int(uint32(v))]; ok {
				le.PutUint64(z.d[p:], v&^0xffffffff|uint64(n))
			}
		}
	}
	return z.d, nil
}

// zenImportedNames reads a package's imported package names (each a name and a
// number), where it keeps them.
func zenImportedNames(d []byte) (*zenNameBatch, []uint32, bool) {
	z := &zenPkg{d: d}
	at, hs := z.u32(zenPkgNamesAt), z.u32(zenHeaderSize)
	if at+4 > hs {
		return nil, nil, false
	}
	nb, err := readZenNameBatch(d, at)
	if err != nil || nb.end+4*len(nb.names) > hs {
		return nil, nil, false
	}
	nums := make([]uint32, len(nb.names))
	for i := range nums {
		nums[i] = binary.LittleEndian.Uint32(d[nb.end+4*i:])
	}
	return nb, nums, true
}

// renameZenImportedNames renames entries of a package's imported package names (full
// paths, old -> new), where it keeps them.
func renameZenImportedNames(d []byte, ren map[string]string) ([]byte, error) {
	nb, nums, ok := zenImportedNames(d)
	if !ok {
		return d, nil // none kept (or a layout this doesn't know: left alone)
	}
	lower := map[string]string{}
	for f, t := range ren {
		lower[strings.ToLower(f)] = t
	}
	done := false
	for i, s := range nb.names {
		if nb.hdr[i]&0x8000 != 0 {
			continue
		}
		if t, ok := lower[strings.ToLower(fullFName(s, nums[i]))]; ok {
			base, n := splitFName(t)
			nb.set(i, base)
			nums[i] = n
			done = true
		}
	}
	if !done {
		return d, nil
	}
	out := nb.bytes()
	for _, n := range nums {
		var b [4]byte
		binary.LittleEndian.PutUint32(b[:], n)
		out = append(out, b[:]...)
	}
	z := &zenPkg{d: append([]byte(nil), d...)}
	z.splice(nb.at, nb.end+4*len(nums), out, zenPkgNamesAt+4)
	return z.d, nil
}

// ---- the container ----

type modChunk struct {
	id    [12]byte
	data  []byte
	flags byte
	hash  bool // the .utoc keeps its BLAKE3 hash
}

// patchPkg is a game package added to a mod's container (modfix's skin-precise fixes: a
// skin's material pointed at the mod's file).
type patchPkg struct {
	path    string   // its /Game path, as the game has it
	data    []byte   // its export data
	imports []uint64 // the packages it imports, as its store entry lists them
	shaders []byte   // its shader map hashes, as stored
}

// containerPath is where a /Game package's .uasset goes in a container mounted at mount.
func containerPath(mount, pkg string) (string, bool) {
	full := "../../../Marvel/Content/" + strings.TrimPrefix(pkg, "/Game/") + ".uasset"
	if !strings.HasPrefix(full, mount) {
		return "", false
	}
	return full[len(mount):], true
}

// moveInContainer writes a copy of a mod's container (utoc) with packages moved
// (old path -> new path), and game packages added (extra), to outUtoc. It returns notes on
// what it had to choose.
func moveInContainer(utoc string, moves map[string]string, outUtoc, cidName string, extra ...patchPkg) ([]string, error) {
	c, err := openContainer(utoc)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	var chunks []*modChunk
	hdrAt := -1
	for i := 0; i < c.l.entries; i++ {
		d, err := c.chunk(i)
		if err != nil {
			return nil, err
		}
		mc := &modChunk{data: d}
		copy(mc.id[:], c.toc[tocHeaderSize+12*i:])
		if m := c.metaAt() + 33*i; m+33 <= len(c.toc) {
			was := blake3Sum(d)
			mc.hash = string(c.toc[m:m+32]) == string(was[:])
			mc.flags = c.toc[m+32]
		}
		if mc.id[11] == ioChunkContainerHeader {
			hdrAt = i
		}
		chunks = append(chunks, mc)
	}
	if hdrAt < 0 {
		return nil, errors.New("container has no header")
	}
	hdr, err := parseIoHeader(chunks[hdrAt].data)
	if err != nil {
		return nil, err
	}
	dirStart := c.l.namesEnd
	dirSize := int(le.Uint32(c.toc[48:]))
	if dirSize == 0 || dirStart+dirSize > len(c.toc) {
		return nil, errors.New("container has no directory index")
	}
	mount, files, err := parseDirIndex(c.toc[dirStart : dirStart+dirSize])
	if err != nil {
		return nil, err
	}
	pkgChunk := map[uint64]int{} // package -> its export data chunk
	for i, ch := range chunks {
		if ch.id[11] == ioChunkExportBundleData {
			pkgChunk[le.Uint64(ch.id[:])] = i
		}
	}
	// which moves are the mod's own packages, and which one is kept per new place
	var froms []string
	for f := range moves {
		froms = append(froms, f)
	}
	sort.Strings(froms)
	newID := map[uint64]uint64{}  // moved package -> new ID
	keep := map[uint64]bool{}     // the copy kept at each new place
	drop := map[uint64]bool{}     // the mod's copies dropped (merged into a kept one)
	hashes := map[uint64]uint64{} // moved exports' hashes, old -> new
	placed := map[string]string{} // new place -> the mod's package now there
	var notes []string
	for _, f := range froms {
		to := moves[f]
		fid, tid := packageID(f), packageID(to)
		newID[fid] = tid
		hashes[publicExportHash(path.Base(f))] = publicExportHash(path.Base(to))
		i, mine := pkgChunk[fid]
		if !mine {
			continue // a game file the mod uses
		}
		if _, ok := pkgChunk[tid]; ok {
			return nil, fmt.Errorf("it already has %s", path.Base(to))
		}
		if k, ok := placed[to]; ok {
			drop[fid] = true
			if !bytes.Equal(chunks[pkgChunk[packageID(k)]].data[le.Uint32(chunks[pkgChunk[packageID(k)]].data[4:]):], chunks[i].data[le.Uint32(chunks[i].data[4:]):]) {
				notes = append(notes, fmt.Sprintf("its %s and %s differ, and the game now has one file for both: %s's is used", path.Base(k), path.Base(f), path.Base(k)))
			}
			continue
		}
		placed[to] = f
		keep[fid] = true
		d, moved, err := moveZenPackage(chunks[i].data, f, to)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", path.Base(f), err)
		}
		chunks[i].data = d
		for o, n := range moved {
			hashes[o] = n
		}
	}
	// the container header and every package using a moved one
	ren := map[string]string{}
	for f, to := range moves {
		ren[f] = to
	}
	var keptIDs []uint64
	var keptImports [][]uint64
	var keptShaders [][]byte
	for k, id := range hdr.ids {
		if drop[id] {
			continue
		}
		slots := map[int]bool{}
		imps := append([]uint64(nil), hdr.imports[k]...)
		for j, imp := range imps {
			if n, ok := newID[imp]; ok {
				imps[j] = n
				slots[j] = true
			}
		}
		if i, ok := pkgChunk[id]; ok && len(slots) > 0 {
			d, err := retargetZenImports(chunks[i].data, slots, hashes)
			if err != nil {
				return nil, fmt.Errorf("a file using a moved one: %v", err)
			}
			if d, err = renameZenImportedNames(d, ren); err != nil {
				return nil, err
			}
			chunks[i].data = d
		}
		if n, ok := newID[id]; ok {
			id = n
		}
		keptIDs = append(keptIDs, id)
		keptImports = append(keptImports, imps)
		keptShaders = append(keptShaders, hdr.shaders[k])
	}
	hdr.ids, hdr.imports, hdr.shaders = keptIDs, keptImports, keptShaders
	hdr.cid = packageID(cidName)
	for id := range newID {
		var b [8]byte
		le.PutUint64(b[:], id)
		if bytes.Contains(hdr.rest, b[:]) {
			return nil, errors.New("container header lists moved packages in a way this can't change")
		}
	}
	chunks[hdrAt].data = hdr.bytes()
	le.PutUint64(chunks[hdrAt].id[:], hdr.cid)
	// chunks: dropped ones go, moved ones get their new IDs; files follow their chunks
	newIndex := map[int]int{}
	var out []*modChunk
	for i, ch := range chunks {
		id := le.Uint64(ch.id[:])
		if ch.id[11] != ioChunkContainerHeader {
			if drop[id] {
				continue
			}
			if n, ok := newID[id]; ok {
				le.PutUint64(ch.id[:], n)
			}
		}
		newIndex[i] = len(out)
		out = append(out, ch)
	}
	newFiles := map[string]uint32{}
	for p, i := range files {
		k, ok := newIndex[int(i)]
		if !ok {
			continue
		}
		np := p
		for _, f := range froms {
			if keep[packageID(f)] {
				if q, ok := movedFile(p, f, moves[f]); ok {
					np = q
				}
			}
		}
		newFiles[np] = uint32(k)
	}
	// game packages added: a chunk, a store entry and a file each (before the header's chunk
	// is written again below)
	if len(extra) > 0 {
		have := map[uint64]bool{}
		for _, id := range hdr.ids {
			have[id] = true
		}
		for _, x := range extra {
			id := packageID(x.path)
			if have[id] {
				return nil, fmt.Errorf("it already has %s", path.Base(x.path))
			}
			name, ok := containerPath(mount, x.path)
			if !ok {
				return nil, fmt.Errorf("its files are mounted at %s, which %s can't go under", mount, path.Base(x.path))
			}
			mc := &modChunk{data: x.data, hash: true}
			le.PutUint64(mc.id[:], id)
			mc.id[11] = ioChunkExportBundleData
			newFiles[name] = uint32(len(out))
			out = append(out, mc)
			hdr.ids = append(hdr.ids, id)
			hdr.imports = append(hdr.imports, x.imports)
			hdr.shaders = append(hdr.shaders, x.shaders)
			have[id] = true
		}
		for _, ch := range out {
			if ch.id[11] == ioChunkContainerHeader {
				ch.data = hdr.bytes()
			}
		}
	}
	return notes, writeModContainer(c, out, mount, newFiles, outUtoc)
}

// pointMaterial is a game material's export data and imports with some of what it uses
// pointed elsewhere (ren: package -> package).
func pointMaterial(data []byte, imports []uint64, ren map[string]string) ([]byte, []uint64, error) {
	ids := map[uint64]uint64{}
	hashes := map[uint64]uint64{}
	for from, to := range ren {
		ids[packageID(from)] = packageID(to)
		hashes[publicExportHash(path.Base(from))] = publicExportHash(path.Base(to))
	}
	imps := append([]uint64(nil), imports...)
	slots := map[int]bool{}
	for j, imp := range imps {
		if n, ok := ids[imp]; ok {
			imps[j] = n
			slots[j] = true
		}
	}
	if len(slots) != len(ren) {
		return nil, nil, errors.New("it doesn't use every file it should be pointed away from")
	}
	d, err := retargetZenImports(data, slots, hashes)
	if err != nil {
		return nil, nil, err
	}
	if d, err = renameZenImportedNames(d, ren); err != nil {
		return nil, nil, err
	}
	return d, imps, nil
}

// movedFile is a container file's new path when its package moved: "…/T_1048311_Body_D.ubulk"
// -> "…/T_Common_Body_D_1048_312.ubulk".
func movedFile(p, from, to string) (string, bool) {
	rel := strings.TrimPrefix(from, "/Game/")
	i := strings.LastIndex(strings.ToLower(p), strings.ToLower(rel)+".")
	if i < 0 || (i > 0 && p[i-1] != '/') {
		return "", false
	}
	return p[:i] + strings.TrimPrefix(to, "/Game/") + p[i+len(rel):], true
}

// writeModContainer writes chunks as an uncompressed container, laid out like the
// original (c): each chunk starting on a block.
func writeModContainer(c *ioContainer, chunks []*modChunk, mount string, files map[string]uint32, utoc string) error {
	le := binary.LittleEndian
	cbs := int(c.cbs)
	var cas bytes.Buffer
	var blocks []tocBlock
	var spans [][2]uint64
	uoff := 0
	for _, ch := range chunks {
		spans = append(spans, [2]uint64{uint64(uoff), uint64(len(ch.data))})
		for k := 0; k < len(ch.data); k += cbs {
			e := min(k+cbs, len(ch.data))
			blocks = append(blocks, tocBlock{off: uint64(cas.Len()), csize: uint32(e - k), usize: uint32(e - k)})
			cas.Write(ch.data[k:e])
		}
		uoff += (len(ch.data) + cbs - 1) / cbs * cbs
	}
	di := dirIndex(mount, files)
	var hdrID uint64
	for _, ch := range chunks {
		if ch.id[11] == ioChunkContainerHeader {
			hdrID = le.Uint64(ch.id[:])
		}
	}
	h := append([]byte(nil), c.toc[:tocHeaderSize]...)
	le.PutUint32(h[24:], uint32(len(chunks)))
	le.PutUint32(h[28:], uint32(len(blocks)))
	le.PutUint32(h[36:], 0)
	le.PutUint32(h[48:], uint32(len(di)))
	le.PutUint64(h[56:], hdrID)
	h[80] = c.toc[80] &^ (tocFlagCompressed | tocFlagEncrypted | tocFlagSigned)
	le.PutUint32(h[84:], 0)
	if h[16] >= 5 {
		le.PutUint32(h[96:], 0)
	}
	var toc bytes.Buffer
	toc.Write(h)
	for _, ch := range chunks {
		toc.Write(ch.id[:])
	}
	for _, s := range spans {
		var e [10]byte
		for k := 0; k < 5; k++ {
			e[k] = byte(s[0] >> (8 * (4 - k)))
			e[5+k] = byte(s[1] >> (8 * (4 - k)))
		}
		toc.Write(e[:])
	}
	for _, b := range blocks {
		var e [12]byte
		b.put(e[:])
		toc.Write(e[:])
	}
	toc.Write(di)
	for _, ch := range chunks {
		if ch.hash {
			x := blake3Sum(ch.data)
			toc.Write(x[:])
		} else {
			toc.Write(make([]byte, 32))
		}
		toc.WriteByte(ch.flags)
	}
	if err := os.MkdirAll(filepath.Dir(utoc), 0o755); err != nil {
		return err
	}
	ucas := strings.TrimSuffix(utoc, ".utoc") + ".ucas"
	if err := os.WriteFile(ucas, cas.Bytes(), 0o644); err != nil {
		return err
	}
	return os.WriteFile(utoc, toc.Bytes(), 0o644)
}
