package main

// Carrying a skin's ability effects over.
//
// A skin's effect files ("cues") are blueprints built on top of the hero's Default cues:
// they only store what differs, such as other particle systems. Copying them over the
// Default ones would make them their own parent, so instead the Default cue is edited:
// each effect asset it points at is pointed at the one the skin's cue uses instead.
// Matching happens per export (the class defaults, or a component of the same name) and
// per asset class, by the words in the asset names (Hit with Hit, Trajectory with
// Trajectory). Upgraded-effect cues (Slots/UpgradedSkinFX) are applied last, so they win.
//
// Many skins (and most "Ability VFX" sets, Slots/UpgradedSkinFX/<item>) ship complete
// copies of a Default cue, or cues of their own built on one. Only their effect assets are
// carried over, into the Default cue, the way child cues are: the Default cue itself is
// never swapped for another class. Other skins' cues are built on it and were saved for its
// exact layout, so a Default cue swapped for a different class crashes the game ("Serial
// size mismatch") whenever one of those loads, such as another player's skin.

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

var effectClasses = map[string]bool{
	"NiagaraSystem": true, "ParticleSystem": true, "StaticMesh": true,
	"SkeletalMesh": true, "MaterialInstanceConstant": true,
}

type effectRef struct {
	imp             int
	class, pkg, obj string
	order           int // position among refs of the same class in the export
}

func (a *legacyAsset) exportData(e legacyExport) []byte {
	s := e.SerialOffset - int64(a.total)
	if s < 0 || e.SerialSize < 0 || s+e.SerialSize > int64(len(a.ue)) {
		return nil
	}
	return a.ue[s : s+e.SerialSize]
}

// effectRefs lists the effect assets each export's data points at, keyed by export name
// ("CDO" for the class defaults).
func effectRefs(a *legacyAsset) map[string][]effectRef {
	out := map[string][]effectRef{}
	for _, e := range a.Exports {
		data := a.exportData(e)
		if len(data) < 4 {
			continue
		}
		key := a.Str(e.Name)
		if strings.HasPrefix(key, "Default__") {
			key = "CDO"
		}
		type hit struct{ pos, imp int }
		var hits []hit
		for i, im := range a.Imports {
			cls := a.Str(im.ClassName)
			if !effectClasses[cls] {
				continue
			}
			v := uint32(int32(-(i + 1)))
			for p := 0; p+4 <= len(data); p++ {
				if binary.LittleEndian.Uint32(data[p:]) == v {
					hits = append(hits, hit{p, i})
					break
				}
			}
		}
		sort.Slice(hits, func(x, y int) bool { return hits[x].pos < hits[y].pos })
		count := map[string]int{}
		for _, h := range hits {
			pkg, obj := a.ImportPath(h.imp)
			cls := a.Str(a.Imports[h.imp].ClassName)
			out[key] = append(out[key], effectRef{h.imp, cls, pkg, obj, count[cls]})
			count[cls]++
		}
	}
	return out
}

// cueParent returns the package of the blueprint a cue's class is built on.
func cueParent(a *legacyAsset) string {
	for _, e := range a.Exports {
		n := a.Str(e.Name)
		if e.Super < 0 && strings.HasSuffix(n, "_C") && !strings.HasPrefix(n, "Default__") {
			pkg, _ := a.ImportPath(int(-e.Super - 1))
			return pkg
		}
	}
	return ""
}

func effectWords(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r == '_' || r == '-' || r == ' ' }) {
		if strings.Trim(w, "0123456789") == "" {
			continue
		}
		switch w {
		case "ns", "p", "sm", "sk", "mi", "fx", "vfx":
			continue
		}
		out[w] = true
	}
	return out
}

