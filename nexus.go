package main

// Nexus Mods update checks. A downloaded mod's Nexus page comes from what it was installed
// from: Nexus names downloads "<name>-<mod id>-<version>-<time>.zip", or folders
// "<name> <mod id> <version> <date> <code>". For mods installed before, the user's
// Downloads folder is looked through for the download a mod's files came from; a link
// pasted in a mod's Edit window wins over both. With the user's personal API key (Nexus
// allows those for personal-use apps), the app asks Nexus for each page's current version
// at most once a day, or when asked.

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	nexusGame      = "marvelrivals"
	galactaNexusID = 12806
	nexusEvery     = 20 * time.Hour
	appName        = "Rivals Skin Changer"
)

// appVersionTag is the app's version. Release builds set it from the release's tag
// (-ldflags "-X main.appVersionTag=61").
var appVersionTag = "62"

var nexusAPI = "https://api.nexusmods.com/v1"

// NexusRef is where a mod is on Nexus.
type NexusRef struct {
	ID      int    `json:"id"`
	Version string `json:"version,omitempty"` // the version installed, when known
	From    string `json:"from,omitempty"`    // "install", "downloads" or "you"
}

// NexusMod is what Nexus said about a mod page.
type NexusMod struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
	Updated int64  `json:"updated,omitempty"` // unix seconds
	Status  string `json:"status,omitempty"`  // "published", "hidden", "removed", …
	Checked int64  `json:"checked,omitempty"`
	Err     string `json:"err,omitempty"`
}

// NexusView is a mod's Nexus line in the mods list.
type NexusView struct {
	ID        int    `json:"id"`
	URL       string `json:"url"`
	Installed string `json:"installed,omitempty"`
	Latest    string `json:"latest,omitempty"`
	Updated   int64  `json:"updated,omitempty"`
	Status    string `json:"status,omitempty"`
	Update    bool   `json:"update,omitempty"` // a newer version is on Nexus
	Newer     bool   `json:"newer,omitempty"`  // ... or (version unknown) the page changed after it was installed
	From      string `json:"from,omitempty"`
}

func nexusURL(id int) string {
	return fmt.Sprintf("https://www.nexusmods.com/%s/mods/%d", nexusGame, id)
}

var (
	nexusDownloadRe = regexp.MustCompile(`^(.+?)-(\d{1,7})-([0-9][0-9A-Za-z\-_.]*?)-(\d{9,11})$`)
	nexusFolderRe   = regexp.MustCompile(`^(.+) (\d{1,7}) (\S+) \d{4}-\d{2}-\d{2}T\d{2}-\d{2}Z \S+$`)
	nexusLinkRe     = regexp.MustCompile(`(?i)nexusmods\.com/(?:games/)?` + nexusGame + `/mods/(\d{1,7})`)
)

// parseNexusName reads a Nexus download's mod ID and version from its file or folder name.
func parseNexusName(name string) (int, string, bool) {
	base := filepath.Base(name)
	for _, e := range []string{".zip", ".rar", ".7z"} {
		if strings.HasSuffix(strings.ToLower(base), e) {
			base = base[:len(base)-len(e)]
		}
	}
	if m := nexusFolderRe.FindStringSubmatch(base); m != nil {
		id, _ := strconv.Atoi(m[2])
		return id, m[3], id > 0
	}
	if m := nexusDownloadRe.FindStringSubmatch(base); m != nil {
		id, _ := strconv.Atoi(m[2])
		return id, strings.ReplaceAll(m[3], "-", "."), id > 0
	}
	return 0, "", false
}

// parseNexusLink reads a mod ID from a Nexus link or a bare number.
func parseNexusLink(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if m := nexusLinkRe.FindStringSubmatch(s); m != nil {
		id, _ := strconv.Atoi(m[1])
		return id, id > 0
	}
	if id, err := strconv.Atoi(s); err == nil && id > 0 && id < 10000000 {
		return id, true
	}
	return 0, false
}

// ---- versions ----

var verPartRe = regexp.MustCompile(`\d+|[A-Za-z]+`)

