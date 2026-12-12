package main

// Skin names, hero names and colour variants (chromas) read from the game's own files,
// so skins added by a patch get their real names and sit under the right skin without
// waiting for the app's built-in lists to be updated.

import (
	"crypto/aes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"
)

// GameText is what the game's English text says about heroes, skins and emotes.
type GameText struct {
	Skins   map[string]string // skin ID -> name
	Chromas map[string]string // colour variant skin ID -> name
	Heroes  map[string]string // hero ID -> name
	Emotes  map[string]string // emote item ID -> name
}

const gameTextPath = "Marvel/Content/Localization/Game/en/Game.locres"

var (
	itemNameRe = regexp.MustCompile(`^MarvelItemTable_(ps)?(\d{7})_ItemName$`)
	heroNameRe = regexp.MustCompile(`^MarvelItemTable_(\d{4})_ItemName$`)
	heroNsRe   = regexp.MustCompile(`^123_Customize_\d{4}_ST$`)
	// emotes (and other 10-digit items) by item; a hero's default emote is named only in
	// its emote table ("DEFAULT")
	emoteNameRe = regexp.MustCompile(`^MarvelItemTable_(\d{10})_ItemName$`)
	// a skin's default emote: <skin><emote> (C&D) or <skin><body><emote> (most heroes)
	emoteDefaultRe = regexp.MustCompile(`^UIHeroEmoteTable_(\d{7})\d?(\d{3})_Name$`)
)

// readGameText reads skin and hero names from the game's localization file.
func readGameText(paks, aesHex string) (*GameText, error) {
	b, _, err := readGameFile(paks, aesHex, gameTextPath)
	if err != nil {
		return nil, err
	}
	return parseGameText(b)
}

func parseGameText(b []byte) (*GameText, error) {
	entries, err := parseLocres(b)
	if err != nil {
		return nil, err
	}
	t := &GameText{Skins: map[string]string{}, Chromas: map[string]string{}, Heroes: map[string]string{}, Emotes: map[string]string{}}
	defaults := map[string]string{}
	for _, e := range entries {
		if !strings.HasPrefix(e.ns, "123_Customize") {
			continue
		}
		name := cleanGameName(e.text)
		if name == "" {
			continue
		}
		if m := itemNameRe.FindStringSubmatch(e.key); m != nil {
			if m[1] != "" {
				t.Chromas[m[2]] = name
			} else {
				t.Skins[m[2]] = name
			}
		} else if m := heroNameRe.FindStringSubmatch(e.key); m != nil && heroNsRe.MatchString(e.ns) {
			t.Heroes[m[1]] = name
		} else if m := emoteNameRe.FindStringSubmatch(e.key); m != nil {
			t.Emotes[m[1]] = name
		} else if m := emoteDefaultRe.FindStringSubmatch(e.key); m != nil {
			if _, ok := defaults[m[1]+m[2]]; !ok {
				defaults[m[1]+m[2]] = name
			}
		}
	}
	for id, n := range defaults {
		if _, ok := t.Emotes[id]; !ok {
			t.Emotes[id] = n
		}
	}
	return t, nil
}

// cleanGameName turns the game's display text into a list name: names written in capitals
// get normal capitalisation, and internal placeholders (unreleased skins have Chinese
// working titles in the English file) are dropped.
func cleanGameName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "Skin_") {
		return ""
	}
	for _, r := range s {
		if unicode.Is(unicode.Han, r) || r == '【' {
			return ""
		}
	}
	if strings.ToUpper(s) != s {
		return s // already mixed case
	}
	out := []rune(strings.ToLower(s))
	start := true
	for i, r := range out {
		if unicode.IsLetter(r) {
			if start {
				out[i] = unicode.ToUpper(r)
			}
			start = false
		} else {
			// a new word starts after a space, hyphen, slash, colon or opening bracket,
			// but not after an apostrophe (Winter's)
			start = r == ' ' || r == '-' || r == '/' || r == ':' || r == '(' || r == '"' || r == '.'
		}
	}
	return romanNumerals(string(out))
}