// matchRef picks the parent ref a child ref replaces: same class, most shared words;
// failing that, the only one of its class, or the one in the same position.
func matchRef(c effectRef, parent []effectRef, childCount int) (effectRef, bool) {
	var same []effectRef
	for _, p := range parent {
		if p.class == c.class {
			same = append(same, p)
		}
	}
	if len(same) == 0 {
		return effectRef{}, false
	}
	cw := effectWords(c.obj)
	best, bestScore, tie := effectRef{}, 0, false
	for _, p := range same {
		score := 0
		for w := range effectWords(p.obj) {
			if cw[w] {
				score++
			}
		}
		switch {
		case score > bestScore:
			best, bestScore, tie = p, score, false
		case score == bestScore && score > 0:
			tie = true
		}
	}
	if bestScore > 0 && !tie {
		return best, true
	}
	if len(same) == 1 {
		return same[0], true
	}
	if childCount == len(same) {
		for _, p := range same {
			if p.order == c.order {
				return p, true
			}
		}
	}
	return effectRef{}, false
}

type effectEdit struct {
	file  string // the Default cue's .uasset path in the export
	asset *legacyAsset
	maps  map[int]effectRef // parent import -> the asset it now points at
}

// pkgFile turns a /Game package path into its .uasset under an export root.
// Packages outside /Game come from plugins: /<Plugin>/X is Marvel/Plugins/<Plugin>/Content/X.
func pkgFile(root, pkg string) string {
	if strings.HasPrefix(pkg, "/Game/") {
		return filepath.Join(root, "Marvel", "Content", filepath.FromSlash(strings.TrimPrefix(pkg, "/Game/"))+".uasset")
	}
	parts := strings.SplitN(strings.TrimPrefix(pkg, "/"), "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[0] == "Script" || parts[0] == "Engine" {
		return ""
	}
	return filepath.Join(root, "Marvel", "Plugins", parts[0], "Content", filepath.FromSlash(parts[1])+".uasset")
}

// relPackage turns a file path under an export root (Marvel/Content/... or
// Marvel/Plugins/<Plugin>/Content/...) into its package name.
func relPackage(rel string) string {
	rel = strings.TrimSuffix(filepath.ToSlash(rel), ".uasset")
	if r, ok := strings.CutPrefix(rel, "Marvel/Content/"); ok {
		return "/Game/" + r
	}
	if r, ok := strings.CutPrefix(rel, "Marvel/Plugins/"); ok {
		if plugin, rest, ok := strings.Cut(r, "/Content/"); ok && !strings.Contains(plugin, "/") {
			return "/" + plugin + "/" + rest
		}
	}
	return ""
}

func loadLegacy(path string) (*legacyAsset, error) {
	ua, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	ue, _ := os.ReadFile(strings.TrimSuffix(path, ".uasset") + ".uexp")
	return parseLegacy(ua, ue)
}

// effectPlan is what carrying a skin's effects over does to the Default cues: their effect
// assets repointed.
type effectPlan struct {
	edits map[string]*effectEdit // Default cue file -> its effect assets repointed
}

func (p *effectPlan) count() int { return len(p.edits) }

