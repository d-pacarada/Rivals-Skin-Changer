package main

import (
	"fmt"
	"os"
	"strings"
	"sync"
)

// Mods the game may treat as cheating. Files that change maps (everything under
// Marvel/Content/Marvel/Environment, which also holds the lobby sets and the MVP stages, and
// any .umap) or the gameplay camera (abilities' camera shakes, moves and curves, and the
// camera's own settings) are what the game's anti-cheat looks at; mods-no-worky never ships
// them for that reason. Camera files inside a character's folder (lobby intro shots, an
// emote's camera prop) and the UI's are cosmetic and don't count. The app's own swaps ship
// neither kind.

// riskOf says what kind of risky file p is: "map", "camera" or "".
func riskOf(p string) string {
	lp := strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	if strings.Contains(lp, "/content/marvel/environment/") || strings.HasPrefix(lp, "marvel/environment/") || strings.HasSuffix(lp, ".umap") {
		return "map"
	}
	if strings.Contains(lp, "camera") && !strings.Contains(lp, "/characters/") && !strings.Contains(lp, "/ui/") {
		return "camera"
	}
	return ""
}

// banRisk is why a mod with these files may get flagged, and a few of the files.
func banRisk(paths []string) (reasons, sample []string) {
	maps, cams := 0, 0
	for _, p := range paths {
		switch riskOf(p) {
		case "map":
			maps++
		case "camera":
			cams++
		default:
			continue
		}
		if len(sample) < 5 {
			sample = append(sample, p)
		}
	}
	if maps > 0 {
		reasons = append(reasons, fmt.Sprintf("changes %d map file(s)", maps))
	}
	if cams > 0 {
		reasons = append(reasons, fmt.Sprintf("changes %d gameplay camera file(s)", cams))
	}
	return reasons, sample
}

var pakRiskCache = struct {
	sync.Mutex
	m map[string][2][]string
}{m: map[string][2][]string{}}

// pakRisk is banRisk for an old-format mod's .pak (read once per file version).
func pakRisk(pak, aes string) ([]string, []string) {
	fi, err := os.Stat(pak)
	if err != nil {
		return nil, nil
	}
	k := fmt.Sprintf("%s|%d|%d", pak, fi.Size(), fi.ModTime().UnixNano())
	pakRiskCache.Lock()
	v, ok := pakRiskCache.m[k]
	pakRiskCache.Unlock()
	if !ok {
		if a, err := openPakArchive(pak, aes); err == nil {
			v[0], v[1] = banRisk(a.Names())
		}
		pakRiskCache.Lock()
		pakRiskCache.m[k] = v
		pakRiskCache.Unlock()
	}
	return v[0], v[1]
}
