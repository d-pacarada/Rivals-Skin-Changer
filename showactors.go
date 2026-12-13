package main

// Show actors. The game shows a hero in the lobby, the Customize screen, hero select and
// MVPs with the skin's show actor (<skin>_ShowBP: its lobby effects and lighting, its
// hover-to-full intro, and the post-process materials special MVP endings fade into, e.g.
// MI_MVP_<skin>_PP with the skin's painting) and its like actor (<skin>_LikeBP), on
// the skin's lobby stage (a map: the common one, or a legendary skin's own set). The skin
// table UISkinTable names all of it per skin, in the row <skin>0 (and <skin>1, <skin>2 for
// a hero with more than one character). A skin swap that shows skin S on skin D gives D's
// rows S's staging: one table for every skin swap, kept in one small mod that follows the
// skin swaps that are on (Parts.NoShow leaves one out). The equipped skin also plays the
// shown skin's versions of the MVPs (MVP table rows): MVP swaps' mods carry that table
// with those changes; with no MVP swaps, this mod does.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	showFormat      = "|show-2" // the whole lobby staging, every character's row
	showStem        = "zz_RSC_ShowActors_9999999_P"
	skinTableFilter = "/Marvel/Data/DataTable/HeroGallery/UISkinTable."
)

var skinRowRe = regexp.MustCompile(`^\d{8}$`)

// showPairs lists the skin swaps that bring their skin's show actor: {shown, equipped}.
func showPairs(swaps []Swap) [][2]string {
	var out [][2]string
	seen := map[string]bool{}
	for _, s := range swaps {
		if s.Kind != "" || !s.Enabled || s.BuiltAt == 0 || s.Parts.NoShow || len(s.Src) != 7 || len(s.Dst) != 7 || s.Src == s.Dst || seen[s.Dst] {
			continue
		}
		seen[s.Dst] = true
		out = append(out, [2]string{s.Src, s.Dst})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1] < out[j][1] })
	return out
}

