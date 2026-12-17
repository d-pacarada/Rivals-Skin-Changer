package main

// The model previewer: a skin's model (its lobby one when it has one) with its colour
// textures, as the game would load them with the mods that are on: the game's files and
// the enabled mods' are stacked the way swaps stack them, then read through retoc.
//
// A cooked skeletal mesh keeps its first LOD in its export data. Its parts are found by
// their shapes (no class layouts are needed): the index buffer (element size, count, then
// the indices) right before the positions (stride 12, count, element size 12, count, then
// x/y/z floats); after the positions the tangents and texture coordinates (counts, then
// half- or full-precision UVs); before the indices the sections (material slot, first
// index, triangle count: one after another, covering every index); and the materials
// (each an import of a material instance, then its slot name).

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type previewSection struct {
	Start     int        `json:"start"`             // first index
	Count     int        `json:"count"`             // indices
	Mat       string     `json:"mat"`               // material instance
	Tex       string     `json:"tex"`               // colour texture key ("" none)
	Cutout    bool       `json:"cutout"`            // its texture's alpha cuts it out (hair, lashes)
	Blend     bool       `json:"blend"`             // drawn see-through, after the solid parts
	Opacity   float32    `json:"opacity,omitempty"` // how solid, with its texture's alpha (0: 1)
	Weapon    bool       `json:"weapon"`            // a weapon (shown on request: in the model's rest pose it often sits inside the body)
	Part      string     `json:"part"`              // a readable name (Hair 1, Outfit 2)
	MatFrom   string     `json:"matFrom,omitempty"` // the mod its material comes from ("" the game)
	TexFrom   string     `json:"texFrom,omitempty"` // the mod its colour texture comes from
	Shine     string     `json:"shine,omitempty"`   // its shine texture: specular colour, and in alpha where it mirrors
	Refl      [3]float32 `json:"refl"`              // the mirroring's tint
	Glow      string     `json:"glow,omitempty"`    // its glow mask
	GlowColor [3]float32 `json:"glowColor"`         // the glow's colour (linear, can be over 1)
	BaseGlow  [3]float32 `json:"baseGlow"`          // how much of its own colour glows
}

type previewMesh struct {
	Name      string           `json:"name"`
	Body      string           `json:"body"`              // the body it dresses (Cloak & Dagger have two)
	Tint      string           `json:"tint,omitempty"`    // base64 rgb per vertex: hair colour (128 = 1, multiplies twice that)
	From      string           `json:"from,omitempty"`    // the mod its model comes from ("" the game)
	Positions string           `json:"positions"`         // base64 float32 x,y,z
	Normals   string           `json:"normals,omitempty"` // base64 int8 x,y,z (/127): the model's own, as the game shades it
	UVs       string           `json:"uvs"`               // base64 float32 u,v (first channel)
	Indices   string           `json:"indices"`           // base64 uint32
	Sections  []previewSection `json:"sections"`
	Skin      *previewSkin     `json:"skin,omitempty"` // its bones and skin weights, for animation
}

type PreviewModel struct {
	Skin     string        `json:"skin"`
	Lobby    bool          `json:"lobby"`
	WithMods bool          `json:"withMods"` // read with the mods that are on (else the game's own files)
	Mods     string        `json:"mods"`     // which: "all", "swaps" (only the app's swaps) or "none"
	Modded   bool          `json:"modded"`   // a mod or swap changes a file it was read from
	Meshes   []previewMesh `json:"meshes"`
	Notes    []string      `json:"notes"`
}

// meshGeometry is a mesh's first LOD.
type meshGeometry struct {
	pos      []float32
	uv       []float32
	uv1      []float32 // the second texture channel (nil without one)
	nrm      []int8    // the vertex normals (x,y,z /127; nil when they weren't found)
	idx      []uint32
	sections []meshSection
	posAt    int // where the positions are in the export
}

func f32(b []byte) float32 { return math.Float32frombits(binary.LittleEndian.Uint32(b)) }

func half(h uint16) float32 {
	s, e, m := uint32(h>>15), uint32(h>>10)&0x1f, uint32(h&0x3ff)
	switch {
	case e == 0:
		f := float32(m) / 1024 / 16384
		if s != 0 {
			f = -f
		}
		return f
	case e == 31:
		return 0
	}
	return math.Float32frombits(s<<31 | (e+112)<<23 | m<<13)
}

// parseMeshGeometry reads a skeletal mesh's first LOD from its export data.
func parseMeshGeometry(d []byte) (*meshGeometry, error) {
	le := binary.LittleEndian
	g := &meshGeometry{}
	for q := 0; q+16 <= len(d); q++ {
		if le.Uint32(d[q:]) != 12 || le.Uint32(d[q+8:]) != 12 {
			continue
		}
		n := int(le.Uint32(d[q+4:]))
		if n < 3 || n > 2000000 || int(le.Uint32(d[q+12:])) != n || q+16+12*n > len(d) {
			continue
		}
		// the index buffer ends right before
		for _, es := range []int{2, 4} {
			for cnt := 3; q-es*cnt-8 >= 0; cnt += 3 {
				s := q - es*cnt - 8
				if int(le.Uint32(d[s:])) != es || int(le.Uint32(d[s+4:])) != cnt {
					continue
				}
				g.idx = make([]uint32, cnt)
				bad := false
				for k := range g.idx {
					if es == 2 {
						g.idx[k] = uint32(le.Uint16(d[s+8+2*k:]))
					} else {
						g.idx[k] = le.Uint32(d[s+8+4*k:])
					}
					bad = bad || int(g.idx[k]) >= n
				}
				if bad {
					g.idx = nil
					continue
				}
				g.posAt = q
				g.pos = make([]float32, 3*n)
				for k := range g.pos {
					g.pos[k] = f32(d[q+16+4*k:])
				}
				g.uv = meshUVs(d, q+16+12*n, n, 0)
				g.uv1 = meshUVs(d, q+16+12*n, n, 1)
				g.nrm = meshNormals(d, q+16+12*n, n)
				g.sections = meshSections(d, s, cnt)
				return g, nil
			}
		}
	}
	return nil, errors.New("no model data found")
}

// meshUVs reads the first texture channel after the positions (at): strip flags, texture
// channels, vertices, full-precision UVs, high-precision tangents, then the tangents and
// the texture coordinates.
func meshUVs(d []byte, at, n, ch int) []float32 {
	le := binary.LittleEndian
	if at+18 > len(d) {
		return nil
	}
	ntc, nv, full := int(le.Uint32(d[at+2:])), int(le.Uint32(d[at+6:])), le.Uint32(d[at+10:]) != 0
	if nv != n || ntc < 1 || ntc > 8 || ch >= ntc {
		return nil
	}
	p := at + 18
	tes, tc := int(le.Uint32(d[p:])), int(le.Uint32(d[p+4:]))
	if tc != n || (tes != 8 && tes != 16) {
		return nil
	}
	p += 8 + tes*n
	if p+8 > len(d) {
		return nil
	}
	// one element per channel and vertex (each vertex's channels together), or one per
	// vertex holding all its channels
	ues, uc := int(le.Uint32(d[p:])), int(le.Uint32(d[p+4:]))
	stride, chs := ues, ues/ntc
	if uc == ntc*n {
		stride, chs = ues*ntc, ues
	} else if uc != n {
		return nil
	}
	if p+8+ues*uc > len(d) {
		return nil
	}
	p += 8
	uv := make([]float32, 2*n)
	for k := 0; k < n; k++ {
		o := p + stride*k + chs*ch
		if full {
			uv[2*k], uv[2*k+1] = f32(d[o:]), f32(d[o+4:])
		} else {
			uv[2*k], uv[2*k+1] = half(le.Uint16(d[o:])), half(le.Uint16(d[o+2:]))
		}
	}
	return uv
}

