package main

// MVP endings. Special MVPs end by switching on a post-process material of the show actor
// (a WeightedBlendables slot, one step from 0 to on shortly before the sequence's end, and
// on until it ends: e.g. slot 2 at 4.4 s of a 5.3 s sequence). Which slot depends on
// the show actor the MVP was made with (of 467 special MVPs: slot 2 in most, 3, 4, 6 …
// in the rest). With that show actor it is the skin's painting (MI_MVP_<skin>_PP); with
// another one the slot is whatever that show actor keeps there: its painting, a black and
// white pass, or another effect. When the painting seen would not be the played MVP's, the
// swap ends the sequence just before the first slot that switches on for good: it holds
// its last shot in colour.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// endingTrack matches the tracks an ending switches on: a show-actor post-process slot.
var endingTrack = regexp.MustCompile(`^Settings\.WeightedBlendables\.Array\[\d+\]\.Weight$`)

// endingWindow: endings switch on in a sequence's last seconds (in all 467 special MVPs,
// within 3 s of their end).
const endingWindow = 4 * 24000

// keepsPainting says whether the played MVP ends on its own painting where it plays: one
// of the skins the equipped MVP's hero is seen with (skin swaps) made it.
func keepsPainting(rows map[string]mvpRow, src, dstHero string, shown []string) bool {
	for _, s := range shown {
		if s[:4] == dstHero && contains(skinMVPs(rows, s, ""), src) {
			return true
		}
	}
	return false
}

// exportClass is an export's class name (MovieScene, MovieSceneFloatTrack, …), or, for
// an export whose class isn't an import, its name's stem (MovieSceneFloatTrack_12).
func exportClass(a *legacyAsset, i int) string {
	c := a.Exports[i].Class
	if c >= 0 {
		if n := int(a.Exports[i].Name.Idx); n >= 0 && n < len(a.names) {
			return a.names[n]
		}
		return ""
	}
	_, obj := a.ImportPath(int(-c - 1))
	return obj
}

// floatKeys finds a float section's keys: times (ticks), values and each key's
// interpolation to the next (FMovieSceneFloatValue, 28 bytes: value, tangents, then
// ERichCurveInterpMode at 24; 1 is constant).
func floatKeys(d []byte) ([]int32, []float32, []byte) {
	le := binary.LittleEndian
	for i := 0; i+8 <= len(d); i++ {
		n := int(int32(le.Uint32(d[i:])))
		if n < 1 || n > 64 || i+4+4*n+8 > len(d) {
			continue
		}
		t := make([]int32, n)
		ok := true
		for j := range t {
			t[j] = int32(le.Uint32(d[i+4+4*j:]))
			if t[j] < 0 || (j > 0 && t[j] <= t[j-1]) {
				ok = false
				break
			}
		}
		p := i + 4 + 4*n
		if !ok || le.Uint32(d[p:]) != 28 || int(le.Uint32(d[p+4:])) != n || p+8+28*n > len(d) {
			continue
		}
		v := make([]float32, n)
		in := make([]byte, n)
		for j := range v {
			v[j] = math.Float32frombits(le.Uint32(d[p+8+28*j:]))
			in[j] = d[p+8+28*j+24]
		}
		return t, v, in
	}
	return nil, nil, nil
}

// endingMargin: the cut ending comes this long before the switch. A finished sequence
// holds the frame at its range's end, and a key at that very time already counts
// (an MVP cut right at the switch held its black-and-white frame).
const endingMargin = 24000 / 15 // two frames at 30 fps

