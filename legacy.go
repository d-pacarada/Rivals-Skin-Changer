package main

// Reading and rewriting cooked UE5.3 legacy assets (.uasset header + .uexp data), as
// retoc's to-legacy writes them. Only what the effects feature needs: the name map, the
// import map and the export map, with names appended and imports pointed elsewhere.
// Every offset in the header that lies past the name map is moved when the map grows.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
)

const legacyTag = 0x9E2A83C1

type fname struct {
	Idx, Num int32
}

type legacyImport struct {
	ClassPackage, ClassName fname
	Outer                   int32
	Name                    fname
}

type legacyExport struct {
	Class, Super, Template, Outer int32
	Name                          fname
	SerialSize, SerialOffset      int64
}

type offsetField struct {
	pos  int
	wide bool
}

type legacyAsset struct {
	ua, ue      []byte
	PackageName string
	pnPos       int // the package name FString in the summary
	pnEnd       int
	newPkgName  string
	renamed     map[int]string // name map entries given new text
	names       []string
	newNames    []string
	nameCountAt int
	namesRefAt  int // the summary's count of names export data may use (the rest only the header)
	nameOff     int
	nameEnd     int
	total       int
	importOff   int
	importSize  int
	exportOff   int
	exportSize  int
	offsets     []offsetField
	Imports     []legacyImport
	Exports     []legacyExport
	dirty       bool
	// export data resized by SetExportData: offsets at or past at move by d
	ueMoves []struct{ at, d int64 }
}

type rd struct {
	b   []byte
	p   int
	err error
}

func (r *rd) need(n int) bool {
	if r.err == nil && (r.p+n > len(r.b) || r.p+n < r.p) {
		r.err = errors.New("asset header is shorter than expected")
	}
	return r.err == nil
}
func (r *rd) i32() int32 {
	if !r.need(4) {
		return 0
	}
	v := int32(binary.LittleEndian.Uint32(r.b[r.p:]))
	r.p += 4
	return v
}
func (r *rd) i64() int64 {
	if !r.need(8) {
		return 0
	}
	v := int64(binary.LittleEndian.Uint64(r.b[r.p:]))
	r.p += 8
	return v
}
func (r *rd) skip(n int) {
	if r.need(n) {
		r.p += n
	}
}
func (r *rd) fstring() string {
	n := int(r.i32())
	switch {
	case n == 0:
		return ""
	case n > 0:
		if !r.need(n) {
			return ""
		}
		s := string(r.b[r.p : r.p+n-1])
		r.p += n
		return s
	default:
		n = -n * 2
		if !r.need(n) {
			return ""
		}
		u := make([]uint16, 0, n/2)
		for i := 0; i+1 < n-2; i += 2 {
			u = append(u, binary.LittleEndian.Uint16(r.b[r.p+i:]))
		}
		r.p += n
		return string(utf16Decode(u))
	}
}

func utf16Decode(u []uint16) []rune {
	out := make([]rune, 0, len(u))
	for i := 0; i < len(u); i++ {
		c := rune(u[i])
		if c >= 0xD800 && c < 0xDC00 && i+1 < len(u) {
			c = (c-0xD800)<<10 + (rune(u[i+1]) - 0xDC00) + 0x10000
			i++
		}
		out = append(out, c)
	}
	return out
}

// parseLegacy reads a cooked legacy asset's header tables, for changing it.
func parseLegacy(ua, ue []byte) (*legacyAsset, error) { return parseLegacyFor(ua, ue, false) }

// readLegacyImports lists the packages a legacy asset uses, without the checks that only
// matter for writing it back.
func readLegacyImports(path string) ([]string, error) {
	ua, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	a, err := parseLegacyFor(ua, nil, true)
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range a.Imports {
		if pkg, _ := a.ImportPath(i); pkg != "" {
			out = append(out, pkg)
		}
	}
	return out, nil
}