// meshNormals reads the vertex normals from the tangents after the positions (at): each
// vertex keeps its tangent and then its normal, packed in 4 bytes or, at high precision, in
// four 16-bit values. Whether those are signed or offset is told by which way they come out
// as unit vectors. The viewer shades with these, like the game, rather than working normals
// out from the triangles (which breaks at every seam where the model's vertices are split).
func meshNormals(d []byte, at, n int) []int8 {
	le := binary.LittleEndian
	if at+26 > len(d) || int(le.Uint32(d[at+6:])) != n {
		return nil
	}
	p := at + 18
	tes, tc := int(le.Uint32(d[p:])), int(le.Uint32(d[p+4:]))
	if tc != n || (tes != 8 && tes != 16) || p+8+tes*n > len(d) {
		return nil
	}
	p += 8
	comp := func(k, c int, signed bool) float32 {
		if tes == 8 {
			b := d[p+8*k+4+c]
			if signed {
				return float32(int8(b)) / 127
			}
			return float32(b)/127.5 - 1
		}
		v := le.Uint16(d[p+16*k+8+2*c:])
		if signed {
			return float32(int16(v)) / 32767
		}
		return float32(v)/32767.5 - 1
	}
	bestErr, best := float32(1e9), false
	for _, signed := range []bool{true, false} {
		var e float32
		step := max(1, n/2000)
		cnt := 0
		for k := 0; k < n; k += step {
			x, y, z := comp(k, 0, signed), comp(k, 1, signed), comp(k, 2, signed)
			l := float32(math.Sqrt(float64(x*x + y*y + z*z)))
			e += float32(math.Abs(float64(l - 1)))
			cnt++
		}
		if e /= float32(max(cnt, 1)); e < bestErr {
			bestErr, best = e, signed
		}
	}
	if bestErr > 0.1 {
		return nil // not unit vectors either way: not normals
	}
	out := make([]int8, 3*n)
	for k := 0; k < n; k++ {
		for c := 0; c < 3; c++ {
			v := comp(k, c, best) * 127
			out[3*k+c] = int8(max(-127, min(127, int(math.Round(float64(v))))))
		}
	}
	return out
}

