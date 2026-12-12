package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"time"
)

// The app's log: one file a day in <data>/logs (2026-12-12.log), kept logKeepDays days and
// at most logTotalCap in all. It holds what each task printed, the errors the app showed,
// errors in the window's own script, and crashes (with the Go runtime's own report), so a
// problem can be looked at after it happened. The Nexus key never goes in, and the user's
// own folder shows as %USERPROFILE%, so a log can be shared.

const (
	logKeepDays = 14
	logFileCap  = 8 << 20  // one day's file; later lines that day are left out
	logTotalCap = 40 << 20 // every file together; the oldest go first
)

var applog struct {
	sync.Mutex
	day     string
	f       *os.File
	size    int64
	full    bool
	secrets []string
	home    string
}

// logNow is the clock the log uses (tests set it).
var logNow = time.Now

var logFileRe = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})\.log$`)

func logsDir() string { return filepath.Join(dataDir, "logs") }

// initLog opens today's log, drops old ones and writes what the app runs with.
func initLog() {
	applog.Lock()
	if h, err := os.UserHomeDir(); err == nil && len(h) > 3 {
		applog.home = h
	}
	applog.Unlock()
	s := snapshot()
	setLogSecrets(s.NexusKey)
	logf("=== %s %s started (%s)", appName, appVersionTag, osVersion())
	logf("data folder: %s", dataDir)
	if validPaks(s.Paks) {
		build := steamBuildID(s.Paks)
		if build == "" {
			build = "not from Steam"
		}
		logf("game: %s (Steam build %s, files %s)", s.Paks, build, gameFingerprint(s.Paks))
	} else {
		logf("game: folder not set")
	}
	logf("swaps: %d saved", len(s.Swaps))
}

// setLogSecrets names text the log must never show (the Nexus key).
func setLogSecrets(secrets ...string) {
	applog.Lock()
	defer applog.Unlock()
	applog.secrets = applog.secrets[:0]
	for _, s := range secrets {
		if len(s) >= 8 {
			applog.secrets = append(applog.secrets, s)
		}
	}
}

// logf writes one line (or several) to today's log, each with the time.
func logf(format string, a ...any) {
	msg := format
	if len(a) > 0 {
		msg = fmt.Sprintf(format, a...)
	}
	applog.Lock()
	defer applog.Unlock()
	now := logNow()
	if !openLogDay(now) {
		return
	}
	msg = cleanLogText(msg)
	var b strings.Builder
	stamp := now.Format("15:04:05")
	for i, line := range strings.Split(strings.TrimRight(msg, "\n"), "\n") {
		if i == 0 {
			b.WriteString(stamp + "  " + line + "\n")
		} else {
			b.WriteString("          " + line + "\n")
		}
	}
	writeLog(b.String())
}

// cleanLogText keeps the Nexus key and the user's folder name out (applog held).
func cleanLogText(s string) string {
	for _, k := range applog.secrets {
		s = strings.ReplaceAll(s, k, "<Nexus key>")
	}
	if h := applog.home; h != "" {
		s = replaceFold(s, h, "%USERPROFILE%")
	}
	return s
}

// replaceFold replaces old in s whatever its letter case (Windows paths).
func replaceFold(s, old, repl string) string {
	lower, lold := strings.ToLower(s), strings.ToLower(old)
	if len(lower) != len(s) || len(lold) != len(old) {
		return strings.ReplaceAll(s, old, repl) // case changes that change lengths: exact only
	}
	if !strings.Contains(lower, lold) {
		return s
	}
	var b strings.Builder
	for {
		i := strings.Index(lower, lold)
		if i < 0 {
			break
		}
		b.WriteString(s[:i] + repl)
		s, lower = s[i+len(old):], lower[i+len(old):]
	}
	b.WriteString(s)
	return b.String()
}

// writeLog appends to today's file up to its cap (applog held, file open).
func writeLog(text string) {
	if applog.full {
		return
	}
	if applog.size+int64(len(text)) > logFileCap {
		applog.full = true
		text = logNow().Format("15:04:05") + "  … today's log is full; later lines today are left out\n"
	}
	n, _ := applog.f.WriteString(text)
	applog.size += int64(n)
}

// openLogDay makes sure the file for now's day is open (applog held). A new day starts a
// new file and drops old ones.
func openLogDay(now time.Time) bool {
	day := now.Format("2006-01-02")
	if applog.f != nil && applog.day == day {
		return true
	}
	if dataDir == "" {
		return false // before the data folder is known
	}
	dir := logsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(dir, day+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return false
	}
	continued := applog.f != nil
	if applog.f != nil {
		_ = applog.f.Close()
	}
	applog.f, applog.day, applog.full, applog.size = f, day, false, 0
	if info, err := f.Stat(); err == nil {
		applog.size = info.Size()
		applog.full = applog.size >= logFileCap
	}
	// a crash (an unrecovered panic in any goroutine) writes the Go runtime's report here
	_ = debug.SetCrashOutput(f, debug.CrashOptions{})
	pruneLogs(dir, now)
	if continued {
		writeLog(now.Format("15:04:05") + "  " + appName + " " + appVersionTag + ", still running\n")
	}
	return true
}

// pruneLogs deletes logs older than logKeepDays, then the oldest until all fit logTotalCap.
// Today's file stays.
func pruneLogs(dir string, now time.Time) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	today := now.Format("2006-01-02")
	oldest := now.AddDate(0, 0, -(logKeepDays - 1)).Format("2006-01-02")
	type logFile struct {
		name string
		size int64
	}
	var keep []logFile
	var total int64
	for _, e := range ents {
		m := logFileRe.FindStringSubmatch(e.Name())
		if m == nil || e.IsDir() {
			continue
		}
		if m[1] < oldest {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		keep = append(keep, logFile{e.Name(), info.Size()})
		total += info.Size()
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].name < keep[j].name })
	for _, f := range keep {
		if total <= logTotalCap || strings.HasPrefix(f.name, today) {
			break
		}
		if os.Remove(filepath.Join(dir, f.name)) == nil {
			total -= f.size
		}
	}
}

// logPanic writes a recovered panic with its stack.
func logPanic(where string, e any) {
	logf("✗ internal error in %s: %v\n%s", where, e, debug.Stack())
}

// recentLog is the newest log's text, at most max bytes from its end (cut at a line).
func recentLog(max int) (string, string) {
	applog.Lock()
	day := applog.day
	applog.Unlock()
	if day == "" {
		day = logNow().Format("2006-01-02")
	}
	p := filepath.Join(logsDir(), day+".log")
	b, err := os.ReadFile(p)
	if err != nil {
		return "", p
	}
	if len(b) > max {
		b = b[len(b)-max:]
		if i := strings.IndexByte(string(b), '\n'); i >= 0 && i < len(b)-1 {
			b = b[i+1:] // from the first whole line, unless the last line alone is longer
		}
	}
	return string(b), p
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}
