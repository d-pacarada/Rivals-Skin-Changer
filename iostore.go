package main

// Compressing IoStore containers. retoc's to-zen writes every block uncompressed, so a
// model swap comes out at 70+ MB. This rewrites the .ucas with each 64 KB block Oodle
// (Kraken) compressed, as the game's own containers and most mods are, and updates the
// .utoc's block table. Chunk offsets, hashes and the directory index don't change: they
// all refer to the uncompressed data.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
)

const (
	ioChunkContainerHeader = 6 // EIoChunkType::ContainerHeader (UE5)
	tocMagic               = "-==--==--==--==-"
	tocHeaderSize          = 0x90
	tocFlagCompressed      = 0x01
	tocFlagEncrypted       = 0x02
	tocFlagSigned          = 0x04
)

type tocLayout struct {
	entries, blocks, methods, methodLen int
	blocksAt, namesEnd                  int
	flags                               byte
}

func parseTocLayout(toc []byte) (tocLayout, error) {
	var l tocLayout
	le := binary.LittleEndian
	if len(toc) < tocHeaderSize || string(toc[:16]) != tocMagic {
		return l, errors.New("not a .utoc file")
	}
	if le.Uint32(toc[20:]) != tocHeaderSize || le.Uint32(toc[32:]) != 12 {
		return l, errors.New("unsupported .utoc layout")
	}
	version := toc[16]
	l.entries = int(le.Uint32(toc[24:]))
	l.blocks = int(le.Uint32(toc[28:]))
	l.methods = int(le.Uint32(toc[36:]))
	l.methodLen = int(le.Uint32(toc[40:]))
	parts := le.Uint32(toc[52:])
	l.flags = toc[80]
	seeds, noHash := 0, 0
	if version >= 4 {
		seeds = int(le.Uint32(toc[84:]))
	}
	if version >= 5 {
		noHash = int(le.Uint32(toc[96:]))
	}
	if parts > 1 {
		return l, errors.New("split containers are not supported")
	}
	l.blocksAt = tocHeaderSize + 12*l.entries + 10*l.entries + 4*seeds + 4*noHash
	l.namesEnd = l.blocksAt + 12*l.blocks + l.methodLen*l.methods
	if l.namesEnd > len(toc) {
		return l, errors.New(".utoc is cut short")
	}
	return l, nil
}

type tocBlock struct {
	off          uint64
	csize, usize uint32
	method       byte
}

func readTocBlock(b []byte) tocBlock {
	v := make([]byte, 8)
	copy(v, b[:5])
	return tocBlock{
		off:    binary.LittleEndian.Uint64(v),
		csize:  uint32(b[5]) | uint32(b[6])<<8 | uint32(b[7])<<16,
		usize:  uint32(b[8]) | uint32(b[9])<<8 | uint32(b[10])<<16,
		method: b[11],
	}
}

func (t tocBlock) put(b []byte) {
	var v [8]byte
	binary.LittleEndian.PutUint64(v[:], t.off)
	copy(b[:5], v[:5])
	b[5], b[6], b[7] = byte(t.csize), byte(t.csize>>8), byte(t.csize>>16)
	b[8], b[9], b[10] = byte(t.usize), byte(t.usize>>8), byte(t.usize>>16)
	b[11] = t.method
}

// containerCompressed reports whether a .utoc already uses compression (or can't be
// recompressed here), so it should be left alone.
func containerCompressed(utoc string) bool {
	toc, err := os.ReadFile(utoc)
	if err != nil {
		return true
	}
	l, err := parseTocLayout(toc)
	if err != nil {
		return true
	}
	return l.flags&(tocFlagCompressed|tocFlagEncrypted|tocFlagSigned) != 0 || l.methods > 0
}

// compressContainer Oodle-compresses an uncompressed .utoc/.ucas pair in place and returns
// the .ucas size before and after. Blocks that don't shrink stay stored.
func compressContainer(utoc string) (int64, int64, error) {
	ucas := utoc[:len(utoc)-len(".utoc")] + ".ucas"
	toc, err := os.ReadFile(utoc)
	if err != nil {
		return 0, 0, err
	}
	l, err := parseTocLayout(toc)
	if err != nil {
		return 0, 0, err
	}
	if l.flags&(tocFlagEncrypted|tocFlagSigned) != 0 {
		return 0, 0, errors.New("encrypted or signed containers are left as they are")
	}
	if l.flags&tocFlagCompressed != 0 || l.methods > 0 {
		return 0, 0, errors.New("already compressed")
	}
	cas, err := os.ReadFile(ucas)
	if err != nil {
		return 0, 0, err
	}
	blocks := make([]tocBlock, l.blocks)
	for i := range blocks {
		blocks[i] = readTocBlock(toc[l.blocksAt+12*i:])
		b := blocks[i]
		if b.method != 0 || b.csize != b.usize || b.off+uint64(b.csize) > uint64(len(cas)) {
			return 0, 0, errors.New("unexpected block layout")
		}
	}

	// The container header must stay stored: the game reads it straight from the .ucas
	// at mount time without decompressing (compressing it crashes the game on start).
	keep := headerBlocks(toc, l)

	// compress blocks in parallel
	out := make([][]byte, len(blocks))
	errs := make([]error, len(blocks))
	var wg sync.WaitGroup
	next := make(chan int)
	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				raw := cas[blocks[i].off : blocks[i].off+uint64(blocks[i].csize)]
				c, err := oodleCompress(raw)
				if err != nil {
					errs[i] = err
					continue
				}
				if len(c) < len(raw) {
					// check the block round-trips before trusting it
					d, err := oodleDecompress(c, len(raw))
					if err != nil || !bytesEqual(d, raw) {
						errs[i] = fmt.Errorf("block %d did not decompress to the original", i)
						continue
					}
					out[i] = c
				}
			}
		}()
	}
	for i := range blocks {
		if !keep[i] {
			next <- i
		}
	}
	close(next)
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return 0, 0, e
		}
	}

	// write the new .ucas and block table
	nb := make([]byte, 0, len(cas)/2)
	newToc := make([]byte, 0, len(toc)+32)
	newToc = append(newToc, toc[:l.blocksAt]...)
	table := make([]byte, 12*len(blocks))
	for i, b := range blocks {
		nbk := tocBlock{off: uint64(len(nb)), usize: b.usize}
		if out[i] != nil {
			nbk.csize, nbk.method = uint32(len(out[i])), 1
			nb = append(nb, out[i]...)
		} else {
			nbk.csize = b.csize
			nb = append(nb, cas[b.off:b.off+uint64(b.csize)]...)
		}
		if nbk.csize >= 1<<24 || nbk.off >= 1<<40 {
			return 0, 0, errors.New("container too large")
		}
		nbk.put(table[12*i:])
	}
	newToc = append(newToc, table...)
	name := make([]byte, 32)
	copy(name, "Oodle")
	newToc = append(newToc, name...)
	newToc = append(newToc, toc[l.namesEnd:]...)
	binary.LittleEndian.PutUint32(newToc[36:], 1)  // compression method count
	binary.LittleEndian.PutUint32(newToc[40:], 32) // method name length
	newToc[80] |= tocFlagCompressed

	if err := replaceFiles(map[string][]byte{ucas: nb, utoc: newToc}); err != nil {
		return 0, 0, err
	}
	return int64(len(cas)), int64(len(nb)), nil
}