func parseLegacyFor(ua, ue []byte, readOnly bool) (*legacyAsset, error) {
	r := &rd{b: ua}
	if uint32(r.i32()) != legacyTag {
		return nil, errors.New("not an Unreal asset")
	}
	legacy := r.i32()
	if legacy != -4 {
		r.skip(4) // UE3 version
	}
	r.skip(4) // UE4 version
	if legacy <= -8 {
		r.skip(4) // UE5 version
	}
	r.skip(4) // licensee version
	if cv := int(r.i32()); cv > 0 {
		r.skip(cv * 20)
	}
	a := &legacyAsset{ua: ua, ue: ue}
	field := func(wide bool) int {
		a.offsets = append(a.offsets, offsetField{r.p, wide})
		if wide {
			return int(r.i64())
		}
		return int(r.i32())
	}
	a.total = field(false)
	a.pnPos = r.p
	a.PackageName = r.fstring()
	a.pnEnd = r.p
	flags := uint32(r.i32())
	a.nameCountAt = r.p
	nameCount := int(r.i32())
	a.nameOff = int(r.i32())
	r.skip(4)    // soft object paths count
	field(false) // soft object paths offset
	if flags&0x80000000 == 0 {
		r.fstring() // localization id (editor packages only)
	}
	r.skip(4) // gatherable text count
	field(false)
	exportCount := int(r.i32())
	a.exportOff = field(false)
	importCount := int(r.i32())
	a.importOff = field(false)
	dependsOff := field(false)
	r.skip(4) // soft package references count
	field(false)
	field(false) // searchable names
	field(false) // thumbnail table
	r.skip(16)   // guid
	if flags&0x80000000 == 0 {
		r.skip(16) // persistent guid
	}
	if g := int(r.i32()); g > 0 {
		r.skip(g * 8)
	}
	for i := 0; i < 2; i++ { // saved-by and compatible-with engine versions
		r.skip(10)
		r.fstring()
	}
	r.skip(4) // compression flags
	if r.i32() != 0 {
		return nil, errors.New("compressed asset")
	}
	r.skip(4) // package source
	if r.i32() != 0 {
		return nil, errors.New("asset lists extra packages to cook")
	}
	field(false) // asset registry data
	field(true)  // bulk data start
	field(false) // world tile info
	if c := int(r.i32()); c > 0 {
		r.skip(c * 4)
	}
	r.skip(4)    // preload dependency count
	field(false) // preload dependency offset
	a.namesRefAt = r.p
	r.skip(4)   // names referenced from export data
	field(true) // payload table of contents
	dataRes := field(false)
	if r.err != nil {
		return nil, r.err
	}
	if r.p != a.nameOff {
		return nil, fmt.Errorf("unexpected header layout (summary ends at %d, names at %d)", r.p, a.nameOff)
	}
	if dataRes > 0 && !readOnly {
		// bulk data entries: fine when the data lives in the separate .ubulk, whose
		// offsets don't move when the header grows
		t := &rd{b: ua, p: dataRes}
		t.skip(4) // version
		n := int(t.i32())
		for i := 0; i < n && t.err == nil; i++ {
			t.skip(4 + 8*4 + 4)
			if flags := uint32(t.i32()); flags&0x100 == 0 {
				return nil, errors.New("asset keeps bulk data inside itself")
			}
		}
		if t.err != nil || n < 0 {
			return nil, errors.New("unreadable bulk data table")
		}
	}
	for i := 0; i < nameCount; i++ {
		a.names = append(a.names, r.fstring())
		r.skip(4) // hashes
	}
	if r.err != nil {
		return nil, r.err
	}
	a.nameEnd = r.p
	if importCount > 0 {
		a.importSize = (a.exportOff - a.importOff) / importCount
	}
	if exportCount > 0 {
		a.exportSize = (dependsOff - a.exportOff) / exportCount
	}
	if importCount > 0 && a.importSize != 32 && a.importSize != 36 || exportCount > 0 && a.exportSize < 72 {
		return nil, errors.New("unexpected import or export table size")
	}
	le := binary.LittleEndian
	fn := func(p int) fname { return fname{int32(le.Uint32(ua[p:])), int32(le.Uint32(ua[p+4:]))} }
	for i := 0; i < importCount; i++ {
		p := a.importOff + i*a.importSize
		a.Imports = append(a.Imports, legacyImport{fn(p), fn(p + 8), int32(le.Uint32(ua[p+16:])), fn(p + 20)})
	}
	for i := 0; i < exportCount; i++ {
		p := a.exportOff + i*a.exportSize
		a.Exports = append(a.Exports, legacyExport{
			Class: int32(le.Uint32(ua[p:])), Super: int32(le.Uint32(ua[p+4:])),
			Template: int32(le.Uint32(ua[p+8:])), Outer: int32(le.Uint32(ua[p+12:])),
			Name: fn(p + 16), SerialSize: int64(le.Uint64(ua[p+28:])), SerialOffset: int64(le.Uint64(ua[p+36:])),
		})
	}
	if len(a.Exports) > 0 && a.Exports[0].SerialOffset != int64(a.total) {
		return nil, errors.New("export data does not start where the header ends")
	}
	return a, nil
}

