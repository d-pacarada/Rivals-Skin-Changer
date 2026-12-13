package main

// Changes to the game's mods folder made while the game is running wait until it closes:
// the game holds its mod files open, and swapping them under it breaks or crashes it.
// Each such request is kept (its path and body) and replayed in order once the game is
// gone, then the swaps those changes made out of date are rebuilt.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"time"
)

type heldReq struct {
	Path  string `json:"-"`
	Body  []byte `json:"-"`
	Label string `json:"label"`
	Key   string `json:"key,omitempty"` // the mod key or swap ID it is about
}

var held = struct {
	sync.Mutex
	reqs     []heldReq
	handlers map[string]http.HandlerFunc
	applying bool
	note     string // what the last replay did
	noteSeq  int
	once     sync.Once
}{handlers: map[string]http.HandlerFunc{}}

// guard registers h as a handler whose changes wait while the game runs or is updated.
// gameIsRunning says whether changes must wait: the game runs, or its files are being
// updated (gameUpdating). Swappable in tests.
var gameIsRunning = func() bool { return gameRunning() || gameUpdating() != "" }

func guard(p string, h http.HandlerFunc) http.HandlerFunc {
	held.Lock()
	held.handlers[p] = h
	held.Unlock()
	return func(w http.ResponseWriter, r *http.Request) {
		if !gameIsRunning() {
			h(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			fail(w, err)
			return
		}
		label, key := heldLabel(p, body)
		held.Lock()
		held.reqs = append(held.reqs, heldReq{Path: p, Body: body, Label: label, Key: key})
		held.Unlock()
		wait := "waits until you close the game"
		if u := gameUpdating(); u != "" && !gameRunning() {
			wait = "waits until the game update is done"
		}
		writeJSON(w, map[string]any{"held": true, "message": label + ": " + wait})
	}
}

// heldList is what waits, for the status.
func heldList() []heldReq {
	held.Lock()
	defer held.Unlock()
	return append([]heldReq{}, held.reqs...)
}

func heldNote() (string, int) {
	held.Lock()
	defer held.Unlock()
	return held.note, held.noteSeq
}

func cancelHeld() int {
	held.Lock()
	defer held.Unlock()
	n := len(held.reqs)
	held.reqs = nil
	return n
}

func jobBusy() bool {
	job.Lock()
	defer job.Unlock()
	return job.running
}

func waitJob() {
	for jobBusy() {
		time.Sleep(300 * time.Millisecond)
	}
}

// watchHeld replays what waits once the game has closed (checked every few seconds),
// then rebuilds the swaps it made out of date with rebuild.
func watchHeld(rebuild func(ids []string) error) {
	held.once.Do(func() {
		go func() {
			for {
				time.Sleep(3 * time.Second)
				held.Lock()
				waiting := len(held.reqs) > 0 && !held.applying
				held.Unlock()
				if !waiting || gameIsRunning() {
					continue
				}
				// give the game a moment to let go of its files
				time.Sleep(2 * time.Second)
				if gameIsRunning() {
					continue
				}
				replayHeld(rebuild)
			}
		}()
	})
}

func replayHeld(rebuild func(ids []string) error) {
	held.Lock()
	reqs := held.reqs
	held.reqs, held.applying = nil, true
	held.Unlock()
	done, failed := 0, []string{}
	for _, q := range reqs {
		waitJob()
		held.Lock()
		h := held.handlers[q.Path]
		held.Unlock()
		if h == nil {
			continue
		}
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodPost, q.Path, bytes.NewReader(q.Body)))
		time.Sleep(200 * time.Millisecond)
		waitJob()
		if rec.Code >= 400 {
			var e struct{ Error string }
			_ = json.Unmarshal(rec.Body.Bytes(), &e)
			failed = append(failed, q.Label+" ("+strings.TrimSpace(e.Error)+")")
			continue
		}
		done++
	}
	// swaps that changed mods made out of date: rebuild them, as the app does after a change
	var stale []string
	if st, ok := statusPayload()["swaps"].([]Swap); ok {
		for _, sw := range st {
			if sw.Stale == "mods" && sw.Enabled {
				stale = append(stale, sw.ID)
			}
		}
	}
	if len(stale) > 0 {
		waitJob()
		_ = rebuild(stale)
		time.Sleep(200 * time.Millisecond)
		waitJob()
	}
	note := fmt.Sprintf("The game closed: made %d change%s that waited for it", done, plural(done))
	if len(stale) > 0 {
		note += fmt.Sprintf(" and rebuilt %d swap%s", len(stale), plural(len(stale)))
	}
	if len(failed) > 0 {
		note += ". Failed: " + strings.Join(failed, "; ")
	}
	held.Lock()
	held.applying = false
	held.note = note
	held.noteSeq++
	held.Unlock()
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// heldLabel says, in a few words, what a held request does.
func heldLabel(p string, body []byte) (label, key string) {
	var in struct {
		Key, ID, Name, Kind, Src, Dst string
		On, All                       bool
		IDs, Keys                     []string
	}
	_ = json.Unmarshal(body, &in)
	s := snapshot()
	modName := func(k string) string {
		if n := s.ModMeta[k].Name; n != "" {
			return n
		}
		return prettyStem(path.Base(k))
	}
	swapName := func(id string) string {
		for _, sw := range s.Swaps {
			if sw.ID == id {
				if sw.Kind == "emote" {
					return "Emote: " + shortEmote(sw.Src) + " on " + shortEmote(sw.Dst)
				}
				if sw.Kind == "mvp" {
					return "MVP: " + shortEmote(sw.Src) + " on " + shortEmote(sw.Dst)
				}
				return shortSkin(sw.Src) + " on " + shortSkin(sw.Dst)
			}
		}
		return "a swap"
	}
	onOff := map[bool]string{true: "Turn on ", false: "Turn off "}
	switch p {
	case "/api/mods/toggle":
		return onOff[in.On] + modName(in.Key), in.Key
	case "/api/mods/delete":
		return "Delete " + modName(in.Key), in.Key
	case "/api/mods/repair":
		if in.All {
			return "Fix the mods that won't load", ""
		}
		return "Fix " + modName(in.Key), in.Key
	case "/api/mods/sound":
		return "Repack " + modName(in.Key), in.Key
	case "/api/mods/fix":
		return "Fix " + modName(in.Key) + " for this game version", in.Key
	case "/api/mods/undo-fix":
		return "Undo the fix of " + modName(in.Key), in.Key
	case "/api/mods/check":
		return "Check your mods against this game version", ""
	case "/api/mods/remove-all":
		return "Turn off all mods", ""
	case "/api/mods/install":
		var names []string
		for _, k := range in.Keys {
			names = append(names, prettyStem(path.Base(k)))
		}
		return "Install " + strings.Join(names, ", "), ""
	case "/api/swaps/add":
		if in.Kind == "mvp" {
			return "Build MVP swap " + shortEmote(in.Src) + " on " + shortEmote(in.Dst), ""
		}
		if in.Kind == "emote" {
			return "Build emote swap " + shortEmote(in.Src) + " on " + shortEmote(in.Dst), ""
		}
		return "Build swap " + shortSkin(in.Src) + " on " + shortSkin(in.Dst), ""
	case "/api/swaps/rebuild":
		if len(in.IDs) == 1 {
			return "Rebuild " + swapName(in.IDs[0]), in.IDs[0]
		}
		return fmt.Sprintf("Rebuild %d swaps", len(in.IDs)), ""
	case "/api/swaps/toggle":
		return onOff[in.On] + swapName(in.ID), in.ID
	case "/api/swaps/delete":
		return "Delete " + swapName(in.ID), in.ID
	case "/api/profiles/apply":
		return "Apply profile " + in.Name, ""
	}
	return "A change", ""
}
