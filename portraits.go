package main

// Game index (which skins exist, where UI pictures are) and skin portraits read from the
// player's own game files, decoded and cached as small PNGs.

import (
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type GameIndex struct {
	FP    string              `json:"fp"`
	Skins map[string][]string `json:"skins"` // hero -> skin IDs found in the game
	UI    []string            `json:"ui"`    // UI texture paths that contain a skin ID
	// read from the game's own files (empty when they couldn't be read)
	Names   map[string]string    `json:"names,omitempty"`   // skin ID -> name
	Heroes  map[string]string    `json:"heroes,omitempty"`  // hero ID -> name
	Chromas map[string][2]string `json:"chromas,omitempty"` // colour variant ID -> {name, skin it recolors}
	Text    bool                 `json:"text"`              // names were read
	Ver     int                  `json:"ver"`               // gameIndexVer it was built with
	// hero ID -> its emote animations (paths under Marvel/Content without .uasset)
	Emotes     map[string][]string `json:"emotes,omitempty"`
	EmoteNames map[string]string   `json:"emoteNames,omitempty"` // emote item ID -> name
}

// gameIndexVer goes up when the index learns something new, so older ones are rebuilt.
const gameIndexVer = 3

var (
	gidxMu sync.Mutex
	gidx   *GameIndex
)

var skinIDRe = regexp.MustCompile(`10\d{5}`)

// gameIndexVersion changes when the index gets new fields, so older caches are rebuilt.
const gameIndexVersion = "2"

func indexPath(fp string) string {
	return filepath.Join(dataDir, "cache", "gameindex-v"+gameIndexVersion+"-"+fp+".json")
}

// LoadGameIndex returns the cached index for this game version, building it if asked.
func LoadGameIndex(paks string, r Retoc, build bool) (*GameIndex, error) {
	fp := gameFingerprint(paks)
	if fp == "" {
		return nil, errors.New("game not found")
	}
	gidxMu.Lock()
	defer gidxMu.Unlock()
	if gidx != nil && gidx.FP == fp && (gidx.Ver >= gameIndexVer || !build) {
		return gidx, nil
	}
	if b, err := os.ReadFile(indexPath(fp)); err == nil {
		var g GameIndex
		if json.Unmarshal(b, &g) == nil && (g.Ver >= gameIndexVer || !build) {
			gidx = &g
			if !g.Text && build {
				// the names couldn't be read last time (no Oodle yet): try again
				if addGameText(&g, paks, r, nil) {
					saveGameIndex(&g)
				}
			}
			useGameNames(gidx)
			return gidx, nil
		}
	}
	if !build {
		return nil, nil
	}
	paths, err := r.List(paks)
	if err != nil {
		return nil, err
	}
	g := &GameIndex{FP: fp, Skins: map[string][]string{}, Ver: gameIndexVer, Emotes: map[string][]string{}}
	seen := map[string]bool{}
	for _, p := range paths {
		if f, ok := parseEmoteFile(p); ok {
			if !seen[f.Path] { // patches list files again
				seen[f.Path] = true
				g.Emotes[f.Body[:4]] = append(g.Emotes[f.Body[:4]], f.Path)
			}
			continue
		}
		if m := skinPathRe.FindStringSubmatch(p); m != nil {
			if !seen[m[2]] {
				seen[m[2]] = true
				g.Skins[m[1]] = append(g.Skins[m[1]], m[2])
			}
			continue
		}
		low := strings.ToLower(p)
		if strings.Contains(low, "/ui/") && skinIDRe.MatchString(filepath.Base(p)) {
			g.UI = append(g.UI, p)
		}
	}
	for h := range g.Skins {
		sort.Strings(g.Skins[h])
	}
	sort.Strings(g.UI)
	addGameText(g, paks, r, paths)
	saveGameIndex(g)
	gidx = g
	useGameNames(g)
	return g, nil
}

var (
	gidxBuilding atomic.Bool
	gidxErr      atomic.Value // string: why the last background build failed
)

// buildGameIndex builds (or refreshes) the game index in the background, once at a time.
func buildGameIndex(paks string) {
	if !gidxBuilding.CompareAndSwap(false, true) {
		return
	}
	defer gidxBuilding.Store(false)
	gidxErr.Store("")
	defer func() {
		if e := recover(); e != nil {
			gidxErr.Store(fmt.Sprint(e))
		}
	}()
	if _, err := LoadGameIndex(paks, retoc(), true); err != nil {
		gidxErr.Store(err.Error())
	}
}

func saveGameIndex(g *GameIndex) {
	b, _ := json.Marshal(g)
	_ = os.MkdirAll(filepath.Dir(indexPath(g.FP)), 0o755)
	_ = os.WriteFile(indexPath(g.FP), b, 0o644)
}

// addGameText fills in names and colour variants from the game's own files. paths are the
// game's package files (listed again when nil). Reports whether the names were read.
func addGameText(g *GameIndex, paks string, r Retoc, paths []string) bool {
	t, err := readGameText(paks, r.AES)
	if err != nil {
		if r.Log != nil {
			r.Log("Could not read skin names from the game (%v); using the built-in list", err)
		}
		return false
	}
	g.Names, g.Heroes, g.Text, g.EmoteNames = t.Skins, t.Heroes, true, t.Emotes
	inGame := map[string]bool{}
	for _, ids := range g.Skins {
		for _, id := range ids {
			inGame[id] = true
		}
	}
	var ids []string
	for id := range t.Chromas {
		if inGame[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if paths == nil {
		var err error
		if paths, err = r.List(paks); err != nil {
			paths = nil
		}
	}
	bases, err := chromaBases(paks, r.AES, ids, paths)
	if err != nil && r.Log != nil {
		r.Log("Could not work out which skins the colour variants belong to (%v)", err)
	}
	g.Chromas = map[string][2]string{}
	for _, id := range ids {
		g.Chromas[id] = [2]string{t.Chromas[id], bases[id]}
	}
	return true
}

// portraitCandidates ranks UI pictures that mention the skin ID. Marvel Rivals keeps one
// inventory icon per skin (UI/Textures/Item/Skin/item_skin_<id>) and a showcase picture
// (UI/Textures/Show/Skin/img_skin_<id>), which are the best portraits.
func portraitCandidates(g *GameIndex, id string) []string {
	type cand struct {
		p     string
		score int
	}
	var cs []cand
	for _, p := range g.UI {
		base := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		if !strings.Contains(base, id) {
			continue
		}
		low := strings.ToLower(p)
		lb := strings.ToLower(base)
		s := 0
		switch {
		case lb == "item_skin_"+id:
			s = 1000
		case lb == "img_skin_"+id:
			s = 900
		case lb == "img_skin_"+id+"_full":
			s = 800
		case strings.Contains(low, "/mall/skincard/") && strings.HasSuffix(lb, "_skin"):
			s = 600
		case strings.Contains(low, "skin"):
			s = 100
		}
		for _, bad := range []string{"discount", "advertisement", "spread", "playerhead", "nameplate", "spray", "emote", "mvp", "decoration", "bg", "recommend", "activity"} {
			if strings.Contains(low, bad) {
				s -= 300
			}
		}
		cs = append(cs, cand{p, s})
	}
	sort.SliceStable(cs, func(i, j int) bool { return cs[i].score > cs[j].score })
	out := []string{}
	for _, c := range cs {
		out = append(out, c.p)
	}
	return out
}

const portraitCacheVersion = "2"

// resetPortraitCacheIfOld clears portraits made by older versions of the finder.
func resetPortraitCacheIfOld() {
	marker := filepath.Join(dataDir, "cache", "portraits", "version")
	if b, _ := os.ReadFile(marker); string(b) == portraitCacheVersion {
		return
	}
	dir := filepath.Join(dataDir, "cache", "portraits")
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		os.Remove(filepath.Join(dir, e.Name()))
	}
	_ = os.WriteFile(marker, []byte(portraitCacheVersion), 0o644)
}

// TestPortraits extracts the top candidates for one skin and reports what each one decodes to.
func TestPortraits(paks string, r Retoc, id string) ([]string, error) {
	g, err := LoadGameIndex(paks, r, true)
	if err != nil || g == nil {
		return nil, errors.New("game index not ready")
	}
	cs := portraitCandidates(g, id)
	if len(cs) == 0 {
		return []string{fmt.Sprintf("No picture files mention %s (%d UI pictures indexed).", id, len(g.UI))}, nil
	}
	if len(cs) > 6 {
		cs = cs[:6]
	}
	tmp, err := os.MkdirTemp(filepath.Join(dataDir, "work"), "ptest-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	var filters []string
	for _, c := range cs {
		filters = append(filters, strings.TrimSuffix(c, filepath.Ext(c)))
	}
	if err := r.ToLegacy(paks, tmp, filters...); err != nil {
		return []string{"retoc could not extract the pictures: " + err.Error()}, nil
	}
	var out []string
	saved := false
	for _, c := range cs {
		base := filepath.Join(tmp, filepath.FromSlash(strings.TrimSuffix(c, filepath.Ext(c))))
		if _, err := os.Stat(base + ".uasset"); err != nil {
			out = append(out, c+"\n    → not extracted")
			continue
		}
		img, pf, err := LoadTexture(base)
		if err != nil {
			out = append(out, fmt.Sprintf("%s\n    → %s: %v", c, pf, err))
			continue
		}
		out = append(out, fmt.Sprintf("%s\n    → OK %s %dx%d", c, pf, img.Bounds().Dx(), img.Bounds().Dy()))
		if !saved {
			if f, err := os.Create(portraitFile(id)); err == nil {
				_ = png.Encode(f, shrink(img, 320, 400))
				f.Close()
				os.Remove(portraitMiss(id))
				saved = true
			}
		}
	}
	return out, nil
}

func portraitFile(id string) string { return filepath.Join(dataDir, "cache", "portraits", id+".png") }
func portraitMiss(id string) string { return filepath.Join(dataDir, "cache", "portraits", id+".none") }

// shrink scales an image down to fit within maxW x maxH (box filter).
func shrink(src image.Image, maxW, maxH int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxW && h <= maxH {
		return src
	}
	scale := float64(maxW) / float64(w)
	if s2 := float64(maxH) / float64(h); s2 < scale {
		scale = s2
	}
	nw, nh := int(float64(w)*scale), int(float64(h)*scale)
	if nw < 1 {
		nw = 1
	}
	if nh < 1 {
		nh = 1
	}
	dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		y0, y1 := y*h/nh, (y+1)*h/nh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < nw; x++ {
			x0, x1 := x*w/nw, (x+1)*w/nw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bb, a, n uint32
			for yy := y0; yy < y1; yy++ {
				for xx := x0; xx < x1; xx++ {
					cr, cg, cb, ca := src.At(b.Min.X+xx, b.Min.Y+yy).RGBA()
					r, g, bb, a, n = r+cr, g+cg, bb+cb, a+ca, n+1
				}
			}
			i := (y*nw + x) * 4
			if a == 0 {
				continue
			}
			// un-premultiply
			dst.Pix[i] = uint8(r * 255 / a)
			dst.Pix[i+1] = uint8(g * 255 / a)
			dst.Pix[i+2] = uint8(bb * 255 / a)
			dst.Pix[i+3] = uint8(a / n >> 8)
		}
	}
	return dst
}

// Portraits are made in batches so one retoc run serves many skins.
type portraitQueue struct {
	sync.Mutex
	want    map[string][]chan bool
	running bool
}

var pq = &portraitQueue{want: map[string][]chan bool{}}

// ---- one-pass prefetch of every skin's inventory icon ----

var prefetch = struct {
	sync.Mutex
	running bool
	done    chan struct{}
	total   int64
	ready   int64
	fp      string
}{}

func portraitStatus() map[string]any {
	prefetch.Lock()
	defer prefetch.Unlock()
	return map[string]any{"running": prefetch.running, "total": atomic.LoadInt64(&prefetch.total), "ready": atomic.LoadInt64(&prefetch.ready)}
}

// PrefetchPortraits extracts all item_skin_<id> icons with a single retoc run and decodes
// them in parallel. It runs once per game version; later only lazy lookups are needed.
func PrefetchPortraits(paks string, r Retoc) {
	fp := gameFingerprint(paks)
	marker := filepath.Join(dataDir, "cache", "portraits", "prefetched-"+fp)
	if _, err := os.Stat(marker); err == nil || fp == "" {
		return
	}
	prefetch.Lock()
	if prefetch.running {
		prefetch.Unlock()
		return
	}
	prefetch.running, prefetch.done, prefetch.fp = true, make(chan struct{}), fp
	atomic.StoreInt64(&prefetch.total, 0)
	atomic.StoreInt64(&prefetch.ready, 0)
	done := prefetch.done
	prefetch.Unlock()
	defer func() {
		prefetch.Lock()
		prefetch.running = false
		prefetch.Unlock()
		close(done)
	}()
	waitForGameClosed() // reading every portrait takes the processor for minutes
	g, err := LoadGameIndex(paks, r, true)
	if err != nil || g == nil {
		return
	}
	want := map[string]string{} // id -> icon path
	for _, p := range g.UI {
		base := strings.TrimSuffix(filepath.Base(p), filepath.Ext(p))
		if strings.HasPrefix(base, "item_skin_") && len(base) == len("item_skin_")+7 {
			id := base[len("item_skin_"):]
			if _, err := os.Stat(portraitFile(id)); err != nil {
				want[id] = p
			}
		}
	}
	atomic.StoreInt64(&prefetch.total, int64(len(want)))
	if len(want) > 0 {
		tmp, err := os.MkdirTemp(filepath.Join(dataDir, "work"), "prefetch-")
		if err != nil {
			return
		}
		defer os.RemoveAll(tmp)
		waitForGameClosed()
		if err := r.ToLegacy(paks, tmp, "/UI/Textures/Item/Skin/item_skin_"); err != nil {
			return
		}
		ids := make(chan string)
		var wg sync.WaitGroup
		for w := 0; w < runtime.NumCPU(); w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for id := range ids {
					p := want[id]
					base := filepath.Join(tmp, filepath.FromSlash(strings.TrimSuffix(p, filepath.Ext(p))))
					img, _, err := LoadTexture(base)
					if err != nil {
						continue
					}
					if f, err := os.Create(portraitFile(id)); err == nil {
						_ = png.Encode(f, shrink(img, 320, 400))
						f.Close()
						os.Remove(portraitMiss(id))
						atomic.AddInt64(&prefetch.ready, 1)
					}
				}
			}()
		}
		n := 0
		for id := range want {
			if n++; n%16 == 0 {
				waitForGameClosed()
			}
			ids <- id
		}
		close(ids)
		wg.Wait()
	}
	_ = os.WriteFile(marker, nil, 0o644)
}