func b64i8(v []int8) string {
	b := make([]byte, len(v))
	for i, x := range v {
		b[i] = byte(x)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// meshSections finds the sections before the index buffer (at): first index and triangle
// count, one section after another, covering the cnt indices. Each record starts with its
// strip flags (01 00) and material slot (uint16), and a flag (0 or 1) follows the count;
// records that look like that are tried first, then any.
// meshSection is one part of a mesh: its material slot, its indices and where its record
// is in the export (0 when it wasn't found).
type meshSection struct{ mat, start, count, rec int }

func meshSections(d []byte, at, cnt int) []meshSection {
	le := binary.LittleEndian
	for _, strict := range []bool{true, false} {
		// where each candidate first-index value sits (multiples of 3 below the count)
		where := map[int][]int{}
		for p := 4; p+12 <= at; p++ {
			v := int(le.Uint32(d[p:]))
			if v%3 != 0 || v >= cnt {
				continue
			}
			nt := int(le.Uint32(d[p+4:]))
			if nt <= 0 || v+3*nt > cnt {
				continue
			}
			if strict && (d[p-4] != 1 || d[p-3] != 0 || le.Uint16(d[p-2:]) >= 256 || le.Uint32(d[p+8:]) > 1) {
				continue
			}
			where[v] = append(where[v], p)
		}
		// solve(r): the chain of sections starting with the record at r, to the last index;
		// remembered per record
		memo := map[int][]int{}
		var solve func(r, depth int) []int
		solve = func(r, depth int) []int {
			if c, ok := memo[r]; ok {
				return c
			}
			memo[r] = nil // cuts loops
			next := int(le.Uint32(d[r:])) + 3*int(le.Uint32(d[r+4:]))
			var out []int
			if next == cnt {
				out = []int{r}
			} else if depth < 64 {
				for _, r2 := range where[next] {
					if r2 > r {
						if c := solve(r2, depth+1); c != nil {
							out = append([]int{r}, c...)
							break
						}
					}
				}
			}
			memo[r] = out
			return out
		}
		// the last chain before the index buffer: sections are written before it
		starts := where[0]
		for i := len(starts) - 1; i >= 0; i-- {
			if r := solve(starts[i], 0); len(r) > 0 {
				var out []meshSection
				for _, x := range r {
					out = append(out, meshSection{int(le.Uint16(d[x-2:])), int(le.Uint32(d[x:])), 3 * int(le.Uint32(d[x+4:])), x})
				}
				return out
			}
		}
	}
	return []meshSection{{0, 0, cnt, 0}}
}

// meshMaterials finds the materials array: a count, then per material its import (a
// negative index, or 0 for an empty slot), its slot name, a list of names (usually empty
// or one), the UV channel data (two flags, four floats) and another list of names. It returns the imports' indices (-1 for an empty slot).
func meshMaterials(d []byte, names int, atLeast int) []int {
	le := binary.LittleEndian
	// a count, then that many names (an optional name is a count of 0 or 1)
	flagName := func(q int) (int, bool) {
		if q+4 > len(d) {
			return q, false
		}
		n := int(le.Uint32(d[q:]))
		if n > 16 || q+4+8*n > len(d) {
			return q, false
		}
		for k := 0; k < n; k++ {
			if int(le.Uint32(d[q+4+8*k:])) >= names {
				return q, false
			}
		}
		return q + 4 + 8*n, true
	}
	for p := 0; p+4 <= len(d); p++ {
		m := int(le.Uint32(d[p:]))
		if m < max(1, atLeast) || m > 64 {
			continue
		}
		q, ok, imports := p+4, true, 0
		var out []int
		for k := 0; k < m && ok; k++ {
			if q+12 > len(d) {
				ok = false
				break
			}
			v := int32(le.Uint32(d[q:]))
			nm, num := int(le.Uint32(d[q+4:])), le.Uint32(d[q+8:])
			if v > 0 || v <= -100000 || nm >= names || num > 4096 {
				ok = false
				break
			}
			if q, ok = flagName(q + 12); !ok {
				break
			}
			if q+24 > len(d) || le.Uint32(d[q:]) > 1 || le.Uint32(d[q+4:]) > 1 {
				ok = false
				break
			}
			if q, ok = flagName(q + 24); !ok {
				break
			}
			if v < 0 {
				imports++
			}
			out = append(out, int(-v-1))
		}
		if ok && imports*2 >= m {
			return out
		}
	}
	return stockMeshMaterials(d, names, atLeast)
}

// stockMeshMaterials reads the materials array as stock Unreal 5.3 writes it (models cooked
// for mods with the engine, such as the bunny suit): per material its import, its slot name,
// a flag saying whether the imported slot name follows (and then that name), and the UV
// channel data (two flags, four floats); nothing after it.
func stockMeshMaterials(d []byte, names int, atLeast int) []int {
	le := binary.LittleEndian
	for p := 0; p+4 <= len(d); p++ {
		m := int(le.Uint32(d[p:]))
		if m < max(1, atLeast) || m > 64 {
			continue
		}
		q, ok, imports := p+4, true, 0
		var out []int
		for k := 0; k < m && ok; k++ {
			if q+16 > len(d) {
				ok = false
				break
			}
			v := int32(le.Uint32(d[q:]))
			nm, num, flag := int(le.Uint32(d[q+4:])), le.Uint32(d[q+8:]), le.Uint32(d[q+12:])
			if v > 0 || v <= -100000 || nm >= names || num > 4096 || flag > 1 {
				ok = false
				break
			}
			q += 16
			if flag == 1 {
				if q+8 > len(d) || int(le.Uint32(d[q:])) >= names {
					ok = false
					break
				}
				q += 8
			}
			if q+24 > len(d) || le.Uint32(d[q:]) > 1 || le.Uint32(d[q+4:]) > 1 {
				ok = false
				break
			}
			q += 24
			if v < 0 {
				imports++
			}
			out = append(out, int(-v-1))
		}
		if ok && imports*2 >= m {
			return out
		}
	}
	return nil
}

// ---- textures ----

// bodyRe: the body a mesh dresses, from its name (SK_10250_1025001_Lobby: 10250,
// SK_1042_Girl_1042001_Lobby: 1042_Girl)
var bodyRe = regexp.MustCompile(`^SK_(.+?)_\d{7}(_|$)`)

// scleraRe: an eye material's white (the colour texture holds only the iris)
var scleraRe = regexp.MustCompile(`(?i)sclera`)

// eyeShaderRe: the game's eye material, which puts the iris on the eye's white
var eyeShaderRe = regexp.MustCompile(`(?i)^M_.*Eye(_Opt)?$|^M_Common_Eye`)

// glassRe: effect layers over the eyes (eye shine, fake shadows): not drawn
var glassRe = regexp.MustCompile(`(?i)eyes?_?high_?li?ght|eyes?_?hightlight|eyes?_?shadow`)

// opMaskRe: a see-through mask beside a material's colour texture
var opMaskRe = regexp.MustCompile(`(?i)_(M|Mask|Opacity|Alpha|OP)(_\d+)*$`)

// hairShaderRe, translucentRe: the game's materials for strands and for see-through layers
var hairShaderRe = regexp.MustCompile(`(?i)^M_.*(hair|fur)`)
var translucentRe = regexp.MustCompile(`(?i)^M_.*translucent`)

// crystalRe: the game's gem materials (refraction and reflections; shown as shiny)
var crystalRe = regexp.MustCompile(`(?i)^M_.*(crystal|gem|diamond)`)

// glowOf reads a material's glow: its emissive colour times strength (masked by its
// Emissive texture), and its base glow (its own colour, glowing). set says whether the
// material set any of them.
func glowOf(p map[string][4]float32) (glow, base [3]float32, set bool) {
	ec, okC := p["EmissiveColor"]
	es, okS := p["EmissiveStrength"]
	if okS && es[0] > 0 && es[0] < 1000 {
		if !okC {
			ec = [4]float32{1, 1, 1, 1}
		}
		glow = [3]float32{ec[0] * es[0], ec[1] * es[0], ec[2] * es[0]}
	}
	bc, okBC := p["BaseGlowColor"]
	bp, okBP := p["BaseGlowPower"]
	if okBP && bp[0] > 0 && bp[0] < 100 {
		if !okBC {
			bc = [4]float32{1, 1, 1, 1}
		}
		base = [3]float32{bc[0] * bp[0], bc[1] * bp[0], bc[2] * bp[0]}
	}
	return glow, base, okC || okS || okBC || okBP
}

// shineInfo is a material's shine texture (specular colour, and in alpha where it mirrors
// its surroundings) and its reflections' tint.
type shineInfo struct {
	key  string
	refl [3]float32
}

// hairPaint is a hair material's colour map (on its second texture channel) and tint.
type hairPaint struct {
	m    *image.NRGBA
	tint [3]float32
}

// alphaMode is how a material is drawn see-through.
type alphaMode struct {
	cut, blend bool
	opacity    float32
}

// weaponRe: weapon parts
var weaponRe = regexp.MustCompile(`(?i)weapon|/WP_|_WP_|sword|blade`)

// cutoutRe: materials whose texture alpha cuts shapes out (strands of hair, lashes, lace);
// elsewhere the alpha holds other data and is ignored
var cutoutRe = regexp.MustCompile(`(?i)hair|lash|brow|fur|feather|lace|leaf|fringe|tassel`)

var diffuseRe = regexp.MustCompile(`(?i)(_D|_BaseColor|_Albedo|_Diffuse|_BC|_Color)(_\d+)*$`)

// pickDiffuse chooses a material's colour texture among the textures it imports: one
// named as a colour map, the one sharing the material's own name best.
func pickDiffuse(mat string, texs []string) string {
	stem := strings.TrimPrefix(path.Base(mat), "MI_")
	best, score := "", -1
	for _, t := range texs {
		b := path.Base(t)
		if !strings.HasPrefix(b, "T_") || !diffuseRe.MatchString(b) {
			continue
		}
		s := 0
		for _, part := range strings.Split(stem, "_") {
			if strings.Contains(b, part) {
				s++
			}
		}
		if s > score || s == score && t < best {
			best, score = t, s
		}
	}
	return best
}

var previewCache = struct {
	sync.Mutex
	tex   map[string][]byte // texture key -> PNG
	order []string
	size  int
}{tex: map[string][]byte{}}

// cacheTexture keeps a texture for the viewer. A model with two figures has a hundred or
// more (colours, shine, glow): the cache holds several models' worth, by size.
func cacheTexture(key string, b []byte) {
	previewCache.Lock()
	defer previewCache.Unlock()
	if old, ok := previewCache.tex[key]; ok {
		previewCache.size -= len(old)
	} else {
		previewCache.order = append(previewCache.order, key)
	}
	previewCache.tex[key] = b
	previewCache.size += len(b)
	for len(previewCache.order) > 1 && (previewCache.size > 512<<20 || len(previewCache.order) > 3000) {
		k := previewCache.order[0]
		previewCache.size -= len(previewCache.tex[k])
		delete(previewCache.tex, k)
		previewCache.order = previewCache.order[1:]
	}
}

func previewTexture(key string) ([]byte, bool) {
	previewCache.Lock()
	defer previewCache.Unlock()
	b, ok := previewCache.tex[key]
	return b, ok
}

// readOnlyLegacy loads a legacy asset for reading (bulk data inside it allowed).
func readOnlyLegacy(p string) (*legacyAsset, error) {
	ua, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	ue, err := os.ReadFile(strings.TrimSuffix(p, ".uasset") + ".uexp")
	if err != nil {
		return nil, err
	}
	return parseLegacyFor(ua, ue, true)
}

// legacyFiles lists the .uasset files under dir that are among pkgs (or all, with none).
func legacyFiles(dir string) map[string]string {
	out := map[string]string{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(p, ".uasset") {
			if rel, err := filepath.Rel(dir, p); err == nil {
				pkg := "/Game/" + strings.TrimPrefix(filepath.ToSlash(strings.TrimSuffix(rel, ".uasset")), "Marvel/Content/")
				out[strings.ToLower(pkg)] = p
			}
		}
		return nil
	})
	return out
}

// BuildPreview reads a skin's model as the game would load it with the mods that are on.
// BuildPreview reads a skin's model for the viewer, with the mods that are on ("all"), only
// the app's own swaps ("swaps"), or none.
func BuildPreview(paks string, r Retoc, skin string, lobby bool, withMods string, log Logger) (*PreviewModel, error) {
	if len(skin) != 7 {
		return nil, errors.New("pick a skin")
	}
	sess, err := newPreviewSession(paks, r, skin, withMods, log)
	if err != nil {
		return nil, err
	}
	defer sess.close()
	return buildPreview(sess, skin, lobby)
}

// previewSession holds what reading one skin's models takes (the mods that are on, linked
// beside the game's files), and every package read so far. A lobby model and an in-game
// model share most of their materials and textures, so the second is read in the same
// session: retoc goes through all the game's files each time it's run (most of the wait),
// and here it's only run for packages the session hasn't read yet.
type previewSession struct {
	paks, withMods  string
	r               Retoc
	log             Logger
	work, stack     string
	cleanup         func()
	mods, modNames  []string
	files           map[string]string // every package read so far: package (lower case) -> .uasset
	dirOf           map[string]string // where each filter's packages were read to
	n, calls        int
	setup, retocDur time.Duration
}

func newPreviewSession(paks string, r Retoc, skin, withMods string, log Logger) (*previewSession, error) {
	t0 := time.Now()
	work := filepath.Join(workDir(paks), "preview-"+skin+"-"+withMods) // the modded and the game's own model are read side by side
	_ = os.RemoveAll(work)
	s := &previewSession{paks: paks, withMods: withMods, r: r, log: log, work: work, files: map[string]string{}, dirOf: map[string]string{}}
	var mods, modNames []string
	seen := map[string]bool{}
	var all []*Mod
	if withMods != "none" {
		all = ScanMods(paks, r, false)
	}
	for _, m := range all {
		if withMods == "swaps" && !m.IsSwap {
			continue
		}
		// the mods the game loads (both halves there, nothing for the app to fix first); one
		// path each (the stack takes its .utoc and .ucas), one per file name
		ucas := strings.TrimSuffix(m.utoc, ".utoc") + ".ucas"
		base := strings.ToLower(filepath.Base(m.utoc))
		if m.Enabled && m.utoc != "" && m.Load == "" && !m.Encrypted && !seen[base] {
			if _, err := os.Stat(ucas); err == nil {
				seen[base] = true
				mods = append(mods, m.utoc)
				modNames = append(modNames, m.Name)
			}
		}
	}
	stack, cleanup, err := stackDir(paks, work, "stack", mods, log)
	if err != nil {
		_ = os.RemoveAll(work)
		return nil, err
	}
	s.stack, s.mods, s.modNames = stack, mods, modNames
	s.cleanup = func() { cleanup(); _ = os.RemoveAll(work) }
	s.setup = time.Since(t0)
	return s, nil
}

func (s *previewSession) close() {
	if s.cleanup != nil {
		s.cleanup()
		s.cleanup = nil
	}
}

// legacy reads out what the filters match that this session hasn't read yet, and gives every
// package read so far (more than was asked for: callers look up what they need by name).
func (s *previewSession) legacy(filters ...string) (map[string]string, error) {
	var miss []string
	for _, f := range filters {
		if _, ok := s.dirOf[f]; !ok {
			miss = append(miss, f)
		}
	}
	if len(miss) > 0 {
		s.n++
		dir := filepath.Join(s.work, fmt.Sprintf("read%d", s.n))
		t := time.Now()
		err := s.r.ToLegacy(s.stack, dir, miss...)
		s.calls++
		s.retocDur += time.Since(t)
		if err != nil {
			return nil, err
		}
		for _, f := range miss {
			s.dirOf[f] = dir
		}
		for k, v := range legacyFiles(dir) {
			if _, ok := s.files[k]; !ok {
				s.files[k] = v
			}
		}
	}
	out := make(map[string]string, len(s.files))
	for k, v := range s.files {
		out[k] = v
	}
	return out, nil
}

func buildPreview(sess *previewSession, skin string, lobby bool) (*PreviewModel, error) {
	if len(skin) != 7 {
		return nil, errors.New("pick a skin")
	}
	hero := skin[:4]
	paks, mods, modNames, withMods, log := sess.paks, sess.mods, sess.modNames, sess.withMods, sess.log
	t0, calls0, dur0 := time.Now(), sess.calls, sess.retocDur
	defer func() {
		log("preview %s (%s, mods %s): %v, of which retoc %v in %d run(s)", skin, map[bool]string{true: "lobby", false: "in-game"}[lobby], withMods,
			time.Since(t0).Round(time.Millisecond), (sess.retocDur - dur0).Round(time.Millisecond), sess.calls-calls0)
	}()
	out := &PreviewModel{Skin: skin, Lobby: lobby, WithMods: withMods != "none", Mods: withMods}
	// texture keys name the files they were read with: the same material can look different
	// with mods, with only the swaps, and without
	variant := withMods
	if withMods != "none" {
		variant += ":" + modsStamp(paks)
	}
	vk := func(k string) string { return variant + "#" + k }
	// the skin's models (in Meshes, or Mesh for some skins), and its blueprint, which names
	// the skin whose models a recolor uses
	// (and models kept in other folders, named for the skin: Penni's own, beside her mech's)
	files, err := sess.legacy("/Characters/"+hero+"/"+skin+"/Mesh", "/"+skin+"_ChildBP.", "_"+skin+"_Lobby.", "_"+skin+".")
	if err != nil {
		return nil, fmt.Errorf("couldn't read the skin's files: %v", err)
	}
	meshDir := sess.dirOf["/"+skin+"_ChildBP."]
	pick := func(files map[string]string, id string, lobby bool) []string {
		var out []string
		for _, p := range files {
			b := strings.TrimSuffix(filepath.Base(p), ".uasset")
			lb := strings.ToLower(b)
			// the skin's own body parts (not its weapons, effect meshes or cloth helpers)
			if isMeshPkg(b) && strings.Contains(b, id) && !strings.HasPrefix(lb, "sk_wp_") && !strings.Contains(lb, "physics") &&
				!strings.Contains(lb, "_cloth") && !strings.Contains(lb, "_vfx") && !strings.HasSuffix(lb, "_fa") && strings.Contains(lb, "_lobby") == lobby {
				out = append(out, p)
			}
		}
		return out
	}
	from := skin // the skin whose models are shown
	meshes := pick(files, skin, lobby)
	if lobby && len(meshes) > 0 && len(mods) > 0 {
		// a mod that changes only the in-game model (its lobby model stays the game's): show
		// that, since the lobby one wouldn't show the mod at all
		owner := packageOwners(mods, modNames)
		modded := func(fs []string) bool {
			for pkg, f := range files {
				for _, x := range fs {
					if x == f && owner[packageID(pkg)] != "" {
						return true
					}
				}
			}
			return false
		}
		if ingame := pick(files, skin, false); len(ingame) > 0 && modded(ingame) && !modded(meshes) {
			meshes, lobby, out.Lobby = ingame, false, false
			out.Notes = append(out.Notes, "a mod changes only this skin's in-game model, so that is shown (its lobby model is the game's)")
		}
	}
	if len(meshes) == 0 && len(pick(files, skin, !lobby)) == 0 {
		// a recolor: another skin's models with its own materials
		base := recolorBase(filepath.Join(meshDir, "Marvel", "Content", "Marvel", "Characters", hero, skin), hero, skin)
		if base == "" {
			return nil, errors.New("this skin has no model of its own, and which skin's it uses wasn't found")
		}
		bf, err := sess.legacy("/Characters/"+hero+"/"+base+"/Mesh", "_"+base+"_Lobby.", "_"+base+".")
		if err != nil {
			return nil, fmt.Errorf("couldn't read the files of the skin it recolors: %v", err)
		}
		files, from = bf, base
		meshes = pick(files, base, lobby)
		out.Notes = append(out.Notes, fmt.Sprintf("a recolor of %s: its model with this skin's materials", base))
	}
	if len(meshes) == 0 && lobby {
		return buildPreview(sess, skin, false)
	}
	if len(meshes) == 0 {
		return nil, errors.New("this skin's model wasn't found")
	}
	sort.Strings(meshes)
	type part struct {
		g    *meshGeometry
		name string
		mats []string
		pkg  string // its package (/Game/...)
		skin *previewSkin
	}
	// which mod each package comes from (the one the game loads, when several have it)
	owner := packageOwners(mods, modNames)
	pkgOf := map[string]string{} // file -> package
	for k, v := range files {
		pkgOf[v] = k
	}
	var parts []part
	matSet := map[string]bool{}
	for _, f := range meshes {
		a, err := readOnlyLegacy(f)
		if err != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("%s: %v", filepath.Base(f), err))
			continue
		}
		name := strings.TrimSuffix(filepath.Base(f), ".uasset")
		ei := skeletonExport(a, name)
		if ei < 0 {
			continue
		}
		d := a.exportBytes(ei)
		g, err := parseMeshGeometry(d)
		if err != nil {
			out.Notes = append(out.Notes, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		maxMat := 0
		for _, s := range g.sections {
			maxMat = max(maxMat, s.mat+1)
		}
		var mats []string
		for _, imp := range meshMaterials(d, len(a.names)+len(a.newNames), maxMat) {
			if imp < len(a.Imports) {
				pkg, _ := a.ImportPath(imp)
				mats = append(mats, pkg)
				if pkg != "" {
					matSet[pkg] = true
				}
			} else {
				mats = append(mats, "")
			}
		}
		all := int32(len(a.names) + len(a.newNames))
		skin, err := meshSkin(d, g, func(idx, num int32) (string, bool) {
			if idx < 0 || idx >= all || num < 0 || num > 1000 {
				return "", false
			}
			return a.Str(fname{idx, num}), true
		})
		if err != nil {
			log("  %s: no skinning (%v)", name, err)
		}
		parts = append(parts, part{g, name, mats, pkgOf[f], skin})
	}
	if len(parts) == 0 {
		return nil, fmt.Errorf("couldn't read its model (%s)", strings.Join(out.Notes, "; "))
	}
	// a recolor's own materials stand in for the base skin's, where it has them
	swapped := map[string]string{}
	recolorOf := func(m string) string {
		if from == skin {
			return ""
		}
		return strings.ReplaceAll(m, from, skin)
	}
	// their materials, then the materials' colour textures
	tex := map[string]string{}
	alphaOf := map[string]alphaMode{}     // materials drawn see-through
	diffuseOf := map[string]string{}      // materials' colour textures (packages)
	hairOf := map[string]hairPaint{}      // hair materials' colour maps
	hairMats := map[string][3]float32{}   // hair materials (and their tint), with or without a colour map
	shineOf := map[string]shineInfo{}     // materials' shine (specular colour, reflections)
	glowTexOf := map[string]string{}      // materials' glow masks
	glowOf2 := map[string][2][3]float32{} // materials' glow colours: masked, and of their own colour
	if len(matSet) > 0 {
		var filters []string
		for m := range matSet {
			filters = append(filters, nameFilter(m))
			if rc := recolorOf(m); rc != "" && rc != m {
				filters = append(filters, nameFilter(rc))
			}
		}
		sort.Strings(filters)
		if mf, err := sess.legacy(filters...); err == nil {
			var matList []string
			for m := range matSet {
				matList = append(matList, m)
				if rc := recolorOf(m); rc != "" && rc != m {
					matList = append(matList, rc)
				}
			}
			chains := materialChains(sess.legacy, mf, matList)
			texSet := map[string]bool{}
			// what each material does to its colour texture: recolor it (dye.go), put an
			// iris on an eye's white, cut strands and lashes out with a mask
			type matJob struct {
				diffuse        string
				dyeMask        string // the dye mask ("" none)
				params         map[string][4]float32
				parent         string
				eye            bool
				sclera         string // the eye's white ("" a plain one)
				opacity        bool   // strands, lashes, translucent layers: parts are see-through
				hair           bool   // strands, lashes, brows: cut out, softened at the edges
				opMask         string // a separate see-through mask ("" the colour texture's alpha)
				hairColor      string // hair: the colour map its grey strands are multiplied by (second texture channel)
				tint           [3]float32
				spec, cubeMask string     // shine: the specular colour map and where it reflects
				refl           [3]float32 // the reflection's tint
				crystal        bool       // a gem: shines and mirrors all over
				emissive       string     // a glow mask
				glow, baseGlow [3]float32 // the glow's colour (times its strength), and how much of its own colour glows
				glowParams     bool       // whether the material set its glow (else its parent's)
			}
			jobs := map[string]*matJob{}
			for m := range matSet {
				if rc := recolorOf(m); rc != "" {
					if _, ok := mf[strings.ToLower(rc)]; ok {
						swapped[m] = rc
						m = rc
					}
				}
				p, ok := mf[strings.ToLower(m)]
				if !ok {
					continue
				}
				a, err := readOnlyLegacy(p)
				if err != nil {
					continue
				}
				j := &matJob{hair: cutoutRe.MatchString(path.Base(m))}
				var texs []string
				glass := glassRe.MatchString(path.Base(m))
				translucent := false
				for i := range a.Imports {
					pkg, _ := a.ImportPath(i)
					b := path.Base(pkg)
					switch {
					case strings.HasPrefix(b, "T_"):
						texs = append(texs, pkg)
						if j.dyeMask == "" && dyeTexRe.MatchString(b) {
							j.dyeMask = pkg
						}
						if j.sclera == "" && scleraRe.MatchString(b) {
							j.sclera = pkg
						}
					case strings.HasPrefix(b, "MI_") && !strings.EqualFold(pkg, m):
						j.parent = pkg
					case strings.HasPrefix(b, "M_"):
						j.crystal = j.crystal || crystalRe.MatchString(b)
						j.eye = j.eye || eyeShaderRe.MatchString(b)
						glass = glass || glassRe.MatchString(b)
						j.hair = j.hair || hairShaderRe.MatchString(b)
						translucent = translucent || translucentRe.MatchString(b)
					}
				}
				// a material saved by the stock engine: its shader, and the textures it leaves alone,
				// are along the materials it derives from
				ci := chains[strings.ToLower(m)]
				colorMap := false // hair coloured by a map on its second texture channel
				if ci != nil {
					for _, ms := range ci.masters {
						b := path.Base(ms)
						glass = glass || glassRe.MatchString(b)
						colorMap = colorMap || hairShaderRe.MatchString(b)
						translucent = translucent || translucentRe.MatchString(b)
					}
					colorMap = colorMap || ci.tex["ShadowColor(UV1)"] != ""
				}
				if glass {
					continue // eye shine, glass, fake shadows: effects, not drawn
				}
				t := pickDiffuse(m, texs)
				if t == "" && ci != nil {
					t = ci.tex["BaseColor"]
				}
				if t == "" {
					continue
				}
				j.diffuse = t
				tex[m] = vk(t)
				diffuseOf[m] = t
				texSet[t] = true
				names := append(append([]string{}, a.names...), a.newNames...)
				if j.sclera != "" {
					j.eye = true
				}
				if j.eye && j.sclera == "" {
					// some eyes keep their white as the material's _S texture
					for _, x := range texs {
						if x != t && strings.HasSuffix(strings.ToUpper(path.Base(x)), "_S") {
							j.sclera = x
						}
					}
				}
				j.opacity = j.hair || translucent
				if ei := skeletonExport(a, path.Base(m)); ei >= 0 {
					// shine: a specular colour map, and a mask where it mirrors its surroundings
					ex := a.exportBytes(ei)
					tp := textureParams(ex, names)
					imp := func(k string) string {
						if v, ok := tp[k]; ok && -v-1 < len(a.Imports) {
							p, _ := a.ImportPath(-v - 1)
							return p
						}
						return ""
					}
					j.spec, j.cubeMask = imp("SpecularTexture"), imp("CubeMap_Mask")
					j.emissive = imp("Emissive")
					mp := materialParams(ex, names)
					j.glow, j.baseGlow, j.glowParams = glowOf(mp)
					if v, ok := mp["CubeMap_RelectionTint"]; ok {
						j.refl = [3]float32{v[0], v[1], v[2]}
					} else if j.cubeMask != "" {
						j.refl = [3]float32{0.6, 0.6, 0.6}
					}
				}
				if j.hair && (ci == nil || colorMap) {
					hairMats[m] = [3]float32{1, 1, 1}
					// hair keeps grey strands; its colour is a map on the second texture channel
					// (the material's ShadowColor(UV1)), times its BaseTint
					j.tint = [3]float32{1, 1, 1}
					if ei := skeletonExport(a, path.Base(m)); ei >= 0 {
						ex := a.exportBytes(ei)
						if v, ok := textureParams(ex, names)["ShadowColor(UV1)"]; ok && -v-1 < len(a.Imports) {
							j.hairColor, _ = a.ImportPath(-v - 1)
						}
						if bt, ok := materialParams(ex, names)["BaseTint"]; ok && bt[0]+bt[1]+bt[2] > 0.05 {
							j.tint = [3]float32{bt[0], bt[1], bt[2]}
							hairMats[m] = j.tint
						}
					}
					if j.hairColor == "" && ci != nil {
						j.hairColor = ci.tex["ShadowColor(UV1)"]
						if bt, ok := ci.params["BaseTint"]; ok && bt[0]+bt[1]+bt[2] > 0.05 && j.tint == [3]float32{1, 1, 1} {
							j.tint = [3]float32{bt[0], bt[1], bt[2]}
							hairMats[m] = j.tint
						}
					}
					if j.hairColor == "" {
						for _, x := range texs {
							if strings.HasSuffix(strings.ToUpper(path.Base(x)), "_AO") {
								j.hairColor = x
							}
						}
					}
				}
				if translucent {
					// drawn see-through: by its mask where it has one, else evenly
					op := float32(0.6)
					if ei := skeletonExport(a, path.Base(m)); ei >= 0 {
						ps := materialParams(a.exportBytes(ei), names)
						if ci != nil {
							for k, v := range ci.params {
								if _, ok := ps[k]; !ok {
									ps[k] = v
								}
							}
						}
						for _, k := range []string{"OpacityMultiplier", "Opacity"} {
							if v, ok := ps[k]; ok && v[0] > 0.05 && v[0] <= 1 {
								op = v[0]
								break
							}
						}
					}
					alphaOf[m] = alphaMode{blend: true, opacity: op}
				}
				if j.opacity {
					for _, x := range texs {
						if x != t && opMaskRe.MatchString(path.Base(x)) {
							j.opMask = x
						}
					}
					if j.opMask == "" && ci != nil && ci.tex["OpacityMask"] != t {
						j.opMask = ci.tex["OpacityMask"]
					}
				}
				if j.dyeMask != "" {
					if ei := skeletonExport(a, path.Base(m)); ei >= 0 {
						j.params = materialParams(a.exportBytes(ei), names)
					} else {
						j.dyeMask = ""
					}
				}
				for _, x := range []string{j.dyeMask, j.sclera, j.opMask, j.hairColor, j.spec, j.cubeMask, j.emissive} {
					if x != "" {
						texSet[x] = true
					}
				}
				if j.dyeMask != "" || j.eye || j.opacity || j.spec != "" || j.cubeMask != "" || j.crystal || j.emissive != "" || j.baseGlow != ([3]float32{}) {
					jobs[m] = j
				}
			}
			if len(texSet) > 0 {
				var tf []string
				for t := range texSet {
					tf = append(tf, nameFilter(t))
				}
				// a recoloring material's parent, for the region colours it leaves to it
				for _, j := range jobs {
					if j.parent != "" && (j.dyeMask != "" || j.emissive != "" && !j.glowParams) {
						tf = append(tf, nameFilter(j.parent))
					}
				}
				sort.Strings(tf)
				if tfiles, err := sess.legacy(tf...); err == nil {
					need := map[string]bool{} // textures the jobs use: kept as images
					for _, j := range jobs {
						for _, x := range []string{j.diffuse, j.dyeMask, j.sclera, j.opMask, j.hairColor, j.spec, j.cubeMask, j.emissive} {
							if x != "" {
								need[x] = true
							}
						}
					}
					imgs := map[string]image.Image{}
					formats := map[string]string{}
					for t := range texSet {
						p, ok := tfiles[strings.ToLower(t)]
						if !ok {
							continue
						}
						img, fm, err := LoadTexture(strings.TrimSuffix(p, ".uasset"))
						if err != nil {
							out.Notes = append(out.Notes, fmt.Sprintf("%s: %v", path.Base(t), err))
							continue
						}
						formats[t] = fm
						if dyeTexRe.MatchString(path.Base(t)) || t != "" && need[t] && opMaskRe.MatchString(path.Base(t)) {
							imgs[t] = nearestTo(img, 1024)
							continue
						}
						small := shrinkTo(img, previewTexSize)
						if need[t] {
							imgs[t] = small
						}
						var buf bytes.Buffer
						if png.Encode(&buf, small) == nil {
							cacheTexture(vk(t), buf.Bytes())
						}
					}
					for m, j := range jobs {
						if j.hairColor != "" && imgs[j.hairColor] != nil {
							hairOf[m] = hairPaint{toNRGBA(shrinkTo(imgs[j.hairColor], 256)), j.tint}
						}
						var sh image.Image
						if j.crystal {
							sh, j.refl = crystalTexture(), [3]float32{0.75, 0.75, 0.8}
						} else {
							sh = shineTexture(imgs[j.spec], imgs[j.cubeMask], 512)
						}
						if j.emissive != "" && !j.glowParams && j.parent != "" {
							// the glow's colour and strength, left to its parent
							if p, ok := tfiles[strings.ToLower(j.parent)]; ok {
								if a, err := readOnlyLegacy(p); err == nil {
									if ei := skeletonExport(a, path.Base(j.parent)); ei >= 0 {
										names := append(append([]string{}, a.names...), a.newNames...)
										j.glow, j.baseGlow, _ = glowOf(materialParams(a.exportBytes(ei), names))
									}
								}
							}
						}
						if j.emissive != "" && imgs[j.emissive] != nil && j.glow != ([3]float32{}) {
							var buf bytes.Buffer
							if png.Encode(&buf, shrinkTo(imgs[j.emissive], 512)) == nil {
								key := vk("glow|" + m)
								cacheTexture(key, buf.Bytes())
								glowTexOf[m] = key
							}
						}
						if j.glow != ([3]float32{}) || j.baseGlow != ([3]float32{}) {
							glowOf2[m] = [2][3]float32{j.glow, j.baseGlow}
						}
						if sh != nil {
							var buf bytes.Buffer
							if png.Encode(&buf, sh) == nil {
								key := vk("shine|" + m)
								cacheTexture(key, buf.Bytes())
								shineOf[m] = shineInfo{key, j.refl}
							}
						}
						base := imgs[j.diffuse]
						if base == nil {
							continue
						}
						changed := false
						if j.dyeMask != "" && imgs[j.dyeMask] != nil && formatHasAlpha(formats[j.dyeMask]) {
							if j.parent != "" {
								if p, ok := tfiles[strings.ToLower(j.parent)]; ok {
									if a, err := readOnlyLegacy(p); err == nil {
										if ei := skeletonExport(a, path.Base(j.parent)); ei >= 0 {
											names := append(append([]string{}, a.names...), a.newNames...)
											for k, v := range materialParams(a.exportBytes(ei), names) {
												if _, ok := j.params[k]; !ok {
													j.params[k] = v
												}
											}
										}
									}
								}
							}
							if dyed, ok := applyDye(base, imgs[j.dyeMask], j.params); ok {
								base, changed = dyed, true
							}
						}
						if j.eye {
							base, changed = eyeTexture(base, imgs[j.sclera], 512), true
						}
						if j.opacity {
							if see, ok := withOpacity(base, formatHasAlpha(formats[j.diffuse]), imgs[j.opMask], formatHasAlpha(formats[j.opMask])); ok {
								base, changed = see, true
								am := alphaOf[m]
								am.blend, am.cut = true, j.hair
								if !j.hair {
									am.opacity = 1 // its mask says how see-through
								}
								alphaOf[m] = am
							}
						}
						if !changed {
							continue
						}
						var buf bytes.Buffer
						if png.Encode(&buf, base) == nil {
							key := vk("mat|" + m + "|" + j.diffuse)
							cacheTexture(key, buf.Bytes())
							tex[m] = key
						}
					}
				}
			}
		}
	}
	for _, p := range parts {
		pm := previewMesh{Name: p.name, Positions: b64f(p.g.pos), UVs: b64f(p.g.uv), Indices: b64u(p.g.idx), From: owner[packageID(p.pkg)], Skin: p.skin}
		if len(p.g.nrm) == len(p.g.pos) {
			pm.Normals = b64i8(p.g.nrm)
		}
		// hair colour per vertex, from its colour map on the second texture channel; hair
		// layers without a map of their own (see-through strands) take the hair's
		var tint []byte
		var meshHair *hairPaint
		for _, s := range p.g.sections {
			if s.mat < len(p.mats) {
				mat := p.mats[s.mat]
				if rc, ok := swapped[mat]; ok {
					mat = rc
				}
				if hp, ok := hairOf[mat]; ok && meshHair == nil {
					meshHair = &hp
				}
			}
		}
		for _, s := range p.g.sections {
			if s.mat >= len(p.mats) {
				continue
			}
			mat := p.mats[s.mat]
			if rc, ok := swapped[mat]; ok {
				mat = rc
			}
			hp, ok := hairOf[mat]
			if !ok {
				t, isHair := hairMats[mat]
				if !isHair || meshHair == nil {
					continue
				}
				hp = hairPaint{meshHair.m, t}
			}
			if tint == nil {
				tint = bytes.Repeat([]byte{128}, 3*(len(p.g.pos)/3))
			}
			var mean [3]float32
			if p.g.uv1 == nil {
				// no second channel: the map's average colour
				var sum [3]float64
				for i := 0; i < len(hp.m.Pix); i += 4 {
					for k := 0; k < 3; k++ {
						sum[k] += float64(hp.m.Pix[i+k])
					}
				}
				for k := 0; k < 3; k++ {
					mean[k] = float32(sum[k]/float64(len(hp.m.Pix)/4)) * hp.tint[k]
				}
			}
			for i := s.start; i < s.start+s.count && i < len(p.g.idx); i++ {
				v := int(p.g.idx[i])
				var c [3]uint8
				if p.g.uv1 != nil {
					c = hairColorAt(hp.m, p.g.uv1[2*v], p.g.uv1[2*v+1], hp.tint)
				} else {
					c = [3]uint8{uint8(mean[0]), uint8(mean[1]), uint8(mean[2])}
				}
				copy(tint[3*v:], c[:])
			}
		}
		if tint != nil {
			pm.Tint = base64.StdEncoding.EncodeToString(tint)
		}
		if m := bodyRe.FindStringSubmatch(p.name); m != nil {
			pm.Body = m[1]
		}
		for _, s := range p.g.sections {
			ps := previewSection{Start: s.start, Count: s.count}
			if s.mat < len(p.mats) {
				ps.Mat = p.mats[s.mat]
				if rc, ok := swapped[ps.Mat]; ok {
					ps.Mat = rc
				}
				am := alphaOf[ps.Mat]
				ps.Cutout, ps.Blend, ps.Opacity = am.cut, am.blend, am.opacity
				ps.Weapon = weaponRe.MatchString(ps.Mat)
				ps.Part = partName(ps.Mat)
				ps.MatFrom, ps.TexFrom = owner[packageID(ps.Mat)], owner[packageID(diffuseOf[ps.Mat])]
				if g, ok := glowOf2[ps.Mat]; ok {
					if k := glowTexOf[ps.Mat]; k != "" {
						if _, ok := previewTexture(k); ok {
							ps.Glow, ps.GlowColor = k, g[0]
						}
					}
					ps.BaseGlow = g[1]
				}
				if sh, ok := shineOf[ps.Mat]; ok {
					if _, ok := previewTexture(sh.key); ok {
						ps.Shine, ps.Refl = sh.key, sh.refl
					}
				}
				if t := tex[ps.Mat]; t != "" {
					if _, ok := previewTexture(t); ok {
						ps.Tex = t
					}
				}
			}
			pm.Sections = append(pm.Sections, ps)
		}
		out.Meshes = append(out.Meshes, pm)
	}
	// whether a mod or swap changes any file the model was read from (the viewer then offers
	// its before / after split)
	for pkg := range files {
		if owner[packageID(pkg)] != "" {
			out.Modded = true
			break
		}
	}
	return out, nil
}

// nearestTo scales a mask down to n by picking pixels (no blending across regions).
func nearestTo(img image.Image, n int) image.Image {
	b := img.Bounds()
	if b.Dx() <= n && b.Dy() <= n {
		return img
	}
	w, h := n, n
	if b.Dx() > b.Dy() {
		h = max(1, b.Dy()*n/b.Dx())
	} else if b.Dy() > b.Dx() {
		w = max(1, b.Dx()*n/b.Dy())
	}
	src := toNRGBA(img)
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		sy := y * src.Rect.Dy() / h
		for x := 0; x < w; x++ {
			sx := x * src.Rect.Dx() / w
			copy(out.Pix[y*out.Stride+4*x:y*out.Stride+4*x+4], src.Pix[sy*src.Stride+4*sx:])
		}
	}
	return out
}