func normVersion(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	v = strings.TrimPrefix(v, "version")
	v = strings.TrimLeft(v, " v")
	return strings.Join(verPartRe.FindAllString(v, -1), ".")
}

// versionNewer says whether version b is newer than a (numbers compared as numbers; a
// version that isn't comparable is newer when it differs).
func versionNewer(a, b string) bool {
	na, nb := normVersion(a), normVersion(b)
	if na == "" || nb == "" || na == nb {
		return false
	}
	pa, pb := strings.Split(na, "."), strings.Split(nb, ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y string
		if i < len(pa) {
			x = pa[i]
		}
		if i < len(pb) {
			y = pb[i]
		}
		if x == y {
			continue
		}
		xi, ex := strconv.Atoi(x)
		yi, ey := strconv.Atoi(y)
		switch {
		case ex == nil && ey == nil:
			return yi > xi
		case x == "": // 1.2 -> 1.2.1 or 1.2a
			return true
		case y == "":
			return false
		default:
			return y > x
		}
	}
	return false
}

// ---- the API ----

var nexusClient = &http.Client{Timeout: 20 * time.Second}

var errNexusKey = errors.New("Nexus didn't accept the API key: copy it again from your Nexus account's API keys page")

func nexusGet(key, path string, out any) error {
	req, err := http.NewRequest("GET", nexusAPI+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("apikey", key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Application-Name", appName)
	req.Header.Set("Application-Version", appVersionTag)
	resp, err := nexusClient.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't reach Nexus: %v", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return errNexusKey
	case resp.StatusCode == 404:
		return fs.ErrNotExist
	case resp.StatusCode == 429:
		return errors.New("Nexus asks to slow down: it'll be tried again later")
	case resp.StatusCode != 200:
		return fmt.Errorf("Nexus answered %s", resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// nexusValidate checks a key and says whose it is.
func nexusValidate(key string) (string, error) {
	var u struct {
		Name string `json:"name"`
	}
	if err := nexusGet(key, "/users/validate.json", &u); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", errNexusKey
		}
		return "", err
	}
	return u.Name, nil
}

func nexusModInfo(key string, id int) (NexusMod, error) {
	var m struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		Updated   int64  `json:"updated_timestamp"`
		Status    string `json:"status"`
		Available bool   `json:"available"`
	}
	err := nexusGet(key, fmt.Sprintf("/games/%s/mods/%d.json", nexusGame, id), &m)
	if errors.Is(err, fs.ErrNotExist) {
		return NexusMod{Status: "removed"}, nil
	}
	if err != nil {
		return NexusMod{}, err
	}
	st := m.Status
	if st == "" && !m.Available {
		st = "hidden"
	}
	return NexusMod{Name: m.Name, Version: m.Version, Updated: m.Updated, Status: st}, nil
}

// ---- finding pages ----

// downloadsDir is the user's Downloads folder (tests point it elsewhere).
var downloadsDir = func() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, "Downloads")
}

type nexusDownload struct {
	id      int
	version string
	size    int64 // the mod file's size in it (0: unknown)
	mtime   time.Time
}

// scanDownloads lists the mod files in Nexus downloads (archives and extracted folders
// in the Downloads folder), by lower-case file name.
func scanDownloads(dir string) map[string][]nexusDownload {
	out := map[string][]nexusDownload{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	add := func(name string, d nexusDownload) {
		ext := strings.ToLower(filepath.Ext(name))
		if ext == ".utoc" || ext == ".ucas" || ext == ".pak" {
			k := strings.ToLower(filepath.Base(name))
			out[k] = append(out[k], d)
		}
	}
	for _, e := range ents {
		id, ver, ok := parseNexusName(e.Name())
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		p := filepath.Join(dir, e.Name())
		base := nexusDownload{id: id, version: ver, mtime: info.ModTime()}
		switch ext := strings.ToLower(filepath.Ext(e.Name())); {
		case e.IsDir():
			_ = filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if d.IsDir() && strings.Count(strings.TrimPrefix(f, p), string(filepath.Separator)) > 4 {
					return filepath.SkipDir
				}
				if !d.IsDir() {
					x := base
					if fi, err := d.Info(); err == nil {
						x.size = fi.Size()
					}
					add(f, x)
				}
				return nil
			})
		case ext == ".zip":
			if z, err := zip.OpenReader(p); err == nil {
				for _, f := range z.File {
					x := base
					x.size = int64(f.UncompressedSize64)
					add(f.Name, x)
				}
				z.Close()
			}
		case ext == ".rar" || ext == ".7z":
			for _, n := range listArchive(p) {
				add(n, base)
			}
		}
	}
	return out
}