// Str turns an FName into text, with its number suffix.
func (a *legacyAsset) Str(n fname) string {
	all := len(a.names) + len(a.newNames)
	if n.Idx < 0 || int(n.Idx) >= all {
		return "?"
	}
	s := ""
	if int(n.Idx) < len(a.names) {
		s = a.names[n.Idx]
	} else {
		s = a.newNames[int(n.Idx)-len(a.names)]
	}
	if n.Num > 0 {
		s += "_" + strconv.Itoa(int(n.Num-1))
	}
	return s
}

// Name returns (adding it if needed) the FName for a string, splitting off a number suffix
// the way the engine does.
func (a *legacyAsset) Name(s string) fname {
	base, num := s, int32(0)
	if i := strings.LastIndexByte(s, '_'); i > 0 && i < len(s)-1 {
		d := s[i+1:]
		if (d == "0" || d[0] != '0') && len(d) <= 9 {
			if v, err := strconv.Atoi(d); err == nil {
				base, num = s[:i], int32(v+1)
			}
		}
	}
	for i, n := range a.names {
		if n == base {
			return fname{int32(i), num}
		}
	}
	for i, n := range a.newNames {
		if n == base {
			return fname{int32(len(a.names) + i), num}
		}
	}
	a.newNames = append(a.newNames, base)
	return fname{int32(len(a.names) + len(a.newNames) - 1), num}
}

// ImportPath returns an import's object name and the package it lives in.
func (a *legacyAsset) ImportPath(i int) (pkg, obj string) {
	if i < 0 || i >= len(a.Imports) {
		return "", ""
	}
	im := a.Imports[i]
	obj = a.Str(im.Name)
	for o := im.Outer; o < 0 && int(-o-1) < len(a.Imports); o = a.Imports[-o-1].Outer {
		pkg = a.Str(a.Imports[-o-1].Name)
	}
	return pkg, obj
}

// Retarget points import i (an asset object directly inside its package) at another asset.
// Its package import must not be shared with other imports.
func (a *legacyAsset) Retarget(i int, pkg, obj string) error {
	im := a.Imports[i]
	if im.Outer >= 0 {
		return errors.New("import is not inside a package")
	}
	pi := int(-im.Outer - 1)
	for k, other := range a.Imports {
		if k != i && other.Outer == im.Outer {
			return errors.New("package is shared with other imports")
		}
	}
	a.Imports[i].Name = a.Name(obj)
	a.Imports[pi].Name = a.Name(pkg)
	a.dirty = true
	return nil
}

// RetargetPackage points every import of package old (and of the asset of the same name
// in it) at package new and its asset of the same name: a package the game moved. It says
// how many imports changed.
func (a *legacyAsset) RetargetPackage(old, new string) int {
	n := 0
	for k, im := range a.Imports {
		if im.Outer == 0 && strings.EqualFold(a.Str(im.Name), old) {
			a.Imports[k].Name = a.Name(new)
			n++
			for j, o := range a.Imports {
				if o.Outer == int32(-k-1) && strings.EqualFold(a.Str(o.Name), path.Base(old)) {
					a.Imports[j].Name = a.Name(path.Base(new))
					n++
				}
			}
		}
	}
	if n > 0 {
		a.dirty = true
	}
	return n
}

func encodeName(s string) []byte {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	var b []byte
	if ascii {
		b = binary.LittleEndian.AppendUint32(nil, uint32(len(s)+1))
		b = append(append(b, s...), 0)
	} else {
		u := []rune(s)
		var w []uint16
		for _, c := range u {
			if c >= 0x10000 {
				c -= 0x10000
				w = append(w, uint16(0xD800+(c>>10)), uint16(0xDC00+(c&0x3FF)))
			} else {
				w = append(w, uint16(c))
			}
		}
		w = append(w, 0)
		b = binary.LittleEndian.AppendUint32(nil, uint32(-int32(len(w))))
		for _, c := range w {
			b = binary.LittleEndian.AppendUint16(b, c)
		}
	}
	return append(b, 0, 0, 0, 0) // name hashes: tools rebuild them
}

// SetPackageName gives the package a new path, e.g. when it moves to another folder.
// The name map entry holding the old path is renamed too.
func (a *legacyAsset) SetPackageName(p string) {
	old := a.PackageName
	a.newPkgName = p
	a.PackageName = p
	a.RenameName(old, p)
	a.dirty = true
}

// RenameName changes the text of a name map entry (every FName using it follows).
func (a *legacyAsset) RenameName(old, new string) bool {
	for i, n := range a.names {
		if n == old {
			if a.renamed == nil {
				a.renamed = map[int]string{}
			}
			a.renamed[i] = new
			a.names[i] = new
			a.dirty = true
			return true
		}
	}
	return false
}