// planEffects works out what to do to the base skin's cues (exported under baseRoot) to
// give them the effects of the cues under skinDir.
func planEffects(skinDir, baseRoot, baseID string, log func(string, ...any)) *effectPlan {
	var cues []string
	_ = filepath.Walk(skinDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasPrefix(info.Name(), "Cue_") && strings.HasSuffix(p, ".uasset") {
			cues = append(cues, p)
		}
		return nil
	})
	upgraded := func(p string) bool { return strings.Contains(filepath.ToSlash(p), "/Slots/") }
	sort.SliceStable(cues, func(i, j int) bool {
		if upgraded(cues[i]) != upgraded(cues[j]) {
			return !upgraded(cues[i])
		}
		return cues[i] < cues[j]
	})
	baseDir := "/" + baseID + "/"
	edits := map[string]*effectEdit{}
	open := func(pkg string) *effectEdit {
		f := pkgFile(baseRoot, pkg)
		if f == "" || !strings.Contains(pkg, baseDir) {
			return nil
		}
		if e, ok := edits[f]; ok {
			return e
		}
		a, err := loadLegacy(f)
		if err != nil {
			return nil
		}
		e := &effectEdit{file: f, asset: a, maps: map[int]effectRef{}}
		edits[f] = e
		return e
	}
	// the Default cues by file name, for skin cues that are complete copies of one
	defaultCues := map[string]string{}
	_ = filepath.Walk(baseRoot, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasPrefix(info.Name(), "Cue_") && strings.HasSuffix(p, ".uasset") &&
			strings.Contains(filepath.ToSlash(p), "/Characters/"+baseID[:4]+"/"+baseID+"/Cues/") {
			defaultCues[strings.ToLower(info.Name())] = p
		}
		return nil
	})
	for _, cf := range cues {
		child, err := loadLegacy(cf)
		if err != nil {
			continue
		}
		parent := open(cueParent(child))
		if parent == nil {
			// a complete copy of a Default cue: its effect assets go into that cue
			df, ok := defaultCues[strings.ToLower(filepath.Base(cf))]
			if !ok {
				continue
			}
			def, err := loadLegacy(df)
			if err != nil {
				continue
			}
			e, ok := edits[df]
			if !ok {
				e = &effectEdit{file: df, asset: def, maps: map[int]effectRef{}}
				edits[df] = e
			}
			parent = e
		}
		pRefs := effectRefs(parent.asset)
		for key, crefs := range effectRefs(child) {
			counts := map[string]int{}
			for _, c := range crefs {
				counts[c.class]++
			}
			for _, c := range crefs {
				target, prefs := parent, pRefs[key]
				p, ok := matchRef(c, prefs, counts[c.class])
				if !ok && key == "CDO" {
					// class defaults the parent inherits from its own parent
					if gp := open(cueParent(parent.asset)); gp != nil {
						if p, ok = matchRef(c, effectRefs(gp.asset)["CDO"], counts[c.class]); ok {
							target = gp
						}
					}
				}
				if !ok || p.pkg == c.pkg && p.obj == c.obj {
					continue
				}
				target.maps[p.imp] = c
			}
		}
	}
	for f, e := range edits {
		if len(e.maps) == 0 {
			delete(edits, f)
		}
	}
	return &effectPlan{edits: edits}
}

// applyEffects writes the edited base cues into the stage folder. It returns how many cues
// were written.
func applyEffects(plan *effectPlan, baseRoot, stage string, log func(string, ...any)) int {
	return applyEdits(plan.edits, baseRoot, stage, log)
}

func applyEdits(edits map[string]*effectEdit, baseRoot, stage string, log func(string, ...any)) int {
	files := make([]string, 0, len(edits))
	for f := range edits {
		files = append(files, f)
	}
	sort.Strings(files)
	n := 0
	for _, f := range files {
		e := edits[f]
		imps := make([]int, 0, len(e.maps))
		for i := range e.maps {
			imps = append(imps, i)
		}
		sort.Ints(imps)
		ok := 0
		for _, i := range imps {
			c := e.maps[i]
			_, old := e.asset.ImportPath(i)
			if err := e.asset.Retarget(i, c.pkg, c.obj); err != nil {
				log("  ! %s: %s: %v", filepath.Base(f), old, err)
				continue
			}
			log("  Effect: %s → %s", old, c.obj)
			ok++
		}
		if ok == 0 {
			continue
		}
		rel, err := filepath.Rel(baseRoot, f)
		if err != nil {
			continue
		}
		ua, ue := e.asset.Bytes()
		out := filepath.Join(stage, rel)
		if os.MkdirAll(filepath.Dir(out), 0o755) != nil {
			continue
		}
		if os.WriteFile(out, ua, 0o644) != nil || os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644) != nil {
			continue
		}
		n++
	}
	return n
}
