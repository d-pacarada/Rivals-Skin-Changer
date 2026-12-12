package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The app's swaps are mod files named so a person can tell them apart, with the IDs at the
// end for the app:
//
//	zz_RSC Skin - <shown skin> to <equipped skin> (<hero>) <shown id>-<equipped id>_9999999_P
//	zz_RSC Emote - <played emote> to <used emote> (<hero>) <played id>-<used id>[-<hero id>]_9999999_P
//	zz_RSC MVP - <played MVP> to <used MVP> (<hero>) <played id>-<used id>_9999999_P
//
// "zz_RSC" keeps them loading after other mods (the game loads mods with the same _P
// number in name order and the later one wins). Skin swaps, emote swaps and MVP swaps
// don't share files, so their order among themselves doesn't matter. Older versions named
// them zz_RSC_<src>_to_<dst>_9999999_P (zz_RSC_E_… emotes, zz_RSC_M_… MVPs): those names
// are still read, and renamed to these once (renameSwapMods).

var (
	readableStemRe = regexp.MustCompile(`^zz_RSC (Skin|Emote|MVP) - .* (\d{7}|\d{10})-(\d{7}|\d{10})(?:-(\d{4}))?_9999999_P$`)
	swapStemRe     = regexp.MustCompile(`^zz_RSC_(\d{7})_to_(\d{7})(?:_9999999)?_P$`)
	emoteStemRe    = regexp.MustCompile(`^zz_RSC_E_(\d{10})_to_(\d{10})(?:_(\d{4}))?_9999999_P$`)
	mvpStemRe      = regexp.MustCompile(`^zz_RSC_M_(\d{10})_to_(\d{10})_9999999_P$`)
	swapSoundsRe   = regexp.MustCompile(`^zz_RSC(?:_(?:E_)?\d+_to_\d+(?:_\d{4})?| (?:Skin|Emote) - .* [\d-]+)_Sounds_9999999_P$`)
)

// swapStemInfo is what a swap's mod file name says: its kind ("skin", "emote" or "mvp"),
// what it shows or plays and on what, and for an emote every hero has, the hero.
type swapStemInfo struct{ Kind, Src, Dst, Hero string }

// parseSwapStem reads a swap's mod file name, in the current or the older form.
func parseSwapStem(stem string) (swapStemInfo, bool) {
	if m := readableStemRe.FindStringSubmatch(stem); m != nil {
		kind := map[string]string{"Skin": "skin", "Emote": "emote", "MVP": "mvp"}[m[1]]
		if (kind == "skin") != (len(m[2]) == 7) || len(m[2]) != len(m[3]) {
			return swapStemInfo{}, false
		}
		return swapStemInfo{kind, m[2], m[3], m[4]}, true
	}
	if m := swapStemRe.FindStringSubmatch(stem); m != nil {
		return swapStemInfo{"skin", m[1], m[2], ""}, true
	}
	if m := emoteStemRe.FindStringSubmatch(stem); m != nil {
		return swapStemInfo{"emote", m[1], m[2], m[3]}, true
	}
	if m := mvpStemRe.FindStringSubmatch(stem); m != nil {
		return swapStemInfo{"mvp", m[1], m[2], ""}, true
	}
	return swapStemInfo{}, false
}

// stemText makes a name safe and plain for a file name: letters, digits, spaces, dashes,
// brackets, dots and exclamation marks; accented letters without their accents.
func stemText(s string, max int) string {
	plain := map[rune]string{'ā': "a", 'á': "a", 'à': "a", 'â': "a", 'ä': "a", 'ã': "a", 'å': "a", 'ē': "e", 'é': "e", 'è': "e", 'ê': "e", 'ë': "e",
		'ī': "i", 'í': "i", 'ì': "i", 'î': "i", 'ï': "i", 'ō': "o", 'ó': "o", 'ò': "o", 'ô': "o", 'ö': "o", 'õ': "o", 'ø': "o", 'ū': "u", 'ú': "u",
		'ù': "u", 'û': "u", 'ü': "u", 'ñ': "n", 'ç': "c", 'ß': "ss", 'Ō': "O", 'É': "E", 'Ö': "O", 'Ü': "U", 'Ä': "A", '&': "and", '’': "", '\'': ""}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == ' ', r == '-', r == '(', r == ')', r == '.', r == '!':
			b.WriteRune(r)
		default:
			if p, ok := plain[r]; ok {
				if p == "and" {
					p = " and "
				}
				b.WriteString(p)
			} else {
				b.WriteRune(' ')
			}
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if len(out) > max {
		out = strings.TrimSpace(out[:max])
	}
	return out
}

