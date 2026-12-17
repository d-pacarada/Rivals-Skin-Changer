package main

// Editing single chunks of IoStore containers (mods are Oodle-compressed, not
// encrypted) and reading zen packages' import maps. Used to repair mods that retoc
// can't read as they are (importfix.go).

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const (
	ioChunkExportBundleData = 1
	zenNullImport           = ^uint64(0)
)

type ioContainer struct {
	utoc, ucas string
	toc, cas   []byte
	l          tocLayout
	cbs        uint64
}

func openContainer(utoc string) (*ioContainer, error) {
	c := &ioContainer{utoc: utoc, ucas: strings.TrimSuffix(utoc, filepath.Ext(utoc)) + ".ucas"}
	var err error
	if c.toc, err = os.ReadFile(utoc); err != nil {
		return nil, err
	}
	if c.l, err = parseTocLayout(c.toc); err != nil {
		return nil, err
	}
	if c.l.flags&(tocFlagEncrypted|tocFlagSigned) != 0 {
		return nil, errors.New("encrypted or signed container")
	}
	c.cbs = uint64(binary.LittleEndian.Uint32(c.toc[44:]))
	if c.cbs == 0 {
		return nil, errors.New("container has no block size")
	}
	if c.cas, err = os.ReadFile(c.ucas); err != nil {
		return nil, err
	}
	return c, nil
}

// find returns the TOC entry of a chunk, or -1.
func (c *ioContainer) find(id uint64, typ byte) int {
	for i := 0; i < c.l.entries; i++ {
		e := c.toc[tocHeaderSize+12*i:]
		if binary.LittleEndian.Uint64(e) == id && e[11] == typ {
			return i
		}
	}
	return -1
}

func (c *ioContainer) span(i int) (off, n uint64) {
	e := c.toc[tocHeaderSize+12*c.l.entries+10*i:]
	be40 := func(b []byte) uint64 {
		return uint64(b[0])<<32 | uint64(b[1])<<24 | uint64(b[2])<<16 | uint64(b[3])<<8 | uint64(b[4])
	}
	return be40(e), be40(e[5:])
}

func (c *ioContainer) block(k uint64) (tocBlock, []byte, error) {
	if k >= uint64(c.l.blocks) {
		return tocBlock{}, nil, errors.New("chunk runs past the block table")
	}
	b := readTocBlock(c.toc[c.l.blocksAt+12*int(k):])
	if b.off+uint64(b.csize) > uint64(len(c.cas)) {
		return b, nil, errors.New("block runs past the end of the .ucas")
	}
	d := c.cas[b.off : b.off+uint64(b.csize)]
	if b.method != 0 {
		raw, err := oodleDecompress(d, int(b.usize))
		if err != nil {
			return b, nil, err
		}
		return b, raw, nil
	}
	return b, d, nil
}

// chunk returns a chunk's (uncompressed) data.
func (c *ioContainer) chunk(i int) ([]byte, error) {
	off, n := c.span(i)
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, 0, n+c.cbs)
	for k := off / c.cbs; k <= (off+n-1)/c.cbs; k++ {
		_, d, err := c.block(k)
		if err != nil {
			return nil, err
		}
		out = append(out, d...)
	}
	s := off % c.cbs
	if s+n > uint64(len(out)) {
		return nil, errors.New("chunk is cut short")
	}
	return out[s : s+n], nil
}

func (c *ioContainer) metaAt() int {
	dir := int(binary.LittleEndian.Uint32(c.toc[48:]))
	return c.l.namesEnd + dir
}

// setChunks writes new data (same lengths) for several chunks into a new .utoc/.ucas
// pair: the blocks they cover are stored uncompressed, every other block is copied as
// is, and the chunks' hashes in the .utoc are updated.
func (c *ioContainer) setChunks(chunks map[int][]byte) (toc, cas []byte, err error) {
	newBlock := map[uint64][]byte{}
	toc = append([]byte(nil), c.toc...)
	for i, data := range chunks {
		off, n := c.span(i)
		if uint64(len(data)) != n {
			return nil, nil, errors.New("chunk size changed")
		}
		old, err := c.chunk(i)
		if err != nil {
			return nil, nil, err
		}
		for k := off / c.cbs; k <= (off+n-1)/c.cbs; k++ {
			nd, ok := newBlock[k]
			if !ok {
				_, d, err := c.block(k)
				if err != nil {
					return nil, nil, err
				}
				nd = append([]byte(nil), d...)
			}
			bs := k * c.cbs
			for j := range nd {
				if p := bs + uint64(j); p >= off && p < off+n {
					nd[j] = data[p-off]
				}
			}
			newBlock[k] = nd
		}
		// FIoChunkHash: BLAKE3 of the chunk. Only rewrite it if it was that to begin with.
		if m := c.metaAt() + 33*i; m+33 <= len(toc) {
			was := blake3Sum(old)
			if string(toc[m:m+32]) == string(was[:]) {
				h := blake3Sum(data)
				copy(toc[m:m+32], h[:])
			}
		}
	}
	cas = make([]byte, 0, len(c.cas)+len(newBlock)*int(c.cbs))
	for k := 0; k < c.l.blocks; k++ {
		b := readTocBlock(c.toc[c.l.blocksAt+12*k:])
		nb := tocBlock{off: uint64(len(cas)), csize: b.csize, usize: b.usize, method: b.method}
		if d, ok := newBlock[uint64(k)]; ok {
			nb.csize, nb.usize, nb.method = uint32(len(d)), uint32(len(d)), 0
			cas = append(cas, d...)
		} else {
			cas = append(cas, c.cas[b.off:b.off+uint64(b.csize)]...)
		}
		nb.put(toc[c.l.blocksAt+12*k:])
	}
	return toc, cas, nil
}

type zenImports struct {
	at      int      // offset of the import map
	imports []uint64 // FPackageObjectIndex per import
	hashes  []uint64 // imported public export hashes
}

// parseZenImports reads a UE 5.3 zen package's import map and imported export hashes.
func parseZenImports(d []byte) (*zenImports, error) {
	if len(d) < 52 {
		return nil, errors.New("not a package")
	}
	le := binary.LittleEndian
	if _, err := zenNamesAt(d); err != nil { // with or without versioning info
		return nil, err
	}
	hashesAt, impAt, expAt := int(le.Uint32(d[24:])), int(le.Uint32(d[28:])), int(le.Uint32(d[32:]))
	namesAt := int(le.Uint32(d[48:]))
	hsize := int(le.Uint32(d[4:]))
	if !(52 <= hashesAt && hashesAt <= impAt && impAt <= expAt && expAt <= hsize && namesAt < hsize && hsize <= len(d)) ||
		(impAt-hashesAt)%8 != 0 || (expAt-impAt)%8 != 0 {
		return nil, errors.New("unexpected package layout")
	}
	z := &zenImports{at: impAt}
	for p := hashesAt; p < impAt; p += 8 {
		z.hashes = append(z.hashes, le.Uint64(d[p:]))
	}
	for p := impAt; p < expAt; p += 8 {
		z.imports = append(z.imports, le.Uint64(d[p:]))
	}
	return z, nil
}
