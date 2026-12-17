package main

// Swap engine: extract skins with retoc, rename the source skin's packages onto the
// target skin, pack one mod per swap with retoc to-zen.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

type Parts struct {
	Model  bool `json:"model"`
	FX     bool `json:"fx"`
	Anims  bool `json:"anims"`
	Sounds bool `json:"sounds"`
	// NoShow keeps the equipped skin's own show actor (lobby effects, lighting, MVP
	// endings): see showactors.go
	NoShow bool `json:"noShow,omitempty"`
}

// EmoteHero is the hero an emote swap is for.
func (s Swap) EmoteHero() string {
	if s.Hero != "" {
		return s.Hero
	}
	if len(s.Dst) >= 4 {
		return s.Dst[:4]
	}
	return ""
}

type Swap struct {
	Kind    string   `json:"kind,omitempty"` // "" a skin swap, "emote" an emote swap (Src/Dst are emote IDs)
	ID      string   `json:"id"`             // e.g. 1017002-1017001
	Src     string   `json:"src"`            // skin shown
	Dst     string   `json:"dst"`            // skin replaced (equip this one)
	Parts   Parts    `json:"parts"`
	Enabled bool     `json:"enabled"`
	BuiltAt int64    `json:"builtAt"`
	GameFP  string   `json:"gameFp"`           // game fingerprint at build time
	Inputs  []string `json:"inputs,omitempty"` // the filters its build read the game with (Retoc.Recording)
	Report  string   `json:"report"`           // last build summary
	ModStem string   `json:"modStem"`          // file stem of the built mod
	Chained []string `json:"chained"`          // installed mods the source was taken from
	ChainFP string   `json:"chainFp"`          // fingerprint of those mods at build time
	Base    string   `json:"base,omitempty"`   // for a recolor source: the skin whose models it uses
	Hero    string   `json:"hero,omitempty"`   // for an emote swap: the hero (Dst can be an emote every hero has)
	// another hero's emote or MVP: "" keeps this hero's own build, "anim" follows the
	// animation's (its hands then reach what the animation holds; the face stays fitted)
	Fit   string `json:"fit,omitempty"`
	Stale string `json:"stale"` // "", "game" or "mods": why it needs a rebuild (computed)
	// the hero's other skins that wear Dst's model, which a model swap shows on too, with
	// their own colours on it (computed, sharedmodel.go)
	AlsoOn []string `json:"alsoOn,omitempty"`
}

// (swapStem, in stems.go, names a swap's mod files. The _9999999_P ending is what every
// Rivals mod tool expects, and it is also the load priority.)

type Logger func(format string, a ...any)

// Retoc wraps the bundled retoc.exe.
type Retoc struct {
	Exe  string
	AES  string
	Log  Logger
	seen *inputLog // what a build read (Recording)
}

// inputLog keeps the filters a build read the game's packages with: after a game update,
// a swap whose filters match none of the packages it changed needs no rebuild.
type inputLog struct {
	sync.Mutex
	filters map[string]bool
}

// Recording is r noting the filters it reads with.
func (r Retoc) Recording() Retoc {
	r.seen = &inputLog{filters: map[string]bool{}}
	return r
}

// Inputs is what a Recording read with, sorted ("*": everything).
func (r Retoc) Inputs() []string {
	if r.seen == nil {
		return nil
	}
	r.seen.Lock()
	defer r.seen.Unlock()
	var out []string
	for f := range r.seen.filters {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

func (r Retoc) run(args ...string) ([]string, error) {
	full := args
	if strings.TrimSpace(r.AES) != "" {
		full = append([]string{"--aes-key", strings.TrimSpace(r.AES)}, args...)
	}
	cmd := exec.Command(r.Exe, full...)
	cmd.Dir = filepath.Dir(r.Exe)
	hideWindow(cmd)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("could not start retoc: %v", err)
	}
	var lines []string
	done := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			lines = append(lines, sc.Text())
		}
		close(done)
	}()
	err := cmd.Wait()
	pw.Close()
	<-done
	if err != nil {
		tail := lines
		if len(tail) > 6 {
			tail = tail[len(tail)-6:]
		}
		return lines, fmt.Errorf("retoc failed: %v %s", err, strings.Join(tail, " | "))
	}
	return lines, nil
}

