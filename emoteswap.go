package main

// Emote swaps: one emote of a hero played in place of another. A hero's emotes are
// animations in its Default folder, named by the emote's item ID and the body they move
// (Cloak & Dagger has two): Characters/1025/1025001/Animations/10250/Emotes/Emote_<item><body>
// with _MT (the montage the game plays, which carries the effects and sounds), _Lobby
// (the hero screen's version) and _Lobby_MT. A swap writes the played emote's files over
// the equipped emote's, each under the equipped one's name. Emote mods installed on the
// played emote are carried over the way skin swaps carry model mods.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

var (
	// heroes with more than one body keep each body's in a folder (Animations/10250/Emotes);
	// the others keep them in Animations/Emotes
	emoteFileRe = regexp.MustCompile(`^Marvel/Content/Marvel/Characters/(\d{4})/(\d{4})001/Animations/(?:(\d{5})/)?Emotes/Emote_(\d{10})(\d)(_Lobby)?(_MT)?\.uasset$`)
)

// emoteFile is one of a hero's emote animations.
type emoteFile struct {
	Path string // under Marvel/Content, without .uasset
	Item string // the emote's item ID, e.g. 9999001297
	Body string // the body it moves, e.g. 10250
	Kind string // "", "_MT", "_Lobby" or "_Lobby_MT"
}

func parseEmoteFile(p string) (emoteFile, bool) {
	m := emoteFileRe.FindStringSubmatch(p)
	if m != nil && m[3] == "" {
		m[3] = m[1] + m[5]
	}
	if m == nil || m[1] != m[2] || !strings.HasPrefix(m[3], m[1]) {
		return emoteFile{}, false
	}
	return emoteFile{strings.TrimSuffix(p, ".uasset"), m[4], m[3], m[6] + m[7]}, true
}

// heroEmotes groups a hero's emote files by emote.
func heroEmotes(files []string) map[string][]emoteFile {
	out := map[string][]emoteFile{}
	for _, p := range files {
		if f, ok := parseEmoteFile(p + ".uasset"); ok {
			out[f.Item] = append(out[f.Item], f)
		}
	}
	return out
}

// emotePairs matches each of the equipped emote's files with the played emote's file
// for the same body and kind; a hero-screen version the played emote lacks takes its
// in-match one.
func emotePairs(src, dst []emoteFile) [][2]emoteFile {
	have := map[string]emoteFile{}
	for _, f := range src {
		have[f.Body+f.Kind] = f
	}
	var out [][2]emoteFile
	for _, d := range dst {
		s, ok := have[d.Body+d.Kind]
		if !ok {
			s, ok = have[d.Body+strings.Replace(d.Kind, "_Lobby", "", 1)]
		}
		if ok {
			out = append(out, [2]emoteFile{s, d})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1].Path < out[j][1].Path })
	return out
}

