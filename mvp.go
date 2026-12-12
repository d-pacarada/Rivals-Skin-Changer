package main

// MVP swaps: play one MVP animation when another is equipped. The game finds an MVP's
// level sequence (LS_<id>_MVP, with its own lights, effects, props and camera) in one data
// table for every hero, UIHeroMVPTable: a row per MVP item ID, holding the sequence for
// each skin that has its own version. A swap makes every sequence of the equipped MVP's
// row the played MVP's (copying the whole row shows nothing: the row's IDs and skins
// must stay the equipped MVP's). The table is one file for all heroes, so every MVP swap's mod carries
// every MVP swap's change (whichever mod the game reads it from).
//
// Another hero's MVP plays that hero's animations on this hero (experimental, as for
// emotes): both heroes' skeletons are set to keep each body's own build (skeletonfit.go).

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const mvpTableFilter = "/Marvel/Data/DataTable/UI/HeroSkin/UIHeroMVPTable."

// MVPInfo is an MVP for the app's lists.
type MVPInfo struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Skins int    `json:"skins"` // skins with their own version of it
}

// mvpRow is what an MVP's table row plays: its level sequences (first: the main one),
// and which skin has which version of it (skin ID -> sequence).
type mvpRow struct {
	seqs  []string
	skins map[string]string
}

// An MVP's item ID is the skin it comes with plus three digits (Psylocke's 1048304309
// comes with skin 1048304); every hero's Default MVP is <hero>001301, with a version
// for nearly every skin.
func mvpDefault(hero string) string { return hero + "001301" }

// entrySkin is the skin a row's sequence is for: the string just before its soft path
// ("1048311", or "ps1048503").
func entrySkin(row []byte, at int) string {
	for _, l := range []int{7, 9} {
		st := at - 4 - (l + 1)
		if st < 0 || int(int32(binary.LittleEndian.Uint32(row[st:]))) != l+1 || row[at-1] != 0 {
			continue
		}
		v := strings.TrimPrefix(string(row[st+4:at-1]), "ps")
		if skinIDRe.MatchString(v) && len(v) == 7 {
			return v
		}
	}
	return ""
}

// lsSkin is the skin a level sequence was made for (LS_1048304301_MVP: 1048304).
func lsSkin(seq string) string {
	b := path.Base(seq)
	if len(b) >= 10 && strings.HasPrefix(b, "LS_") && skinIDRe.MatchString(b[3:10]) {
		return b[3:10]
	}
	return ""
}