// RequestPortrait blocks until the portrait is ready or known missing (max ~90 s).
func RequestPortrait(id string, get func() (string, Retoc)) bool {
	if _, err := os.Stat(portraitFile(id)); err == nil {
		return true
	}
	// a running prefetch will most likely produce it: wait for it instead of a separate read
	prefetch.Lock()
	running, done := prefetch.running, prefetch.done
	prefetch.Unlock()
	if running {
		select {
		case <-done:
		case <-time.After(120 * time.Second):
		}
		if _, err := os.Stat(portraitFile(id)); err == nil {
			return true
		}
	}
	if info, err := os.Stat(portraitMiss(id)); err == nil && time.Since(info.ModTime()) < 24*time.Hour {
		return false
	}
	ch := make(chan bool, 1)
	pq.Lock()
	pq.want[id] = append(pq.want[id], ch)
	if !pq.running {
		pq.running = true
		go pq.loop(get)
	}
	pq.Unlock()
	select {
	case ok := <-ch:
		return ok
	case <-time.After(90 * time.Second):
		return false
	}
}

func (q *portraitQueue) loop(get func() (string, Retoc)) {
	for {
		time.Sleep(250 * time.Millisecond) // gather a batch
		q.Lock()
		if len(q.want) == 0 {
			q.running = false
			q.Unlock()
			return
		}
		batch := q.want
		q.want = map[string][]chan bool{}
		q.Unlock()
		results := makePortraits(batch, get)
		for id, chans := range batch {
			for _, c := range chans {
				c <- results[id]
			}
		}
	}
}