// formatHasAlpha: pixel formats that keep an alpha channel.
func formatHasAlpha(pf string) bool {
	for _, f := range []string{"DXT3", "DXT5", "BC3", "BC7", "A8", "A16", "A32", "FloatRGBA"} {
		if strings.Contains(pf, f) {
			return true
		}
	}
	return false
}

// previewTexSize caps the colour textures the 3D view keeps (the AI skin exporter raises it).
var previewTexSize = 1024

func shrinkTo(img image.Image, n int) image.Image {
	b := img.Bounds()
	if b.Dx() <= n && b.Dy() <= n {
		return img
	}
	return shrink(img, n, n)
}

func b64f(v []float32) string {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(x))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func b64u(v []uint32) string {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[4*i:], x)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// previewFor gives a skin's preview, reading it once per skin, model kind and set of mods
// (the last few kept).
var previews = struct {
	sync.Mutex
	busy  map[string]*sync.Mutex   // per kind ("all", "swaps", "none"): one read at a time each, so the game's own model and the modded one are read side by side
	gen   map[string]*atomic.Int64 // per kind, counts requests: the other model isn't read in the background once a newer one came
	m     map[string]*PreviewModel
	order []string
}{m: map[string]*PreviewModel{}, busy: map[string]*sync.Mutex{}, gen: map[string]*atomic.Int64{}}

