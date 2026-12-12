package main

// Reading files out of the game's own .pak archives (the legacy, non-IoStore
// ones). The Wwise sound banks live there, Oodle-compressed and encrypted.

import (
	"bytes"
	"compress/zlib"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type pakArchive struct {
	path    string
	f       *os.File
	c       cipher.Block
	methods []string
	enc     []byte            // encoded entries
	files   map[string]int    // lower-case path below the mount point -> encoded entry offset
	paths   map[string]string // the same key -> the path as the pak spells it
}

// pakPath is a path below the mount point, as spelled, with \ and // tidied.
func pakPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return strings.TrimPrefix(strings.TrimPrefix(p, "../../../"), "/")
}

func pakKey(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	p = strings.TrimPrefix(p, "../../../")
	return strings.ToLower(strings.TrimPrefix(p, "/"))
}

func openPakArchive(path, aesHex string) (*pakArchive, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() < pakFooterSize {
		return nil, errors.New("not a pak")
	}
	le := binary.LittleEndian
	foot := make([]byte, pakFooterSize)
	if _, err := f.ReadAt(foot, st.Size()-pakFooterSize); err != nil {
		return nil, err
	}
	if le.Uint32(foot[17:]) != pakMagic {
		return nil, errors.New("not a pak")
	}
	a := &pakArchive{path: path, f: f, files: map[string]int{}, paths: map[string]string{}}
	for i := 0; i < 5; i++ {
		m := foot[pakFooterSize-5*32+32*i : pakFooterSize-5*32+32*(i+1)]
		a.methods = append(a.methods, string(bytes.TrimRight(m, "\x00")))
	}
	if foot[16] == 1 {
		if a.c, err = ueCipher(aesHex); err != nil {
			return nil, err
		}
	}
	read := func(o, n uint64) ([]byte, error) {
		if n > 1<<28 || o+n > uint64(st.Size()) {
			return nil, errors.New("pak index out of range")
		}
		d := make([]byte, (n+15)/16*16)
		if a.c == nil {
			d = d[:n]
		}
		if _, err := f.ReadAt(d, int64(o)); err != nil && err != io.EOF {
			return nil, err
		}
		if a.c != nil {
			ueCrypt(a.c, d, false)
		}
		return d, nil
	}
	idx, err := read(le.Uint64(foot[25:]), le.Uint64(foot[33:]))
	if err != nil {
		return nil, err
	}
	p := 0
	need := func(n int) error {
		if p+n > len(idx) {
			return errors.New("pak index is damaged (wrong AES key?)")
		}
		return nil
	}
	if err := need(4); err != nil {
		return nil, err
	}
	ml := int(int32(le.Uint32(idx)))
	p = 4
	if ml < 0 || ml > 1024 {
		return nil, errors.New("pak index is damaged (wrong AES key?)")
	}
	if err := need(ml + 16); err != nil {
		return nil, err
	}
	mount := strings.TrimRight(string(idx[p:p+ml]), "\x00")
	p += ml + 12 // mount, entry count, path hash seed
	if le.Uint32(idx[p:]) != 0 {
		p += 4 + 36
	} else {
		p += 4
	}
	if err := need(4); err != nil {
		return nil, err
	}
	hasDir := le.Uint32(idx[p:]) != 0
	p += 4
	var dirOff, dirSize uint64
	if hasDir {
		if err := need(36); err != nil {
			return nil, err
		}
		dirOff, dirSize = le.Uint64(idx[p:]), le.Uint64(idx[p+8:])
		p += 36
	}
	if err := need(4); err != nil {
		return nil, err
	}
	es := int(le.Uint32(idx[p:]))
	p += 4
	if err := need(es); err != nil {
		return nil, err
	}
	a.enc = idx[p : p+es]
	if !hasDir {
		return nil, errors.New("pak has no directory index")
	}
	d, err := read(dirOff, dirSize)
	if err != nil {
		return nil, err
	}
	q := 0
	str := func() (string, bool) {
		if q+4 > len(d) {
			return "", false
		}
		n := int(int32(le.Uint32(d[q:])))
		q += 4
		if n < 0 || q+n > len(d) {
			return "", false
		}
		s := strings.TrimRight(string(d[q:q+n]), "\x00")
		q += n
		return s, true
	}
	if len(d) < 4 {
		return nil, errors.New("pak directory index is damaged")
	}
	dirs := int(le.Uint32(d))
	q = 4
	for i := 0; i < dirs; i++ {
		dir, ok := str()
		if !ok || q+4 > len(d) {
			return nil, errors.New("pak directory index is damaged")
		}
		nf := int(le.Uint32(d[q:]))
		q += 4
		for j := 0; j < nf; j++ {
			fn, ok := str()
			if !ok || q+4 > len(d) {
				return nil, errors.New("pak directory index is damaged")
			}
			k := pakKey(mount + dir + "/" + fn)
			a.files[k] = int(int32(le.Uint32(d[q:])))
			a.paths[k] = pakPath(mount + dir + "/" + fn)
			q += 4
		}
	}
	ok = true
	return a, nil
}