// emoteChain lists the installed, enabled mods that change the played emote's animations.
// With list false it only looks at mods already listed (no retoc runs).
func emoteChain(mods []*Mod, r Retoc, src, hero string, list bool) []string {
	var out []string
	for _, m := range mods {
		if !m.Enabled || m.IsSwap || m.GalactaOff || m.utoc == "" {
			continue
		}
		var paths []string
		ok := false
		if list {
			paths, ok = modPaths(r, m.utoc)
		} else {
			listCache.Lock()
			paths, ok = listCache.m[cacheKey(m.utoc)]
			listCache.Unlock()
		}
		if !ok {
			continue
		}
		for _, p := range paths {
			if f, ok := parseEmoteFile(p); ok && f.Item == src && strings.HasPrefix(f.Body, hero) {
				out = append(out, m.utoc)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// emoteRowRe matches a hero's emote table's row names: emote IDs, some with a skin's
// variant (1025305208/001).
var emoteRowRe = regexp.MustCompile(`^\d{10}(/\d{3})?$`)

// errNotListed: an emote table (a skin's) that doesn't list both emotes, so has nothing to change.
var errNotListed = errors.New("it doesn't list both emotes")

// emoteRows finds where each row of an emote table's data starts: at its name (an FName
// of a row name) and running to the next row. Every row name must turn up exactly once.
func emoteRows(a *legacyAsset, data []byte) (map[string][2]int, error) {
	return tableRows(a, data, emoteRowRe, false)
}

// tableRows finds a DataTable's rows whose names match re: name -> [start, end) of the
// row's data in the table's export data. With partial, names that match but aren't rows
// (a value elsewhere in the table) are let be.
func tableRows(a *legacyAsset, data []byte, re *regexp.Regexp, partial bool) (map[string][2]int, error) {
	rowName := map[int32]string{}
	for i, n := range a.names {
		if re.MatchString(n) {
			rowName[int32(i)] = n
		}
	}
	if len(rowName) == 0 {
		return nil, errNotListed
	}
	le := binary.LittleEndian
	type start struct {
		at   int
		name string
	}
	var starts []start
	seen := map[string]bool{}
	for p := 0; p+10 <= len(data); p++ {
		n, ok := rowName[int32(le.Uint32(data[p:]))]
		if !ok || le.Uint32(data[p+4:]) != 0 || seen[n] {
			continue
		}
		// a row's data begins with its struct's property header, the same in every row
		if len(starts) > 0 && (p-starts[len(starts)-1].at < 40 || data[p+8] != data[starts[0].at+8]) {
			continue
		}
		seen[n] = true
		starts = append(starts, start{p, n})
	}
	if len(starts) != len(rowName) && !partial {
		return nil, fmt.Errorf("found %d of its %d rows", len(starts), len(rowName))
	}
	out := map[string][2]int{}
	for i, s := range starts {
		end := len(data)
		if i+1 < len(starts) {
			end = starts[i+1].at
		}
		out[s.name] = [2]int{s.at + 8, end}
	}
	return out, nil
}

// retableEmote gives the used emote's row of a hero's emote table the played emote's
// settings (which animations, whether it loops, its effects), so it lasts as long.
func retableEmote(a *legacyAsset, src, dst string) error {
	return editEmoteTable(a, []emoteEdit{{Src: src, Dst: dst}})
}

// emoteEdit is one emote swap's change to a hero's emote table: Dst's row becomes Src's,
// or, with Montage set (another hero's emote), an every-hero row playing that montage.
// With Seq set (MVP swaps), Dst's row stays as it is but every level sequence it names
// becomes Seq.
type emoteEdit struct {
	Src, Dst, Montage, Seq string
	Span                   []byte // MVP swaps: the played version's entry (sequence, level name, stage)
	// MVP rows a skin swap touches: {skin shown, skin equipped}, the equipped skin's
	// version of the MVP becomes the shown skin's
	Versions [][2]string
}

// editEmoteTable makes all of a hero's emote swaps' changes to one of its emote tables at
// once, each from the table as the game has it (so a swap that uses another's played emote
// still gets the original). Swaps whose rows the table lacks are left out.
func editEmoteTable(a *legacyAsset, edits []emoteEdit) error {
	if len(a.Exports) != 1 {
		return errors.New("not an emote table")
	}
	data := a.exportBytes(0)
	if len(data) < 4 {
		return errors.New("empty emote table")
	}
	rows, err := emoteRows(a, data)
	if err != nil {
		return err
	}
	type change struct {
		at  [2]int
		row []byte
	}
	var changes []change
	done := map[string]bool{}
	for _, e := range edits {
		d, ok := rows[e.Dst]
		if !ok || done[e.Dst] {
			continue
		}
		var row []byte
		if e.Seq != "" {
			row = seqRow(a, data[d[0]:d[1]], e.Seq, e.Span)
		} else if len(e.Versions) > 0 {
			if row = versionsRow(a, data[d[0]:d[1]], e.Versions); row == nil {
				continue
			}
		} else if e.Montage != "" {
			if row, err = crossRow(a, data, rows, e.Montage); err != nil {
				return err
			}
		} else if s, ok := rows[e.Src]; ok {
			row = data[s[0]:s[1]]
		} else {
			continue
		}
		done[e.Dst] = true
		changes = append(changes, change{d, row})
	}
	if len(changes) == 0 {
		return errNotListed
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].at[0] < changes[j].at[0] })
	var nd []byte
	at := 0
	for _, c := range changes {
		nd = append(append(nd, data[at:c.at[0]]...), c.row...)
		at = c.at[1]
	}
	nd = append(nd, data[at:]...)
	return a.SetExportData(0, nd)
}

// alsoOthers notes, in a log line, that a table carries the hero's other emote swaps too.
func alsoOthers(edits []emoteEdit) string {
	switch len(edits) {
	case 0:
		return ""
	case 1:
		return ", with your other emote swap on this hero"
	}
	return fmt.Sprintf(", with your %d other emote swaps on this hero", len(edits))
}

// alsoOtherMVPs is alsoOthers for MVP swaps: they all share one table, for every hero.
func alsoOtherMVPs(edits []emoteEdit) string {
	switch len(edits) {
	case 0:
		return ""
	case 1:
		return ", with your other MVP swap (" + emoteLabel(edits[0].Src) + " on " + emoteLabel(edits[0].Dst) + ")"
	}
	return fmt.Sprintf(", with your %d other MVP swaps", len(edits))
}

// patchEmoteTables changes each of the hero's emote tables (its skins' too) with edit and
// stages them. It returns how many it changed.
func patchEmoteTables(in BuildInput, input, work, stage, hero string, edit func(*legacyAsset) error, what string) int {
	var tf []string
	for _, sk := range in.HeroSkins {
		tf = append(tf, "/Characters/"+hero+"/"+sk+"/"+sk+"_EmoteResTable")
	}
	tables := 0
	tabOut := filepath.Join(work, "tables")
	if len(tf) == 0 || in.Retoc.ToLegacy(input, tabOut, tf...) != nil {
		return 0
	}
	_ = filepath.Walk(tabOut, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, "_EmoteResTable.uasset") {
			return nil
		}
		name := strings.TrimSuffix(filepath.Base(p), ".uasset")
		a, err := loadLegacy(p)
		if err == nil {
			err = edit(a)
		}
		if errors.Is(err, errNotListed) {
			return nil
		}
		if err != nil {
			in.Log("  ! %s: %v, skipped", name, err)
			return nil
		}
		rel, err := filepath.Rel(tabOut, p)
		if err != nil {
			return nil
		}
		ua, ue := a.Bytes()
		out := filepath.Join(stage, rel)
		if os.MkdirAll(filepath.Dir(out), 0o755) != nil || os.WriteFile(out, ua, 0o644) != nil ||
			os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644) != nil {
			return nil
		}
		in.Log("  Emote table: in %s, %s", name, what)
		tables++
		return nil
	})
	return tables
}