var romanRe = regexp.MustCompile(`\b(Ii|Iii|Iv|Vi|Vii|Viii|Ix|Xi|Xii)\b`)

func romanNumerals(s string) string {
	return romanRe.ReplaceAllStringFunc(s, strings.ToUpper)
}

type locEntry struct{ ns, key, text string }

// parseLocres reads an Unreal .locres file (format version 2 or 3).
func parseLocres(b []byte) ([]locEntry, error) {
	magic, _ := hex.DecodeString("0e147475674a03fc4a15909dc3377f1b")
	if len(b) < 33 || string(b[:16]) != string(magic) {
		return nil, errors.New("not a .locres file")
	}
	ver := b[16]
	if ver < 2 || ver > 3 {
		return nil, fmt.Errorf("unsupported .locres version %d", ver)
	}
	le := binary.LittleEndian
	strOff := int(int64(le.Uint64(b[17:])))
	p := 25
	bad := errors.New(".locres is damaged")
	u32 := func() (uint32, bool) {
		if p+4 > len(b) {
			return 0, false
		}
		v := le.Uint32(b[p:])
		p += 4
		return v, true
	}
	str := func() (string, bool) {
		n, ok := u32()
		if !ok {
			return "", false
		}
		l := int(int32(n))
		if l >= 0 {
			if p+l > len(b) {
				return "", false
			}
			s := string(b[p : p+l])
			p += l
			return strings.TrimRight(s, "\x00"), true
		}
		l = -l
		if p+2*l > len(b) {
			return "", false
		}
		u := make([]uint16, l)
		for i := range u {
			u[i] = le.Uint16(b[p+2*i:])
		}
		p += 2 * l
		return strings.TrimRight(string(utf16.Decode(u)), "\x00"), true
	}
	// the strings table
	if strOff < 25 || strOff+4 > len(b) {
		return nil, bad
	}
	save := p
	p = strOff
	n, _ := u32()
	if int(n) > len(b)/4 {
		return nil, bad
	}
	texts := make([]string, 0, n)
	for i := 0; i < int(n); i++ {
		s, ok := str()
		if !ok {
			return nil, bad
		}
		p += 4 // reference count
		texts = append(texts, s)
	}
	p = save
	if ver >= 3 {
		p += 4 // entry count
	}
	nns, ok := u32()
	if !ok {
		return nil, bad
	}
	var out []locEntry
	for i := 0; i < int(nns); i++ {
		p += 4 // namespace hash
		ns, ok := str()
		if !ok {
			return nil, bad
		}
		nk, ok := u32()
		if !ok {
			return nil, bad
		}
		for j := 0; j < int(nk); j++ {
			p += 4 // key hash
			key, ok := str()
			if !ok {
				return nil, bad
			}
			p += 4 // source string hash
			idx, ok := u32()
			if !ok || int(idx) >= len(texts) {
				return nil, bad
			}
			out = append(out, locEntry{ns, key, texts[idx]})
		}
	}
	return out, nil
}

// ---- which skin a colour variant belongs to ----