func (a *pakArchive) Close() { a.f.Close() }

// Size returns a file's unpacked size from the index, without reading it.
func (a *pakArchive) Size(name string) (uint64, bool) {
	loc, ok := a.files[pakKey(name)]
	if !ok || loc < 0 || loc+4 > len(a.enc) {
		return 0, false
	}
	le := binary.LittleEndian
	v := le.Uint32(a.enc[loc:])
	p := loc + 4
	need := 0
	for _, small := range []bool{v>>31&1 == 1, v>>30&1 == 1} {
		if small {
			need += 4
		} else {
			need += 8
		}
	}
	if p+need > len(a.enc) {
		return 0, false
	}
	if v>>31&1 == 1 {
		p += 4
	} else {
		p += 8
	}
	if v>>30&1 == 1 {
		return uint64(le.Uint32(a.enc[p:])), true
	}
	return le.Uint64(a.enc[p:]), true
}

// Path returns a file's path below the mount point as the pak spells it.
func (a *pakArchive) Path(name string) string {
	if p, ok := a.paths[pakKey(name)]; ok {
		return p
	}
	return name
}

func (a *pakArchive) Has(name string) bool { _, ok := a.files[pakKey(name)]; return ok }

// Names lists the archive's files (lower-case, below the mount point).
func (a *pakArchive) Names() []string {
	var out []string
	for k := range a.files {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Read returns a file's bytes, decrypted and decompressed.
func (a *pakArchive) Read(name string) ([]byte, error) {
	loc, ok := a.files[pakKey(name)]
	if !ok {
		return nil, os.ErrNotExist
	}
	if loc < 0 || loc+4 > len(a.enc) {
		return nil, errors.New("unsupported pak entry")
	}
	le := binary.LittleEndian
	v := le.Uint32(a.enc[loc:])
	p := loc + 4
	num := func(small bool) uint64 {
		if small {
			r := uint64(le.Uint32(a.enc[p:]))
			p += 4
			return r
		}
		r := le.Uint64(a.enc[p:])
		p += 8
		return r
	}
	encrypted := v>>22&1 == 1
	method := int(v >> 23 & 0x3f)
	off := num(v>>31&1 == 1)
	usize := num(v>>30&1 == 1)
	if method != 0 {
		num(v>>29&1 == 1)
	}
	// NetEase encrypts only the first part of a file: a length derived from its path.
	limit := uint64(0)
	if encrypted {
		if a.c == nil {
			return nil, errors.New("pak entry is encrypted but no key was given")
		}
		limit = netEaseEncryptedBytes(pakKey(name))
	}
	// readPart reads n bytes at o; while limit lasts, the bytes are decrypted.
	readPart := func(o, n uint64) ([]byte, error) {
		b := make([]byte, n)
		if limit > 0 {
			src := (n + 15) / 16 * 16
			enc := src
			if n >= limit {
				enc = limit
			}
			e := make([]byte, enc)
			if _, err := a.f.ReadAt(e, int64(o)); err != nil && err != io.EOF {
				return nil, err
			}
			ueCrypt(a.c, e, false)
			copy(b, e)
			if enc < n {
				if _, err := a.f.ReadAt(b[enc:], int64(o+enc)); err != nil && err != io.EOF {
					return nil, err
				}
			}
			if enc >= limit {
				limit = 0
			} else {
				limit -= enc
			}
			return b, nil
		}
		if _, err := a.f.ReadAt(b, int64(o)); err != nil && err != io.EOF {
			return nil, err
		}
		return b, nil
	}
	if method == 0 {
		return readPart(off+53, usize)
	}
	if method > len(a.methods) {
		return nil, errors.New("unknown pak compression")
	}
	mname := a.methods[method-1]
	hdr := make([]byte, 64)
	if _, err := a.f.ReadAt(hdr, int64(off)); err != nil {
		return nil, err
	}
	nb := int(le.Uint32(hdr[48:]))
	if nb <= 0 || nb > 1<<20 {
		return nil, errors.New("pak entry is damaged")
	}
	hdr = make([]byte, 52+16*nb+5)
	if _, err := a.f.ReadAt(hdr, int64(off)); err != nil {
		return nil, err
	}
	bsize := uint64(le.Uint32(hdr[52+16*nb+1:]))
	if bsize == 0 {
		bsize = usize
	}
	out := make([]byte, 0, usize)
	for k := 0; k < nb; k++ {
		s, e := le.Uint64(hdr[52+16*k:]), le.Uint64(hdr[60+16*k:])
		if e < s || e-s > 1<<26 {
			return nil, errors.New("pak entry is damaged")
		}
		blk, err := readPart(off+s, e-s)
		if err != nil {
			return nil, err
		}
		want := usize - uint64(len(out))
		if want > bsize {
			want = bsize
		}
		var raw []byte
		switch strings.ToLower(mname) {
		case "oodle":
			raw, err = oodleDecompress(blk, int(want))
		case "zlib":
			var r io.ReadCloser
			if r, err = zlib.NewReader(bytes.NewReader(blk)); err == nil {
				raw, err = io.ReadAll(r)
				r.Close()
			}
		default:
			err = fmt.Errorf("unsupported pak compression %q", mname)
		}
		if err != nil {
			return nil, fmt.Errorf("%s (block %d of %d)", err, k+1, nb)
		}
		out = append(out, raw...)
	}
	if uint64(len(out)) != usize {
		return nil, errors.New("pak entry has the wrong size after decompression")
	}
	return out, nil
}

// gamePaks lists the game's .pak archives, newest patch first, then the base chunks.
func gamePaks(paksDir string) []string { return gameArchives(paksDir, ".pak") }

// gameArchives lists the game's own archives with this extension (.pak or .utoc), newest
// patch first, then the base chunks. Mods live in a subfolder, so they aren't listed.
func gameArchives(paksDir, ext string) []string {
	ents, _ := os.ReadDir(paksDir)
	var patches, base []string
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.EqualFold(filepath.Ext(n), ext) {
			continue
		}
		if strings.HasPrefix(strings.ToLower(n), "patch_") {
			patches = append(patches, n)
		} else {
			base = append(base, n)
		}
	}
	sort.Slice(patches, func(i, j int) bool { return patchNewer(patches[i], patches[j]) })
	var out []string
	for _, n := range append(patches, base...) {
		out = append(out, filepath.Join(paksDir, n))
	}
	return out
}

// patchNewer orders Patch_-Windows_1.1.4159728_P.pak style names by version, newest first.
func patchNewer(a, b string) bool {
	va, vb := patchVersion(a), patchVersion(b)
	for i := 0; i < len(va) && i < len(vb); i++ {
		if va[i] != vb[i] {
			return va[i] > vb[i]
		}
	}
	return len(va) > len(vb)
}

func patchVersion(n string) []int {
	var v []int
	cur, in := 0, false
	for _, r := range n {
		if r >= '0' && r <= '9' {
			cur, in = cur*10+int(r-'0'), true
		} else if in {
			v = append(v, cur)
			cur, in = 0, false
		}
	}
	if in {
		v = append(v, cur)
	}
	return v
}

// readGameFile finds a file in the game's paks (the newest patch that has it wins)
// and returns its bytes and the archive it came from.
func readGameFile(paksDir, aesHex, name string) ([]byte, string, error) {
	for _, p := range gamePaks(paksDir) {
		a, err := openPakArchive(p, aesHex)
		if err != nil {
			continue
		}
		if a.Has(name) {
			b, err := a.Read(name)
			a.Close()
			return b, p, err
		}
		a.Close()
	}
	return nil, "", fmt.Errorf("%s is not in the game files", filepath.Base(name))
}

// netEaseEncryptedBytes is how many leading bytes of a file Marvel Rivals encrypts
// in its paks (NetEase's scheme; formula from CUE4Parse, Apache-2.0).
func netEaseEncryptedBytes(path string) uint64 {
	b := append([]byte{0x11, 0x22, 0x33, 0x44}, strings.ToLower(path)...)
	if len(b) > 1024 {
		b = b[:1024] // paths are far shorter; blake3Sum32 handles one chunk
	}
	h := blake3Sum32(b)
	v := binary.LittleEndian.Uint64(h[:])
	return (63*(v%0x3D) + 319) &^ 63
}