// softPath is a soft reference (package name, asset name) inside a row's data.
type softPath struct {
	at         int // offset in the row
	pkg, asset int32
}

// rowSoftPaths finds a row's soft references: two FNames, a package path and its asset,
// then an empty sub-path.
func rowSoftPaths(a *legacyAsset, row []byte) []softPath {
	le := binary.LittleEndian
	var out []softPath
	for i := 0; i+20 <= len(row); i++ {
		p, pn, o, on, sub := int32(le.Uint32(row[i:])), le.Uint32(row[i+4:]), int32(le.Uint32(row[i+8:])), le.Uint32(row[i+12:]), le.Uint32(row[i+16:])
		if pn != 0 || on != 0 || sub != 0 || p < 0 || o < 0 || int(p) >= len(a.names)+len(a.newNames) || int(o) >= len(a.names)+len(a.newNames) {
			continue
		}
		pkg, obj := a.Str(fname{p, 0}), a.Str(fname{o, 0})
		if strings.HasPrefix(pkg, "/") && path.Base(pkg) == obj {
			out = append(out, softPath{i, p, o})
		}
	}
	return out
}

// crossRetable makes the used emote's row play another hero's montage.
func crossRetable(a *legacyAsset, montagePkg, dst string) error {
	return editEmoteTable(a, []emoteEdit{{Dst: dst, Montage: montagePkg}})
}

// crossRow is a row that plays another hero's montage, the way the table's every-hero
// emotes do: those rows name one montage, made on a generic body, which the game fits onto
// this hero as it plays (some name a montage made on the hero instead). It is such a row
// with the other hero's montage in place of the generic one.
func crossRow(a *legacyAsset, data []byte, rows map[string][2]int, montagePkg string) ([]byte, error) {
	// a row of an every-hero emote whose montage is made on the generic body (9999000);
	// the soft paths after it hide the hero's weapons while it plays. Not one with its own
	// retargeter (a rig made for that emote).
	var tmpl []byte
	var tsp softPath
	names := make([]string, 0, len(rows))
	for n := range rows {
		names = append(names, n)
	}
	sort.Strings(names)
rows:
	for _, n := range names {
		r := rows[n]
		row := data[r[0]:r[1]]
		sp := rowSoftPaths(a, row)
		if len(sp) == 0 || !strings.HasPrefix(a.Str(fname{sp[0].pkg, 0}), "/Game/Marvel/Characters/9999/9999000/Animations/") {
			continue
		}
		for _, p := range sp {
			if strings.Contains(a.Str(fname{p.pkg, 0}), "/Rig/") {
				continue rows
			}
		}
		tmpl, tsp = row, sp[0]
		break
	}
	if tmpl == nil {
		return nil, errors.New("this hero has no every-hero emote to model it on")
	}
	row := append([]byte{}, tmpl...)
	le := binary.LittleEndian
	pk, as := a.Name(montagePkg), a.Name(path.Base(montagePkg))
	le.PutUint32(row[tsp.at:], uint32(pk.Idx))
	le.PutUint32(row[tsp.at+4:], uint32(pk.Num))
	le.PutUint32(row[tsp.at+8:], uint32(as.Idx))
	le.PutUint32(row[tsp.at+12:], uint32(as.Num))
	return row, nil
}