// showFP says what the show actors mod holds (empty: no mod); withMVP: the MVP table too.
func showFP(gameFP string, pairs [][2]string, withMVP bool) string {
	if len(pairs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(gameFP + showFormat)
	if withMVP {
		b.WriteString("|mvp" + mvpFormat)
	}
	for _, p := range pairs {
		b.WriteString("|" + p[0] + ">" + p[1])
	}
	return b.String()
}

// actorPaths finds a skin row's show and like actor class paths ("ShowBP", "LikeBP" ->
// where in the row): a package FName, the class FName (<name>_C) and an empty sub-path.
func actorPaths(a *legacyAsset, row []byte) map[string]int {
	le := binary.LittleEndian
	out := map[string]int{}
	for p := 0; p+20 <= len(row); p++ {
		i, n := int(le.Uint32(row[p:])), le.Uint32(row[p+4:])
		if n != 0 || i >= len(a.names) {
			continue
		}
		pkg := a.names[i]
		kind := ""
		switch {
		case strings.HasSuffix(pkg, "_ShowBP"):
			kind = "ShowBP"
		case strings.HasSuffix(pkg, "_LikeBP"):
			kind = "LikeBP"
		}
		if kind == "" || !strings.HasPrefix(pkg, "/Game/") || out[kind] != 0 {
			continue
		}
		c, cn := int(le.Uint32(row[p+8:])), le.Uint32(row[p+12:])
		if cn != 0 || c >= len(a.names) || a.names[c] != filepath.Base(pkg)+"_C" || le.Uint32(row[p+16:]) != 0 {
			continue
		}
		out[kind] = p
	}
	return out
}

// A skin row ends with how the lobby stages the skin: the scene's name in the lobby map
// ("00_skin" on the common stage, "skin_<skin>" on a skin's own), the lobby map (a
// legendary skin's own set), the show actor
// and everything after it (like actor, effects, accessory collision). The show actor's
// hover-to-full intro (LS_HoverToFull) is shot for that map: on another stage its camera
// looks at nothing. So the whole staging goes with the skin shown.
type staging struct {
	at, show int    // where the scene's name and the show actor start in the row
	stage    string // the lobby map
}

// rowStaging finds a skin row's staging; tail is how long the rows run from the show
// actor on (rows found cut short or run together have another length: left alone).
func rowStaging(a *legacyAsset, row []byte, tail int) (staging, bool) {
	le := binary.LittleEndian
	show, ok := actorPaths(a, row)["ShowBP"]
	m := show - 20
	if !ok || len(row)-show != tail || m < 6 || row[m-1] != 0 {
		return staging{}, false
	}
	for l := 2; l <= 128 && m-4-l >= 0; l++ {
		s := m - 4 - l
		if int(int32(le.Uint32(row[s:]))) != l {
			continue
		}
		for _, c := range row[s+4 : m-1] {
			if c < 0x20 || c > 0x7e {
				return staging{}, false
			}
		}
		i, n := int32(le.Uint32(row[m:])), int32(le.Uint32(row[m+4:]))
		if int(i) >= len(a.names) {
			return staging{}, false
		}
		return staging{at: s, show: show, stage: a.Str(fname{i, n})}, true
	}
	return staging{}, false
}

// showEdit is what a skin swap did to one row of the skin table.
type showEdit struct {
	Row, Stage, From string // From: the skin whose stage it got, when not the shown skin's
	Whole            bool   // the whole staging (else only the show and like actors)
}

// editSkinTable gives each pair's equipped skin the shown skin's staging, in every row of
// the skin (Cloak & Dagger have one per character: <skin>1, <skin>2). A recolor shown on
// the common stage while the skin it recolors has a set of its own (same show
// actor, same intro) gets that set (family: skin -> the skin it recolors).
func editSkinTable(a *legacyAsset, pairs [][2]string, family map[string]string) ([]showEdit, error) {
	if len(a.Exports) != 1 {
		return nil, errors.New("not the skin table")
	}
	data := a.exportBytes(0)
	rows, err := tableRows(a, data, skinRowRe, true)
	if err != nil {
		return nil, err
	}
	// the length rows have from the show actor on, and the stage most skins use
	tails, stages := map[int]int{}, map[string]int{}
	for _, x := range rows {
		r := data[x[0]:x[1]]
		if sb, ok := actorPaths(a, r)["ShowBP"]; ok {
			tails[len(r)-sb]++
		}
	}
	tail := mode(tails)
	for _, x := range rows {
		if st, ok := rowStaging(a, data[x[0]:x[1]], tail); ok {
			stages[st.stage]++
		}
	}
	common := ""
	if len(stages) > 1 {
		common = modeStr(stages)
	}
	type piece struct {
		start, end int
		with       []byte
	}
	var pieces []piece
	var out []showEdit
	taken := map[string]bool{}
	for _, p := range pairs {
		for d := '0'; d <= '9'; d++ {
			sk, dk := p[0]+string(d), p[1]+string(d)
			sr, ok1 := rows[sk]
			dr, ok2 := rows[dk]
			if !ok1 || !ok2 || taken[dk] {
				continue
			}
			taken[dk] = true
			srow, drow := data[sr[0]:sr[1]], data[dr[0]:dr[1]]
			ss, ok1 := rowStaging(a, srow, tail)
			ds, ok2 := rowStaging(a, drow, tail)
			if ok1 && ok2 {
				with := append([]byte{}, srow[ss.at:]...)
				e := showEdit{Row: dk, Stage: ss.stage, Whole: true}
				if f := family[p[0]]; f != "" && ss.stage == common {
					if fr, ok := rows[f+string(d)]; ok {
						frow := data[fr[0]:fr[1]]
						if fs, ok := rowStaging(a, frow, tail); ok && fs.stage != common {
							with = append(append([]byte{}, frow[fs.at:fs.show]...), srow[ss.show:]...)
							e.Stage, e.From = fs.stage, f
						}
					}
				}
				if !bytes.Equal(with, drow[ds.at:]) {
					pieces = append(pieces, piece{dr[0] + ds.at, dr[1], with})
					out = append(out, e)
				}
				continue
			}
			// a row laid out otherwise: the show and like actors only
			sp, dp := actorPaths(a, srow), actorPaths(a, drow)
			changed := false
			for _, k := range []string{"ShowBP", "LikeBP"} {
				s, ok1 := sp[k]
				d, ok2 := dp[k]
				if ok1 && ok2 && !bytes.Equal(srow[s:s+16], drow[d:d+16]) {
					pieces = append(pieces, piece{dr[0] + d, dr[0] + d + 16, append([]byte{}, srow[s:s+16]...)})
					changed = true
				}
			}
			if changed {
				out = append(out, showEdit{Row: dk})
			}
		}
	}
	if len(pieces) == 0 {
		return nil, nil
	}
	sort.Slice(pieces, func(i, j int) bool { return pieces[i].start < pieces[j].start })
	nd := make([]byte, 0, len(data)+1024)
	at := 0
	for _, pc := range pieces {
		if pc.start < at {
			return nil, errors.New("the skin table's rows overlap")
		}
		nd = append(append(nd, data[at:pc.start]...), pc.with...)
		at = pc.end
	}
	nd = append(nd, data[at:]...)
	return out, a.SetExportData(0, nd)
}

// skinFamily maps each skin shown to the skin it is a recolor of, from the MVP table: the
// version of its hero's Default MVP it plays was made for that skin (a recolor plays
// its original's), unless that's the base skin's.
func skinFamily(rows map[string]mvpRow, pairs [][2]string) map[string]string {
	out := map[string]string{}
	for _, p := range pairs {
		s := p[0]
		if f := lsSkin(rows[mvpDefault(s[:4])].skins[s]); f != "" && f != s && f != s[:4]+"001" {
			out[s] = f
		}
	}
	return out
}

func mode(c map[int]int) int {
	best, n := 0, -1
	for k, v := range c {
		if v > n || v == n && k < best {
			best, n = k, v
		}
	}
	return best
}

func modeStr(c map[string]int) string {
	best, n := "", -1
	for k, v := range c {
		if v > n || v == n && k < best {
			best, n = k, v
		}
	}
	return best
}

// hasMVPSwaps says whether an MVP swap's mod carries the MVP table.
func hasMVPSwaps(swaps []Swap) bool {
	for _, s := range swaps {
		if s.Kind == "mvp" && s.Enabled && s.BuiltAt > 0 {
			return true
		}
	}
	return false
}

// buildShowActors makes the show actors mod for pairs (or removes it, with none); withMVP
// adds the MVP table with the pairs' MVP versions.
func buildShowActors(paks string, r Retoc, log Logger, pairs [][2]string, withMVP bool) error {
	if len(pairs) == 0 {
		removeShowActors(paks)
		log("  Lobby looks: no skin swaps to follow, removed")
		return nil
	}
	work := filepath.Join(workDir(paks), "showactors")
	_ = os.RemoveAll(work)
	defer os.RemoveAll(work)
	tabDir := filepath.Join(work, "table")
	if err := r.ToLegacy(paks, tabDir, skinTableFilter); err != nil {
		return fmt.Errorf("could not read the game's skin table: %w", err)
	}
	var file string
	_ = filepath.Walk(tabDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.EqualFold(filepath.Base(p), "UISkinTable.uasset") {
			file = p
		}
		return nil
	})
	if file == "" {
		return errors.New("the game's skin table was not found")
	}
	a, err := loadLegacy(file)
	if err != nil {
		return err
	}
	var family map[string]string
	if rows, err := gameMVPs(r, paks, work); err == nil {
		family = skinFamily(rows, pairs)
	}
	edits, err := editSkinTable(a, pairs, family)
	if err != nil {
		return err
	}
	n := len(edits)
	stage := filepath.Join(work, "stage", showStem)
	if n > 0 {
		if err := stageLegacy(a, tabDir, file, stage); err != nil {
			return err
		}
		logStaging(pairs, edits, log)
	}
	versions := 0
	if withMVP {
		mvpDir := filepath.Join(work, "mvptable")
		b, mfile, err := readMVPTable(r, paks, mvpDir)
		if err != nil {
			return fmt.Errorf("could not read the game's MVP table: %w", err)
		}
		rows, err := mvpRows(b)
		if err != nil {
			return err
		}
		data := b.exportBytes(0)
		at, err := emoteRows(b, data)
		if err != nil {
			return err
		}
		if edits, _ := mvpTableEdits(b, data, at, rows, nil, nil, pairs); len(edits) > 0 {
			if err := editEmoteTable(b, edits); err != nil {
				return err
			}
			if err := stageLegacy(b, mvpDir, mfile, stage); err != nil {
				return err
			}
			logVersions(edits, log)
			versions = len(edits)
		}
	}
	if n == 0 && versions == 0 {
		removeShowActors(paks)
		log("  Lobby looks: the game's tables have none of these skins")
		return nil
	}
	res := BuildResult{Stem: showStem}
	in := BuildInput{Paks: paks, Retoc: r, OutDir: filepath.Join(dataDir, "built"), Log: log}
	if err := packSwap(in, &res, stage, nil, log); err != nil {
		return err
	}
	target := modsDir(paks)
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	_ = removeSwapFiles(paks, showStem)
	for _, f := range res.Files {
		if err := copyFile(f, filepath.Join(target, filepath.Base(f))); err != nil {
			return err
		}
	}
	return nil
}