// List returns the package paths in a .utoc (or a folder of them), normalised to
// "Marvel/Content/...", .uasset entries only.
func (r Retoc) List(utoc string) ([]string, error) {
	lines, err := r.run("list", "--path", utoc)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range lines {
		f := strings.Fields(l)
		if len(f) < 4 {
			continue
		}
		p := strings.Join(f[3:], " ")
		p = strings.TrimLeft(strings.ReplaceAll(p, `\`, "/"), "./")
		if strings.HasSuffix(p, ".uasset") || strings.HasSuffix(p, ".umap") {
			out = append(out, p)
		}
	}
	return out, nil
}

func (r Retoc) ToLegacy(input, out string, filters ...string) error {
	if r.seen != nil {
		r.seen.Lock()
		if len(filters) == 0 {
			r.seen.filters["*"] = true
		}
		for _, f := range filters {
			r.seen.filters[f] = true
		}
		r.seen.Unlock()
	}
	args := []string{"to-legacy"}
	for _, f := range filters {
		args = append(args, "--filter", f)
	}
	args = append(args, input, out)
	lines, err := r.run(args...)
	noteUnresolved(out, lines) // what it couldn't resolve: a swap's failed check names it
	return err
}

func (r Retoc) ToZen(input, utoc string) error {
	// to-zen needs no key
	saved := r.AES
	r.AES = ""
	_, err := r.run("to-zen", "--version", "UE5_3", input, utoc)
	r.AES = saved
	return err
}

// cuesFilter matches a skin's cue folder both in the game's content and in plugins.
func cuesFilter(id string) string {
	return "/Content/Marvel/Characters/" + id[:4] + "/" + id + "/Cues/"
}

func skinPrefix(id string) string {
	return "Marvel/Content/Marvel/Characters/" + id[:4] + "/" + id + "/"
}

// assetsUnder lists packages (rel paths without extension) under a skin folder in an export.
func assetsUnder(skinDir string) (map[string]bool, error) {
	out := map[string]bool{}
	err := filepath.Walk(skinDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(p, ".uasset") {
			return nil
		}
		rel, _ := filepath.Rel(skinDir, p)
		out[filepath.ToSlash(strings.TrimSuffix(rel, ".uasset"))] = true
		return nil
	})
	return out, err
}

// category decides which swap part an asset belongs to. "" = never swapped.
// setupClasses mark assets that define or drive how the hero is put together: blueprint
// classes, animation blueprints, level sequences and data assets. Renamed copies of these
// from another skin crash Marvel Rivals when the hero loads, so swaps never include them.
var setupClasses = []string{
	"BlueprintGeneratedClass", "AnimBlueprintGeneratedClass", "WidgetBlueprintGeneratedClass",
	"LevelSequence", "MovieScene", "DataTable", "PrimaryDataAsset", "DataAsset",
}

func isSetupAsset(uasset []byte) bool {
	names, err := parseNameMap(uasset)
	if err != nil {
		return true // can't tell: leave it alone
	}
	for _, n := range names {
		for _, c := range setupClasses {
			if n.s == c {
				return true
			}
		}
	}
	return false
}

// meshDirs are the folders a skin keeps its models in: Meshes/ for most skins, Mesh/ for
// some, and Meshs/ for a few (the game's own spelling, Luna Snow's Disco Pop for one).
var meshDirs = []string{"Meshes/", "Mesh/", "Meshs/"}

// inMeshDir says whether rel, a path inside a skin folder, is in one of its model folders.
func inMeshDir(rel string) bool {
	low := strings.ToLower(rel)
	for _, d := range meshDirs {
		if strings.HasPrefix(low, strings.ToLower(d)) {
			return true
		}
	}
	return false
}

func category(rel string) string {
	low := strings.ToLower(rel)
	base := strings.ToLower(filepath.Base(rel))
	switch {
	case strings.HasPrefix(low, "materials/") || strings.HasPrefix(low, "textures/") || strings.Contains(low, "/tex/") || strings.Contains(low, "/material/"):
		return "" // the swapped models keep using the source skin's own materials
	case strings.Contains(base, "physicsasset") || strings.HasSuffix(base, "_skeleton"):
		return ""
	case inMeshDir(rel) && !strings.Contains(low, "/vfx/"):
		return "model"
	case strings.HasPrefix(low, "animations/") || strings.Contains(low, "/animations/") || strings.HasPrefix(base, "mvp_"):
		return "anims"
	default:
		return "fx"
	}
}

type BuildInput struct {
	Swap      Swap
	Paks      string   // game Paks folder
	WorkDir   string   // scratch folder on the same drive as the game if possible
	OutDir    string   // where the built mod is written
	ChainMods []string // .utoc paths of installed mods that change the source skin
	// HelperMods: other enabled mods holding files the ChainMods load (helperMods in swapwhy.go):
	// read along with them so those references resolve
	HelperMods []string
	// ChainFor lists the installed mods that change another skin: used for the skin a
	// recolor takes its models from, so a model mod on that skin shows on the recolor too.
	ChainFor func(skin string) []string
	Retoc    Retoc
	Log      Logger
	// EmoteFiles lists the hero's emote animations in the game (emote swaps): paths under
	// Marvel/Content without .uasset
	EmoteFiles []string
	HeroSkins  []string // the hero's skins (emote swaps patch their emote tables)
	// the played emote's hero's emote animations, when it is another hero's
	SrcEmoteFiles []string
	// the hero's other emote swaps: the emote tables are whole files, so every swap's mod
	// carries all of their changes (whichever mod the game reads them from)
	EmoteEdits []emoteEdit
	// hero -> the skins its skin swaps show (MVP swaps play those skins' versions)
	ShownSkins map[string][]string
	// the skin swaps that bring their skin's lobby look: {shown, equipped} (their MVP
	// versions go into the MVP table with every MVP swap)
	SkinPairs [][2]string
	// Known says whether a package exists outside the swap (the game, or an enabled mod):
	// the built swap is read back and every package it loads checked against it before it
	// goes into ~mods (swapcheck.go). nil skips the check.
	Known func(uint64) bool
}

type BuildResult struct {
	Stem      string
	Base      string   // the skin a recolor source took its models from
	BaseChain []string // installed mods on Base that were used
	Files     []string
	Summary   string
	Counts    map[string][2]int // part -> {swapped, tried}
}

// stackDir builds a folder of hard links: the game's containers plus the chained mods,
// so retoc reads the source skin with those mods applied on top.
func stackDir(paks, work, name string, mods []string, log func(string, ...any)) (string, func(), error) {
	dir := filepath.Join(work, name)
	_ = os.RemoveAll(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	link := func(src string) error {
		dst := filepath.Join(dir, filepath.Base(src))
		if err := os.Link(src, dst); err != nil {
			return err
		}
		return nil
	}
	ents, err := os.ReadDir(paks)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	for _, e := range ents {
		n := strings.ToLower(e.Name())
		if e.IsDir() || !(strings.HasSuffix(n, ".utoc") || strings.HasSuffix(n, ".ucas")) {
			continue
		}
		if err := link(filepath.Join(paks, e.Name())); err != nil {
			cleanup()
			return "", nil, fmt.Errorf("could not link game files (%v)", err)
		}
	}
	for _, m := range mods {
		stem := strings.TrimSuffix(m, filepath.Ext(m))
		// a mod retoc can't read as it is gets a repaired copy instead of a link
		if n, err := repairedCopy(stem+".utoc", dir); err == nil && n > 0 {
			log("  Repaired %d package(s) in %s so they can be read (the installed mod is unchanged)", n, filepath.Base(stem))
			continue
		}
		for _, ext := range []string{".utoc", ".ucas"} {
			if err := link(stem + ext); err != nil {
				cleanup()
				return "", nil, fmt.Errorf("could not link mod %s (%v)", filepath.Base(stem), err)
			}
		}
	}
	return dir, cleanup, nil
}

func BuildSwap(in BuildInput) (BuildResult, error) {
	sw := in.Swap
	log := in.Log
	src, dst := sw.Src, sw.Dst
	res := BuildResult{Stem: swapStem(src, dst), Counts: map[string][2]int{}}
	if len(src) != 7 || len(dst) != 7 || src[:4] != dst[:4] {
		return res, errors.New("both skins must be 7-digit IDs of the same hero")
	}
	if src == dst {
		return res, errors.New("pick two different skins")
	}
	hero := src[:4]
	work := filepath.Join(in.WorkDir, "swap-"+src+"-"+dst)
	_ = os.RemoveAll(work)
	defer os.RemoveAll(work)

	srcInput := in.Paks
	if len(in.ChainMods) > 0 {
		names := []string{}
		for _, m := range in.ChainMods {
			names = append(names, strings.TrimSuffix(filepath.Base(m), filepath.Ext(m)))
		}
		log("  Using your installed mod(s) on %s: %s", src, strings.Join(names, ", "))
		if len(in.HelperMods) > 0 {
			var hn []string
			for _, m := range in.HelperMods {
				hn = append(hn, strings.TrimSuffix(filepath.Base(m), filepath.Ext(m)))
			}
			log("  Also reading %s: the mod(s) above load files from it", strings.Join(hn, ", "))
		}
		d, cleanup, err := stackDir(in.Paks, work, "stack", append(append([]string(nil), in.ChainMods...), in.HelperMods...), log)
		if err != nil {
			log("  ! Could not combine with the installed mods (%v). Using the original skin.", err)
		} else {
			defer cleanup()
			srcInput = d
		}
	}
	log("  Reading skin %s…", src)
	srcOut := filepath.Join(work, "src")
	if err := in.Retoc.ToLegacy(srcInput, srcOut, skinPrefix(src), skinFilesFilter(hero, src), eventsFilter(hero, src)); err != nil {
		return res, err
	}
	log("  Reading skin %s…", dst)
	dstOut := filepath.Join(work, "dst")
	if err := in.Retoc.ToLegacy(in.Paks, dstOut, skinPrefix(dst), skinFilesFilter(hero, dst)); err != nil {
		return res, err
	}
	srcDir := filepath.Join(srcOut, filepath.FromSlash(skinPrefix(src)))
	dstDir := filepath.Join(dstOut, filepath.FromSlash(skinPrefix(dst)))
	srcAssets, err := assetsUnder(srcDir)
	if err != nil || len(srcAssets) == 0 {
		return res, fmt.Errorf("skin %s was not found in the game files", src)
	}
	dstAssets, err := assetsUnder(dstDir)
	if err != nil || len(dstAssets) == 0 {
		return res, fmt.Errorf("skin %s was not found in the game files", dst)
	}
	stage := filepath.Join(work, "stage", res.Stem)
	outSkin := filepath.Join(stage, filepath.FromSlash(skinPrefix(dst)))
	want := map[string]bool{"model": sw.Parts.Model, "fx": sw.Parts.FX, "anims": sw.Parts.Anims, "sounds": sw.Parts.Sounds}

	// A recolor skin has no models (and often no animations or effects) of its own: its
	// blueprint puts its materials on another skin's models. Swap that skin's files in,
	// with the material slots pointed at the recolor's materials.
	from, fromDir, fromAssets, fromRoot := src, srcDir, srcAssets, srcOut
	var matMap map[string]string
	if base := recolorBase(srcDir, hero, src); !hasCategory(srcAssets, "model") && (base != "" || want["model"]) {
		if base == "" {
			return res, fmt.Errorf("skin %s has no models of its own, and the app couldn't tell which skin's models it uses", src)
		}
		log("  %s is a recolor of %s: using %s's models with %s's materials", src, base, base, src)
		res.Base = base
		baseIn := in.Paks
		if in.ChainFor != nil {
			if mods := in.ChainFor(base); len(mods) > 0 {
				names := []string{}
				for _, m := range mods {
					names = append(names, strings.TrimSuffix(filepath.Base(m), filepath.Ext(m)))
				}
				log("  Using your installed mod(s) on %s: %s", base, strings.Join(names, ", "))
				d, cleanup, err := stackDir(in.Paks, work, "stack-"+base, mods, log)
				if err != nil {
					log("  ! Could not combine with the installed mods (%v). Using the original skin.", err)
				} else {
					defer cleanup()
					baseIn = d
					res.BaseChain = mods
				}
			}
		}
		baseDir, baseAssets, baseRoot := dstDir, dstAssets, dstOut
		if base != dst || baseIn != in.Paks {
			baseOut := filepath.Join(work, "base-"+base)
			baseRoot = baseOut
			if err := in.Retoc.ToLegacy(baseIn, baseOut, skinPrefix(base), skinFilesFilter(hero, base), eventsFilter(hero, base)); err != nil {
				return res, err
			}
			baseDir = filepath.Join(baseOut, filepath.FromSlash(skinPrefix(base)))
			if baseAssets, err = assetsUnder(baseDir); err != nil || len(baseAssets) == 0 {
				return res, fmt.Errorf("skin %s (which %s recolors) was not found in the game files", base, src)
			}
		}
		matMap = recolorMaterials(hero, src, base, srcAssets, baseAssets)
		log("  %d material(s) of %s replaced by %s's", len(matMap), base, src)
		from, fromDir, fromAssets, fromRoot = base, baseDir, baseAssets, baseRoot
	}

	rels := make([]string, 0, len(fromAssets))
	for r := range fromAssets {
		rels = append(rels, r)
	}
	sort.Strings(rels)
	swapped, setup := 0, 0
	var ownModels []string // the target's own models that were swapped
	for _, rel := range rels {
		cat := category(rel)
		if cat == "" || !want[cat] {
			continue
		}
		c := res.Counts[cat]
		c[1]++
		res.Counts[cat] = c
		newRel := mapRel(rel, from, dst, dstAssets)
		if newRel == "" {
			continue // the target skin has no such asset, so the game would never load it
		}
		srcBase := filepath.Join(fromDir, filepath.FromSlash(rel))
		ua, err := os.ReadFile(srcBase + ".uasset")
		if err != nil {
			continue
		}
		ue, _ := os.ReadFile(srcBase + ".uexp")
		if cat != "model" && isSetupAsset(ua) {
			setup++
			continue // blueprints and sequences: swapping these crashed the game in testing
		}
		if cat != "fx" || inMeshDir(rel) {
			td, _ := os.ReadFile(filepath.Join(dstDir, filepath.FromSlash(newRel)) + ".uasset")
			if a, b := strings.Join(skeletons(ua), ","), strings.Join(skeletons(td), ","); a != b {
				log("  ! %s uses a different skeleton, skipped", filepath.Base(rel))
				continue
			}
		}
		if len(matMap) > 0 {
			if ua, ue, err = retargetMaterials(ua, ue, matMap); err != nil {
				log("  ! %s: %v, skipped", filepath.Base(rel), err)
				continue
			}
		}
		rr, err := renamePackage(ua, ue, rel, hero, from, dst)
		if err != nil {
			log("  ! %s: %v, skipped", filepath.Base(rel), err)
			continue
		}
		if newRel != strings.ReplaceAll(rel, from, dst) {
			// the target keeps it in another model folder (Mesh/, Meshes/ or Meshs/): move the package
			a, err := parseLegacy(rr.uasset, rr.uexp)
			if err != nil {
				log("  ! %s: %v, skipped", filepath.Base(rel), err)
				continue
			}
			a.SetPackageName("/Game/Marvel/Characters/" + hero + "/" + dst + "/" + newRel)
			rr.uasset, rr.uexp = a.Bytes()
		}
		outBase := filepath.Join(outSkin, filepath.FromSlash(newRel))
		if err := os.MkdirAll(filepath.Dir(outBase), 0o755); err != nil {
			return res, err
		}
		if err := os.WriteFile(outBase+".uasset", rr.uasset, 0o644); err != nil {
			return res, err
		}
		if rr.uexp != nil {
			if err := os.WriteFile(outBase+".uexp", rr.uexp, 0o644); err != nil {
				return res, err
			}
		}
		for _, ext := range []string{".ubulk", ".uptnl", ".m.ubulk"} {
			if b, err := os.ReadFile(srcBase + ext); err == nil {
				_ = os.WriteFile(outBase+ext, b, 0o644)
			}
		}
		c = res.Counts[cat]
		c[0]++
		res.Counts[cat] = c
		swapped++
		if _, ok := modelRel(newRel, hero, dst); ok && cat == "model" {
			ownModels = append(ownModels, newRel)
		}
	}
	if len(ownModels) > 0 {
		noteSharedModel(in, hero, dst, log) // other skins that wear the target's model (sharedmodel.go)
	}
	if setup > 0 {
		log("  Kept the target skin's own blueprints and sequences (%d file(s)); swapping them crashes the game", setup)
	}
	if want["fx"] {
		// ability effects: edit the hero's Default cues to use this skin's effect assets
		base := hero + "001"
		// the Default cues, including those the game keeps in plugin folders
		// (Marvel/Plugins/<name>/Content/...), which a skin's cues can build on too
		baseRoot := filepath.Join(work, "base")
		if err := in.Retoc.ToLegacy(in.Paks, baseRoot, cuesFilter(base)); err != nil {
			log("  ! Could not read the Default skin's effects (%v)", err)
			baseRoot = ""
		}
		if baseRoot != "" {
			if n := applyEffects(planEffects(fromDir, baseRoot, base, log), baseRoot, stage, log); n > 0 {
				c := res.Counts["fx"]
				c[0] += n
				c[1] += n
				res.Counts["fx"] = c
				swapped += n
				log("  Changed %d of the hero's ability effect file(s). Other skins of this hero that use the Default effects show them too.", n)
			} else {
				log("  No ability effects to carry over for this skin")
			}
		}
	}
	var soundFiles []pakFile
	if want["sounds"] {
		// the sound tables (see soundswap.go); a recolor's own first, then its base skin's
		sources := []soundSource{{srcOut, src}}
		if from != src {
			sources = append(sources, soundSource{fromRoot, from})
		}
		n, tried := swapSounds(sources, dstOut, hero, dst, stage, log)
		// the game loads only the equipped skin's sound banks: the target's banks get the
		// source's sounds (soundbank.go)
		skins := []soundSkin{{src, skinEventNames(srcOut, hero, src)}}
		if from != src {
			skins = append(skins, soundSkin{from, skinEventNames(fromRoot, hero, from)})
		}
		soundFiles = swapBanks(in.Paks, in.Retoc.AES, dst, swapSoundsStem(res.Stem), skins, log)
		n += len(soundFiles)
		tried += len(soundFiles)
		res.Counts["sounds"] = [2]int{n, tried}
		swapped += n
		if tried == 0 {
			log("  No sounds of its own to carry over for this skin")
		}
	}
	var parts []string
	for _, cat := range []string{"model", "fx", "anims", "sounds"} {
		if !want[cat] {
			continue
		}
		c := res.Counts[cat]
		label := map[string]string{"model": "Model", "fx": "Effects", "anims": "Animations", "sounds": "Sounds"}[cat]
		if c[0] == 0 && cat == "sounds" {
			parts = append(parts, "Sounds: none of its own")
		} else if c[0] == 0 && cat != "model" {
			parts = append(parts, label+": not swappable (model only)")
		} else {
			parts = append(parts, fmt.Sprintf("%s: %d file(s)", label, c[0]))
		}
	}
	res.Summary = strings.Join(parts, " · ")
	if want["model"] && res.Counts["model"][0] == 0 {
		return res, errors.New("the models of these two skins don't fit together (different skeleton or layout)")
	}
	if swapped == 0 {
		return res, errors.New("nothing could be swapped for this pair")
	}
	log("  %s", res.Summary)
	err = packSwap(in, &res, stage, soundFiles, log)
	return res, err
}

// packSwap packs a swap's staged files into its mod (res.Stem) in in.OutDir, with the sound
// banks, if any, in a .pak of their own. It fills res.Files.
func packSwap(in BuildInput, res *BuildResult, stage string, soundFiles []pakFile, log Logger) error {
	if err := os.MkdirAll(in.OutDir, 0o755); err != nil {
		return err
	}
	for _, e := range []string{".utoc", ".ucas", ".pak"} {
		_ = os.Remove(filepath.Join(in.OutDir, res.Stem+e))
	}
	soundPak := filepath.Join(in.OutDir, swapSoundsStem(res.Stem)+".pak")
	_ = os.Remove(soundPak)
	if n := clearPlaceholders(stage); n > 0 {
		log("  Cleared %d unused placeholder reference(s) left by reading a repaired mod package", n)
	}
	log("  Packing…")
	if err := in.Retoc.ToZen(stage, filepath.Join(in.OutDir, res.Stem+".utoc")); err != nil {
		return err
	}
	if err := checkBuiltSwap(filepath.Join(in.OutDir, res.Stem+".utoc"), in.Known, log); err != nil {
		explainFailedCheck(in, filepath.Dir(filepath.Dir(stage)), stage, log)
		for _, e := range []string{".utoc", ".ucas", ".pak"} {
			_ = os.Remove(filepath.Join(in.OutDir, res.Stem+e))
		}
		return err
	}
	// retoc's .pak is the pre-September-2026 kind the game skips; write the current one
	if err := WriteCompanionPak(filepath.Join(in.OutDir, res.Stem+".pak"), in.Retoc.AES); err != nil {
		return err
	}
	// retoc stores everything uncompressed; Oodle brings a model swap from ~75 MB to ~25 MB
	log("  Compressing…")
	if before, after, err := compressContainer(filepath.Join(in.OutDir, res.Stem+".utoc")); err != nil {
		log("  ! Could not compress the mod (%v). It works the same, it just takes more space.", err)
	} else {
		log("  Compressed %s to %s", mb(before), mb(after))
	}
	for _, e := range []string{".utoc", ".ucas", ".pak"} {
		p := filepath.Join(in.OutDir, res.Stem+e)
		if _, err := os.Stat(p); err == nil {
			res.Files = append(res.Files, p)
		}
	}
	if len(res.Files) == 0 {
		return errors.New("packing finished but produced no files")
	}
	if len(soundFiles) > 0 {
		// sound banks can't go in the companion .pak (files there stop the game loading the
		// swap): they get a .pak of their own, which Project Galacta's loader reads
		b, err := buildPak(in.Retoc.AES, soundFiles)
		if err == nil {
			err = os.WriteFile(soundPak, b, 0o644)
		}
		if err != nil {
			log("  ! Could not write the sound banks (%v). The rest of the swap works without them.", err)
		} else {
			res.Files = append(res.Files, soundPak)
			log("  Sound banks play through Project Galacta's loader")
		}
	}
	return nil
}

// mapRel gives the target skin's path for a source asset: the same path with the skin ID
// swapped, or in the target's model folder when the two skins name it differently (Mesh/,
// Meshes/ or Meshs/). "" when the target has no such asset.
func mapRel(rel, src, dst string, dstAssets map[string]bool) string {
	c := strings.ReplaceAll(rel, src, dst)
	if dstAssets[c] {
		return c
	}
	for _, from := range meshDirs {
		if !strings.HasPrefix(c, from) {
			continue
		}
		for _, to := range meshDirs {
			if alt := to + c[len(from):]; to != from && dstAssets[alt] {
				return alt
			}
		}
	}
	return ""
}

func hasCategory(assets map[string]bool, cat string) bool {
	for r := range assets {
		if category(r) == cat {
			return true
		}
	}
	return false
}

// recolorBase finds the skin whose models a recolor skin uses: the skin its blueprint
// takes models from or inherits from (another skin's ChildBP, Default's only as a last
// resort, since every skin's blueprint mentions Default's).
func recolorBase(skinDir, hero, skin string) string {
	ua, err := os.ReadFile(filepath.Join(skinDir, skin+"_ChildBP.uasset"))
	if err != nil {
		return ""
	}
	names, err := parseNameMap(ua)
	if err != nil {
		return ""
	}
	mesh := regexp.MustCompile(`^/Game/Marvel/Characters/` + hero + `/(\d{7})/Mesh(?:es|s)?/SK_`)
	bp := regexp.MustCompile(`^/Game/Marvel/Characters/` + hero + `/(\d{7})/(\d{7})_ChildBP$`)
	meshes, bps := map[string]int{}, map[string]bool{}
	for _, n := range names {
		if m := mesh.FindStringSubmatch(n.s); m != nil && m[1] != skin {
			meshes[m[1]]++
		}
		if m := bp.FindStringSubmatch(n.s); m != nil && m[1] == m[2] && m[1] != skin {
			bps[m[1]] = true
		}
	}
	best := ""
	for id, n := range meshes {
		if best == "" || n > meshes[best] || n == meshes[best] && id < best {
			best = id
		}
	}
	if best != "" {
		return best
	}
	def := hero + "001"
	for id := range bps {
		if id != def && (best == "" || id < best) {
			best = id
		}
	}
	if best == "" && bps[def] {
		best = def
	}
	return best
}

// recolorMaterials maps the base skin's material packages to the recolor's, where the
// recolor has a material of the same name and folder.
func recolorMaterials(hero, recolor, base string, recolorAssets, baseAssets map[string]bool) map[string]string {
	out := map[string]string{}
	for r := range recolorAssets {
		if !strings.Contains(strings.ToLower(r), "materials/") {
			continue
		}
		br := strings.ReplaceAll(r, recolor, base)
		if br != r && baseAssets[br] {
			out["/Game/Marvel/Characters/"+hero+"/"+base+"/"+br] = "/Game/Marvel/Characters/" + hero + "/" + recolor + "/" + r
		}
	}
	return out
}

// retargetMaterials points an asset's imports of base-skin materials at the recolor's.
func retargetMaterials(ua, ue []byte, matMap map[string]string) ([]byte, []byte, error) {
	a, err := parseLegacy(ua, ue)
	if err != nil {
		return nil, nil, err
	}
	changed := false
	for i := range a.Imports {
		pkg, obj := a.ImportPath(i)
		to, ok := matMap[pkg]
		if !ok || obj != filepath.Base(pkg) || a.Imports[i].Outer >= 0 {
			continue
		}
		if err := a.Retarget(i, to, filepath.Base(to)); err != nil {
			return nil, nil, err
		}
		changed = true
	}
	if !changed {
		return ua, ue, nil
	}
	nu, ne := a.Bytes()
	return nu, ne, nil
}
