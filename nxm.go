package main

// Nexus "Mod Manager Download" links. Free Nexus accounts can't get download links from
// the API on their own: the mod page's "Mod Manager Download" button opens an nxm:// link
// (nxm://marvelrivals/mods/4367/files/12345?key=…&expires=…) that lets the app ask for
// one. With the user's say-so (a switch in Settings) the app is the program Windows opens
// those links with. A link opens a second copy of the app, which hands it to the one
// running (through instance.json in the app data folder) and closes.
//
// The download replaces what it updates: installed mods from the same Nexus page whose
// files it brings, or the page's only installed mod when the download has one mod. The
// old version is turned off, not deleted. A download that matches nothing installed (or
// several things) goes to the usual install window to pick from.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type nxmLink struct {
	Mod, File    int
	Key, Expires string
}

var nxmRe = regexp.MustCompile(`(?i)^nxm://([^/]+)/mods/(\d+)/files/(\d+)/?(\?.*)?$`)

func parseNXM(s string) (nxmLink, error) {
	m := nxmRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return nxmLink{}, errors.New("not a Nexus download link")
	}
	if !strings.EqualFold(m[1], nexusGame) {
		return nxmLink{}, fmt.Errorf("that download is for another game (%s)", m[1])
	}
	l := nxmLink{}
	l.Mod, _ = strconv.Atoi(m[2])
	l.File, _ = strconv.Atoi(m[3])
	if q, err := url.ParseQuery(strings.TrimPrefix(m[4], "?")); err == nil {
		l.Key, l.Expires = q.Get("key"), q.Get("expires")
	}
	return l, nil
}

// ---- one app at a time ----

type instanceInfo struct {
	URL   string `json:"url"` // http://127.0.0.1:port
	Token string `json:"token"`
	PID   int    `json:"pid"`
}

func instancePath() string { return filepath.Join(dataDir, "instance.json") }

func writeInstance(base string) {
	b, _ := json.Marshal(instanceInfo{URL: base, Token: apiToken, PID: os.Getpid()})
	_ = os.WriteFile(instancePath(), b, 0o600)
}