// logStaging tells what each skin swap's skin got in the lobby.
func logStaging(pairs [][2]string, edits []showEdit, log Logger) {
	for _, p := range pairs {
		var mine []showEdit
		for _, e := range edits {
			if e.Row[:7] == p[1] {
				mine = append(mine, e)
			}
		}
		if len(mine) == 0 {
			continue
		}
		e := mine[0]
		what := "its show actor (lobby effects, lighting, MVP endings)"
		if e.Whole {
			what = "its lobby stage (" + path.Base(e.Stage) + "), intro, show actor (lobby effects, lighting, MVP endings)"
		}
		if len(mine) > 1 {
			what += fmt.Sprintf(", for each of its %d characters", len(mine))
		}
		log("  Lobby looks: %s shows as %s: %s", skinLabel(p[1]), skinLabel(p[0]), what)
		if e.From != "" {
			log("    %s is a recolor of %s and uses that skin's own set, which its intro is made for", skinLabel(p[0]), skinLabel(e.From))
		}
	}
}

func removeShowActors(paks string) { _ = removeSwapFiles(paks, showStem) }

// stageLegacy writes an edited asset extracted under dir (from file) into stage.
func stageLegacy(a *legacyAsset, dir, file, stage string) error {
	rel, err := filepath.Rel(dir, file)
	if err != nil {
		return err
	}
	out := filepath.Join(stage, rel)
	ua, ue := a.Bytes()
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(out, ua, 0o644); err != nil {
		return err
	}
	return os.WriteFile(strings.TrimSuffix(out, ".uasset")+".uexp", ue, 0o644)
}