// skinMVPs lists the MVPs that come with a skin: the ones made for it, or for the skin it
// is a version of (base, a recolor's skin, or the one whose Default MVP it shares).
func skinMVPs(rows map[string]mvpRow, skin, base string) []string {
	if len(skin) != 7 {
		return nil
	}
	hero := skin[:4]
	fam := []string{skin}
	if base != "" {
		fam = append(fam, base)
	}
	if f := lsSkin(rows[mvpDefault(hero)].skins[skin]); f != "" && f != hero+"001" {
		fam = append(fam, f)
	}
	var out []string
	for id := range rows {
		if id != mvpDefault(hero) && len(id) == 10 && contains(fam, id[:7]) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// mvpTableEdits is what the MVP table gets: each MVP swap's equipped MVP plays the played
// one (a skin swap's skin's version of it, when it has one, on its stage), and in the
// other rows each skin swap's equipped skin plays the shown skin's version (Storm's Default
// MVP as Marvel Tokon plays it). It also returns the last MVP swap's stage.
func mvpTableEdits(a *legacyAsset, data []byte, at map[string][2]int, rows map[string]mvpRow, swaps []emoteEdit, shown map[string][]string, pairs [][2]string) ([]emoteEdit, string) {
	var edits []emoteEdit
	level := ""
	taken := map[string]bool{}
	for _, e := range swaps {
		if _, ok := at[e.Src]; !ok {
			continue
		}
		sh := shown[e.Dst[:4]]
		row := data[at[e.Src][0]:at[e.Src][1]]
		ent, ok := mvpVersion(mvpEntries(a, row), sh)
		if ok {
			edits = append(edits, emoteEdit{Src: e.Src, Dst: e.Dst, Seq: ent.seq, Span: append([]byte{}, row[ent.at:ent.end]...)})
			level = ent.stage
		} else if q := mvpSeq(rows[e.Src], sh); q != "" {
			edits = append(edits, emoteEdit{Src: e.Src, Dst: e.Dst, Seq: q})
			level = ""
		}
		taken[e.Dst] = true
	}
	var ids []string
	for id := range at {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if taken[id] {
			continue
		}
		var vs [][2]string
		for _, p := range pairs {
			if p[1][:4] == id[:4] {
				vs = append(vs, p)
			}
		}
		if len(vs) > 0 && versionsRow(a, data[at[id][0]:at[id][1]], vs) != nil {
			edits = append(edits, emoteEdit{Src: id, Dst: id, Versions: vs})
		}
	}
	return edits, level
}

// logVersions tells which MVPs play a skin swap's skin's version.
func logVersions(edits []emoteEdit, log Logger) {
	for _, e := range edits {
		for _, p := range e.Versions {
			log("  %s with %s: plays %s's version", emoteLabel(e.Dst), skinLabel(p[1]), skinLabel(p[0]))
		}
	}
}

// mvpVersion picks the version of an MVP to play: a shown skin's own, else its first.
func mvpVersion(ents []mvpEntry, shown []string) (mvpEntry, bool) {
	for _, s := range shown {
		for _, e := range ents {
			if e.skin == s {
				return e, true
			}
		}
	}
	if len(ents) == 0 {
		return mvpEntry{}, false
	}
	return ents[0], true
}

// mvpSeq is the sequence an MVP plays for the skins shown (skin swaps): a shown skin's own
// version of it when there is one, else its main one.
func mvpSeq(r mvpRow, shown []string) string {
	for _, s := range shown {
		if q := r.skins[s]; q != "" {
			return q
		}
	}
	if len(r.seqs) > 0 {
		return r.seqs[0]
	}
	return ""
}

var mvpCache struct {
	sync.Mutex
	fp   string
	rows map[string]mvpRow
}

// readMVPTable extracts the game's MVP table to dir and loads it.
func readMVPTable(r Retoc, paks, dir string) (*legacyAsset, string, error) {
	if err := r.ToLegacy(paks, dir, mvpTableFilter); err != nil {
		return nil, "", err
	}
	var file string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.EqualFold(filepath.Base(p), "UIHeroMVPTable.uasset") {
			file = p
		}
		return nil
	})
	if file == "" {
		return nil, "", errors.New("the game's MVP table was not found")
	}
	a, err := loadLegacy(file)
	return a, file, err
}

// mvpRows reads the table's rows: each MVP's level sequences.
func mvpRows(a *legacyAsset) (map[string]mvpRow, error) {
	if len(a.Exports) != 1 {
		return nil, errors.New("not the MVP table")
	}
	data := a.exportBytes(0)
	rows, err := emoteRows(a, data)
	if err != nil {
		return nil, err
	}
	out := map[string]mvpRow{}
	for id, r := range rows {
		row := mvpRow{skins: map[string]string{}}
		b := data[r[0]:r[1]]
		for _, sp := range rowSoftPaths(a, b) {
			p := a.Str(fname{sp.pkg, 0})
			if !strings.HasPrefix(path.Base(p), "LS_") {
				continue
			}
			if !contains(row.seqs, p) {
				row.seqs = append(row.seqs, p)
			}
			if k := entrySkin(b, sp.at); k != "" && row.skins[k] == "" {
				row.skins[k] = p
			}
		}
		out[id] = row
	}
	return out, nil
}

// mvpCacheFile keeps the game's MVP list between runs (one per game version).
func mvpCacheFile(fp string) string {
	return filepath.Join(dataDir, "cache", "mvps-v1-"+fp+".json")
}

