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
// copies of a Default cue instead: same name, same base class, same components, with
// their own effect assets and settings. The game swaps such a copy in for the Default
// one, so a swap does the same: the copy takes the Default cue's place. Should a copy's
// layout differ from the Default cue (components added or missing), only its effect
// assets are carried over, the way child cues are.

import (
	"encoding/binary"
	"errors"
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

// effectPlan is what carrying a skin's effects over does to the Default cues.
type effectPlan struct {
	edits   map[string]*effectEdit // Default cue file -> its effect assets repointed
	replace map[string]string      // Default cue file -> the skin's copy that takes its place
	// Default cue file -> an Ability VFX cue built on it (a skin's
	// Cue_Ability_Loop_<id> built on Default's), which takes its place whole: such cues also change settings
	// (spawn paths, screen effects, sounds) that repointing assets can't carry.
	reparent map[string]string
}

func (p *effectPlan) count() int { return len(p.edits) + len(p.replace) + len(p.reparent) }

// exportPaths lists a legacy package's exports as outer-qualified names with their class.
func exportPaths(a *legacyAsset) map[string]string {
	out := map[string]string{}
	for i, e := range a.Exports {
		name := a.Str(e.Name)
		for o, n := e.Outer, 0; o > 0 && int(o-1) < len(a.Exports) && n < 32; o, n = a.Exports[o-1].Outer, n+1 {
			name = a.Str(a.Exports[o-1].Name) + "." + name
		}
		cls := ""
		if e.Class < 0 {
			_, cls = a.ImportPath(int(-e.Class - 1))
		} else if e.Class > 0 && int(e.Class-1) < len(a.Exports) {
			cls = a.Str(a.Exports[e.Class-1].Name)
		}
		_ = i
		out[name] = cls
	}
	return out
}

// sameCueLayout reports whether a skin's cue has every export of the Default cue, with
// the same class (it may have extras, such as an empty InheritableComponentHandler), and
// is built on the same base class.
func sameCueLayout(def, skin *legacyAsset) bool {
	ds, ss := exportPaths(def), exportPaths(skin)
	for n, c := range ds {
		if sc, ok := ss[n]; !ok || sc != c {
			return false
		}
	}
	superOf := func(a *legacyAsset) string {
		for _, e := range a.Exports {
			n := a.Str(e.Name)
			if strings.HasSuffix(n, "_C") && !strings.HasPrefix(n, "Default__") && e.Super < 0 {
				p, o := a.ImportPath(int(-e.Super - 1))
				return p + "." + o
			}
		}
		return ""
	}
	return superOf(def) != "" && superOf(def) == superOf(skin)
}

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
	replace := map[string]string{}
	reparent := map[string]string{}
	contrib := map[string]map[string]bool{} // Default cue file -> skin cues that edit it
	for _, cf := range cues {
		child, err := loadLegacy(cf)
		if err != nil {
			continue
		}
		parent := open(cueParent(child))
		if parent != nil && upgraded(cf) {
			// an Ability VFX cue built on a Default cue takes its place whole; one of the
			// same name wins over others built on the same cue
			if old, ok := reparent[parent.file]; !ok || !strings.EqualFold(filepath.Base(old), filepath.Base(parent.file)) {
				reparent[parent.file] = cf
			}
		}
		if parent == nil {
			// a complete copy of a Default cue: it takes that cue's place
			df, ok := defaultCues[strings.ToLower(filepath.Base(cf))]
			if !ok {
				continue
			}
			def, err := loadLegacy(df)
			if err != nil {
				continue
			}
			if sameCueLayout(def, child) {
				replace[df] = cf
				continue
			}
			// a different layout: carry its effect assets over into the Default cue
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
				if contrib[target.file] == nil {
					contrib[target.file] = map[string]bool{}
				}
				contrib[target.file][cf] = true
			}
		}
	}
	// cues that take a Default cue's place carry their own changes: edits they make to
	// other Default cues (ones they inherit settings from) don't count against those
	whole := map[string]bool{}
	for _, cf := range reparent {
		whole[cf] = true
	}
	for f, cf := range reparent {
		_, copied := replace[f]
		others := false
		for c := range contrib[f] {
			others = others || c != cf && !whole[c]
		}
		if copied || others || !coversCue(f, cf) {
			// other cues change it too, or cues built on it would miss parts of it: keep
			// to repointing its assets
			delete(reparent, f)
		}
	}
	for f, e := range edits {
		_, copied := replace[f]
		_, moved := reparent[f]
		if len(e.maps) == 0 || copied || moved {
			delete(edits, f) // a cue taking the Default cue's place wins over edits to it
		}
	}
	return &effectPlan{edits: edits, replace: replace, reparent: reparent}
}