// fitSkeletons stages the skeletons the montages are made for, set to keep each body's own
// bone lengths (skeletonfit.go). It returns how many it staged.
// nameFilter is a retoc filter that finds a package whatever the case of its folders:
// references don't always spell a folder the way the game's files do (a sequence names
// Animations/MVP/MVP_1033504308, the file is in Animations/Mvp), and retoc's filters
// match case. It can find same-named packages elsewhere too: isPackage tells them apart.
func nameFilter(pkg string) string { return "/" + path.Base(pkg) + "." }

// isPackage says whether a file extracted under dir is one of pkgs (/Game/… paths),
// whatever the case.
func isPackage(dir, file string, pkgs []string) bool {
	rel, err := filepath.Rel(dir, file)
	if err != nil {
		return false
	}
	f := "/" + strings.ToLower(filepath.ToSlash(strings.TrimSuffix(rel, filepath.Ext(rel))))
	for _, p := range pkgs {
		if strings.HasSuffix(f, strings.ToLower(strings.TrimPrefix(p, "/Game"))) {
			return true
		}
	}
	return false
}

func fitSkeletons(in BuildInput, work, stage string, montages []string) int {
	var filters []string
	for _, m := range montages {
		filters = append(filters, nameFilter(m))
	}
	monOut := filepath.Join(work, "montages")
	if len(filters) == 0 || in.Retoc.ToLegacy(in.Paks, monOut, filters...) != nil {
		in.Log("  ! Could not read the animations' skeletons: bodies may look stretched")
		return 0
	}
	skels := map[string]bool{}
	_ = filepath.Walk(monOut, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".uasset") || !isPackage(monOut, p, montages) {
			return nil
		}
		if a, err := loadLegacy(p); err == nil {
			for i := range a.Imports {
				if pk, _ := a.ImportPath(i); strings.HasSuffix(pk, "_Skeleton") && strings.HasPrefix(pk, "/Game/") {
					skels[pk] = true
				}
			}
		}
		return nil
	})
	filters = filters[:0]
	var skelList []string
	for pk := range skels {
		filters = append(filters, nameFilter(pk))
		skelList = append(skelList, pk)
	}
	sort.Strings(filters)
	skOut := filepath.Join(work, "skeletons")
	if len(filters) == 0 || in.Retoc.ToLegacy(in.Paks, skOut, filters...) != nil {
		in.Log("  ! Could not read the animations' skeletons: bodies may look stretched")
		return 0
	}
	n := 0
	_ = filepath.Walk(skOut, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, "_Skeleton.uasset") || !isPackage(skOut, p, skelList) {
			return nil
		}
		name := strings.TrimSuffix(filepath.Base(p), ".uasset")
		a, err := loadLegacy(p)
		var bones int
		if err == nil {
			bones, err = fitSkeletonTo(a, name, in.Swap.Fit == "anim")
		}
		if err != nil {
			in.Log("  ! %s: %v, left as it is", name, err)
			return nil
		}
		rel, err := filepath.Rel(skOut, p)
		if err != nil || bones == 0 {
			return nil
		}
		ua, ue := a.Bytes()
		out := filepath.Join(stage, rel)
		if os.MkdirAll(filepath.Dir(out), 0o755) != nil || os.WriteFile(out, ua, 0o644) != nil ||
			os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644) != nil {
			return nil
		}
		if in.Swap.Fit == "anim" {
			in.Log("  Proportions: %s follows the animation's build, with each body's own face (%d bones)", name, bones)
		} else {
			in.Log("  Proportions: %s keeps each body's own build and face in other bodies' animations (%d bones)", name, bones)
		}
		n++
		return nil
	})
	return n
}

// seqRow is a copy of an MVP row whose every version plays another MVP: each entry's
// level sequence, level name and stage (the level it plays in, with its own lights,
// backdrop and colour grading) become span's, one entry of the played MVP's row. The row
// keeps its own MVP's ID, name and skins, which the game checks. Without span (or for an
// entry laid out otherwise) only the level sequence is changed, to seq.
func seqRow(a *legacyAsset, row []byte, seq string, span []byte) []byte {
	le := binary.LittleEndian
	pk, as := a.Name(seq), a.Name(path.Base(seq))
	ends := map[int]int{} // a whole entry's level sequence -> the entry's end
	if len(span) > 0 {
		for _, e := range mvpEntries(a, row) {
			ends[e.at] = e.end
		}
	}
	var out []byte
	prev := 0
	for _, sp := range rowSoftPaths(a, row) {
		if sp.at < prev || !strings.HasPrefix(path.Base(a.Str(fname{sp.pkg, 0})), "LS_") {
			continue
		}
		out = append(out, row[prev:sp.at]...)
		if end, ok := ends[sp.at]; ok {
			out = append(out, span...)
			prev = end
			continue
		}
		out = le.AppendUint32(out, uint32(pk.Idx))
		out = le.AppendUint32(out, uint32(pk.Num))
		out = le.AppendUint32(out, uint32(as.Idx))
		out = le.AppendUint32(out, uint32(as.Num))
		prev = sp.at + 16
	}
	return append(out, row[prev:]...)
}