type mvpCached struct {
	Seqs  []string          `json:"seqs"`
	Skins map[string]string `json:"skins,omitempty"`
}

// gameMVPs lists the game's MVPs (cached per game version, in memory and on disk).
func gameMVPs(r Retoc, paks, work string) (map[string]mvpRow, error) {
	fp := gameFingerprint(paks)
	mvpCache.Lock()
	defer mvpCache.Unlock()
	if mvpCache.rows != nil && mvpCache.fp == fp {
		return mvpCache.rows, nil
	}
	if b, err := os.ReadFile(mvpCacheFile(fp)); err == nil {
		var c map[string]mvpCached
		if json.Unmarshal(b, &c) == nil && len(c) > 0 {
			rows := map[string]mvpRow{}
			for id, x := range c {
				if x.Skins == nil {
					x.Skins = map[string]string{}
				}
				rows[id] = mvpRow{seqs: x.Seqs, skins: x.Skins}
			}
			mvpCache.fp, mvpCache.rows = fp, rows
			return rows, nil
		}
	}
	dir, err := os.MkdirTemp(work, "mvps-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	a, _, err := readMVPTable(r, paks, dir)
	if err != nil {
		return nil, err
	}
	rows, err := mvpRows(a)
	if err != nil {
		return nil, err
	}
	mvpCache.fp, mvpCache.rows = fp, rows
	c := map[string]mvpCached{}
	for id, x := range rows {
		c[id] = mvpCached{x.seqs, x.skins}
	}
	if b, err := json.Marshal(c); err == nil && os.MkdirAll(filepath.Dir(mvpCacheFile(fp)), 0o755) == nil {
		_ = os.WriteFile(mvpCacheFile(fp), b, 0o644)
	}
	return rows, nil
}

// mvpLists groups the MVPs by hero, with their names.
func mvpLists(rows map[string]mvpRow, name func(string) string) map[string][]MVPInfo {
	out := map[string][]MVPInfo{}
	for id, r := range rows {
		out[id[:4]] = append(out[id[:4]], MVPInfo{ID: id, Name: name(id), Skins: len(r.seqs)})
	}
	for h := range out {
		sort.Slice(out[h], func(i, j int) bool { return out[h][i].ID < out[h][j].ID })
	}
	return out
}

// BuildMVPSwap builds the mod that plays MVP Src when MVP Dst is equipped.
func BuildMVPSwap(in BuildInput) (BuildResult, error) {
	src, dst, log := in.Swap.Src, in.Swap.Dst, in.Log
	res := BuildResult{Stem: mvpStem(src, dst), Counts: map[string][2]int{}}
	if len(src) != 10 || len(dst) != 10 || src == dst {
		return res, errors.New("pick two different MVPs")
	}
	work := filepath.Join(in.WorkDir, "mvp-"+src+"-"+dst)
	_ = os.RemoveAll(work)
	defer os.RemoveAll(work)
	tabDir := filepath.Join(work, "table")
	a, file, err := readMVPTable(in.Retoc, in.Paks, tabDir)
	if err != nil {
		return res, fmt.Errorf("could not read the game's MVP table: %w", err)
	}
	rows, err := mvpRows(a)
	if err != nil {
		return res, err
	}
	if _, ok := rows[src]; !ok {
		return res, fmt.Errorf("%s is not in the game's MVP table", emoteLabel(src))
	}
	if _, ok := rows[dst]; !ok {
		return res, fmt.Errorf("%s is not in the game's MVP table", emoteLabel(dst))
	}
	if len(rows[src].seqs) == 0 {
		return res, fmt.Errorf("%s has no animation in the game's MVP table", emoteLabel(src))
	}
	// the equipped MVP keeps its own row (the game checks its skins and IDs); only the
	// sequences it plays become the played MVP's
	// (a skin swap's skin plays its own version of the MVP, when it has one)
	// It plays on the played MVP's stage too (most special MVPs have a level of their own).
	data := a.exportBytes(0)
	at, err := emoteRows(a, data)
	if err != nil {
		return res, err
	}
	edits, level := mvpTableEdits(a, data, at, rows, append(append([]emoteEdit{}, in.EmoteEdits...), emoteEdit{Src: src, Dst: dst}), in.ShownSkins, in.SkinPairs)
	srcSeq := ""
	for _, e := range edits {
		if e.Dst == dst {
			srcSeq = e.Seq
		}
	}
	if len(rows[src].seqs) > 0 && srcSeq != rows[src].seqs[0] {
		log("  Your skin swap's skin (%s) has its own version of it: playing that one", lsSkin(srcSeq))
	}
	if err := editEmoteTable(a, edits); err != nil {
		return res, err
	}
	rel, err := filepath.Rel(tabDir, file)
	if err != nil {
		return res, err
	}
	stage := filepath.Join(work, "stage", res.Stem)
	out := filepath.Join(stage, rel)
	ua, ue := a.Bytes()
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return res, err
	}
	if err := os.WriteFile(out, ua, 0o644); err != nil {
		return res, err
	}
	if err := os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644); err != nil {
		return res, err
	}
	log("  MVP table: %s now plays %s%s", emoteLabel(dst), emoteLabel(src), alsoOtherMVPs(in.EmoteEdits))
	logVersions(edits, log)
	if level != "" && level != "None" {
		log("  Stage: %s", path.Base(level))
	}
	fitted := 0
	if src[:4] != dst[:4] {
		log("  Experimental: another hero's MVP, played on this hero")
		// the sequences' animations would carry their hero's bone lengths
		seqs := []string{srcSeq}
		if s := rows[dst].seqs; len(s) > 0 {
			seqs = append(seqs, s[0])
		}
		fitted = fitSkeletons(in, work, stage, seqAnimations(in, work, seqs))
	}
	// its painted ending is the played MVP's only on its own skin family's show actor
	var ending foreignEnding
	if !keepsPainting(rows, src, dst[:4], in.ShownSkins[dst[:4]]) {
		var err error
		ending, err = cutEnding(in, work, stage, srcSeq)
		if l := endingNote(ending, err); l != "" {
			log("%s", l)
		}
	}
	res.Counts["mvp"] = [2]int{1, 1}
	res.Summary = fmt.Sprintf("MVP: %s plays %s", emoteLabel(dst), emoteLabel(src))
	if fitted > 0 {
		res.Summary += fmt.Sprintf(", %d skeleton(s) fitted", fitted)
	}
	if ending.Cut > 0 {
		res.Summary += ", ends in colour"
	}
	log("  %s", res.Summary)
	err = packSwap(in, &res, stage, nil, log)
	return res, err
}

// seqAnimations lists the characters' assets that level sequences use (their animations
// among them), for fitSkeletons to find the skeletons from.
func seqAnimations(in BuildInput, work string, seqs []string) []string {
	var filters []string
	for _, s := range seqs {
		filters = append(filters, nameFilter(s))
	}
	dir := filepath.Join(work, "sequences")
	if len(filters) == 0 || in.Retoc.ToLegacy(in.Paks, dir, filters...) != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".uasset") || !isPackage(dir, p, seqs) {
			return nil
		}
		a, err := loadLegacy(p)
		if err != nil {
			return nil
		}
		for i := range a.Imports {
			pk, _ := a.ImportPath(i)
			b := path.Base(pk)
			// the hero's animations (not the props': Animations/Mvp/Weapons)
			if strings.HasPrefix(pk, "/Game/Marvel/Characters/") && !strings.HasPrefix(b, "LS_") && !seen[pk] &&
				!strings.Contains(strings.ToLower(pk), "/weapons/") &&
				(strings.Contains(pk, "/Animations/") || strings.HasPrefix(b, "MVP_")) {
				seen[pk] = true
				out = append(out, pk)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}
