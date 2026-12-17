package main

import (
	"path"
	"sort"
	"strings"
)

// matChain is what a material takes from the materials it derives from, nearest first: their
// textures by parameter, their other parameters, and their shaders (master materials).
type matChain struct {
	tex     map[string]string
	params  map[string][4]float32
	masters []string
}

// taggedPackage says whether a package was saved by the stock engine, every property with its
// name and type (materials cooked for mods, like the bunny suit's), rather than the game's way.
func taggedPackage(names []string) bool {
	for _, n := range names {
		switch n {
		case "NameProperty", "ObjectProperty", "StructProperty", "BoolProperty", "FloatProperty", "ArrayProperty":
			return true
		}
	}
	return false
}

// materialChains reads, for the model's materials saved by the stock engine, the materials
// they derive from. Such a material keeps only what it changes (the bunny suit's main hair
// only its colour map); its colour texture, see-through mask and shader are the game
// material's it derives from, or that one's parent's. mf holds the materials already read
// out; the parents not among them are read with fetch (which gives every package read so
// far), a step at a time (four at most).
func materialChains(fetch func(filters ...string) (map[string]string, error), mf map[string]string, mats []string) map[string]*matChain {
	out := map[string]*matChain{}
	files := map[string]string{}
	for k, v := range mf {
		files[k] = v
	}
	type link struct {
		parent  string
		masters []string
		tex     map[string]string
		params  map[string][4]float32
	}
	links := map[string]*link{}
	read := func(pkg string) *link {
		key := strings.ToLower(pkg)
		if l, ok := links[key]; ok {
			return l
		}
		p, ok := files[key]
		if !ok {
			return nil
		}
		a, err := readOnlyLegacy(p)
		if err != nil {
			return nil
		}
		l := &link{tex: map[string]string{}, params: map[string][4]float32{}}
		for i := range a.Imports {
			ip, _ := a.ImportPath(i)
			switch b := path.Base(ip); {
			case strings.HasPrefix(b, "MI_") && !strings.EqualFold(ip, pkg):
				l.parent = ip
			case strings.HasPrefix(b, "M_"):
				l.masters = append(l.masters, ip)
			}
		}
		if ei := skeletonExport(a, path.Base(pkg)); ei >= 0 {
			names := append(append([]string{}, a.names...), a.newNames...)
			ex := a.exportBytes(ei)
			for k, v := range textureParams(ex, names) {
				if -v-1 < len(a.Imports) {
					if ip, _ := a.ImportPath(-v - 1); ip != "" {
						l.tex[k] = ip
					}
				}
			}
			l.params = materialParams(ex, names)
		}
		links[key] = l
		return l
	}
	var roots []string
	for _, m := range mats {
		p, ok := mf[strings.ToLower(m)]
		if !ok {
			continue
		}
		if a, err := readOnlyLegacy(p); err == nil && taggedPackage(append(append([]string{}, a.names...), a.newNames...)) {
			roots = append(roots, m)
		}
	}
	if len(roots) == 0 {
		return out
	}
	for step := 0; step < 4; step++ {
		need := map[string]bool{}
		for _, m := range roots {
			l := read(m)
			for n := 0; l != nil && l.parent != "" && n < 6; n++ {
				next := read(l.parent)
				if next == nil {
					need[l.parent] = true
				}
				l = next
			}
		}
		if len(need) == 0 {
			break
		}
		var filters []string
		for p := range need {
			filters = append(filters, nameFilter(p))
		}
		sort.Strings(filters)
		fetched, err := fetch(filters...)
		if err != nil {
			break
		}
		got := false
		for k, v := range fetched {
			if _, ok := files[k]; !ok {
				files[k], got = v, true
			}
		}
		if !got {
			break
		}
	}
	for _, m := range roots {
		c := &matChain{tex: map[string]string{}, params: map[string][4]float32{}}
		seen := map[string]bool{strings.ToLower(m): true}
		for l, n := read(m), 0; l != nil && n < 8; n++ {
			for k, v := range l.tex {
				if _, ok := c.tex[k]; !ok {
					c.tex[k] = v
				}
			}
			for k, v := range l.params {
				if _, ok := c.params[k]; !ok {
					c.params[k] = v
				}
			}
			c.masters = append(c.masters, l.masters...)
			if l.parent == "" || seen[strings.ToLower(l.parent)] {
				break
			}
			seen[strings.ToLower(l.parent)] = true
			l = read(l.parent)
		}
		out[strings.ToLower(m)] = c
	}
	return out
}