func makePortraits(batch map[string][]chan bool, get func() (string, Retoc)) map[string]bool {
	res := map[string]bool{}
	paks, r := get()
	g, err := LoadGameIndex(paks, r, true)
	if err != nil || g == nil {
		return res
	}
	type job struct{ id, path string }
	var jobs []job
	var filters []string
	for id := range batch {
		cs := portraitCandidates(g, id)
		if len(cs) > 4 {
			cs = cs[:4]
		}
		for _, c := range cs {
			jobs = append(jobs, job{id, c})
			filters = append(filters, strings.TrimSuffix(c, filepath.Ext(c)))
		}
		if len(cs) == 0 {
			_ = os.WriteFile(portraitMiss(id), nil, 0o644)
		}
	}
	if len(filters) == 0 {
		return res
	}
	tmp, err := os.MkdirTemp(filepath.Join(dataDir, "work"), "portraits-")
	if err != nil {
		return res
	}
	defer os.RemoveAll(tmp)
	if err := r.ToLegacy(paks, tmp, filters...); err != nil {
		return res
	}
	for _, j := range jobs {
		if res[j.id] {
			continue
		}
		base := filepath.Join(tmp, filepath.FromSlash(strings.TrimSuffix(j.path, filepath.Ext(j.path))))
		img, _, err := LoadTexture(base)
		if err != nil {
			continue
		}
		small := shrink(img, 320, 400)
		f, err := os.Create(portraitFile(j.id))
		if err != nil {
			continue
		}
		_ = png.Encode(f, small)
		f.Close()
		res[j.id] = true
	}
	for id := range batch {
		if !res[id] {
			_ = os.WriteFile(portraitMiss(id), nil, 0o644)
		}
	}
	return res
}

// waitForGameClosed holds background work (like reading every portrait) while the game runs,
// so it doesn't take the game's processor time.
func waitForGameClosed() {
	for gameRunning() {
		time.Sleep(5 * time.Second)
	}
}