// Everything the app builds follows what it's built from on its own (maybeReconcile):
// the lobby looks mod follows the skin swaps that are on; each swap follows the game, the
// mods it takes its look from, and the swaps it shares tables with (emote and MVP swaps).
var reconcileTry struct {
	sync.Mutex
	key string // last tried and failed: not tried again until something changes
}

// staleWhy says, for the log, why a swap is rebuilt on its own ("missing": its files were
// deleted outside the app, is left to the person).
var staleWhy = map[string]string{
	"game":   "the game was updated",
	"app":    "made by an older version of the app",
	"mods":   "what it builds on changed (mods on its skin or emote, or your other swaps that share its tables)",
	"format": "its files wouldn't load",
}

// reconcileWork is what is out of step: the swaps to rebuild (skin swaps first, then emote
// and MVP swaps, whose tables carry the skin swaps' versions), and whether the lobby looks
// mod is.
func reconcileWork(s State) (redo []Swap, fp string, build bool) {
	pairs := showPairs(s.Swaps)
	fp = showFP(gameFingerprint(s.Paks), pairs, !hasMVPSwaps(s.Swaps))
	for _, sw := range s.Swaps {
		if sw.BuiltAt == 0 || !sw.Enabled {
			continue // turned off: brought up to date when turned on
		}
		if _, ok := staleWhy[sw.Stale]; ok {
			redo = append(redo, sw)
		}
	}
	order := map[string]int{"": 0, "emote": 1, "mvp": 2}
	sort.SliceStable(redo, func(i, j int) bool { return order[redo[i].Kind] < order[redo[j].Kind] })
	return redo, fp, fp != s.ShowFP
}

