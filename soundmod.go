package main

// Sound mods that pack whole voice lines into a sound bank make the game load (and keep)
// tens of megabytes at once, which stalls it. The game's own banks keep only the first
// part of each streamed sound and read the rest from a separate .wem file when it plays.
// optimizeSoundBank rebuilds a mod's bank that way: the game's current bank, with the
// mod's sounds swapped in, and the mod's audio for each streamed sound as its own file.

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
	"strconv"
	"strings"
	"sync"
	"time"
)

const wwSound = 2

// wwSourceRef is where a sound object names its audio: stream type and in-bank size.
type wwSourceRef struct {
	obj    int // index into bank objs
	stream byte
	mem    uint32
}

// soundSources maps each audio source ID to the sound objects that play it.
// A v145 sound object starts: ID, plugin ID, stream type, source ID, in-memory size.
func (bk *wwBank) soundSources() map[uint32][]wwSourceRef {
	le := binary.LittleEndian
	out := map[uint32][]wwSourceRef{}
	for i, o := range bk.objs {
		if o.typ != wwSound || len(o.data) < 18 {
			continue
		}
		src := le.Uint32(o.data[9:])
		out[src] = append(out[src], wwSourceRef{i, o.data[8], le.Uint32(o.data[13:])})
	}
	return out
}

// setMem sets a sound object's in-bank size for its audio.
func (bk *wwBank) setMem(obj int, n uint32) {
	d := append([]byte{}, bk.objs[obj].data...)
	binary.LittleEndian.PutUint32(d[13:], n)
	bk.objs[obj].data = d
}

func (bk *wwBank) setMedia(id uint32, data []byte) {
	for i := range bk.media {
		if bk.media[i].id == id {
			bk.media[i].data = data
			return
		}
	}
	bk.media = append(bk.media, wwMedia{id, data})
}

// SoundOptimize says what optimizeSoundBank did.
type SoundOptimize struct {
	Streamed int // sounds now read from their own file
	InBank   int // short sounds kept whole in the bank, as the game does
	Same     int // sounds the mod leaves as they are
	Unknown  int // sounds the game's bank no longer has
	Before   int // bank size before
	After    int // bank size after
}

// optimizeSoundBank returns the game's bank with the mod's audio swapped in, plus the files
// the streamed sounds read from (by source ID). game is the bank as the game ships it now;
// with none, the mod's own bank is rebuilt.
func optimizeSoundBank(game, mod []byte) ([]byte, map[uint32][]byte, SoundOptimize, error) {
	var st SoundOptimize
	st.Before = len(mod)
	mb, err := parseBank(mod)
	if err != nil {
		return nil, nil, st, err
	}
	base := mb
	if game != nil {
		if base, err = parseBank(game); err != nil {
			return nil, nil, st, err
		}
		if base.bankID() != mb.bankID() {
			return nil, nil, st, errors.New("the mod's sound bank is a different bank from the game's")
		}
	}
	baseMedia := map[uint32][]byte{}
	for _, m := range base.media {
		baseMedia[m.id] = m.data
	}
	modMedia := map[uint32][]byte{}
	for _, m := range mb.media {
		modMedia[m.id] = m.data
	}
	files := map[uint32][]byte{}
	srcs := base.soundSources()
	for id, refs := range srcs {
		m, ok := modMedia[id]
		if !ok {
			continue
		}
		had, inBank := baseMedia[id]
		if game != nil && inBank && bytes.Equal(had, m) {
			st.Same++
			continue
		}
		switch refs[0].stream {
		case 0: // played from the bank: keep it whole there
			base.setMedia(id, m)
			for _, r := range refs {
				base.setMem(r.obj, uint32(len(m)))
			}
			st.InBank++
		default: // streamed: the bank keeps only the first part
			pre := int(refs[0].mem)
			if inBank && game != nil {
				pre = len(had)
			}
			if len(m) <= pre {
				// no more than the first part: the rest still comes from the game's file
				base.setMedia(id, m)
				for _, r := range refs {
					base.setMem(r.obj, uint32(len(m)))
				}
				st.InBank++
				continue
			}
			files[id] = m
			if refs[0].stream == 1 && pre > 0 {
				base.setMedia(id, m[:pre])
				for _, r := range refs {
					base.setMem(r.obj, uint32(pre))
				}
			}
			st.Streamed++
		}
	}
	for id := range modMedia {
		if _, ok := srcs[id]; !ok {
			st.Unknown++
		}
	}
	out := base.encode()
	st.After = len(out)
	return out, files, st, nil
}