// endingCut finds where to end a sequence so it never shows its ending: just before its
// last post-process switches. A slot switching on (or easing in within half a second) in
// the sequence's last seconds and on until its end is a switch; the ending is the last
// one and those within half a second before it (several slots can switch together;
// earlier ones are the final shot's own effects). 0: none.
func endingCut(a *legacyAsset, end int32) int32 {
	le := binary.LittleEndian
	var pats []string
	for i, n := range a.names {
		if endingTrack.MatchString(n) {
			var pat [8]byte
			le.PutUint32(pat[:], uint32(i))
			pats = append(pats, string(pat[:]))
		}
	}
	from := max(end/2, end-endingWindow)
	var sw [][2]int32 // switch time, where to stop before it
	for k := range a.Exports {
		if exportClass(a, k) != "MovieSceneFloatTrack" {
			continue
		}
		d := a.exportBytes(k)
		slot := false
		for _, p := range pats {
			slot = slot || strings.Contains(string(d), p)
		}
		if !slot {
			continue
		}
		// its sections: an array of export references
		for i := 0; i+8 <= len(d); i++ {
			n := int(le.Uint32(d[i:]))
			if n < 1 || n > 8 || i+4+4*n > len(d) {
				continue
			}
			for s := 0; s < n; s++ {
				r := int(int32(le.Uint32(d[i+4+4*s:]))) - 1
				if r < 0 || r >= len(a.Exports) || exportClass(a, r) != "MovieSceneFloatSection" {
					break
				}
				if at, stop := switchOn(a.exportBytes(r), from, end); at > 0 {
					sw = append(sw, [2]int32{at, stop})
				}
			}
		}
	}
	last := int32(0)
	for _, x := range sw {
		last = max(last, x[0])
	}
	cut := int32(0)
	for _, x := range sw {
		if x[0] >= last-endingCluster && (cut == 0 || x[1] < cut) {
			cut = x[1]
		}
	}
	return cut
}

// endingCluster: slots switching on this close before the last one are part of the ending.
const endingCluster = 24000 / 2

// switchOn finds a slot's last switch from 0 to on within [from, end) when it stays on
// until the end: its time, and where its keys must stop to keep it off (held at 0 until the
// switch: a moment before it; eased in: the key it eases from). 0: none.
func switchOn(sec []byte, from, end int32) (int32, int32) {
	t, v, in := floatKeys(sec)
	last := len(t) - 1
	for last >= 0 && t[last] >= end {
		last--
	}
	if last < 1 || v[last] <= 0 {
		return 0, 0 // off (or never switched) by the end
	}
	j := last
	for j >= 1 && v[j-1] > 0 {
		j-- // on: back to where it came on
	}
	if j < 1 || v[j-1] != 0 || t[j] < from {
		return 0, 0
	}
	if in[j-1] == 1 {
		return t[j], max(t[j]-endingMargin, t[j-1])
	}
	if t[j]-t[j-1] > endingCluster {
		return 0, 0 // a slow fade in: the shot's own
	}
	return t[j], t[j-1]
}

// playbackRange finds a sequence's playback range in its MovieScene: [lower, upper) as
// TRange<FFrameNumber> (bound type byte and value: inclusive 0, exclusive end).
func playbackRange(a *legacyAsset) (exp, at int, end int32) {
	le := binary.LittleEndian
	for k := range a.Exports {
		if exportClass(a, k) != "MovieScene" {
			continue
		}
		d := a.exportBytes(k)
		for i := 0; i+10 <= len(d); i++ {
			if d[i] == 1 && d[i+5] == 0 && le.Uint32(d[i+1:]) == 0 {
				if hi := int32(le.Uint32(d[i+6:])); hi >= 24000 && hi <= 24000*120 {
					return k, i + 6, hi
				}
			}
		}
	}
	return -1, 0, 0
}

// cutEnding stages the played sequence ending just before its ending switches on.
// slotChannel finds a float section's channel: where its key values start, how many keys
// it has, and where its default value is (checked by the tick resolution, 24000/1, after
// it). -1: none.
func slotChannel(d []byte) (vals, n, def int) {
	le := binary.LittleEndian
	for i := 0; i+16 <= len(d); i++ {
		n := int(int32(le.Uint32(d[i:])))
		if n < 0 || n > 64 || i+4+4*n+8 > len(d) {
			continue
		}
		p := i + 4 + 4*n
		if le.Uint32(d[p:]) != 28 || int(le.Uint32(d[p+4:])) != n {
			continue
		}
		v := p + 8
		def := v + 28*n
		if def+16 > len(d) || le.Uint32(d[def+8:]) != 24000 || le.Uint32(d[def+12:]) != 1 {
			continue
		}
		return v, n, def
	}
	return -1, 0, -1
}