// maybeReconcile starts bringing everything up to date when something it depends on
// changed (a swap or mod added, turned on or off, deleted, or the game updated), unless a
// task runs or the game is open. s carries each swap's Stale; inputs identifies what the
// swaps are built from.
func maybeReconcile(s State, found bool, inputs string) {
	if !found || jobBusy() || gameIsRunning() || patchPending(s.Paks) {
		return
	}
	redo, fp, build := reconcileWork(s)
	gfp := gameFingerprint(s.Paks)
	// the game version, the mods there are, and how the check works (a better check looks again)
	modsFor := gfp + inputs[strings.LastIndex(inputs, "|"):] + fmt.Sprintf("|v%d", modCheckVersion)
	checkMods := gfp != "" && (s.ModsCheckedFP != gfp || s.ModsCheckedFor != modsFor)
	if !build && len(redo) == 0 && !checkMods {
		return
	}
	key := fp + "|" + inputs + "|" + s.ModsCheckedFP
	for _, sw := range redo {
		key += "|" + sw.ID + ":" + sw.Stale + ":" + emoteSetFP(s.Swaps, sw)
	}
	reconcileTry.Lock()
	if reconcileTry.key == key {
		reconcileTry.Unlock()
		return
	}
	reconcileTry.key = key
	reconcileTry.Unlock()
	paks := s.Paks
	pairs, withMVP := showPairs(s.Swaps), !hasMVPSwaps(s.Swaps)
	title := "Bringing your swaps up to date"
	if len(redo) == 0 && build {
		title = "Updating your skin swaps' lobby looks"
	} else if len(redo) == 0 {
		title = "Checking your mods against this game version"
	}
	_ = startJob(title, func() error {
		_, _ = LoadGameIndex(paks, retoc(), false) // names for the log
		if checkMods {
			// before the swaps: those built on a mod it updates come out of step with it
			checkModsNow(paks, gfp, modsFor, false)
		}
		if build {
			jlog("Lobby looks for your skin swaps")
			if err := buildShowActors(paks, retoc(), jlog, pairs, withMVP); err != nil {
				return err
			}
			withState(func(s *State) { s.ShowFP = fp })
			jlog("  ✓ Done")
		}
		if len(redo) == 0 {
			return nil
		}
		// after a game update, swaps built from files it didn't change only need noting
		redo = keepUnchanged(paks, redo)
		if len(redo) == 0 {
			jlog("")
			jlog("Done.")
			return nil
		}
		jlog("")
		jlog("Rebuilding %d swap(s) that are out of step:", len(redo))
		for _, sw := range redo {
			jlog("  %s: %s", swapName(sw), staleWhy[sw.Stale])
		}
		failed, stopped := buildSwaps(paks, redo, gameIsRunning)
		if stopped > 0 {
			reconcileTry.Lock()
			reconcileTry.key = "" // try again once it's closed
			reconcileTry.Unlock()
			return fmt.Errorf("Marvel Rivals was started (or an update began), so %d swap(s) wait: they're rebuilt once it's done", stopped)
		}
		if failed > 0 {
			return fmt.Errorf("%d swap(s) could not be rebuilt", failed)
		}
		jlog("")
		jlog("Done.")
		return nil
	})
}

// keepUnchanged takes the swaps out of step only with the game whose files no update
// since their build changed (updateTouches) off the list: they're marked as made for this
// version of the game. The rest are returned.
func keepUnchanged(paks string, redo []Swap) []Swap {
	fp := gameFingerprint(paks)
	recs := map[string]*patchRecord{}
	load := func(from string) *patchRecord {
		if r, ok := recs[from]; ok {
			return r
		}
		r := loadPatchRecord(from)
		recs[from] = r
		return r
	}
	var out, kept []Swap
	for _, sw := range redo {
		if sw.Stale == "game" && !updateTouches(sw, fp, load) && sameSharers(paks, sw) {
			kept = append(kept, sw)
		} else {
			out = append(out, sw)
		}
	}
	if len(kept) == 0 {
		return out
	}
	withState(func(s *State) {
		for i := range s.Swaps {
			for _, k := range kept {
				if s.Swaps[i].ID == k.ID && s.Swaps[i].GameFP == k.GameFP {
					s.Swaps[i].GameFP = fp
				}
			}
		}
	})
	jlog("")
	jlog("The game update didn't change what %d swap(s) are made from: kept as they are", len(kept))
	for _, sw := range kept {
		jlog("  %s", swapName(sw))
	}
	return out
}