// previewLocks are the read lock and request counter of one kind of preview.
func previewLocks(withMods string) (*sync.Mutex, *atomic.Int64) {
	previews.Lock()
	defer previews.Unlock()
	if previews.busy[withMods] == nil {
		previews.busy[withMods], previews.gen[withMods] = &sync.Mutex{}, &atomic.Int64{}
	}
	return previews.busy[withMods], previews.gen[withMods]
}

// Finished models are also kept on disk (each with its textures), so a skin opened before
// shows at once, after a restart too: until the game updates, or (with mods) the mods
// that are on change. The oldest go beyond previewDiskMax.
const previewDiskMax = 2 << 30

func previewDiskDir() string { return filepath.Join(dataDir, "previews") }

func previewDiskFile(key string) string {
	return filepath.Join(previewDiskDir(), fmt.Sprintf("%016x.bin", cityHash64([]byte(key))))
}

type diskPreview struct {
	Key   string
	Model []byte // the model as the viewer gets it (JSON)
	Tex   map[string][]byte
}

func savePreviewDisk(key string, m *PreviewModel) {
	if dataDir == "" {
		return
	}
	j, err := json.Marshal(m)
	if err != nil {
		return
	}
	d := diskPreview{Key: key, Model: j, Tex: map[string][]byte{}}
	for _, me := range m.Meshes {
		for _, s := range me.Sections {
			for _, k := range []string{s.Tex, s.Shine, s.Glow} {
				if k == "" {
					continue
				}
				b, ok := previewTexture(k)
				if !ok {
					return // not all there: not kept
				}
				d.Tex[k] = b
			}
		}
	}
	if os.MkdirAll(previewDiskDir(), 0o755) != nil {
		return
	}
	f := previewDiskFile(key)
	tmp := f + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return
	}
	err = gob.NewEncoder(out).Encode(&d)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil || os.Rename(tmp, f) != nil {
		_ = os.Remove(tmp)
		return
	}
	trimPreviewDisk()
}

