package main

// Some mods have packages whose import map lists the same object twice (seen: two
// entries for /Script/Engine in a reworked skeletal mesh). The game doesn't mind, but
// retoc's legacy conversion panics on it ("asset_conversion.rs: called Option::unwrap()
// on a None value"). Before such a mod is read for a swap, the app makes a copy of its
// container with the repeated entries turned into empty ones, which retoc treats as gaps.
// The installed mod is never changed.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
)

// duplicateImports returns the import map slots that repeat an earlier entry, with the
// slot each one repeats.
func duplicateImports(pkg []byte) (map[int]int, *zenImports, error) {
	z, err := parseZenImports(pkg)
	if err != nil {
		return nil, nil, err
	}
	first := map[uint64]int{}
	dup := map[int]int{}
	for i, v := range z.imports {
		if v == zenNullImport {
			continue
		}
		if f, ok := first[v]; ok {
			dup[i] = f
			continue
		}
		first[v] = i
	}
	return dup, z, nil
}

// zenDependencyEntries returns where a UE 5.3 zen package's dependency bundle entries
// (one FPackageIndex each) start and end.
func zenDependencyEntries(pkg []byte) (int, int, bool) {
	if len(pkg) < 52 {
		return 0, 0, false
	}
	from, to := int(binary.LittleEndian.Uint32(pkg[44:])), int(binary.LittleEndian.Uint32(pkg[48:]))
	if from < 52 || to < from || to > len(pkg) || (to-from)%4 != 0 {
		return 0, 0, false
	}
	return from, to, true
}

// repairedCopy writes a copy of the mod container (utoc) into dir with repeated import
// entries removed. It returns the packages it changed (as chunk indices) or none, in
// which case nothing is written.
func repairedCopy(utoc, dir string) (int, error) {
	c, err := openContainer(utoc)
	if err != nil {
		return 0, err
	}
	fixed := map[int][]byte{}
	for i := 0; i < c.l.entries; i++ {
		if c.toc[tocHeaderSize+12*i+11] != ioChunkExportBundleData {
			continue
		}
		d, err := c.chunk(i)
		if err != nil {
			return 0, err
		}
		dup, z, err := duplicateImports(d)
		if err != nil || len(dup) == 0 {
			continue
		}
		nd := append([]byte(nil), d...)
		for s := range dup {
			binary.LittleEndian.PutUint64(nd[z.at+8*s:], zenNullImport)
		}
		// load dependencies on a removed entry point at the one it repeated
		if from, to, ok := zenDependencyEntries(nd); ok {
			for p := from; p < to; p += 4 {
				idx := int32(binary.LittleEndian.Uint32(nd[p:]))
				if idx < 0 {
					if f, ok := dup[int(-idx-1)]; ok {
						binary.LittleEndian.PutUint32(nd[p:], uint32(int32(-(f + 1))))
					}
				}
			}
		}
		fixed[i] = nd
	}
	if len(fixed) == 0 {
		return 0, nil
	}
	toc, cas, err := c.setChunks(fixed)
	if err != nil {
		return 0, err
	}
	base := filepath.Join(dir, filepath.Base(strings.TrimSuffix(utoc, filepath.Ext(utoc))))
	if err := os.WriteFile(base+".ucas", cas, 0o644); err != nil {
		return 0, err
	}
	if err := os.WriteFile(base+".utoc", toc, 0o644); err != nil {
		return 0, err
	}
	return len(fixed), nil
}