// versionsRow is a copy of an MVP row where each pair's equipped skin plays the shown
// skin's version of the MVP (its sequence, level name and stage), or nil when the row has
// no versions for those skins.
func versionsRow(a *legacyAsset, row []byte, pairs [][2]string) []byte {
	cur, changed := row, false
	for _, p := range pairs {
		var s, d *mvpEntry
		ents := mvpEntries(a, cur)
		for i := range ents {
			switch ents[i].skin {
			case p[0]:
				s = &ents[i]
			case p[1]:
				d = &ents[i]
			}
		}
		if s == nil || d == nil || string(cur[s.at:s.end]) == string(cur[d.at:d.end]) {
			continue
		}
		span := append([]byte{}, cur[s.at:s.end]...)
		cur = append(append(append([]byte{}, cur[:d.at]...), span...), cur[d.end:]...)
		changed = true
	}
	if !changed {
		return nil
	}
	return cur
}

// mvpEntry is one version of an MVP in its row: the skin it is for, its level sequence,
// and the bytes [at, end) that hold the sequence, its level's name ("00_mvp", or
// "mvp_<id>" for an MVP with a stage of its own) and that level.
type mvpEntry struct {
	skin, seq, stage string
	at, end          int
}

func mvpEntries(a *legacyAsset, row []byte) []mvpEntry {
	le := binary.LittleEndian
	var out []mvpEntry
	for _, sp := range rowSoftPaths(a, row) {
		seq := a.Str(fname{sp.pkg, 0})
		p := sp.at + 20
		if !strings.HasPrefix(path.Base(seq), "LS_") || p+4 > len(row) {
			continue
		}
		l := int(int32(le.Uint32(row[p:])))
		q := p + 4 + l
		if l < 1 || l > 128 || q+20 > len(row) || row[q-1] != 0 || le.Uint32(row[q+16:]) != 0 {
			continue
		}
		// the stage: a level's path (its FName may carry a number: MVP + _1048304309), or None
		st := a.Str(fname{int32(le.Uint32(row[q:])), int32(le.Uint32(row[q+4:]))})
		if st != "None" && !strings.HasPrefix(st, "/Game/") {
			continue
		}
		out = append(out, mvpEntry{entrySkin(row, sp.at), seq, st, sp.at, q + 20})
	}
	return out
}

// emoteMontage is the package of an emote's in-match montage (its first body's), from a
// hero's emote files.
func emoteMontage(files []string, id string) string {
	var mt string
	for _, f := range heroEmotes(files)[id] {
		if f.Kind == "_MT" && (mt == "" || f.Path < mt) {
			mt = f.Path
		}
	}
	if mt == "" {
		return ""
	}
	return relPackage(mt + ".uasset")
}

