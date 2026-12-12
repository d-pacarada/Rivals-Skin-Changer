package main

// Companion .pak files for IoStore mods, in the layout Marvel Rivals accepts.
//
// Every IoStore mod (.utoc/.ucas) needs a small .pak next to it. Since the
// September 2026 update the game only loads a mod whose .pak has an encrypted
// index and NetEase's extra block before the footer. retoc writes a plain
// .pak, so the game skips those mods and shows the original skin.
//
// The layout follows repak-rivals' write_companion_pak (natimerry/repak-rivals,
// MIT OR Apache-2.0): pak version 11, mount point "../../../", no files,
// path-hash and full-directory indexes, UE-style AES-256 with each 4-byte word
// byte-swapped, then a fixed 35-byte block and the footer.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	pakMagic      = 0x5A6F12E1
	pakVersion    = 11
	pakFooterSize = 16 + 1 + 4 + 4 + 8 + 8 + 20 + 5*32 // guid, encrypted, magic, version, offset, size, hash, compression names
	pakMountPoint = "../../../"
	utocFlagCrypt = 0x02
	utocFlagsAt   = 80
)

// neteaseBlock sits between the indexes and the footer in every pak the game writes.
var neteaseBlock = []byte{
	0x06, 0x12, 0x24, 0x20, 0x06, 0x00, 0x00, 0x00, 0x01, 0x02, 0x00, 0x10, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x10, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
}

func swapWords(b []byte) {
	for i := 0; i+4 <= len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
}

// ueCipher turns the hex AES key into the block cipher Unreal uses for pak indexes.
func ueCipher(aesHex string) (cipher.Block, error) {
	h := strings.TrimSpace(aesHex)
	h = strings.TrimPrefix(strings.TrimPrefix(h, "0x"), "0X")
	k, err := hex.DecodeString(h)
	if err != nil || len(k) != 32 {
		return nil, errors.New("the AES key in Settings is not a 64-character hex key")
	}
	swapWords(k)
	return aes.NewCipher(k)
}

func ueCrypt(c cipher.Block, b []byte, enc bool) {
	for i := 0; i+16 <= len(b); i += 16 {
		blk := b[i : i+16]
		swapWords(blk)
		if enc {
			c.Encrypt(blk, blk)
		} else {
			c.Decrypt(blk, blk)
		}
		swapWords(blk)
	}
}

func pad16(b []byte) []byte {
	if r := len(b) % 16; r != 0 {
		b = append(b, make([]byte, 16-r)...)
	}
	return b
}

func putString(w *bytes.Buffer, s string) {
	_ = binary.Write(w, binary.LittleEndian, int32(len(s)+1))
	w.WriteString(s)
	w.WriteByte(0)
}

// companionPak returns the bytes of an empty companion .pak.
func companionPak(aesHex string) ([]byte, error) { return buildPak(aesHex, nil) }

// pakFile is a file stored in a .pak: Path is below the mount point, e.g.
// "Marvel/Content/WwiseAudio/bnk_sfx_1025001.bnk".
type pakFile struct {
	Path    string
	Data    []byte
	Encrypt bool // NetEase-style: only the first part, a length set by the path, is encrypted
}

// pakPathHash is Unreal's FNV-64 path hash for the path-hash index.
func pakPathHash(path string, seed uint64) uint64 {
	h := uint64(0xcbf29ce484222325) + seed
	for _, r := range strings.ToLower(path) {
		// UTF-16LE, as Unreal hashes TCHARs; paths here are ASCII
		for _, c := range []byte{byte(r), byte(r >> 8)} {
			h ^= uint64(c)
			h *= 0x100000001b3
		}
	}
	return h
}