// exportData returns an export's serialized data (from the .uexp).
func (a *legacyAsset) exportBytes(i int) []byte {
	e := a.Exports[i]
	start := e.SerialOffset - int64(a.total)
	if start < 0 || start+e.SerialSize > int64(len(a.ue)) {
		return nil
	}
	return a.ue[start : start+e.SerialSize]
}

// SetExportData replaces an export's serialized data; it may change size.
func (a *legacyAsset) SetExportData(i int, data []byte) error {
	e := a.Exports[i]
	start := e.SerialOffset - int64(a.total)
	end := start + e.SerialSize
	if start < 0 || end > int64(len(a.ue)) {
		return errors.New("export data is not where expected")
	}
	ue := append(append(append([]byte{}, a.ue[:start]...), data...), a.ue[end:]...)
	d := int64(len(data)) - e.SerialSize
	at := e.SerialOffset + e.SerialSize // in the original layout
	for k := range a.Exports {
		if k != i && a.Exports[k].SerialOffset >= at {
			a.Exports[k].SerialOffset += d
		}
	}
	a.Exports[i].SerialSize = int64(len(data))
	if d != 0 {
		a.ueMoves = append(a.ueMoves, struct{ at, d int64 }{at, d})
	}
	a.ue = ue
	a.dirty = true
	return nil
}

// Bytes writes the asset back out (with its .uexp, changed only by SetExportData).
func (a *legacyAsset) Bytes() (uasset, uexp []byte) {
	if !a.dirty && len(a.newNames) == 0 {
		return a.ua, a.ue
	}
	le := binary.LittleEndian
	// package name in the summary
	pn := a.ua[a.pnPos:a.pnEnd]
	if a.newPkgName != "" {
		pn = encodeName(a.newPkgName)
		pn = pn[:len(pn)-4] // an FString, without the name hashes
	}
	dpn := len(pn) - (a.pnEnd - a.pnPos)
	// name map: the original bytes when no entry was renamed, else rebuilt
	var nm []byte
	if len(a.renamed) == 0 {
		nm = append(nm, a.ua[a.nameOff:a.nameEnd]...)
	} else {
		for _, n := range a.names {
			nm = append(nm, encodeName(n)...)
		}
	}
	for _, n := range a.newNames {
		nm = append(nm, encodeName(n)...)
	}
	dn := len(nm) - (a.nameEnd - a.nameOff)
	out := make([]byte, 0, len(a.ua)+dpn+dn)
	out = append(out, a.ua[:a.pnPos]...)
	out = append(out, pn...)
	out = append(out, a.ua[a.pnEnd:a.nameOff]...)
	out = append(out, nm...)
	out = append(out, a.ua[a.nameEnd:]...)
	shift := func(v int64) int64 {
		// past resized export data (bulk data start, payload table)
		for _, m := range a.ueMoves {
			if v >= m.at {
				v += m.d
			}
		}
		switch {
		case v > int64(a.nameOff):
			return v + int64(dpn+dn)
		case v > int64(a.pnPos):
			return v + int64(dpn)
		}
		return v
	}
	moved := func(pos int) int {
		if pos >= a.pnEnd {
			return pos + dpn
		}
		return pos
	}
	le.PutUint32(out[moved(a.nameCountAt):], uint32(len(a.names)+len(a.newNames)))
	if len(a.newNames) > 0 {
		// added names can be used by export data (a soft path in a table row): IoStore
		// packages keep only the names export data may use, so count them all
		le.PutUint32(out[moved(a.namesRefAt):], uint32(len(a.names)+len(a.newNames)))
	}
	le.PutUint32(out[moved(a.nameCountAt)+4:], uint32(a.nameOff+dpn))
	for _, f := range a.offsets {
		p := moved(f.pos)
		if f.wide {
			le.PutUint64(out[p:], uint64(shift(int64(le.Uint64(out[p:])))))
		} else {
			le.PutUint32(out[p:], uint32(int32(shift(int64(int32(le.Uint32(out[p:])))))))
		}
	}
	put := func(p int, n fname) {
		le.PutUint32(out[p:], uint32(n.Idx))
		le.PutUint32(out[p+4:], uint32(n.Num))
	}
	d := dpn + dn
	for i, im := range a.Imports {
		p := a.importOff + d + i*a.importSize
		put(p, im.ClassPackage)
		put(p+8, im.ClassName)
		le.PutUint32(out[p+16:], uint32(im.Outer))
		put(p+20, im.Name)
	}
	for i := range a.Exports {
		p := a.exportOff + d + i*a.exportSize
		put(p+16, a.Exports[i].Name)
		le.PutUint64(out[p+28:], uint64(a.Exports[i].SerialSize))
		le.PutUint64(out[p+36:], uint64(a.Exports[i].SerialOffset+int64(d)))
	}
	return out, a.ue
}