// listArchive lists a .rar or .7z archive's files (Windows' tar reads both).
var listArchive = func(p string) []string {
	tar := filepath.Join(os.Getenv("SystemRoot"), "System32", "tar.exe")
	if _, err := os.Stat(tar); err != nil {
		tar = "tar"
	}
	cmd := exec.Command(tar, "-tf", p)
	hideWindow(cmd)
	b, err := cmd.Output()
	if err != nil {
		return nil
	}
	return strings.Split(strings.ReplaceAll(string(b), "\r", ""), "\n")
}

// findInDownloads finds the Nexus download a mod's files came from: one with a file of the
// same name (and size, where it says, to pick the version among several downloads).
func findInDownloads(m *Mod, dl map[string][]nexusDownload) (NexusRef, bool) {
	var best *nexusDownload
	bestSize := false
	for _, f := range m.files {
		fi, err := os.Stat(f)
		if err != nil {
			continue
		}
		for i := range dl[strings.ToLower(filepath.Base(f))] {
			d := &dl[strings.ToLower(filepath.Base(f))][i]
			same := d.size > 0 && d.size == fi.Size()
			if best == nil || same && !bestSize || same == bestSize && d.mtime.After(best.mtime) {
				best, bestSize = d, same
			}
		}
	}
	if best == nil {
		return NexusRef{}, false
	}
	return NexusRef{ID: best.id, Version: best.version, From: "downloads"}, true
}

// galactaVersion is the version of the newest Galacta download in the Downloads folder.
func galactaVersion(dir string) string {
	ents, _ := os.ReadDir(dir)
	v := ""
	for _, e := range ents {
		if id, ver, ok := parseNexusName(e.Name()); ok && id == galactaNexusID && (v == "" || versionNewer(v, ver)) {
			v = ver
		}
	}
	return v
}

// ---- checking ----

var nexusRun = struct {
	sync.Mutex
	running bool
	last    string // what the last check said
}{}