// buildPak returns a pak in the layout the game accepts. Files are stored uncompressed, and
// encrypted the way the game's own are when Encrypt is set; the index is encrypted. With no
// files it is an empty companion .pak.
func buildPak(aesHex string, files []pakFile) ([]byte, error) {
	c, err := ueCipher(aesHex)
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })

	// file data, each behind its in-file entry header
	var data, encoded bytes.Buffer
	locs := make([]int32, len(files))
	for i, f := range files {
		if uint64(data.Len())+uint64(len(f.Data)) >= 1<<32-64 {
			return nil, errors.New("files too large for one pak")
		}
		locs[i] = int32(encoded.Len())
		off := uint32(data.Len())
		flags := uint32(0xE0000000) // offset/sizes fit in 32 bits, stored
		body := f.Data
		if f.Encrypt && len(f.Data) > 0 {
			flags |= 1 << 22
			// the game decrypts the first netEaseEncryptedBytes of the file, or all of it,
			// padded to the AES block, when the file is shorter
			body = append([]byte{}, f.Data...)
			for len(body)%16 != 0 {
				body = append(body, 0)
			}
			n := netEaseEncryptedBytes(pakKey(f.Path))
			if uint64(len(f.Data)) < n {
				n = uint64(len(body))
			}
			ueCrypt(c, body[:n], true)
		}
		_ = binary.Write(&encoded, le, flags)
		_ = binary.Write(&encoded, le, off)
		_ = binary.Write(&encoded, le, uint32(len(f.Data)))
		sum := sha1.Sum(f.Data)
		_ = binary.Write(&data, le, uint64(0))
		_ = binary.Write(&data, le, uint64(len(f.Data)))
		_ = binary.Write(&data, le, uint64(len(f.Data)))
		_ = binary.Write(&data, le, uint32(0))
		data.Write(sum[:])
		if f.Encrypt && len(f.Data) > 0 {
			data.WriteByte(1)
		} else {
			data.WriteByte(0)
		}
		_ = binary.Write(&data, le, uint32(0))
		data.Write(body)
	}

	// path hash index: entries, then an empty pruned directory index
	var phiB bytes.Buffer
	_ = binary.Write(&phiB, le, uint32(len(files)))
	for i, f := range files {
		_ = binary.Write(&phiB, le, pakPathHash(f.Path, 0))
		_ = binary.Write(&phiB, le, locs[i])
	}
	_ = binary.Write(&phiB, le, uint32(0))
	// full directory index: every folder (with its parents) and the files in it
	type dirEnt struct {
		name string
		loc  int32
	}
	dirs := map[string][]dirEnt{}
	for i, f := range files {
		d, n := "/", f.Path
		if k := strings.LastIndex(f.Path, "/"); k >= 0 {
			d, n = f.Path[:k+1], f.Path[k+1:]
		}
		dirs[d] = append(dirs[d], dirEnt{n, locs[i]})
		for p := strings.TrimSuffix(d, "/"); ; {
			k := strings.LastIndex(p, "/")
			if k < 0 {
				if _, ok := dirs["/"]; !ok {
					dirs["/"] = nil
				}
				break
			}
			p = p[:k]
			if _, ok := dirs[p+"/"]; !ok {
				dirs[p+"/"] = nil
			}
		}
	}
	var names []string
	for d := range dirs {
		names = append(names, d)
	}
	sort.Strings(names)
	var fdiB bytes.Buffer
	_ = binary.Write(&fdiB, le, uint32(len(names)))
	for _, d := range names {
		putString(&fdiB, d)
		_ = binary.Write(&fdiB, le, uint32(len(dirs[d])))
		for _, e := range dirs[d] {
			putString(&fdiB, e.name)
			_ = binary.Write(&fdiB, le, e.loc)
		}
	}
	phi := pad16(phiB.Bytes())
	fdi := pad16(fdiB.Bytes())
	if len(files) == 0 {
		// the exact layout of an empty companion: no directories at all
		phi = pad16(make([]byte, 8))
		fdi = pad16(make([]byte, 4))
	}
	phiHash, fdiHash := sha1.Sum(phi), sha1.Sum(fdi)
	ueCrypt(c, phi, true)
	ueCrypt(c, fdi, true)

	headerSize := 4 + len(pakMountPoint) + 1 + 4 + 8 + 4 + 36 + 4 + 36 + 4 + encoded.Len() + 4
	base := uint64(data.Len())
	phiOff := base + uint64(len(pad16(make([]byte, headerSize))))
	fdiOff := phiOff + uint64(len(phi))

	var idx bytes.Buffer
	putString(&idx, pakMountPoint)
	_ = binary.Write(&idx, le, uint32(len(files)))
	_ = binary.Write(&idx, le, uint64(0)) // path hash seed
	_ = binary.Write(&idx, le, uint32(1))
	_ = binary.Write(&idx, le, phiOff)
	_ = binary.Write(&idx, le, uint64(len(phi)))
	idx.Write(phiHash[:])
	_ = binary.Write(&idx, le, uint32(1))
	_ = binary.Write(&idx, le, fdiOff)
	_ = binary.Write(&idx, le, uint64(len(fdi)))
	idx.Write(fdiHash[:])
	_ = binary.Write(&idx, le, uint32(encoded.Len()))
	idx.Write(encoded.Bytes())
	_ = binary.Write(&idx, le, uint32(0)) // files not in the encoded list
	index := pad16(idx.Bytes())
	indexHash := sha1.Sum(index)
	ueCrypt(c, index, true)

	var out bytes.Buffer
	out.Write(data.Bytes())
	out.Write(index)
	out.Write(phi)
	out.Write(fdi)
	out.Write(neteaseBlock)
	out.Write(make([]byte, 16)) // encryption key guid: the game's main key
	out.WriteByte(1)            // index is encrypted
	_ = binary.Write(&out, le, uint32(pakMagic))
	_ = binary.Write(&out, le, uint32(pakVersion))
	_ = binary.Write(&out, le, base) // index offset
	_ = binary.Write(&out, le, uint64(len(index)))
	out.Write(indexHash[:])
	out.Write(make([]byte, 5*32)) // no compression methods
	return out.Bytes(), nil
}