func loadPreviewDisk(key string) *PreviewModel {
	if dataDir == "" {
		return nil
	}
	f, err := os.Open(previewDiskFile(key))
	if err != nil {
		return nil
	}
	var d diskPreview
	err = gob.NewDecoder(f).Decode(&d)
	f.Close()
	if err != nil || d.Key != key {
		return nil
	}
	m := &PreviewModel{}
	if json.Unmarshal(d.Model, m) != nil {
		return nil
	}
	for k, b := range d.Tex {
		cacheTexture(k, b)
	}
	now := time.Now()
	_ = os.Chtimes(previewDiskFile(key), now, now) // used: kept longest
	return m
}

// trimPreviewDisk removes the least recently used models beyond previewDiskMax, and
// leftovers of interrupted writes.
func trimPreviewDisk() {
	ents, err := os.ReadDir(previewDiskDir())
	if err != nil {
		return
	}
	type kept struct {
		p    string
		size int64
		t    time.Time
	}
	var list []kept
	for _, e := range ents {
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		p := filepath.Join(previewDiskDir(), e.Name())
		if strings.HasSuffix(e.Name(), ".tmp") {
			if time.Since(info.ModTime()) > time.Hour {
				_ = os.Remove(p)
			}
			continue
		}
		list = append(list, kept{p, info.Size(), info.ModTime()})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].t.After(list[j].t) })
	var total int64
	for _, k := range list {
		total += k.size
		if total > previewDiskMax {
			_ = os.Remove(k.p)
		}
	}
}

