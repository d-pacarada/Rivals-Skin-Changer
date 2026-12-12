package main

// Sound swaps.
//
// Which sounds a skin makes is set by a few small tables in its folder:
//   <skin>_SoundTable      the sound event each ability posts (row per ability ID)
//   <skin>_GAS_SoundTable  the same for abilities run by the MarvelGAS plugin (the
//                          hero's Default one lives in the plugin's folder)
//   <skin>_AeroAudio       flight sounds, for heroes who fly
// A skin with its own sounds has copies of the Default tables with some rows pointing at
// its own events (sfx_<skin>_…). Each event asset names the sound bank it lives in, and
// the game's Wwise setup loads that bank when the event is loaded, so giving the target
// skin the source skin's tables is enough: the target then posts the source's events and
// their banks come along. Nothing goes through Galacta.
//
// When the source table has every row the target's has, it takes the target's place
// (skins often add rows). When the rows don't line up (a row the source lacks, or one
// named differently), the target's table is kept and its events are pointed at the
// source's events of the same name instead.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var soundKinds = []string{"SoundTable", "GAS_SoundTable", "AeroAudio"}

// skinFilesFilter matches a skin's own top-level files (<id>_…), in the game's content
// and in plugins, for retoc.
func skinFilesFilter(hero, id string) string {
	return "/Content/Marvel/Characters/" + hero + "/" + id + "/" + id + "_"
}

// findSkinFile finds <id>_<kind>.uasset for a skin under an export root, whether it sits
// in the game's content or in a plugin folder.
func findSkinFile(root, hero, id, kind string) string {
	want := id + "_" + kind + ".uasset"
	dir := "/Characters/" + hero + "/" + id + "/"
	found := ""
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if !info.IsDir() && info.Name() == want && strings.Contains(filepath.ToSlash(p), dir) {
			found = p
		}
		return nil
	})
	return found
}

// rowNames are a table's names that are ability IDs (its rows).
func rowNames(a *legacyAsset) []string {
	var out []string
	for _, n := range a.names {
		if n != "" && strings.Trim(n, "0123456789") == "" {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// tableStruct is the row struct a table is built on, e.g. /Script/Marvel.MarvelAbilityAudioPack
// ("" when there is none).
func tableStruct(a *legacyAsset) string {
	for i, im := range a.Imports {
		p, o := a.ImportPath(i)
		c := a.Str(im.ClassName)
		if im.Outer < 0 && strings.HasPrefix(p, "/Script/") && c != "Class" && c != "Package" &&
			!strings.HasPrefix(o, "Default__") {
			return p + "." + o
		}
	}
	return ""
}

// sameKind reports whether a source table is the same kind of asset as the target's:
// the same exports with the same classes, built on the same row struct.
func sameKind(src, dst *legacyAsset) bool {
	if len(src.Exports) != len(dst.Exports) || tableStruct(src) != tableStruct(dst) {
		return false
	}
	cls := func(a *legacyAsset, e legacyExport) string {
		if e.Class < 0 {
			_, c := a.ImportPath(int(-e.Class - 1))
			return c
		}
		return ""
	}
	for i := range src.Exports {
		if cls(src, src.Exports[i]) != cls(dst, dst.Exports[i]) {
			return false
		}
	}
	return true
}

// covers reports whether every target row is also a source row.
func covers(src, dst []string) bool {
	have := map[string]bool{}
	for _, r := range src {
		have[r] = true
	}
	for _, r := range dst {
		if !have[r] {
			return false
		}
	}
	return true
}

// retargetEvents points the target table's own sound events at the source skin's events
// of the same name (sfx_<dst>_q_release_play -> sfx_<src>_q_release_play), where the
// source table uses one. It keeps the target's rows: for tables whose rows don't line up.
func retargetEvents(t, src *legacyAsset, sid, dst string) int {
	srcEv := map[string]string{}
	for i, im := range src.Imports {
		if src.Str(im.ClassName) == "AkAudioEvent" {
			p, o := src.ImportPath(i)
			srcEv[o] = p
		}
	}
	n := 0
	for i, im := range t.Imports {
		if t.Str(im.ClassName) != "AkAudioEvent" {
			continue
		}
		p, o := t.ImportPath(i)
		if !strings.Contains(o, dst) {
			continue
		}
		want := strings.ReplaceAll(o, dst, sid)
		if sp, ok := srcEv[want]; ok && sp != p && t.Retarget(i, sp, want) == nil {
			n++
		}
	}
	return n
}

type soundSource struct{ root, id string }

// swapSounds writes the source skin's sound tables into the stage under the target's
// names. sources are tried in order (a recolor's own folder, then its base skin's).
// It returns how many tables were swapped and how many the source had.
func swapSounds(sources []soundSource, dstRoot, hero, dst, stage string, log func(string, ...any)) (swapped, tried int) {
	for _, kind := range soundKinds {
		var sf, sid string
		for _, s := range sources {
			if f := findSkinFile(s.root, hero, s.id, kind); f != "" {
				sf, sid = f, s.id
				break
			}
		}
		if sf == "" {
			continue
		}
		tried++
		tf := findSkinFile(dstRoot, hero, dst, kind)
		if tf == "" {
			log("  ! %s_%s: the target skin has no %s, skipped", sid, kind, kind)
			continue
		}
		a, err := loadLegacy(sf)
		if err != nil {
			log("  ! %s_%s: %v, skipped", sid, kind, err)
			continue
		}
		t, err := loadLegacy(tf)
		if err != nil {
			log("  ! %s_%s: %v, skipped", dst, kind, err)
			continue
		}
		if !sameKind(a, t) {
			log("  ! %s_%s is a different kind of table from %s_%s, skipped", sid, kind, dst, kind)
			continue
		}
		own := 0
		for i := range a.Imports {
			if p, _ := a.ImportPath(i); strings.Contains(p, "/"+sid+"/") {
				own++
			}
		}
		if own == 0 {
			log("  %s_%s has no sounds of its own", sid, kind)
			continue
		}
		rel, err := filepath.Rel(dstRoot, tf)
		if err != nil {
			continue
		}
		var out *legacyAsset
		if covers(rowNames(a), rowNames(t)) {
			// the source table has every row the target has: it takes the target's place
			pkg := relPackage(rel)
			if pkg == "" {
				continue
			}
			a.SetPackageName(pkg)
			a.RenameName(sid+"_"+kind, dst+"_"+kind)
			out = a
		} else {
			// rows that don't line up: keep the target's rows, use the source's events
			if own = retargetEvents(t, a, sid, dst); own == 0 {
				log("  %s_%s: none of its sounds match %s_%s's rows, skipped", sid, kind, dst, kind)
				continue
			}
			out = t
		}
		ua, ue := out.Bytes()
		dest := filepath.Join(stage, rel)
		if os.MkdirAll(filepath.Dir(dest), 0o755) != nil ||
			os.WriteFile(dest, ua, 0o644) != nil ||
			os.WriteFile(strings.TrimSuffix(dest, ".uasset")+".uexp", ue, 0o644) != nil {
			log("  ! %s_%s: could not write it, skipped", sid, kind)
			continue
		}
		log("  Sound: %s_%s now plays %s's sounds (%d of its own)", dst, kind, sid, own)
		swapped++
	}
	return swapped, tried
}
