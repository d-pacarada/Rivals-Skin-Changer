package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Updating the app itself from its GitHub releases. At start (and every few hours) the app
// asks GitHub for the latest release; a newer one shows a pop-up. Updating downloads the
// release's exe and its .sha256, checks one against the other, puts the new exe in place of
// the running one (Windows lets a running exe be renamed, not deleted: it becomes
// "<name>.old", removed at the next start) and starts it.

const (
	updateRepo  = "d-pacarada/Rivals-Skin-Changer"
	updateAsset = "Rivals-Skin-Changer.exe"
	updateEvery = 6 * time.Hour
)

var updateAPI = "https://api.github.com/repos/" + updateRepo + "/releases/latest"

var updateClient = &http.Client{Timeout: 20 * time.Second}

// AppUpdate is a release newer than the running app.
type AppUpdate struct {
	Version string `json:"version"` // "62"
	Title   string `json:"title"`
	Notes   string `json:"notes"`
	Page    string `json:"page"`
	exe     string
	sha     string
}

var appUpdate struct {
	sync.Mutex
	found   *AppUpdate
	checked time.Time
	err     string
}

// versionNumber reads "v62" or "62" (0 if it isn't one).
func versionNumber(s string) int {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "v"), "V"))
	if err != nil {
		return 0
	}
	return n
}

// checkAppUpdate asks GitHub for the latest release.
func checkAppUpdate() (*AppUpdate, error) {
	req, err := http.NewRequest("GET", updateAPI, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", appName+"/"+appVersionTag)
	resp, err := updateClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't reach GitHub: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errors.New("no release found on GitHub (the repository may be private)")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	var rel struct {
		Tag    string `json:"tag_name"`
		Name   string `json:"name"`
		Body   string `json:"body"`
		Page   string `json:"html_url"`
		Draft  bool   `json:"draft"`
		Pre    bool   `json:"prerelease"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, err
	}
	latest, have := versionNumber(rel.Tag), versionNumber(appVersionTag)
	if rel.Draft || rel.Pre || latest == 0 || latest <= have {
		return nil, nil
	}
	u := &AppUpdate{Version: strconv.Itoa(latest), Title: rel.Name, Notes: rel.Body, Page: rel.Page}
	for _, a := range rel.Assets {
		switch a.Name {
		case updateAsset:
			u.exe = a.URL
		case updateAsset + ".sha256":
			u.sha = a.URL
		}
	}
	if u.exe == "" || u.sha == "" {
		return nil, nil // its files aren't up yet (the release workflow is still building)
	}
	return u, nil
}

// refreshAppUpdate checks now and remembers what it found.
func refreshAppUpdate() {
	u, err := checkAppUpdate()
	appUpdate.Lock()
	defer appUpdate.Unlock()
	appUpdate.checked = time.Now()
	if err != nil {
		if appUpdate.err != err.Error() {
			logf("Update check: %v", err)
		}
		appUpdate.err = err.Error()
		return
	}
	appUpdate.err = ""
	if u != nil && (appUpdate.found == nil || appUpdate.found.Version != u.Version) {
		logf("Update check: version %s is out", u.Version)
	}
	appUpdate.found = u
}

// watchAppUpdates checks soon after start and then every updateEvery.
func watchAppUpdates() {
	time.Sleep(2 * time.Second)
	for {
		refreshAppUpdate()
		time.Sleep(updateEvery)
	}
}

// appUpdateStatus is the update to offer, unless the user skipped that version.
func appUpdateStatus(s State) map[string]any {
	appUpdate.Lock()
	defer appUpdate.Unlock()
	out := map[string]any{"version": appVersionTag}
	if u := appUpdate.found; u != nil && u.Version != s.SkipUpdate {
		out["update"] = u
	}
	return out
}

// installAppUpdate downloads the update, checks it and puts it in place of the running exe.
// It returns the exe to start.
func installAppUpdate(u *AppUpdate) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	return exe, replaceExe(u, exe)
}

// replaceExe downloads the update and puts it at exe; the old one becomes "<exe>.old".
func replaceExe(u *AppUpdate, exe string) error {
	sumText, err := fetchSmall(u.sha)
	if err != nil {
		return fmt.Errorf("couldn't get the update's checksum: %v", err)
	}
	f := strings.Fields(sumText)
	if len(f) == 0 || len(f[0]) != 64 {
		return errors.New("the update's checksum file isn't readable")
	}
	want := strings.ToLower(f[0])
	jlog("Downloading version %s…", u.Version)
	tmp := exe + ".new"
	got, err := downloadHashed(u.exe, tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("couldn't download the update: %v", err)
	}
	if got != want {
		_ = os.Remove(tmp)
		return errors.New("the download doesn't match the release's checksum, so it wasn't used")
	}
	jlog("Checked: it matches the release's checksum")
	old := exe + ".old"
	_ = os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("couldn't replace the app in %s: %v", filepath.Dir(exe), err)
	}
	if err := os.Rename(tmp, exe); err != nil {
		_ = os.Rename(old, exe)
		_ = os.Remove(tmp)
		return fmt.Errorf("couldn't put the new version in place: %v", err)
	}
	return nil
}

// restartInto starts exe and ends this run.
func restartInto(exe string) {
	cmd := exec.Command(exe)
	cmd.Dir = filepath.Dir(exe)
	if err := cmd.Start(); err != nil {
		logf("✗ Couldn't start the new version: %v", err)
		return
	}
	logf("Restarting into the new version")
	time.Sleep(700 * time.Millisecond) // let the window get its last answer
	os.Exit(0)
}

// removeOldExe deletes the copy an update left behind.
func removeOldExe() {
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(exe + ".old")
		_ = os.Remove(exe + ".new")
	}
}

func fetchSmall(url string) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", appName+"/"+appVersionTag)
	resp, err := updateClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New(resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return string(b), err
}

// downloadHashed writes url to path and returns its SHA-256.
func downloadHashed(url, path string) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", appName+"/"+appVersionTag)
	resp, err := downloadClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New(resp.Status)
	}
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 200<<20))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