// soundMediaPath is where the game reads a streamed sound: Media/<language>/<2 digits>/<id>.wem
// next to the bank's language folder.
func soundMediaPath(bankPath string, id uint32) string {
	dir := path.Dir(bankPath) // Marvel/Content/WwiseAudio[/<language>]
	root, lang := dir, ""
	if !strings.EqualFold(path.Base(dir), "WwiseAudio") {
		root, lang = path.Dir(dir), path.Base(dir)
	}
	s := strconv.FormatUint(uint64(id), 10)
	sub := s
	if len(s) > 2 {
		sub = s[:2]
	}
	p := root + "/Media/"
	if lang != "" {
		p += lang + "/"
	}
	return p + sub + "/" + s + ".wem"
}

func (s SoundOptimize) String() string {
	kept := ""
	if s.InBank > 0 {
		kept = fmt.Sprintf(", %d short ones kept in the bank", s.InBank)
	}
	return fmt.Sprintf("%d sounds now stream from their own file%s; bank %s → %s",
		s.Streamed, kept, mb(int64(s.Before)), mb(int64(s.After)))
}

// ---- sound mods in the mod list ----

// soundInfo is what an old-format mod's .pak holds in the game's sound folder.
type soundInfo struct {
	Sound bool     // it changes sounds
	Heavy bool     // a bank is far bigger than the game's: it stalls the game when it loads
	Skins []string // skins whose banks it changes (bnk_vo_1048001 -> 1048001)
	// skins whose effect, lobby or breath banks it changes (the ones swaps build on)
	BankSkins []string
	Voice     bool // voice lines (bnk_vo_) rather than effects
}

var (
	soundCache = struct {
		sync.Mutex
		m map[string]soundInfo // pak path|size|mtime
	}{m: map[string]soundInfo{}}
	gameBankCache = struct {
		sync.Mutex
		key   string
		sizes map[string]uint64 // lower-case bank path -> size in the game
	}{}
	bankSkinRe = regexp.MustCompile(`_(\d{7})\.bnk$`)
)

const soundPrefix = "marvel/content/wwiseaudio/"

// gameBankSizes lists the size of each sound bank the game ships (newest patch wins).
func gameBankSizes(paks, aes string) map[string]uint64 {
	arcs := gamePaks(paks)
	key := paks
	for _, p := range arcs {
		if fi, err := os.Stat(p); err == nil {
			key += fmt.Sprintf("|%s|%d|%d", filepath.Base(p), fi.Size(), fi.ModTime().Unix())
		}
	}
	gameBankCache.Lock()
	defer gameBankCache.Unlock()
	if gameBankCache.key == key && gameBankCache.sizes != nil {
		return gameBankCache.sizes
	}
	sizes := map[string]uint64{}
	for _, p := range arcs {
		a, err := openPakArchive(p, aes)
		if err != nil {
			continue
		}
		for _, n := range a.Names() {
			if strings.HasPrefix(n, soundPrefix) && strings.HasSuffix(n, ".bnk") {
				if _, seen := sizes[n]; !seen {
					if sz, ok := a.Size(n); ok {
						sizes[n] = sz
					}
				}
			}
		}
		a.Close()
	}
	gameBankCache.key, gameBankCache.sizes = key, sizes
	return sizes
}