// quietSlots turns off a sequence's post-process slot switches: their keys and default
// values become 0, with flat tangents. A sequence made with another skin's show actor
// switches that actor's slots; where it plays, the same slots hold other materials (on
// another skin, the switches drew it in black-and-white ink).
// It says how many slots were switched on somewhere.
func quietSlots(a *legacyAsset) (int, error) {
	le := binary.LittleEndian
	var pats []string
	for i, n := range a.names {
		if endingTrack.MatchString(n) {
			var pat [8]byte
			le.PutUint32(pat[:], uint32(i))
			pats = append(pats, string(pat[:]))
		}
	}
	done := map[int]bool{}
	on := 0
	for k := range a.Exports {
		if exportClass(a, k) != "MovieSceneFloatTrack" {
			continue
		}
		d := a.exportBytes(k)
		slot := false
		for _, p := range pats {
			slot = slot || strings.Contains(string(d), p)
		}
		if !slot {
			continue
		}
		for i := 0; i+8 <= len(d); i++ {
			n := int(le.Uint32(d[i:]))
			if n < 1 || n > 8 || i+4+4*n > len(d) {
				continue
			}
			for s := 0; s < n; s++ {
				r := int(int32(le.Uint32(d[i+4+4*s:]))) - 1
				if r < 0 || r >= len(a.Exports) || exportClass(a, r) != "MovieSceneFloatSection" || done[r] {
					break
				}
				done[r] = true
				sec := append([]byte{}, a.exportBytes(r)...)
				v, nk, def := slotChannel(sec)
				if v < 0 {
					continue
				}
				was := math.Float32frombits(le.Uint32(sec[def:])) != 0 && le.Uint32(sec[def+4:]) != 0
				for j := 0; j < nk; j++ {
					kv := sec[v+28*j:]
					was = was || math.Float32frombits(le.Uint32(kv)) != 0
					for b := 0; b < 20; b++ {
						kv[b] = 0
					}
				}
				le.PutUint32(sec[def:], 0)
				if was {
					on++
				}
				if err := a.SetExportData(r, sec); err != nil {
					return on, err
				}
			}
		}
	}
	return on, nil
}

// cutEnding readies a played MVP's sequence for another skin's show actor: no post-process
// slot switches (quietSlots), and it ends just before its painted ending (endingCut).

// foreignEnding is what cutEnding did: where the sequence now ends (seconds, 0: as it was)
// and how many of its post-process slots it no longer switches.
type foreignEnding struct {
	Cut   float64
	Slots int
}

func cutEnding(in BuildInput, work, stage, seq string) (foreignEnding, error) {
	dir := filepath.Join(work, "ending")
	if err := in.Retoc.ToLegacy(in.Paks, dir, nameFilter(seq)); err != nil {
		return foreignEnding{}, err
	}
	var file string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(p, ".uasset") && isPackage(dir, p, []string{seq}) {
			file = p
		}
		return nil
	})
	var out foreignEnding
	if file == "" {
		return out, errors.New("its sequence was not found")
	}
	a, err := loadLegacy(file)
	if err != nil {
		return out, err
	}
	k, at, end := playbackRange(a)
	if k < 0 {
		return out, errors.New("its length was not found")
	}
	// the ending first (where its switches are), then no switches at all: what the
	// sequence hides behind its painting (characters hidden, effects ended) stays cut off
	cut := endingCut(a, end)
	if out.Slots, err = quietSlots(a); err != nil {
		return out, err
	}
	if cut > 0 && cut < end {
		d := append([]byte{}, a.exportBytes(k)...)
		binary.LittleEndian.PutUint32(d[at:], uint32(cut))
		if err := a.SetExportData(k, d); err != nil {
			return out, err
		}
		out.Cut = float64(cut) / 24000
	}
	if out.Cut == 0 && out.Slots == 0 {
		return out, nil
	}
	return out, stageLegacy(a, dir, file, stage)
}

// endingNote is the build log's word on how the played MVP ends.
func endingNote(e foreignEnding, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("  ! Could not change its ending (%v): it may end in black and white", err)
	case e.Cut > 0 && e.Slots > 0:
		return fmt.Sprintf("  Ending: holds its last shot in colour at %.1f s, and its %d post-process effect(s) stay off (they were made for another skin's lobby look)", e.Cut, e.Slots)
	case e.Cut > 0:
		return fmt.Sprintf("  Ending: holds its last shot in colour at %.1f s (its painting is another skin's)", e.Cut)
	case e.Slots > 0:
		return fmt.Sprintf("  Its %d post-process effect(s) stay off (they were made for another skin's lobby look)", e.Slots)
	}
	return ""
}