// WriteCompanionPak writes (or replaces) the companion .pak of an IoStore mod.
func WriteCompanionPak(path, aesHex string) error {
	b, err := companionPak(aesHex)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PakCheck describes a mod's companion .pak.
type PakCheck struct {
	State string   // "ok", "old" (plain index or missing NetEase block), "missing", "unreadable"
	Files []string // files inside the pak, when the index could be read
}

// CheckCompanionPak reads a .pak's footer and index.
func CheckCompanionPak(path, aesHex string) PakCheck {
	b, err := os.ReadFile(path)
	if err != nil {
		return PakCheck{State: "missing"}
	}
	if len(b) < pakFooterSize {
		return PakCheck{State: "unreadable"}
	}
	le := binary.LittleEndian
	f := len(b) - pakFooterSize
	if le.Uint32(b[f+17:]) != pakMagic {
		return PakCheck{State: "unreadable"}
	}
	encrypted := b[f+16] == 1
	off, size := le.Uint64(b[f+25:]), le.Uint64(b[f+33:])
	hasBlock := f >= len(neteaseBlock) && bytes.Equal(b[f-len(neteaseBlock):f], neteaseBlock)
	res := PakCheck{State: "ok"}
	if !encrypted || !hasBlock {
		res.State = "old"
	}
	if off+size > uint64(len(b)) || size > 1<<24 {
		return PakCheck{State: "unreadable"}
	}
	var c cipher.Block
	if encrypted {
		if c, err = ueCipher(aesHex); err != nil {
			return res
		}
	}
	read := func(o, n uint64) []byte {
		if o+n > uint64(len(b)) {
			return nil
		}
		d := append([]byte(nil), b[o:o+n]...)
		if c != nil {
			ueCrypt(c, d, false)
		}
		return d
	}
	res.Files = pakFileNames(read(off, size), read)
	return res
}

// pakFileNames lists the files of a v10+ pak index using its full directory index.
func pakFileNames(idx []byte, read func(o, n uint64) []byte) []string {
	le := binary.LittleEndian
	p := 0
	need := func(n int) bool { return p+n <= len(idx) }
	if !need(4) {
		return nil
	}
	ml := int(int32(le.Uint32(idx[p:])))
	p += 4
	if ml < 0 || !need(ml) {
		return nil
	}
	p += ml
	if !need(4 + 8 + 4) {
		return nil
	}
	p += 12 // entries, seed
	if le.Uint32(idx[p:]) != 0 {
		p += 4 + 36
	} else {
		p += 4
	}
	if !need(4) || le.Uint32(idx[p:]) == 0 {
		return nil
	}
	p += 4
	if !need(16) {
		return nil
	}
	d := read(le.Uint64(idx[p:]), le.Uint64(idx[p+8:]))
	var names []string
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
		return nil
	}
	dirs := int(le.Uint32(d))
	q = 4
	for i := 0; i < dirs && i < 100000; i++ {
		dir, ok := str()
		if !ok || q+4 > len(d) {
			break
		}
		nf := int(le.Uint32(d[q:]))
		q += 4
		for j := 0; j < nf && j < 100000; j++ {
			fn, ok := str()
			if !ok || q+4 > len(d) {
				return names
			}
			q += 4
			names = append(names, strings.TrimPrefix(dir+fn, "/"))
		}
	}
	return names
}

// pakRepairable reports whether rewriting the pak as an empty companion loses nothing:
// true when it holds no files, or only the leftovers older tools wrote.
func pakRepairable(files []string) bool {
	for _, f := range files {
		switch strings.ToLower(filepath.Base(f)) {
		case "chunknames", "patched_files", "desktop.ini":
		default:
			return false
		}
	}
	return true
}

// UtocEncrypted reports whether a .utoc container is encrypted (obfuscated).
func UtocEncrypted(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, utocFlagsAt+1)
	if _, err := f.ReadAt(b, 0); err != nil {
		return false
	}
	return string(b[:16]) == "-==--==--==--==-" && b[utocFlagsAt]&utocFlagCrypt != 0
}