// modSoundInfo looks at an old-format mod's .pak (its index only: no unpacking).
func modSoundInfo(pak, paks, aes string) soundInfo {
	fi, err := os.Stat(pak)
	if err != nil {
		return soundInfo{}
	}
	ck := fmt.Sprintf("%s|%d|%d", pak, fi.Size(), fi.ModTime().UnixNano())
	soundCache.Lock()
	if si, ok := soundCache.m[ck]; ok {
		soundCache.Unlock()
		return si
	}
	soundCache.Unlock()
	var si soundInfo
	a, err := openPakArchive(pak, aes)
	if err == nil {
		var game map[string]uint64
		seen := map[string]bool{}
		for _, n := range a.Names() {
			if !strings.HasPrefix(n, soundPrefix) {
				continue
			}
			si.Sound = true
			if !strings.HasSuffix(n, ".bnk") {
				continue
			}
			if strings.Contains(path.Base(n), "bnk_vo_") {
				si.Voice = true
			}
			if m := bankSkinRe.FindStringSubmatch(n); m != nil && !seen[m[1]] {
				seen[m[1]] = true
				si.Skins = append(si.Skins, m[1])
			}
			if m := bankSkinRe.FindStringSubmatch(n); m != nil && !strings.Contains(path.Base(n), "bnk_vo_") && !contains(si.BankSkins, m[1]) {
				si.BankSkins = append(si.BankSkins, m[1])
			}
			sz, ok := a.Size(n)
			if !ok {
				continue
			}
			if game == nil {
				game = gameBankSizes(paks, aes)
			}
			if g, ok := game[n]; ok {
				si.Heavy = si.Heavy || sz > 3*g+4<<20
			} else {
				si.Heavy = si.Heavy || sz > 16<<20
			}
		}
		a.Close()
		sort.Strings(si.Skins)
		sort.Strings(si.BankSkins)
	}
	soundCache.Lock()
	soundCache.m[ck] = si
	soundCache.Unlock()
	return si
}

// OptimizeSoundMod rebuilds an old-format sound mod so its banks are the size of the game's
// and its audio streams from separate files. The original is kept in the app's backups.
func OptimizeSoundMod(paks, key, aes string) (string, error) {
	m := findMod(paks, key)
	if m == nil {
		return "", errors.New("mod not found")
	}
	if m.utoc != "" {
		return "", errors.New("only old-format (.pak) sound mods can be optimized")
	}
	for _, f := range m.files {
		if strings.EqualFold(filepath.Ext(f), ".pak") {
			return optimizeSoundPak(f, paks, aes)
		}
	}
	return "", errors.New("the mod has no .pak")
}

func optimizeSoundPak(pak, paks, aes string) (string, error) {
	a, err := openPakArchive(pak, aes)
	if err != nil {
		return "", err
	}
	var files []pakFile
	have := map[string]int{}
	var total SoundOptimize
	changed := false
	add := func(p string, d []byte) {
		k := pakKey(p)
		if i, ok := have[k]; ok {
			files[i].Data = d
			return
		}
		have[k] = len(files)
		files = append(files, pakFile{Path: p, Data: d, Encrypt: true})
	}
	for _, n := range a.Names() {
		d, err := a.Read(n)
		if err != nil {
			a.Close()
			return "", fmt.Errorf("%s: %w", n, err)
		}
		p := a.Path(n)
		if strings.HasPrefix(n, soundPrefix) && strings.HasSuffix(n, ".bnk") {
			game, _, gerr := readGameFile(paks, aes, p)
			if gerr != nil {
				game = nil
			}
			out, wems, st, oerr := optimizeSoundBank(game, d)
			// already repacked (or nothing whole in it): the result is the bank it has
			if oerr == nil && (st.Streamed > 0 || !bytes.Equal(out, d)) {
				add(p, out)
				for id, w := range wems {
					add(soundMediaPath(p, id), w)
				}
				total.Streamed += st.Streamed
				total.InBank += st.InBank
				total.Before += st.Before
				total.After += st.After
				changed = true
				continue
			}
		}
		add(p, d)
	}
	a.Close()
	if !changed {
		return "Its sound banks are already the size of the game's: nothing to change", nil
	}
	b, err := buildPak(aes, files)
	if err != nil {
		return "", err
	}
	// keep the original where the game can't see it
	bak := filepath.Join(dataDir, "backups", strings.TrimSuffix(filepath.Base(pak), ".pak")+"-"+time.Now().Format("20060102-150405")+".pak")
	if err := os.MkdirAll(filepath.Dir(bak), 0o755); err != nil {
		return "", err
	}
	if err := copyFile(pak, bak); err != nil {
		return "", err
	}
	tmp := pak + ".part"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, pak); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return total.String() + ". The original is kept in " + filepath.Dir(bak), nil
}