// previewTexturesKept: every texture a model names is still in the cache (else it's read
// again, rather than shown with parts missing).
func previewTexturesKept(m *PreviewModel) bool {
	for _, me := range m.Meshes {
		for _, s := range me.Sections {
			for _, k := range []string{s.Tex, s.Shine, s.Glow} {
				if k != "" {
					if _, ok := previewTexture(k); !ok {
						return false
					}
				}
			}
		}
	}
	return true
}

func previewFor(paks, skin string, lobby bool, withMods string) (*PreviewModel, error) {
	stamp := modsStamp(paks)
	if withMods == "none" {
		stamp = "-" // the game's own model: the same whatever mods are on
	}
	keyFor := func(lobby bool) string {
		return fmt.Sprintf("%s|%v|%s|%s|%s", skin, lobby, withMods, gameFingerprint(paks), stamp)
	}
	key := keyFor(lobby)
	busy, counter := previewLocks(withMods)
	gen := counter.Add(1)
	keep := func(k string, m *PreviewModel) {
		previews.Lock()
		defer previews.Unlock()
		if _, ok := previews.m[k]; !ok {
			previews.order = append(previews.order, k)
		}
		previews.m[k] = m
		for len(previews.order) > 10 {
			delete(previews.m, previews.order[0])
			previews.order = previews.order[1:]
		}
	}
	cached := func(k string) *PreviewModel {
		previews.Lock()
		m, ok := previews.m[k]
		previews.Unlock()
		if ok && previewTexturesKept(m) {
			return m
		}
		if m := loadPreviewDisk(k); m != nil && previewTexturesKept(m) {
			keep(k, m)
			return m
		}
		return nil
	}
	store := func(k string, m *PreviewModel) {
		keep(k, m)
		go savePreviewDisk(k, m)
	}
	if m := cached(key); m != nil {
		return m, nil
	}
	busy.Lock()                     // one at a time of each kind: each reads through the game's files
	if m := cached(key); m != nil { // read while this waited (the other model, read alongside)
		busy.Unlock()
		return m, nil
	}
	log := func(f string, a ...any) { logf("  "+f, a...) }
	sess, err := newPreviewSession(paks, retoc(), skin, withMods, log)
	if err != nil {
		busy.Unlock()
		return nil, err
	}
	m, err := buildPreview(sess, skin, lobby)
	if err != nil {
		sess.close()
		busy.Unlock()
		return nil, err
	}
	store(key, m)
	// the other model (lobby or in-game) next, in the background with what's already read: most
	// of it is, so switching to it is quick
	other := keyFor(!lobby)
	go func() {
		defer busy.Unlock()
		defer sess.close()
		defer func() {
			if e := recover(); e != nil {
				logPanic("preview of the other model", e)
			}
		}()
		if m.Lobby != lobby || cached(other) != nil || counter.Load() != gen {
			return // this skin has only the one model, it's read already, or something else was asked for since
		}
		if m2, err := buildPreview(sess, skin, !lobby); err == nil && m2.Lobby == !lobby {
			store(other, m2)
		}
		log("preview %s: session read in %v setup + retoc %v in %d run(s)", skin, sess.setup.Round(time.Millisecond), sess.retocDur.Round(time.Millisecond), sess.calls)
	}()
	return m, nil
}

