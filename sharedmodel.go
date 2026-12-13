package main

// Shared models: many skins have no model of their own and wear another skin's. The game
// picks a skin's model by its folder, Meshes/SK_<hero>_<skin> (and _Lobby in the lobby),
// and when the skin has none, it uses the model of the skin whose blueprint its own
// blueprint builds on (Will of Galacta builds on Default's, so it wears Default's model).
// No file names the model, so a swap onto Default replaces the model Will of Galacta wears
// too. keepSharedModels gives each such skin a copy of the original model in its own
// folder, so only the skin swapped onto changes.

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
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
	for _, dir := range []string{"Meshes/", "Mesh/"} {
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

// sharers lists, joined, the other skins that wear dst's model or lobby model ("none").
func (m *skinModels) sharers(dst string) string {
	set := map[string]bool{}
	for _, lobby := range []bool{false, true} {
		for _, s := range m.borrowers(dst, lobby) {
			set[s] = true
		}
	}
	if len(set) == 0 {
		return "none"
	}
	var out []string
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// sameSharers says whether the skins that wear a model swap's target model are still the
// ones its build gave a copy to (a game update can add a skin that wears it).
func sameSharers(paks string, sw Swap) bool {
	if sw.Sharers == "" || len(sw.Dst) != 7 {
		return true
	}
	m, err := newSkinModels(paks, firstNonEmpty(retoc().AES, defaultAES), sw.Dst[:4])
	return err == nil && m.sharers(sw.Dst) == sw.Sharers
}

// modelRel says whether a swapped file is a skin's own model ("Meshes/SK_<hero>_<skin>"
// or its _Lobby), the files the game finds by folder.
func modelRel(rel, hero, skin string) (lobby, ok bool) {
	dir, name := path.Split(rel)
	if dir != "Meshes/" && dir != "Mesh/" {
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

// keepSharedModels writes, into stage, a copy of the game's own dst models (the swapped
// ones, rels) for every other skin that wears them. It returns the skins that wear them
// (Swap.Sharers), "?" when they couldn't all be given one.
func keepSharedModels(in BuildInput, hero, dst string, rels []string, work, stage string, log Logger) (string, error) {
	m, err := newSkinModels(in.Paks, in.Retoc.AES, hero)
	if err != nil {
		return "?", err
	}
	sh := m.sharers(dst)
	if err := m.keep(in, dst, rels, work, stage, log); err != nil {
		return "?", err
	}
	return sh, nil
}

func (m *skinModels) keep(in BuildInput, dst string, rels []string, work, stage string, log Logger) error {
	hero := m.hero
	type copyJob struct{ rel, skin string }
	var jobs []copyJob
	kept := map[string]bool{}
	for _, rel := range rels {
		lobby, _ := modelRel(rel, hero, dst)
		for _, s := range m.borrowers(dst, lobby) {
			jobs = append(jobs, copyJob{rel, s})
			kept[s] = true
		}
	}
	if len(jobs) == 0 {
		return nil
	}
	// the game's own models, not a mod's (an installed mod on dst is not what the other
	// skins wear in the unmodded game)
	game, cleanup, err := stackDir(in.Paks, work, "keep-game", nil, log)
	if err != nil {
		return err
	}
	defer cleanup()
	out := filepath.Join(work, "keep-"+dst)
	_ = os.RemoveAll(out)
	defer os.RemoveAll(out)
	var filters []string
	for _, rel := range rels {
		filters = append(filters, "/Content/Marvel/Characters/"+hero+"/"+dst+"/"+rel)
	}
	if err := in.Retoc.ToLegacy(game, out, filters...); err != nil {
		return err
	}
	dstDir := filepath.Join(out, filepath.FromSlash(skinPrefix(dst)))
	for _, j := range jobs {
		srcBase := filepath.Join(dstDir, filepath.FromSlash(j.rel))
		ua, err := os.ReadFile(srcBase + ".uasset")
		if err != nil {
			return fmt.Errorf("the game's %s could not be read", path.Base(j.rel))
		}
		ue, _ := os.ReadFile(srcBase + ".uexp")
		rr, err := renamePackage(ua, ue, j.rel, hero, dst, j.skin)
		if err != nil {
			return fmt.Errorf("%s: %v", path.Base(j.rel), err)
		}
		newRel := strings.ReplaceAll(j.rel, dst, j.skin)
		outBase := filepath.Join(stage, filepath.FromSlash(skinPrefix(j.skin)), filepath.FromSlash(newRel))
		if err := os.MkdirAll(filepath.Dir(outBase), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(outBase+".uasset", rr.uasset, 0o644); err != nil {
			return err
		}
		if rr.uexp != nil {
			if err := os.WriteFile(outBase+".uexp", rr.uexp, 0o644); err != nil {
				return err
			}
		}
		for _, ext := range []string{".ubulk", ".uptnl", ".m.ubulk"} {
			if b, err := os.ReadFile(srcBase + ext); err == nil {
				if err := os.WriteFile(outBase+ext, b, 0o644); err != nil {
					return err
				}
			}
		}
	}
	if len(kept) == 0 {
		return errors.New("nothing was copied")
	}
	var names []string
	for s := range kept {
		if n, ok := nameOf(s); ok {
			names = append(names, n)
		} else {
			names = append(names, s)
		}
	}
	sort.Strings(names)
	log("  Kept the original model for %d other skin(s) that wear it: %s", len(kept), strings.Join(names, ", "))
	return nil
}