func readableStem(kind, label, ids string) string {
	return "zz_RSC " + kind + " - " + label + " " + ids + "_9999999_P"
}

// swapStem names a skin swap's mod files.
func swapStem(src, dst string) string {
	label := stemText(shortSkin(src), 40) + " to " + stemText(shortSkin(dst), 40) + " (" + stemText(heroLabel(dst[:4]), 30) + ")"
	return readableStem("Skin", label, src+"-"+dst)
}

// emoteStem names an emote swap's mod files. An emote every hero has can be swapped for
// each hero: those name the hero too.
func emoteStem(src, dst, hero string) string {
	if hero == "" {
		hero = dst[:4]
	}
	ids := src + "-" + dst
	if strings.HasPrefix(dst, "9999") && hero != "" {
		ids += "-" + hero
	}
	label := stemText(shortEmote(src), 40) + " to " + stemText(shortEmote(dst), 40) + " (" + stemText(heroLabel(hero), 30) + ")"
	return readableStem("Emote", label, ids)
}

// mvpStem names an MVP swap's mod files.
func mvpStem(src, dst string) string {
	label := stemText(shortEmote(src), 40) + " to " + stemText(shortEmote(dst), 40) + " (" + stemText(heroLabel(dst[:4]), 30) + ")"
	return readableStem("MVP", label, src+"-"+dst)
}

// stemFor is the file name a swap's mod has now.
func stemFor(sw Swap) string {
	switch sw.Kind {
	case "emote":
		return emoteStem(sw.Src, sw.Dst, sw.EmoteHero())
	case "mvp":
		return mvpStem(sw.Src, sw.Dst)
	}
	return swapStem(sw.Src, sw.Dst)
}

// namesKnown: the names a swap's file name uses are the game's (not IDs standing in, before
// the game's names are read), so it won't be renamed again later.
func namesKnown(sw Swap) bool {
	if _, ok := nameOf(sw.Src); !ok {
		return false
	}
	if _, ok := nameOf(sw.Dst); !ok && !strings.HasSuffix(sw.Dst, "001") {
		return false
	}
	return true
}

// renameSwapMods gives built swaps under an older file name their current one (the game
// must be closed: it reads mods while it runs). Settings, profiles and notes follow.
func renameSwapMods(paks string) {
	if !validPaks(paks) || gameRunning() {
		return
	}
	s := snapshot()
	renames := map[string]string{}
	for _, sw := range s.Swaps {
		if sw.ModStem == "" || sw.BuiltAt == 0 || len(sw.Src) < 7 || len(sw.Dst) < 7 || !namesKnown(sw) {
			continue
		}
		to := stemFor(sw)
		if to == sw.ModStem {
			continue
		}
		moved, ok := true, false
		for _, root := range []string{modsDir(paks), disabledDir(paks)} {
			pairs := [][2]string{{swapSoundsStem(sw.ModStem) + ".pak", swapSoundsStem(to) + ".pak"}}
			for _, e := range []string{".utoc", ".ucas", ".pak", ".bak_repak"} {
				pairs = append(pairs, [2]string{sw.ModStem + e, to + e})
			}
			for _, p := range pairs {
				from := filepath.Join(root, p[0])
				if _, err := os.Stat(from); err != nil {
					continue
				}
				if err := os.Rename(from, filepath.Join(root, p[1])); err != nil {
					moved = false
					jlog("Could not rename %s: %v", p[0], err)
				} else {
					ok = true
				}
			}
		}
		if ok && moved {
			renames[sw.ModStem] = to
		}
	}
	if len(renames) == 0 {
		return
	}
	withState(func(s *State) {
		for i := range s.Swaps {
			if to, ok := renames[s.Swaps[i].ModStem]; ok {
				s.Swaps[i].ModStem = to
			}
		}
		for from, to := range renames {
			if meta, ok := s.ModMeta[from]; ok {
				s.ModMeta[to] = meta
				delete(s.ModMeta, from)
			}
		}
		for i := range s.Profiles {
			for j, k := range s.Profiles[i].Mods {
				if to, ok := renames[k]; ok {
					s.Profiles[i].Mods[j] = to
				}
			}
		}
	})
	for from, to := range renames {
		jlog("Renamed %s to %s", from, to)
	}
}