// buildCrossEmote builds a swap that plays another hero's emote (experimental): no
// animation files are copied, the used emote's rows name the other hero's montage.
func buildCrossEmote(in BuildInput, res BuildResult) (BuildResult, error) {
	src, dst, log := in.Swap.Src, in.Swap.Dst, in.Log
	hero := in.Swap.EmoteHero()
	pkg := emoteMontage(in.SrcEmoteFiles, src)
	if pkg == "" {
		return res, fmt.Errorf("%s has no animation to play", emoteLabel(src))
	}
	log("  Experimental: another hero's emote, fitted to this one by the game's own retargeting (the way it fits emotes every hero has)")
	work := filepath.Join(in.WorkDir, "emote-"+src+"-"+dst)
	_ = os.RemoveAll(work)
	defer os.RemoveAll(work)
	stage := filepath.Join(work, "stage", res.Stem)
	edits := append(append([]emoteEdit{}, in.EmoteEdits...), emoteEdit{Src: src, Dst: dst, Montage: pkg})
	tables := patchEmoteTables(in, in.Paks, work, stage, hero, func(a *legacyAsset) error { return editEmoteTable(a, edits) },
		fmt.Sprintf("%s now plays %s%s", emoteLabel(dst), path.Base(pkg), alsoOthers(in.EmoteEdits)))
	if tables == 0 {
		return res, errors.New("the hero's emote table could not be changed")
	}
	// the hero screen (Customize) doesn't go by the table: it plays the used emote's own
	// hero-screen montage, so that one becomes the other hero's
	lobby := crossLobby(in, work, stage, src, dst)
	// the animation would carry its hero's bone lengths: both skeletons keep each body's own
	montages := []string{pkg}
	for _, f := range heroEmotes(in.EmoteFiles)[dst] {
		if f.Kind == "_MT" || len(lobby) > 0 && f.Kind == "_Lobby_MT" {
			if p := relPackage(f.Path + ".uasset"); p != "" {
				montages = append(montages, p)
			}
		}
	}
	montages = append(montages, lobby...)
	fitted := fitSkeletons(in, work, stage, montages)
	if dd := emoteDetails(in.Retoc, in.Paks, work, in.EmoteFiles, map[string]bool{dst: true}); dd[dst].Secs > 0 && !dd[dst].Loops {
		log("  Note: in game it lasts as long as %s does (about %.1f s): the game's servers end it then. To keep it going, use an emote that loops.", emoteLabel(dst), dd[dst].Secs)
	}
	res.Counts["emote"] = [2]int{tables, tables}
	res.Summary = fmt.Sprintf("Emote (experimental): %s's emote in %d table(s), %d skeleton(s) fitted", heroLabel(src[:4]), tables, fitted)
	log("  %s", res.Summary)
	err := packSwap(in, &res, stage, nil, log)
	return res, err
}

// crossEmoteFormat marks another hero's emote swaps built the current way (their
// hero-screen montage too); older ones ask for a rebuild.
const crossEmoteFormat = "|xemote-2"

// crossEmote says whether an emote swap plays another hero's emote.
func crossEmote(sw Swap) bool {
	h := sw.EmoteHero()
	return sw.Kind == "emote" && len(sw.Src) == 10 && sw.Src[:4] != h && sw.Src[:4] != "9999"
}

// crossLobby writes the played emote's hero-screen montage under the used emote's
// hero-screen names (each body's), for the Customize screen. It returns the played
// montages it used (for their skeletons), none when the played emote has no hero-screen
// version.
func crossLobby(in BuildInput, work, stage, src, dst string) []string {
	var from string
	for _, f := range heroEmotes(in.SrcEmoteFiles)[src] {
		if f.Kind == "_Lobby_MT" && (from == "" || f.Path < from) {
			from = f.Path
		}
	}
	var to []emoteFile
	for _, f := range heroEmotes(in.EmoteFiles)[dst] {
		if f.Kind == "_Lobby_MT" {
			to = append(to, f)
		}
	}
	fromPkg := relPackage(from + ".uasset")
	if from == "" || fromPkg == "" || len(to) == 0 {
		return nil
	}
	out := filepath.Join(work, "lobby")
	if err := in.Retoc.ToLegacy(in.Paks, out, nameFilter(fromPkg)); err != nil {
		in.Log("  ! Could not read %s's hero-screen version (%v): Customize shows the old emote", emoteLabel(src), err)
		return nil
	}
	n := 0
	for _, d := range to {
		a, err := loadLegacy(filepath.Join(out, filepath.FromSlash(from)+".uasset"))
		pkg := relPackage(d.Path + ".uasset")
		if err != nil || pkg == "" {
			in.Log("  ! %s: could not be read for the hero screen", path.Base(from))
			return nil
		}
		a.SetPackageName(pkg)
		if !a.RenameName(path.Base(from), path.Base(d.Path)) {
			in.Log("  ! %s: its name is not where expected; Customize shows the old emote", path.Base(from))
			return nil
		}
		ua, ue := a.Bytes()
		f := filepath.Join(stage, filepath.FromSlash(d.Path)+".uasset")
		if os.MkdirAll(filepath.Dir(f), 0o755) != nil || os.WriteFile(f, ua, 0o644) != nil ||
			os.WriteFile(strings.TrimSuffix(f, ".uasset")+".uexp", ue, 0o644) != nil {
			in.Log("  ! %s: could not be written", path.Base(d.Path))
			continue
		}
		in.Log("  Customize screen: %s now plays %s", path.Base(d.Path), path.Base(from))
		n++
	}
	if n == 0 {
		return nil
	}
	return []string{fromPkg}
}