// handOff gives a link to the app already running; false when none answers.
func handOff(link string) bool {
	b, err := os.ReadFile(instancePath())
	if err != nil {
		return false
	}
	var in instanceInfo
	if json.Unmarshal(b, &in) != nil || in.URL == "" {
		return false
	}
	allowForeground(in.PID)
	body, _ := json.Marshal(map[string]string{"link": link})
	req, err := http.NewRequest("POST", in.URL+"/api/nexus/nxm", bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("X-Token", in.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == 200
}

// nxmArg is the nxm:// link the app was opened with, if any.
func nxmArg() string {
	for _, a := range os.Args[1:] {
		if strings.HasPrefix(strings.ToLower(a), "nxm://") {
			return a
		}
	}
	return ""
}

// ---- downloading ----

type nexusFile struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	FileName string `json:"file_name"`
	SizeKB   int64  `json:"size_kb"`
}

func nexusFileInfo(key string, mod, file int) (nexusFile, error) {
	var f nexusFile
	err := nexusGet(key, fmt.Sprintf("/games/%s/mods/%d/files/%d.json", nexusGame, mod, file), &f)
	return f, err
}

func nexusDownloadURL(key string, l nxmLink) (string, error) {
	var links []struct {
		URI string `json:"URI"`
	}
	q := url.Values{"key": {l.Key}, "expires": {l.Expires}}
	if err := nexusGet(key, fmt.Sprintf("/games/%s/mods/%d/files/%d/download_link.json?%s", nexusGame, l.Mod, l.File, q.Encode()), &links); err != nil {
		if errors.Is(err, errNexusKey) {
			return "", errors.New("Nexus refused the download: its link from the site may have expired; click Mod Manager Download again")
		}
		return "", err
	}
	if len(links) == 0 || links[0].URI == "" {
		return "", errors.New("Nexus gave no download for that file")
	}
	return links[0].URI, nil
}

var downloadClient = &http.Client{Timeout: 30 * time.Minute}

// download fetches u into dst, logging progress.
func download(u, dst string, size int64, log Logger) error {
	resp, err := downloadClient.Get(u)
	if err != nil {
		return fmt.Errorf("couldn't download it: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("the download server answered %s", resp.Status)
	}
	if resp.ContentLength > 0 {
		size = resp.ContentLength
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	var got int64
	next := 25
	buf := make([]byte, 256<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			got += int64(n)
			if size > 0 && int(got*100/size) >= next {
				log("  %d%% (%.1f of %.1f MB)", next, float64(got)/1e6, float64(size)/1e6)
				next += 25
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("the download stopped: %v", err)
		}
	}
	return nil
}

// ---- installing what came ----

// nexusPick is a download waiting for the user to choose what to install from it.
var nexusPick = struct {
	sync.Mutex
	Token string    `json:"token"`
	Sets  []ModSet  `json:"sets"`
	Name  string    `json:"name"`
	Seq   int       `json:"seq"`
	at    time.Time // when it came
}{}

// updatePlan says which of a download's mods replace installed ones: their keys in the
// download, and the installed mods they replace.
func updatePlan(mods []*Mod, meta map[string]ModMeta, modID int, sets []ModSet) (keys []string, old []*Mod) {
	var mine []*Mod
	for _, m := range mods {
		if r := meta[m.Key].Nexus; r != nil && r.ID == modID && !m.IsSwap {
			mine = append(mine, m)
		}
	}
	if len(mine) == 0 {
		return nil, nil
	}
	for _, s := range sets {
		stem := strings.ToLower(filepath.Base(s.Stem))
		for _, m := range mine {
			if strings.ToLower(m.Stem) == stem {
				keys = append(keys, s.Stem)
				old = append(old, m)
			}
		}
	}
	if len(keys) == 0 && len(sets) == 1 && len(mine) == 1 {
		return []string{sets[0].Stem}, mine // renamed by its author: still the same mod
	}
	return keys, old
}

// nexusInstall downloads a Mod Manager Download link and installs it (or hands it to the
// install window). It runs as a job.
func nexusInstall(link string) error {
	l, err := parseNXM(link)
	if err != nil {
		return err
	}
	s := snapshot()
	if s.NexusKey == "" {
		return errors.New("add your Nexus API key in Settings first")
	}
	info, err := nexusFileInfo(s.NexusKey, l.Mod, l.File)
	if err != nil {
		return err
	}
	name := info.FileName
	if name == "" {
		name = fmt.Sprintf("nexus-%d-%d.zip", l.Mod, l.File)
	}
	name = filepath.Base(name)
	jlog("Downloading %s %s from Nexus (mod %d)", info.Name, info.Version, l.Mod)
	u, err := nexusDownloadURL(s.NexusKey, l)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Join(dataDir, "work"), "nexus-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, name)
	if err := download(u, file, info.SizeKB*1024, jlog); err != nil {
		return err
	}
	jlog("  Downloaded")
	// the game has to be closed to change mods: wait for it
	for waited := false; gameIsRunning(); waited = true {
		if !waited {
			jlog("Waiting for the game to close to install it…")
		}
		time.Sleep(5 * time.Second)
	}
	paks := snapshot().Paks
	tok, sets, err := PrepareInstall(paks, map[string]string{name: file})
	if err != nil {
		return err
	}
	mods := ScanMods(paks, retoc(), false)
	keys, old := updatePlan(mods, snapshot().ModMeta, l.Mod, sets)
	if len(keys) == 0 {
		nexusPick.Lock()
		nexusPick.Token, nexusPick.Sets, nexusPick.Name, nexusPick.at = tok, sets, info.Name, time.Now()
		nexusPick.Seq++
		nexusPick.Unlock()
		jlog("It isn't an update of a mod you have: pick what to install from it in the window that opened")
		return nil
	}
	// the old versions: kept, turned off; one with the same name as the new one is
	// renamed "(previous version)" so both fit
	on := false
	newStems := map[string]bool{}
	for _, k := range keys {
		newStems[strings.ToLower(filepath.Base(k))] = true
	}
	for _, m := range old {
		on = on || m.Enabled
		if newStems[strings.ToLower(m.Stem)] {
			if err := keepPrevious(paks, m); err != nil {
				return fmt.Errorf("couldn't set the old version aside: %v", err)
			}
			jlog("  The old version is kept, turned off, as %s", previousStem(m.Stem))
		} else if m.Enabled {
			if err := SetModEnabled(paks, m.Key, false); err == nil {
				jlog("  %s (the old version) is turned off", m.Name)
			}
		}
	}
	n, err := FinishInstall(paks, tok, keys, snapshot().AES)
	if err != nil {
		return err
	}
	if !on {
		// it was off: the new version stays off too
		for _, k := range keys {
			_ = SetModEnabled(paks, filepath.Base(k), false)
		}
		jlog("  It was turned off, so the new version is too")
	}
	withState(func(st *State) {
		for _, k := range keys {
			stem := filepath.Base(k)
			meta := st.ModMeta[stem]
			meta.Nexus = &NexusRef{ID: l.Mod, Version: info.Version, From: "install"}
			st.ModMeta[stem] = meta
		}
	})
	jlog("✓ Installed %d mod(s) from %s %s", n, info.Name, info.Version)
	return nil
}

// previousStem names an old version kept beside its update: "X (previous version)_9999999_P".
func previousStem(stem string) string {
	if i := strings.LastIndex(stem, "_"); i > 0 && strings.HasSuffix(stem, "_P") {
		if j := strings.LastIndex(stem[:i], "_"); j > 0 {
			return stem[:j] + " (previous version)" + stem[j:]
		}
	}
	return stem + " (previous version)"
}

// keepPrevious moves a mod's files to the turned-off mods under its previous-version name.
func keepPrevious(paks string, m *Mod) error {
	to := disabledDir(paks)
	if err := os.MkdirAll(to, 0o755); err != nil {
		return err
	}
	ps := previousStem(m.Stem)
	for _, f := range m.files {
		base := filepath.Base(f)
		if !strings.HasPrefix(base, m.Stem) {
			continue
		}
		if err := os.Rename(f, filepath.Join(to, ps+strings.TrimPrefix(base, m.Stem))); err != nil {
			return err
		}
	}
	return nil
}

// startNexusInstall runs a link's download and install as a job, bringing the app to the
// front.
func startNexusInstall(link string) error {
	focusWindow()
	l, err := parseNXM(link)
	if err != nil {
		return err
	}
	go func() {
		// after whatever is running now
		for jobBusy() {
			time.Sleep(time.Second)
		}
		_ = startJob(fmt.Sprintf("Getting mod %d from Nexus", l.Mod), func() error { return nexusInstall(link) })
	}()
	return nil
}
