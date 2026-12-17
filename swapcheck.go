package main

// The check a swap gets after it is packed and before it goes into ~mods: every package
// its packages load (the imports the container header lists for each) has to be somewhere:
// in the swap itself, in the game (its IoStore containers or its legacy .pak archives), or
// in an enabled mod. A swap that loads a file that exists nowhere shows broken or missing
// parts in game, or crashes it when that file is a model, skeleton or material, so it isn't
// installed and the log names what is missing. That happens when a game update moved a file
// the swap still points at, when a file the swap renamed didn't come along, or when it was
// built from a mod that is now off.

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"sync"
)

// missingImports lists the packages a container's packages load that known doesn't know
// and the container doesn't hold itself: by path where a package of the container names
// it, else by package ID.
func missingImports(utoc string, known func(uint64) bool) ([]string, error) {
	c, err := openContainer(utoc)
	if err != nil {
		return nil, err
	}
	var hdr *ioHeader
	names := map[uint64]string{}
	for i := 0; i < c.l.entries; i++ {
		typ := c.toc[tocHeaderSize+12*i+11]
		if typ != ioChunkExportBundleData && typ != ioChunkContainerHeader {
			continue
		}
		d, err := c.chunk(i)
		if err != nil {
			return nil, err
		}
		if typ == ioChunkContainerHeader {
			if hdr, err = parseIoHeader(d); err != nil {
				return nil, err
			}
			continue
		}
		if nb, nums, ok := zenImportedNames(d); ok {
			for k, s := range nb.names {
				if s != "" {
					full := fullFName(s, nums[k])
					names[packageID(full)] = full
				}
			}
		}
	}
	if hdr == nil {
		return nil, errors.New("container has no header")
	}
	own := map[uint64]bool{}
	for _, id := range hdr.ids {
		own[id] = true
	}
	seen := map[uint64]bool{}
	var out []string
	for _, imps := range hdr.imports {
		for _, id := range imps {
			if own[id] || seen[id] || known(id) {
				continue
			}
			seen[id] = true
			if n, ok := names[id]; ok {
				out = append(out, n)
			} else {
				out = append(out, fmt.Sprintf("package %016x", id))
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// checkBuiltSwap reads a freshly packed (not yet compressed) swap back and fails when it
// loads a package that exists nowhere. known nil: no check (tests, or the game's files
// couldn't be listed). A container it can't read is logged and let through: the check is
// a safety net, not a reason to refuse a swap that packed fine.
func checkBuiltSwap(utoc string, known func(uint64) bool, log Logger) error {
	if known == nil {
		return nil
	}
	missing, err := missingImports(utoc, known)
	if err != nil {
		log("  ! Couldn't read the built swap back to check it (%v). Installing it anyway.", err)
		return nil
	}
	if len(missing) == 0 {
		log("  Checked: every file the swap loads is in the game, the swap or an enabled mod")
		return nil
	}
	for i, n := range missing {
		if i == 8 {
			log("  ✗ … and %d more", len(missing)-8)
			break
		}
		log("  ✗ Loads %s, which isn't in the game, the swap or any enabled mod", n)
	}
	return fmt.Errorf("the swap loads %d file(s) that exist nowhere, so it wasn't installed (it would show broken parts or crash the game). "+
		"If it's built from a mod, check that the mod is on; after a game update, the mod may need updating", len(missing))
}

// swapKnown is what a swap may load from outside itself: the game's packages (IoStore
// containers and legacy .pak archives) and the enabled mods' packages. nil when the game's
// files can't be listed (the check is then skipped).
func swapKnown(paks, aesHex string, mods []*Mod) func(uint64) bool {
	ids, err := gamePackageIDs(paks)
	if err != nil {
		return nil
	}
	legacy := gameLegacyPackageIDs(paks, aesHex)
	inMods := map[uint64]bool{}
	for _, m := range mods {
		if m.Enabled {
			for _, p := range m.pkgs {
				inMods[packageID(p)] = true
			}
		}
	}
	return func(id uint64) bool { return ids[id] || legacy[id] || inMods[id] }
}

var legacyIDCache struct {
	sync.Mutex
	fp  string
	ids map[uint64]bool
}

// gameLegacyPackageIDs are the packages in the game's legacy .pak archives (the Wwise
// banks and events live there, and swaps load them), read from their indexes.
func gameLegacyPackageIDs(paks, aesHex string) map[uint64]bool {
	fp := gameFingerprint(paks)
	legacyIDCache.Lock()
	defer legacyIDCache.Unlock()
	if legacyIDCache.ids != nil && legacyIDCache.fp == fp {
		return legacyIDCache.ids
	}
	ids := map[uint64]bool{}
	for _, p := range gamePaks(paks) {
		a, err := openPakArchive(p, aesHex)
		if err != nil {
			continue
		}
		for _, n := range a.Names() {
			if pkg, ok := legacyPackageName(n); ok {
				ids[packageID(pkg)] = true
			}
		}
		a.Close()
	}
	legacyIDCache.fp, legacyIDCache.ids = fp, ids
	return ids
}

// legacyPackageName is the package a legacy .pak entry holds (Marvel/Content/X.uasset ->
// /Game/X), or false for other files.
func legacyPackageName(n string) (string, bool) {
	n = pakPath(n)
	ext := strings.ToLower(path.Ext(n))
	if ext != ".uasset" && ext != ".umap" {
		return "", false
	}
	const root = "marvel/content/"
	if !strings.HasPrefix(strings.ToLower(n), root) {
		return "", false
	}
	return "/Game/" + strings.TrimSuffix(n[len(root):], n[len(n)-len(ext):]), true
}