// applyEffects writes the edited and replaced base cues into the stage folder. It returns
// how many cues were written.
func applyEffects(plan *effectPlan, baseRoot, stage string, log func(string, ...any)) int {
	n := applyEdits(plan.edits, baseRoot, stage, log)
	defs := make([]string, 0, len(plan.replace))
	for f := range plan.replace {
		defs = append(defs, f)
	}
	sort.Strings(defs)
	for _, df := range defs {
		cf := plan.replace[df]
		rel, err := filepath.Rel(baseRoot, df)
		if err != nil {
			continue
		}
		a, err := loadLegacy(cf)
		if err != nil {
			log("  ! %s: %v", filepath.Base(cf), err)
			continue
		}
		pkg := relPackage(rel)
		if pkg == "" {
			continue
		}
		a.SetPackageName(pkg)
		ua, ue := a.Bytes()
		out := filepath.Join(stage, rel)
		if os.MkdirAll(filepath.Dir(out), 0o755) != nil {
			continue
		}
		if os.WriteFile(out, ua, 0o644) != nil || os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644) != nil {
			continue
		}
		where := "skin"
		if strings.Contains(filepath.ToSlash(cf), "/Slots/") {
			where = "ability VFX set"
		}
		log("  Effect: %s now uses the %s's version", strings.TrimSuffix(filepath.Base(df), ".uasset"), where)
		n++
	}
	defs = defs[:0]
	for f := range plan.reparent {
		defs = append(defs, f)
	}
	sort.Strings(defs)
	for _, df := range defs {
		cf := plan.reparent[df]
		if err := reparentCue(df, cf, baseRoot, stage); err != nil {
			log("  ! %s: %v", filepath.Base(cf), err)
			continue
		}
		dn, cn := strings.TrimSuffix(filepath.Base(df), ".uasset"), strings.TrimSuffix(filepath.Base(cf), ".uasset")
		if strings.EqualFold(dn, cn) {
			log("  Effect: %s now is the ability VFX set's version", dn)
		} else {
			log("  Effect: %s now is the ability VFX set's %s", dn, cn)
		}
		n++
	}
	return n
}

// coversCue reports whether a skin cue built on a Default cue has every part of it that
// other cues can build on or point at (its class, defaults and components, all but its
// construction script), with the same class, once renamed to the Default cue's names.
func coversCue(df, cf string) bool {
	def, err := loadLegacy(df)
	if err != nil {
		return false
	}
	child, err := loadLegacy(cf)
	if err != nil {
		return false
	}
	dn := strings.TrimSuffix(filepath.Base(df), ".uasset")
	cn := strings.TrimSuffix(filepath.Base(cf), ".uasset")
	cp := map[string]string{}
	for k, c := range exportPaths(child) {
		cp[strings.ReplaceAll(k, cn+"_C", dn+"_C")] = c
	}
	for k, c := range exportPaths(def) {
		if strings.Contains(k, "SimpleConstructionScript") {
			continue
		}
		if k == dn+"_C" || k == "Default__"+dn+"_C" {
			c = "" // their classes are the cues' own
		}
		if got, ok := cp[k]; !ok || c != "" && got != c {
			return false
		}
	}
	return true
}

// reparentCue puts a skin cue built on a Default cue in that cue's place. The Default cue
// moves next to itself as <name>_RSC, its class renamed to match, and the skin's cue,
// renamed to the Default cue's names, is built on the moved copy. Everything that loads
// the Default cue (or builds on it) then finds the skin's cue under the same names.
func reparentCue(df, cf, baseRoot, stage string) error {
	rel, err := filepath.Rel(baseRoot, df)
	if err != nil {
		return err
	}
	pkg := relPackage(rel)
	if pkg == "" {
		return os.ErrInvalid
	}
	def, err := loadLegacy(df)
	if err != nil {
		return err
	}
	child, err := loadLegacy(cf)
	if err != nil {
		return err
	}
	dn := strings.TrimSuffix(filepath.Base(df), ".uasset") // Cue_Scope_Loop_10257102_BP
	cn := strings.TrimSuffix(filepath.Base(cf), ".uasset") // Cue_Scope_Loop_10257103_BP
	basePkg, baseName := pkg+"_RSC", dn+"_RSC"
	if cueParent(child) != pkg {
		return os.ErrInvalid
	}
	// the Default cue, moved
	def.SetPackageName(basePkg)
	if !def.RenameName(dn+"_C", baseName+"_C") || !def.RenameName("Default__"+dn+"_C", "Default__"+baseName+"_C") {
		return errors.New("its class names are not where expected")
	}
	// the skin's cue: built on the moved copy, under the Default cue's names
	if !child.RenameName(pkg, basePkg) {
		return errors.New("it does not name the Default cue the way expected")
	}
	if !strings.EqualFold(cn, dn) {
		if !child.RenameName(dn+"_C", baseName+"_C") || !child.RenameName("Default__"+dn+"_C", "Default__"+baseName+"_C") {
			return errors.New("it does not name the Default cue the way expected")
		}
	} else {
		// same names as its own class: the Default cue's class and defaults get new ones
		moved := 0
		for i, im := range child.Imports {
			if p, _ := child.ImportPath(i); p != basePkg {
				continue
			}
			switch child.Str(im.Name) {
			case dn + "_C":
				child.Imports[i].Name = child.Name(baseName + "_C")
				moved++
			case "Default__" + dn + "_C":
				child.Imports[i].Name = child.Name("Default__" + baseName + "_C")
				moved++
			}
		}
		if moved < 2 {
			return errors.New("it does not name the Default cue the way expected")
		}
		child.dirty = true
	}
	child.SetPackageName(pkg)
	if !strings.EqualFold(cn, dn) {
		if !child.RenameName(cn+"_C", dn+"_C") || !child.RenameName("Default__"+cn+"_C", "Default__"+dn+"_C") {
			return errors.New("its class names are not where expected")
		}
	}
	write := func(a *legacyAsset, out string) error {
		ua, ue := a.Bytes()
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(out, ua, 0o644); err != nil {
			return err
		}
		return os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644)
	}
	out := filepath.Join(stage, rel)
	if err := write(def, filepath.Join(filepath.Dir(out), baseName+".uasset")); err != nil {
		return err
	}
	return write(child, out)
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