// chromaBases finds the skin each colour variant recolors. A colour variant has no models
// of its own: its blueprints import another skin's models (or that skin's blueprint), so
// the skin whose files they import is the one it recolors. The import lists come from the
// game's container headers, which are stored uncompressed. paths are the game's
// Characters/<hero>/<skin>/... package files.
func chromaBases(paks, aesHex string, chromas []string, paths []string) (map[string]string, error) {
	type pkg struct {
		skin   string
		weight int
	}
	isChroma := map[string]bool{}
	for _, c := range chromas {
		isChroma[c] = true
	}
	owner := map[uint64]pkg{}      // package -> the skin folder it is in
	roots := map[string][]uint64{} // colour variant -> its top-level blueprints
	heroOf := map[string]bool{}    // heroes that have colour variants
	for _, c := range chromas {
		heroOf[c[:4]] = true
	}
	for _, p := range paths {
		m := skinPathRe.FindStringSubmatchIndex(p)
		if m == nil {
			continue
		}
		hero, skin := p[m[2]:m[3]], p[m[4]:m[5]]
		if !heroOf[hero] {
			continue
		}
		rest := p[m[1]:]
		// game content (Marvel/Content/...) or a plugin's (Marvel/Plugins/<P>/Content/...)
		name := relPackage(p)
		if name == "" {
			continue
		}
		id := packageID(name)
		low := strings.ToLower(rest)
		w := 1
		if (strings.HasPrefix(low, "meshes/") || strings.HasPrefix(low, "mesh/")) && strings.HasPrefix(strings.ToLower(filepathBase(rest)), "sk_") {
			w = 10
		}
		owner[id] = pkg{skin, w}
		if isChroma[skin] && !strings.Contains(rest, "/") {
			roots[skin] = append(roots[skin], id)
		}
	}
	want := map[uint64]bool{}
	for _, ids := range roots {
		for _, id := range ids {
			want[id] = true
		}
	}
	imports := map[uint64][]uint64{}
	var firstErr error
	for _, utoc := range gameArchives(paks, ".utoc") {
		got, err := containerImports(utoc, aesHex, want)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", strings.TrimSuffix(filepathBase(utoc), ".utoc"), err)
			}
			continue
		}
		for id, imp := range got {
			if _, seen := imports[id]; !seen { // newest patch first: it wins
				imports[id] = imp
			}
		}
	}
	out := map[string]string{}
	for _, c := range chromas {
		score := map[string]int{}
		for _, r := range roots[c] {
			for _, x := range imports[r] {
				if o, ok := owner[x]; ok && o.skin != c && o.skin[:4] == c[:4] {
					score[o.skin] += o.weight
				}
			}
		}
		base, best := "", 0
		for s, n := range score {
			// the Default skin's blueprint is a parent of most skins': only pick it when
			// nothing else is imported
			if strings.HasSuffix(s, "001") || strings.HasSuffix(s, "000") {
				continue
			}
			if n > best || (n == best && s < base) {
				base, best = s, n
			}
		}
		if base == "" {
			for s := range score {
				if strings.HasSuffix(s, "001") {
					base = s
				}
			}
		}
		if base != "" {
			out[c] = base
		}
	}
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}