// checkNexus finds the Nexus pages of the installed mods that have none yet, then asks Nexus
// about each page not asked in the last day (all of them when force is set).
func checkNexus(force bool) (string, error) {
	nexusRun.Lock()
	if nexusRun.running {
		nexusRun.Unlock()
		return "", errors.New("already checking")
	}
	nexusRun.running = true
	nexusRun.Unlock()
	defer func() {
		nexusRun.Lock()
		nexusRun.running = false
		nexusRun.Unlock()
	}()
	s := snapshot()
	if s.NexusKey == "" {
		return "", errors.New("add your Nexus API key in Settings first")
	}
	mods := ScanMods(s.Paks, retoc(), false)
	// pages found in the Downloads folder for mods that have none
	var dl map[string][]nexusDownload
	found := map[string]NexusRef{}
	for _, m := range mods {
		if m.IsSwap {
			continue
		}
		if meta := s.ModMeta[m.Key]; meta.Nexus != nil {
			continue
		}
		if m.Kind == "galacta" {
			found[m.Key] = NexusRef{ID: galactaNexusID, Version: galactaVersion(downloadsDir()), From: "downloads"}
			continue
		}
		if dl == nil {
			dl = scanDownloads(downloadsDir())
		}
		if r, ok := findInDownloads(m, dl); ok {
			found[m.Key] = r
		}
	}
	ids := map[int]bool{}
	for _, m := range mods {
		if r := found[m.Key]; r.ID > 0 {
			ids[r.ID] = true
		} else if meta := s.ModMeta[m.Key]; meta.Nexus != nil {
			ids[meta.Nexus.ID] = true
		}
	}
	now := time.Now().Unix()
	got := map[int]NexusMod{}
	var firstErr error
	for id := range ids {
		if was, ok := s.NexusMods[id]; ok && !force && was.Err == "" && now-was.Checked < int64(nexusEvery/time.Second) {
			continue
		}
		info, err := nexusModInfo(s.NexusKey, id)
		if errors.Is(err, errNexusKey) {
			firstErr = err
			break
		}
		if err != nil {
			info = s.NexusMods[id]
			info.Err = err.Error()
			if firstErr == nil {
				firstErr = err
			}
		}
		info.Checked = now
		got[id] = info
	}
	withState(func(st *State) {
		if st.NexusMods == nil {
			st.NexusMods = map[int]NexusMod{}
		}
		for id, info := range got {
			st.NexusMods[id] = info
		}
		for k, r := range found {
			meta := st.ModMeta[k]
			if meta.Nexus == nil {
				r := r
				meta.Nexus = &r
				st.ModMeta[k] = meta
			}
		}
		st.NexusChecked = now
	})
	msg := fmt.Sprintf("Checked %d Nexus page(s)", len(got))
	if len(found) > 0 {
		msg += fmt.Sprintf("; found the pages of %d mod(s) in your Downloads folder", len(found))
	}
	nexusRun.Lock()
	nexusRun.last = msg
	nexusRun.Unlock()
	if firstErr != nil {
		logf("Nexus check: %s; ✗ %v", msg, firstErr)
	} else {
		logf("Nexus check: %s", msg)
	}
	return msg, firstErr
}

// maybeCheckNexus runs the daily check in the background when it's due.
func maybeCheckNexus(s State) {
	if s.NexusKey == "" || time.Since(time.Unix(s.NexusChecked, 0)) < nexusEvery {
		return
	}
	nexusRun.Lock()
	busy := nexusRun.running
	nexusRun.Unlock()
	if !busy {
		go func() { _, _ = checkNexus(false) }()
	}
}

// nexusView is a mod's Nexus line, from its page and what Nexus last said.
func nexusView(m *Mod, s *State) *NexusView {
	meta := s.ModMeta[m.Key]
	if meta.Nexus == nil || meta.Nexus.ID == 0 {
		return nil
	}
	r := meta.Nexus
	v := &NexusView{ID: r.ID, URL: nexusURL(r.ID), Installed: r.Version, From: r.From}
	info, ok := s.NexusMods[r.ID]
	if !ok {
		return v
	}
	v.Latest, v.Updated, v.Status = info.Version, info.Updated, info.Status
	if r.Version != "" {
		v.Update = versionNewer(r.Version, info.Version)
	} else if info.Updated > 0 {
		// version unknown: the page changed after its files were installed
		var newest time.Time
		for _, f := range m.files {
			if fi, err := os.Stat(f); err == nil && fi.ModTime().After(newest) {
				newest = fi.ModTime()
			}
		}
		v.Newer = !newest.IsZero() && time.Unix(info.Updated, 0).After(newest.Add(24*time.Hour))
	}
	return v
}

// nexusFromInstall notes the Nexus page of mods installed from a Nexus download.
func nexusFromInstall(source string, files []string) {
	id, ver, ok := parseNexusName(source)
	if !ok {
		return
	}
	keys := map[string]bool{}
	for _, f := range files {
		keys[strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))] = true
	}
	withState(func(s *State) {
		for k := range keys {
			meta := s.ModMeta[k]
			meta.Nexus = &NexusRef{ID: id, Version: ver, From: "install"}
			s.ModMeta[k] = meta
		}
	})
}

// sortedIDs is for tests and logs.
func sortedIDs(m map[int]bool) []int {
	var out []int
	for id := range m {
		out = append(out, id)
	}
	sort.Ints(out)
	return out
}