// headerBlocks marks the compression blocks that hold the container header chunk.
func headerBlocks(toc []byte, l tocLayout) []bool {
	keep := make([]bool, l.blocks)
	cbs := uint64(binary.LittleEndian.Uint32(toc[44:]))
	if cbs == 0 {
		return keep
	}
	ids := tocHeaderSize
	offs := ids + 12*l.entries
	be40 := func(e []byte) uint64 {
		return uint64(e[0])<<32 | uint64(e[1])<<24 | uint64(e[2])<<16 | uint64(e[3])<<8 | uint64(e[4])
	}
	for i := 0; i < l.entries; i++ {
		if toc[ids+12*i+11] != ioChunkContainerHeader {
			continue
		}
		off, n := be40(toc[offs+10*i:]), be40(toc[offs+10*i+5:])
		if n == 0 {
			continue
		}
		for b := off / cbs; b <= (off+n-1)/cbs && b < uint64(len(keep)); b++ {
			keep[b] = true
		}
	}
	return keep
}

// repairContainerHeader stores the container header uncompressed again in containers an
// earlier version of the app compressed whole (the game crashes on start with those).
// It reports whether anything changed.
func repairContainerHeader(utoc string) (bool, error) {
	ucas := utoc[:len(utoc)-len(".utoc")] + ".ucas"
	toc, err := os.ReadFile(utoc)
	if err != nil {
		return false, err
	}
	l, err := parseTocLayout(toc)
	if err != nil || l.flags&(tocFlagEncrypted|tocFlagSigned) != 0 || l.methods == 0 {
		return false, err
	}
	keep := headerBlocks(toc, l)
	broken := false
	for i := range keep {
		if keep[i] && readTocBlock(toc[l.blocksAt+12*i:]).method != 0 {
			broken = true
		}
	}
	if !broken {
		return false, nil
	}
	cas, err := os.ReadFile(ucas)
	if err != nil {
		return false, err
	}
	newToc := append([]byte(nil), toc...)
	nb := make([]byte, 0, len(cas)+4096)
	for i := 0; i < l.blocks; i++ {
		b := readTocBlock(toc[l.blocksAt+12*i:])
		if b.off+uint64(b.csize) > uint64(len(cas)) {
			return false, errors.New("unexpected block layout")
		}
		d := cas[b.off : b.off+uint64(b.csize)]
		nbk := tocBlock{off: uint64(len(nb)), csize: b.csize, usize: b.usize, method: b.method}
		if keep[i] && b.method != 0 {
			raw, err := oodleDecompress(d, int(b.usize))
			if err != nil {
				return false, err
			}
			d = raw
			nbk.csize, nbk.method = uint32(len(raw)), 0
		}
		nb = append(nb, d...)
		nbk.put(newToc[l.blocksAt+12*i:])
	}
	if err := replaceFiles(map[string][]byte{ucas: nb, utoc: newToc}); err != nil {
		return false, err
	}
	return true, nil
}

// replaceFiles swaps in new contents for several files together: if any step fails,
// the originals are put back.
func replaceFiles(files map[string][]byte) error {
	var done []string
	cleanup := func() {
		for p := range files {
			os.Remove(p + ".tmp")
		}
	}
	for p, b := range files {
		if err := os.WriteFile(p+".tmp", b, 0o644); err != nil {
			cleanup()
			return err
		}
	}
	for p := range files {
		if err := os.Rename(p, p+".bak"); err != nil {
			for _, q := range done {
				os.Rename(q+".bak", q)
			}
			cleanup()
			return err
		}
		done = append(done, p)
	}
	for p := range files {
		if err := os.Rename(p+".tmp", p); err != nil {
			for _, q := range done {
				os.Remove(q)
				os.Rename(q+".bak", q)
			}
			cleanup()
			return err
		}
	}
	for p := range files {
		os.Remove(p + ".bak")
	}
	return nil
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

func mb(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/1048576) }