func filepathBase(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

// containerImports reads a container's header and returns the packages each wanted
// package imports.
func containerImports(utoc, aesHex string, want map[uint64]bool) (map[uint64][]uint64, error) {
	toc, err := os.ReadFile(utoc)
	if err != nil {
		return nil, err
	}
	l, err := parseTocLayout(toc)
	if err != nil {
		return nil, err
	}
	hdr := -1
	for i := 0; i < l.entries; i++ {
		if toc[tocHeaderSize+12*i+11] == ioChunkContainerHeader {
			hdr = i
			break
		}
	}
	if hdr < 0 {
		return nil, nil
	}
	d, err := readTocChunk(utoc, toc, l, aesHex, hdr)
	if err != nil {
		return nil, err
	}
	return parseContainerHeader(d, want)
}

// readGameChunk reads one chunk of a game container (decrypted, decompressed).
func readGameChunk(utoc, aesHex string, entry int) ([]byte, error) {
	toc, err := os.ReadFile(utoc)
	if err != nil {
		return nil, err
	}
	l, err := parseTocLayout(toc)
	if err != nil {
		return nil, err
	}
	return readTocChunk(utoc, toc, l, aesHex, entry)
}

func readTocChunk(utoc string, toc []byte, l tocLayout, aesHex string, entry int) ([]byte, error) {
	le := binary.LittleEndian
	blockSize := uint64(le.Uint32(toc[44:]))
	if blockSize == 0 {
		return nil, errors.New("bad block size")
	}
	if entry < 0 || entry >= l.entries {
		return nil, errors.New("no such chunk")
	}
	olAt := tocHeaderSize + 12*l.entries
	e := toc[olAt+10*entry : olAt+10*entry+10]
	var off, size uint64
	for k := 0; k < 5; k++ {
		off = off<<8 | uint64(e[k])
		size = size<<8 | uint64(e[5+k])
	}
	if size == 0 || size > 1<<30 {
		return nil, errors.New("bad chunk size")
	}
	cas, err := os.Open(strings.TrimSuffix(utoc, ".utoc") + ".ucas")
	if err != nil {
		return nil, err
	}
	defer cas.Close()
	var block cipherBlock
	if l.flags&tocFlagEncrypted != 0 {
		key, err := hex.DecodeString(strings.TrimPrefix(strings.TrimPrefix(aesHex, "0x"), "0X"))
		if err != nil || len(key) != 32 {
			return nil, errors.New("the game is encrypted and the AES key is missing")
		}
		c, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		block = c
	}
	data := make([]byte, 0, size)
	first, last := off/blockSize, (off+size-1)/blockSize
	for k := first; k <= last; k++ {
		if int(k) >= l.blocks {
			return nil, errors.New("chunk outside the file")
		}
		blk := readTocBlock(toc[l.blocksAt+12*int(k):])
		n := uint64(blk.csize)
		if block != nil {
			n = (n + 15) &^ 15
		}
		raw := make([]byte, n)
		if _, err := cas.ReadAt(raw, int64(blk.off)); err != nil {
			return nil, err
		}
		if block != nil {
			for i := 0; i+16 <= len(raw); i += 16 {
				block.Decrypt(raw[i:i+16], raw[i:i+16])
			}
		}
		raw = raw[:blk.csize]
		if blk.method != 0 {
			if raw, err = oodleDecompress(raw, int(blk.usize)); err != nil {
				return nil, err
			}
		}
		data = append(data, raw...)
	}
	start := off - first*blockSize
	if start+size > uint64(len(data)) {
		return nil, errors.New("chunk cut short")
	}
	return data[start : start+size], nil
}

type cipherBlock interface{ Decrypt(dst, src []byte) }

// parseContainerHeader reads FIoContainerHeader's package list and store entries.
func parseContainerHeader(b []byte, want map[uint64]bool) (map[uint64][]uint64, error) {
	le := binary.LittleEndian
	bad := errors.New("unreadable container header")
	if len(b) < 20 || le.Uint32(b) != 0x496f436e {
		return nil, bad
	}
	ver := le.Uint32(b[4:])
	p := 16
	n := int(int32(le.Uint32(b[p:])))
	p += 4
	if n < 0 || p+8*n+4 > len(b) {
		return nil, bad
	}
	ids := make([]uint64, n)
	for i := range ids {
		ids[i] = le.Uint64(b[p+8*i:])
	}
	p += 8 * n
	sz := int(int32(le.Uint32(b[p:])))
	p += 4
	if sz < 0 || p+sz > len(b) {
		return nil, bad
	}
	store := b[p : p+sz]
	entry := 24 // export counts, then the two array views
	view := 8
	if ver >= 3 { // NoExportInfo
		entry, view = 16, 0
	}
	if len(store) < entry*n {
		return nil, bad
	}
	out := map[uint64][]uint64{}
	for i, id := range ids {
		if !want[id] {
			continue
		}
		v := i*entry + view
		cnt := int(le.Uint32(store[v:]))
		at := v + int(le.Uint32(store[v+4:]))
		if cnt == 0 {
			out[id] = []uint64{}
			continue
		}
		if at < 0 || at+8*cnt > len(store) {
			return nil, bad
		}
		imp := make([]uint64, cnt)
		for j := range imp {
			imp[j] = le.Uint64(store[at+8*j:])
		}
		out[id] = imp
	}
	return out, nil
}

// packageID is Unreal's FPackageId for a package path: CityHash64 of the lowercased name
// in UTF-16.
func packageID(name string) uint64 {
	u := utf16.Encode([]rune(strings.ToLower(name)))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2*i:], c)
	}
	return cityHash64(b)
}