// warmPreview reads a skin's lobby model in the background when it's picked in the list, so
// the 3D view opens with it ready (and, when mods change it, the game's own model for the
// before / after split). Only the latest pick waits its turn; nothing is read while the
// game runs or the app is building.
var previewWarm struct {
	sync.Mutex
	next, paks string
	running    bool
}

func warmPreview(paks, skin string) {
	previewWarm.Lock()
	previewWarm.next, previewWarm.paks = skin, paks
	if previewWarm.running {
		previewWarm.Unlock()
		return
	}
	previewWarm.running = true
	previewWarm.Unlock()
	go func() {
		defer func() {
			if e := recover(); e != nil {
				logPanic("reading a model ahead", e)
			}
			previewWarm.Lock()
			previewWarm.running = false
			previewWarm.Unlock()
		}()
		for {
			previewWarm.Lock()
			skin, paks := previewWarm.next, previewWarm.paks
			previewWarm.next = ""
			previewWarm.Unlock()
			if skin == "" {
				return
			}
			job.Lock()
			building := job.running
			job.Unlock()
			if building || gameRunning() {
				continue
			}
			if m, err := previewFor(paks, skin, true, "all"); err == nil && m.Modded {
				_, _ = previewFor(paks, skin, true, "none")
			}
		}
	}()
}

// modsStamp changes when the mods that are on change.
func modsStamp(paks string) string {
	var parts []string
	for _, dir := range []string{modsDir(paks)} {
		_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && strings.HasSuffix(strings.ToLower(p), ".utoc") {
				parts = append(parts, fmt.Sprintf("%s:%d:%d", p, info.Size(), info.ModTime().Unix()))
			}
			return nil
		})
	}
	sort.Strings(parts)
	return fmt.Sprintf("%x", cityHash64([]byte(strings.Join(parts, "|"))))
}

// shotsDir is where pictures of the 3D view go: Pictures\Rivals Skin Changer.
func shotsDir() string {
	if p := picturesDir(); p != "" {
		return filepath.Join(p, "Rivals Skin Changer")
	}
	if h, err := os.UserHomeDir(); err == nil {
		return filepath.Join(h, "Pictures", "Rivals Skin Changer")
	}
	return filepath.Join(dataDir, "pictures")
}

var shotNameRe = regexp.MustCompile(`[^\p{L}\p{N} ._-]+`)

// saveShot saves a picture of the 3D view (a base64 PNG, or a data URL) as "<name>
// <date time>.png" and returns its path.
func saveShot(name, b64 string) (string, error) {
	if i := strings.Index(b64, ","); i >= 0 && strings.HasPrefix(b64, "data:") {
		b64 = b64[i+1:]
	}
	b, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(b) < 8 || string(b[1:4]) != "PNG" {
		return "", errors.New("the picture couldn't be read")
	}
	name = strings.TrimSpace(shotNameRe.ReplaceAllString(name, " "))
	if name == "" {
		name = "3D view"
	}
	dir := shotsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name+" "+time.Now().Format("2006-01-02 15.04.05")+".png")
	return p, os.WriteFile(p, b, 0o644)
}

// containerPriority orders containers as the game (and retoc) loads them: "global" first,
// then by the number before "_P" (mods' 9999999 over the game's patches), then by name;
// the higher wins.
func containerPriority(name string) (bool, uint64, string) {
	base, ver := name, uint64(0)
	if b, ok := strings.CutSuffix(base, "_P"); ok {
		base, ver = b, 1
		if i := strings.LastIndex(base, "_"); i >= 0 {
			if v, err := strconv.ParseUint(base[i+1:], 10, 32); err == nil {
				base, ver = base[:i], v+2
			}
		}
	}
	return name == "global", ver, base
}

func priorityLess(a, b string) bool {
	ga, va, na := containerPriority(a)
	gb, vb, nb := containerPriority(b)
	if ga != gb {
		return !ga
	}
	if va != vb {
		return va < vb
	}
	return na < nb
}

// packageOwners maps each package in the mods (by id) to the mod the game takes it from.
func packageOwners(utocs, names []string) map[uint64]string {
	out := map[uint64]string{}
	best := map[uint64]string{} // id -> its container's name
	for i, u := range utocs {
		ids := map[uint64]bool{}
		if readChunkIDs(u, ids, nil, 0) != nil {
			continue
		}
		cn := strings.TrimSuffix(filepath.Base(u), filepath.Ext(u))
		for id := range ids {
			if was, ok := best[id]; !ok || priorityLess(was, cn) {
				best[id], out[id] = cn, names[i]
			}
		}
	}
	return out
}

var partNumRe = regexp.MustCompile(`^0*(\d+)$`)

// partName makes a material's name readable: MI_1029002_10290_Equip_03 -> "Outfit 3".
func partName(mat string) string {
	b := strings.TrimPrefix(path.Base(mat), "MI_")
	var words []string
	for _, w := range strings.Split(b, "_") {
		switch {
		case w == "" || len(w) >= 4 && strings.Trim(w, "0123456789") == "":
			continue // skin and body ids
		case partNumRe.MatchString(w):
			words = append(words, partNumRe.ReplaceAllString(w, "$1"))
		case strings.EqualFold(w, "Equip"):
			words = append(words, "Outfit")
		default:
			words = append(words, w)
		}
	}
	if len(words) == 0 {
		return b
	}
	return strings.Join(words, " ")
}