// BuildEmoteSwap builds the mod that plays emote Src when emote Dst is used.
func BuildEmoteSwap(in BuildInput) (BuildResult, error) {
	sw := in.Swap
	log := in.Log
	src, dst := sw.Src, sw.Dst
	res := BuildResult{Stem: emoteStem(src, dst, in.Swap.EmoteHero()), Counts: map[string][2]int{}}
	if len(src) != 10 || len(dst) != 10 || src == dst {
		return res, errors.New("pick two different emotes")
	}
	hero := in.Swap.EmoteHero()
	if len(hero) != 4 {
		return res, errors.New("no hero for this emote swap")
	}
	if src[:4] != hero && src[:4] != "9999" {
		return buildCrossEmote(in, res)
	}
	emotes := heroEmotes(in.EmoteFiles)
	if len(emotes[dst]) == 0 {
		return res, fmt.Errorf("%s has no animations of its own for this hero", emoteLabel(dst))
	}
	if len(emotes[src]) == 0 {
		return res, fmt.Errorf("%s has no animations of its own for this hero", emoteLabel(src))
	}
	pairs := emotePairs(emotes[src], emotes[dst])
	if len(pairs) == 0 {
		return res, errors.New("the two emotes move different bodies")
	}
	work := filepath.Join(in.WorkDir, "emote-"+src+"-"+dst)
	_ = os.RemoveAll(work)
	defer os.RemoveAll(work)

	input := in.Paks
	if len(in.ChainMods) > 0 {
		var names []string
		for _, m := range in.ChainMods {
			names = append(names, strings.TrimSuffix(filepath.Base(m), filepath.Ext(m)))
		}
		log("  Using your installed mod(s) on %s: %s", emoteLabel(src), strings.Join(names, ", "))
		d, cleanup, err := stackDir(in.Paks, work, "stack", in.ChainMods, log)
		if err != nil {
			log("  ! Could not combine with the installed mods (%v). Using the game's emote.", err)
		} else {
			defer cleanup()
			input = d
		}
	}
	log("  Reading %s…", emoteLabel(src))
	var filters []string
	seen := map[string]bool{}
	for _, p := range pairs {
		f := path.Dir(strings.TrimPrefix(p[0].Path, "Marvel/Content")) + "/Emote_" + src
		if !seen[f] {
			seen[f] = true
			filters = append(filters, f)
		}
	}
	srcOut := filepath.Join(work, "src")
	if err := in.Retoc.ToLegacy(input, srcOut, filters...); err != nil {
		return res, fmt.Errorf("could not read %s: %w", emoteLabel(src), err)
	}
	stage := filepath.Join(work, "stage", res.Stem)
	n := 0
	for _, p := range pairs {
		s, d := p[0], p[1]
		a, err := loadLegacy(filepath.Join(srcOut, filepath.FromSlash(s.Path)+".uasset"))
		if err != nil {
			log("  ! %s: %v, skipped", path.Base(s.Path), err)
			continue
		}
		pkg := relPackage(d.Path + ".uasset")
		if pkg == "" {
			continue
		}
		a.SetPackageName(pkg)
		if !a.RenameName(path.Base(s.Path), path.Base(d.Path)) {
			log("  ! %s: its name is not where expected, skipped", path.Base(s.Path))
			continue
		}
		ua, ue := a.Bytes()
		out := filepath.Join(stage, filepath.FromSlash(d.Path)+".uasset")
		if os.MkdirAll(filepath.Dir(out), 0o755) != nil || os.WriteFile(out, ua, 0o644) != nil ||
			os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644) != nil {
			log("  ! %s: could not write it, skipped", path.Base(d.Path))
			continue
		}
		if ub, err := os.ReadFile(filepath.Join(srcOut, filepath.FromSlash(s.Path)+".ubulk")); err == nil {
			_ = os.WriteFile(strings.TrimSuffix(out, ".uasset")+".ubulk", ub, 0o644)
		}
		log("  Emote: %s now plays %s", path.Base(d.Path), path.Base(s.Path))
		n++
	}
	res.Counts["emote"] = [2]int{n, len(pairs)}
	if n == 0 {
		return res, errors.New("none of the emote's animations could be carried over")
	}
	// the hero's emote tables say how each emote plays (some loop, others stop
	// after a few seconds): the used emote's row takes the played emote's
	edits := append(append([]emoteEdit{}, in.EmoteEdits...), emoteEdit{Src: src, Dst: dst})
	tables := patchEmoteTables(in, input, work, stage, hero, func(a *legacyAsset) error { return editEmoteTable(a, edits) },
		fmt.Sprintf("%s now plays like %s (length, looping)%s", emoteLabel(dst), emoteLabel(src), alsoOthers(in.EmoteEdits)))
	if tables == 0 {
		log("  ! The hero's emote table could not be changed: the emote may stop after its own length")
	}
	// how long it lasts is up to the game's servers, which play the used emote as it is
	if dd := emoteDetails(in.Retoc, in.Paks, work, in.EmoteFiles, map[string]bool{dst: true, src: true}); dd[dst].Secs > 0 && !dd[dst].Loops {
		log("  Note: in game it lasts as long as %s does (about %.1f s): the game's servers end it then. To keep it going, use an emote that loops.", emoteLabel(dst), dd[dst].Secs)
	}
	res.Summary = fmt.Sprintf("Emote: %d of %d animation(s)", n, len(pairs))
	log("  %s", res.Summary)
	err := packSwap(in, &res, stage, nil, log)
	return res, err
}

