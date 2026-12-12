package main

// Sound banks for sound swaps. The game loads the sound banks of the skin that is equipped
// (bnk_sfx_<skin>.bnk, bnk_display_<skin>.bnk, …), never the source skin's, so pointing
// the target's sound tables at the source's events (soundswap.go) alone plays nothing.
// The swap therefore brings the target's banks with the source skin's sounds added, and
// the target's events that the source skin has its own version of
// (sfx_<dst>_q_release_play / sfx_<src>_q_release_play) playing the source's sounds, so
// they win wherever the game plays them from. The banks go in a .pak of their own
// (a companion .pak with files in it stops the game loading the swap), which the game
// reads through Project Galacta's loader.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// maxSwapBank keeps a merged bank to a size the game loads without stalling.
const maxSwapBank = 96 << 20

// wwiseID is Wwise's ID for a name: 32-bit FNV-1 of the lower-case name.
func wwiseID(name string) uint32 {
	h := uint32(2166136261)
	for _, c := range []byte(strings.ToLower(name)) {
		h *= 16777619
		h ^= uint32(c)
	}
	return h
}

// eventsFilter matches a skin's sound event assets for retoc.
func eventsFilter(hero, id string) string {
	return "/WwiseEvents/Characters/" + hero + "/" + id + "/"
}

// skinEventNames lists the names of a skin's sound events among extracted assets.
func skinEventNames(root, hero, id string) []string {
	var out []string
	f := eventsFilter(hero, id)
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(p, ".uasset") &&
			strings.Contains(filepath.ToSlash(p), f) {
			out = append(out, strings.TrimSuffix(filepath.Base(p), ".uasset"))
		}
		return nil
	})
	return out
}

// dstEventName is the target skin's event for a source skin's event: the skin ID swapped,
// also where voice events write it as <hero>0_<last three digits> (vo_10500_502_…).
func dstEventName(n, src, dst string) string {
	n = strings.ReplaceAll(n, src, dst)
	return strings.ReplaceAll(n, src[:4]+"0_"+src[4:], dst[:4]+"0_"+dst[4:])
}

// gameBank is one of the game's sound banks.
type gameBank struct {
	path string // as stored in the pak, below the mount point
	data []byte
}

// readSkinBanks reads the game's sound banks of these skins (file names ending in
// _<skin>.bnk), the newest patch's copy of each. Keys are lower-case paths.
func readSkinBanks(paks, aes string, ids []string) map[string]gameBank {
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	out := map[string]gameBank{}
	seen := map[string]bool{}
	for _, p := range gamePaks(paks) {
		a, err := openPakArchive(p, aes)
		if err != nil {
			continue
		}
		for _, n := range a.Names() {
			if seen[n] || !strings.HasPrefix(n, soundPrefix) || !strings.HasSuffix(n, ".bnk") {
				continue
			}
			m := bankSkinRe.FindStringSubmatch(n)
			if m == nil || !want[m[1]] {
				continue
			}
			seen[n] = true
			if d, err := a.Read(n); err == nil {
				out[n] = gameBank{a.Path(n), d}
			}
		}
		a.Close()
	}
	return out
}

// modBanks reads the banks with these paths (lower-case keys) from the enabled mods that
// replace them, all but the pak named skip: the copy the game ends up with, the mod loaded
// last (by file name) winning. Values are {mod name, bank}.
func modBanks(paks, aes, skip string, keys []string) map[string][2]any {
	ents, _ := os.ReadDir(modsDir(paks))
	var paks2 []string
	for _, e := range ents {
		n := e.Name()
		if !e.IsDir() && strings.EqualFold(filepath.Ext(n), ".pak") && !strings.EqualFold(strings.TrimSuffix(n, filepath.Ext(n)), skip) {
			paks2 = append(paks2, filepath.Join(modsDir(paks), n))
		}
	}
	sort.Strings(paks2)
	out := map[string][2]any{}
	for _, p := range paks2 {
		a, err := openPakArchive(p, aes)
		if err != nil {
			continue
		}
		for _, k := range keys {
			if a.Has(k) {
				if d, err := a.Read(k); err == nil {
					out[k] = [2]any{prettyStem(strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))), d}
				}
			}
		}
		a.Close()
	}
	return out
}

// bankMerge says what mergeBank did.
type bankMerge struct {
	Objects int // sound objects (sounds, containers, actions, events) added
	Media   int // in-bank sounds added
	Events  int // target events that now play the source's sounds
}

