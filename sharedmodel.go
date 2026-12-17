package main

// Shared models: many skins have no model of their own and wear another skin's, the one
// whose blueprint their own blueprint builds on (Will of Galacta builds on Default's, so
// she wears Default's model, with her materials swapped in by name). No file names the
// model, and the game doesn't look for one in the skin's own folder (a copy put there by a
// mod is not used: tested in game), so a swap onto Default shows on Will of Galacta too,
// with her materials on the swapped model. noteSharedModel says so in the swap's log, and
// sharedModelSkins tells the window (the Skins tab, the swap panel, the Mods tab).

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// skinModels answers which skin's model each of a hero's skins wears, from the game's own
// containers (not mods).
type skinModels struct {
	paks, aes, hero string
	ids             map[uint64]bool
	parents         map[string]string
}

func newSkinModels(paks, aes, hero string) (*skinModels, error) {
	ids, err := gamePackageIDs(paks)
	if err != nil {
		return nil, err
	}
	return &skinModels{paks: paks, aes: aes, hero: hero, ids: ids, parents: map[string]string{}}, nil
}

func (m *skinModels) root(skin string) string {
	return "/Game/Marvel/Characters/" + m.hero + "/" + skin + "/"
}

// model is the skin's own model's package ("" when it has none). lobby asks for the
// lobby model.
func (m *skinModels) model(skin string, lobby bool) string {
	name := "SK_" + m.hero + "_" + skin
	if lobby {
		name += "_Lobby"
	}
	for _, dir := range meshDirs {
		if p := m.root(skin) + dir + name; m.ids[packageID(p)] {
			return p
		}
	}
	return ""
}

// blueprint is the skin's in-game blueprint's package ("" when it has none).
func (m *skinModels) blueprint(skin string) string {
	for _, n := range []string{"_ChildBP", "_ChildActor_BP"} {
		if p := m.root(skin) + skin + n; m.ids[packageID(p)] {
			return p
		}
	}
	return ""
}

// skins lists the hero's skins: those with a blueprint.
func (m *skinModels) skins() []string {
	var out []string
	for i := 0; i < 1000; i++ {
		s := fmt.Sprintf("%s%03d", m.hero, i)
		if m.blueprint(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

var childBPRe = regexp.MustCompile(`^/Game/Marvel/Characters/(\d{4})/(\d{7})/(\d{7})_Child(?:BP|Actor_BP)$`)

// parent is the skin whose blueprint the skin's blueprint builds on ("" for none).
// A recolor's blueprint imports both the hero's Default blueprint and the one it builds
// on: the other skin's wins.
func (m *skinModels) parent(skin string) string {
	if p, ok := m.parents[skin]; ok {
		return p
	}
	m.parents[skin] = "" // guards against loops while it's worked out
	out := ""
	if bp := m.blueprint(skin); bp != "" {
		if d, err := gamePackage(m.paks, m.aes, bp); err == nil {
			if nb, _, ok := zenImportedNames(d); ok {
				def := m.hero + "001"
				var cands []string
				for _, n := range nb.names {
					x := childBPRe.FindStringSubmatch(n)
					if x == nil || x[1] != m.hero || x[2] != x[3] || x[2] == skin {
						continue
					}
					cands = append(cands, x[2])
				}
				sort.Strings(cands)
				for _, c := range cands {
					if c != def && (out == "" || m.depth(c) > m.depth(out)) {
						out = c
					}
				}
				if out == "" && len(cands) > 0 {
					out = def
				}
			}
		}
	}
	m.parents[skin] = out
	return out
}

func (m *skinModels) depth(skin string) int {
	n := 0
	for s := m.parent(skin); s != "" && n < 10; s = m.parent(s) {
		n++
	}
	return n
}

// owner is the skin whose model the skin wears ("" when that can't be told).
func (m *skinModels) owner(skin string, lobby bool) string {
	for s, n := skin, 0; s != "" && n < 10; s, n = m.parent(s), n+1 {
		if m.model(s, lobby) != "" {
			return s
		}
	}
	return ""
}

// borrowers lists the hero's other skins that wear dst's model.
func (m *skinModels) borrowers(dst string, lobby bool) []string {
	var out []string
	for _, s := range m.skins() {
		if s != dst && m.model(s, lobby) == "" && m.owner(s, lobby) == dst {
			out = append(out, s)
		}
	}
	return out
}

// modelRel says whether a swapped file is a skin's own model ("Meshes/SK_<hero>_<skin>"
// or its _Lobby, in whichever model folder the skin uses), the files the game finds by folder.
func modelRel(rel, hero, skin string) (lobby, ok bool) {
	dir, name := path.Split(rel)
	if !contains(meshDirs, dir) {
		return false, false
	}
	switch name {
	case "SK_" + hero + "_" + skin:
		return false, true
	case "SK_" + hero + "_" + skin + "_Lobby":
		return true, true
	}
	return false, false
}

// noteSharedModel logs the hero's other skins that wear dst's model: a model swap onto dst
// shows on them too, with their own materials on it.
func noteSharedModel(in BuildInput, hero, dst string, log Logger) {
	m, err := newSkinModels(in.Paks, in.Retoc.AES, hero)
	if err != nil {
		return
	}
	set := map[string]bool{}
	for _, lobby := range []bool{false, true} {
		for _, s := range m.borrowers(dst, lobby) {
			if s != in.Swap.Src {
				set[s] = true
			}
		}
	}
	if len(set) == 0 {
		return
	}
	var names []string
	for s := range set {
		if n, ok := nameOf(s); ok {
			names = append(names, n)
		} else {
			names = append(names, s)
		}
	}
	sort.Strings(names)
	log("  Also shows on %d other skin(s) that wear this skin's model: %s. They put their own colours on it, so they may look broken.", len(names), strings.Join(names, ", "))
}

// sharedModelSkins lists the hero's other skins that wear skin's model or lobby model, from
// the game's own files (nil when that can't be told). Kept per game version; a failure is
// tried again after a minute.
var shareCache = struct {
	sync.Mutex
	m map[string]shareEntry
}{m: map[string]shareEntry{}}

type shareEntry struct {
	skins []string
	at    time.Time
	ok    bool
}

func sharedModelSkins(paks, skin string) []string {
	if len(skin) != 7 {
		return nil
	}
	key := gameFingerprint(paks) + "|" + skin
	shareCache.Lock()
	defer shareCache.Unlock()
	if e, ok := shareCache.m[key]; ok && (e.ok || time.Since(e.at) < time.Minute) {
		return e.skins
	}
	e := shareEntry{at: time.Now()}
	if m, err := newSkinModels(paks, firstNonEmpty(retoc().AES, defaultAES), skin[:4]); err == nil {
		set := map[string]bool{}
		for _, lobby := range []bool{false, true} {
			for _, s := range m.borrowers(skin, lobby) {
				set[s] = true
			}
		}
		for s := range set {
			e.skins = append(e.skins, s)
		}
		sort.Strings(e.skins)
		e.ok = true
	}
	shareCache.m[key] = e
	return e.skins
}