// checkModsNow checks the downloaded mods against this game version (modfix.go) and logs
// what it did.
func checkModsNow(paks, fp, modsFor string, all bool, only ...string) {
	if len(only) == 0 {
		jlog("Checking your downloaded mods against this game version")
	}
	res, err := checkMods(paks, snapshot().ModChecks, all, jlog, only...)
	if err != nil {
		jlog("  ! Couldn't check them: %v", err)
		if len(only) == 0 {
			withState(func(s *State) { s.ModsCheckedFP, s.ModsCheckedFor = fp, modsFor })
		}
		return
	}
	names := map[string]string{}
	for _, m := range ScanMods(paks, retoc(), false) {
		names[m.Key] = m.Name
	}
	name := func(k string) string {
		if n := names[k]; n != "" {
			return n
		}
		return k
	}
	var keys []string
	for k := range res {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	quiet := true
	for _, k := range keys {
		c := res[k]
		switch {
		case c.From != "" && res[c.From].Updated == k:
			continue // the copy just made: said with its original
		case c.Err != "":
			jlog("  ! %s: %s", name(k), c.Err)
		case c.Updated != "" || (len(c.Moves) > 0 || len(c.Patched) > 0) && c.Covered == "":
			n := len(c.Moves) + len(c.Patched)
			if c.Updated != "" {
				jlog("  ✓ %s: %d of its files moved in the update; its updated copy is on and the original is off", name(k), n)
			} else {
				jlog("  ✓ %s: %d of its files moved in the update; updated", name(k), n)
			}
			for from, to := range c.Moves {
				jlog("      %s → %s", path.Base(from), path.Base(to))
			}
			for from, mats := range c.Patched {
				jlog("      %s stays; the game now shares %s between skins, so %d of the skin's materials point at the mod's instead", path.Base(from), path.Base(c.Shared[from]), len(mats))
			}
			if len(c.Same) > 0 {
				jlog("      (%d of its files are the same as the game's: nothing to do for them)", len(c.Same))
			}
			for _, n := range c.Notes {
				jlog("      (%s)", n)
			}
		case c.Covered != "":
			jlog("  %s: what moved is already covered by %s", name(k), c.Covered)
		case len(c.Lost) > 0:
			jlog("  ! %s: %d of its files the game no longer has and no new place was found (%s): it needs an updated version", name(k), len(c.Lost), path.Base(c.Lost[0]))
		case len(c.Optional) > 0:
			jlog("  %s: %d of its bump or shading maps are gone; it still looks right", name(k), len(c.Optional))
		case len(c.Same) > 0:
			jlog("  %s: %d of its files the game moved are the same as the game's own: nothing to fix", name(k), len(c.Same))
		default:
			if len(c.Skel) == 0 {
				continue
			}
		}
		for _, i := range c.Skel {
			jlog("  ! %s: %s", name(k), skelNote(i))
		}
		quiet = false
	}
	if len(res) == 0 {
		jlog("  Nothing new to check")
	} else if quiet {
		jlog("  All of them still fit this game version")
	}
	withState(func(s *State) {
		if s.ModChecks == nil {
			s.ModChecks = map[string]ModCheck{}
		}
		for k, c := range res {
			s.ModChecks[k] = c
		}
		if len(only) == 0 {
			s.ModsCheckedFP, s.ModsCheckedFor = fp, modsFor
			s.ModsCheckedAt = time.Now().Unix()
		}
	})
}

// undoModFix takes an updated copy away and turns its original back on; the original is
// left as it is until the game changes again (key: the copy's or the original's).
func undoModFix(paks, key string) (string, error) {
	s := snapshot()
	copyKey, orig := key, s.ModChecks[key].From
	if orig == "" {
		copyKey, orig = s.ModChecks[key].Updated, key
	}
	if orig == "" || copyKey == "" {
		return "", errors.New("it has no updated copy to undo")
	}
	if err := DeleteMod(paks, copyKey); err != nil {
		return "", fmt.Errorf("couldn't remove the updated copy: %v", err)
	}
	if err := SetModEnabled(paks, orig, true); err != nil {
		return "", fmt.Errorf("the updated copy is gone, but the original couldn't be turned on: %v", err)
	}
	withState(func(s *State) {
		delete(s.ModChecks, copyKey)
		delete(s.ModMeta, copyKey)
		c := s.ModChecks[orig]
		c.Updated, c.Undone = "", true
		s.ModChecks[orig] = c
	})
	logf("Fix undone: %s removed, %s back on", copyKey, orig)
	return orig, nil
}

// swapName names a swap for the log.
func swapName(sw Swap) string {
	switch sw.Kind {
	case "mvp":
		return "MVP " + emoteLabel(sw.Src) + " → " + emoteLabel(sw.Dst)
	case "emote":
		return "Emote " + emoteLabel(sw.Src) + " → " + emoteLabel(sw.Dst)
	}
	return skinLabel(sw.Src) + " → " + skinLabel(sw.Dst)
}