// mergeBank returns the target's bank with the source bank's sounds added: every object
// and in-bank sound the target lacks. Each target event in redirect (target event ID ->
// source event ID) then plays the source event's actions.
func mergeBank(dstB, srcB []byte, redirect map[uint32]uint32) ([]byte, bankMerge, error) {
	var st bankMerge
	d, err := parseBank(dstB)
	if err != nil {
		return nil, st, err
	}
	s, err := parseBank(srcB)
	if err != nil {
		return nil, st, err
	}
	if v1, v2 := d.section("BKHD"), s.section("BKHD"); len(v1) < 4 || len(v2) < 4 || !bytes.Equal(v1[:4], v2[:4]) {
		return nil, st, fmt.Errorf("the banks are from different Wwise versions")
	}
	type key struct {
		typ byte
		id  uint32
	}
	have := map[key]bool{}
	for _, o := range d.objs {
		have[key{o.typ, o.id}] = true
	}
	srcEvents := map[uint32]wwObj{}
	var added []wwObj
	for _, o := range s.objs {
		if o.typ == wwEvent {
			srcEvents[o.id] = o
		}
		if !have[key{o.typ, o.id}] {
			have[key{o.typ, o.id}] = true
			added = append(added, o)
		}
	}
	// the target's events that play the source's sounds go last, after the actions they
	// now name
	var kept, moved []wwObj
	for _, o := range d.objs {
		if sid, ok := redirect[o.id]; ok && o.typ == wwEvent {
			if se, ok := srcEvents[sid]; ok && sid != o.id {
				data := binary.LittleEndian.AppendUint32(nil, o.id)
				moved = append(moved, wwObj{o.typ, o.id, append(data, se.data[4:]...)})
				st.Events++
				continue
			}
		}
		kept = append(kept, o)
	}
	st.Objects = len(added)
	d.objs = append(append(kept, added...), moved...)
	inBank := map[uint32]bool{}
	for _, m := range d.media {
		inBank[m.id] = true
	}
	for _, m := range s.media {
		if !inBank[m.id] {
			inBank[m.id] = true
			d.media = append(d.media, m)
			st.Media++
		}
	}
	if st.Objects == 0 && st.Media == 0 && st.Events == 0 {
		return dstB, st, nil
	}
	return d.encode(), st, nil
}

// soundSkin is a skin whose sounds a swap carries: the source, then the skin a recolor
// source takes the rest from.
type soundSkin struct {
	id     string
	events []string // its sound event names
}

// swapBanks builds the target skin's banks with the source skins' sounds (see the top of
// this file). It returns the files for the swap's sound .pak.
func swapBanks(paks, aes, dst, skip string, skins []soundSkin, log func(string, ...any)) []pakFile {
	ids := []string{dst}
	for _, s := range skins {
		ids = append(ids, s.id)
	}
	banks := readSkinBanks(paks, aes, ids)
	// a sound mod's copy of a target bank is what the game loads: build on that one, so
	// the mod keeps working (the swap's .pak loads after it)
	var dstKeys []string
	for k := range banks {
		if m := bankSkinRe.FindStringSubmatch(k); m != nil && m[1] == dst {
			dstKeys = append(dstKeys, k)
		}
	}
	for k, mb := range modBanks(paks, aes, skip, dstKeys) {
		b := banks[k]
		b.data = mb[1].([]byte)
		banks[k] = b
		log("  %s: building on %s's version of it", strings.TrimSuffix(path.Base(b.path), ".bnk"), mb[0].(string))
	}
	var files []pakFile
	done := map[string]bool{}
	keys := make([]string, 0, len(banks))
	for k := range banks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, sk := range skins {
		for _, k := range keys {
			sb := banks[k]
			m := bankSkinRe.FindStringSubmatch(k)
			if m == nil || m[1] != sk.id {
				continue
			}
			dk := path.Join(path.Dir(k), strings.Replace(path.Base(k), "_"+sk.id+".bnk", "_"+dst+".bnk", 1))
			name := strings.TrimSuffix(path.Base(sb.path), ".bnk")
			if done[dk] {
				continue
			}
			db, ok := banks[dk]
			if !ok {
				log("  %s: the target skin has no such bank, skipped", name)
				continue
			}
			redirect := map[uint32]uint32{}
			for _, e := range sk.events {
				redirect[wwiseID(dstEventName(e, sk.id, dst))] = wwiseID(e)
			}
			out, st, err := mergeBank(db.data, sb.data, redirect)
			dname := strings.TrimSuffix(path.Base(db.path), ".bnk")
			if lang := path.Base(path.Dir(db.path)); !strings.EqualFold(lang, "WwiseAudio") {
				dname = lang + "/" + dname // a language's bank
			}
			switch {
			case err != nil:
				log("  ! %s: %v, skipped", name, err)
				continue
			case st.Objects == 0 && st.Media == 0:
				continue // nothing of its own in it
			case len(out) > maxSwapBank:
				log("  ! %s would grow to %s, too big to load smoothly, skipped", dname, mb(int64(len(out))))
				continue
			}
			done[dk] = true
			files = append(files, pakFile{Path: db.path, Data: out, Encrypt: true})
			kind := "Sound bank"
			if b := strings.ToLower(path.Base(db.path)); strings.HasPrefix(b, "bnk_vo_") || strings.Contains(b, "_vo_") || strings.Contains(b, "breath") {
				kind = "Voice lines" // the skin's voice, or its breathing and effort sounds
			}
			msg := fmt.Sprintf("  %s: %s now holds %s's sounds (%s)", kind, dname, sk.id, mb(int64(len(out))))
			if st.Events > 0 {
				msg += fmt.Sprintf("; %d of its sounds play %s's version", st.Events, sk.id)
			}
			log("%s", msg)
		}
	}
	return files
}

// swapSoundsStem is the file stem of a swap's sound .pak.
func swapSoundsStem(stem string) string {
	return strings.TrimSuffix(stem, "_9999999_P") + "_Sounds_9999999_P"
}