// emoteDetail is how an emote plays, read from its montages.
type emoteDetail struct {
	Loops bool    `json:"loops"` // it has a Loop section: it keeps going until the player moves
	Secs  float64 `json:"secs"`  // the length of one play (0 when it couldn't be read)
}

// montageDetail reads a montage's sections and length. Cooked montages carry no property
// names, so the length is the time value they repeat most (sequence length, segment
// lengths and end times all hold it); times are whole frames at 30 fps.
func montageDetail(a *legacyAsset) emoteDetail {
	var d emoteDetail
	for _, n := range a.names {
		if n == "Loop" {
			d.Loops = true
		}
	}
	le := binary.LittleEndian
	count := map[float32]int{}
	for _, e := range a.Exports {
		if !strings.HasSuffix(a.Str(e.Name), "_MT") {
			continue
		}
		data := a.exportData(e)
		for i := 0; i+4 <= len(data); i++ {
			f := math.Float32frombits(le.Uint32(data[i:]))
			if f > 0.5 && f < 600 && f != 1 && math.Abs(float64(f)*30-math.Round(float64(f)*30)) < 1e-3 {
				count[f]++
			}
		}
	}
	best := 0
	for f, n := range count {
		if n > best || n == best && float64(f) > d.Secs {
			best, d.Secs = n, float64(f)
		}
	}
	if best < 3 {
		d.Secs = 0
	}
	d.Secs = math.Round(d.Secs*10) / 10
	return d
}

// emoteDetails reads how each of these emotes plays (from the game's montages).
func emoteDetails(r Retoc, paks, work string, files []string, ids map[string]bool) map[string]emoteDetail {
	var filters []string
	for _, f := range files {
		if ef, ok := parseEmoteFile(f + ".uasset"); ok && ef.Kind == "_MT" && (ids == nil || ids[ef.Item]) {
			filters = append(filters, strings.TrimPrefix(f, "Marvel/Content")+".")
		}
	}
	out := map[string]emoteDetail{}
	if len(filters) == 0 {
		return out
	}
	if os.MkdirAll(work, 0o755) != nil {
		return out
	}
	dir, err := os.MkdirTemp(work, "emote-details-")
	if err != nil {
		return out
	}
	defer os.RemoveAll(dir)
	if r.ToLegacy(paks, dir, filters...) != nil {
		return out
	}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, "_MT.uasset") {
			return nil
		}
		sp := filepath.ToSlash(p)
		k := strings.Index(sp, "Marvel/Content/")
		if k < 0 {
			return nil
		}
		ef, ok := parseEmoteFile(sp[k:])
		if !ok {
			return nil
		}
		a, err := loadLegacy(p)
		if err != nil {
			return nil
		}
		d := montageDetail(a)
		o := out[ef.Item]
		o.Loops = o.Loops || d.Loops
		o.Secs = math.Max(o.Secs, d.Secs)
		out[ef.Item] = o
		return nil
	})
	return out
}

var emoteDetailCache = struct {
	sync.Mutex
	m       map[string]map[string]emoteDetail // game fingerprint|hero -> emote -> detail
	running map[string]bool
}{m: map[string]map[string]emoteDetail{}, running: map[string]bool{}}

// heroEmoteDetails returns a hero's emote details, reading them in the background the
// first time (nil until they're ready).
func heroEmoteDetails(paks, hero string, files []string) map[string]emoteDetail {
	key := gameFingerprint(paks) + "|" + hero
	emoteDetailCache.Lock()
	defer emoteDetailCache.Unlock()
	if d, ok := emoteDetailCache.m[key]; ok {
		return d
	}
	if !emoteDetailCache.running[key] {
		emoteDetailCache.running[key] = true
		go func() {
			defer func() { recover() }()
			d := emoteDetails(retoc(), paks, workDir(paks), files, nil)
			_ = os.Remove(workDir(paks)) // only removed when empty
			emoteDetailCache.Lock()
			emoteDetailCache.m[key] = d
			delete(emoteDetailCache.running, key)
			emoteDetailCache.Unlock()
		}()
	}
	return nil
}

// emoteLabel names an emote for log lines.
func emoteLabel(id string) string {
	if n, ok := nameOf(id); ok {
		return n + " " + id
	}
	return id
}
