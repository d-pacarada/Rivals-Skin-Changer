package main

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Skinning and animation for the 3D view: a skeletal mesh's bones (reference skeleton),
// which bones move each vertex (skin weights), and a lobby animation (ACL compressed)
// mapped onto those bones by name.

// refSkeleton is a reference skeleton: bones, their parents, and each bone's pose relative
// to its parent (rotation x y z w, translation x y z, scale x y z).
type refSkeleton struct {
	Names   []string
	Parents []int
	Pose    [][10]float32
}

// nameFunc turns a stored FName (index, number) into text; false when out of range.
type nameFunc func(idx, num int32) (string, bool)

// readRefSkeleton finds a reference skeleton in export data: a bone count, the bones (name,
// parent: the first a root, every other's parent before it), the count again and a pose
// per bone (Unreal 5's double-precision transforms: 4+3+3 doubles).
func readRefSkeleton(d []byte, name nameFunc) (*refSkeleton, int) {
	le := binary.LittleEndian
	f64 := func(at int) float64 { return math.Float64frombits(le.Uint64(d[at:])) }
search:
	for q := 0; q+8 <= len(d); q++ {
		m := int(int32(le.Uint32(d[q:])))
		if m < 1 || m > 8000 || q+8+92*m > len(d) {
			continue
		}
		e := q + 4
		if int32(le.Uint32(d[e+8:])) != -1 {
			continue
		}
		if int(int32(le.Uint32(d[e+12*m:]))) != m {
			continue
		}
		// the poses: unit rotations
		p := e + 12*m + 4
		for i := 0; i < min(m, 8); i++ {
			x, y, z, w := f64(p+80*i), f64(p+80*i+8), f64(p+80*i+16), f64(p+80*i+24)
			if l := x*x + y*y + z*z + w*w; math.IsNaN(l) || math.Abs(l-1) > 1e-3 {
				continue search
			}
		}
		s := &refSkeleton{}
		for i := 0; i < m; i++ {
			idx, num, parent := int32(le.Uint32(d[e:])), int32(le.Uint32(d[e+4:])), int32(le.Uint32(d[e+8:]))
			if (i == 0 && parent != -1) || (i > 0 && (parent < 0 || int(parent) >= i)) {
				continue search
			}
			n, ok := name(idx, num)
			if !ok {
				continue search
			}
			s.Names = append(s.Names, n)
			s.Parents = append(s.Parents, int(parent))
			e += 12
		}
		for i := 0; i < m; i++ {
			var t [10]float32
			for k := range t {
				t[k] = float32(f64(p + 80*i + 8*k))
			}
			s.Pose = append(s.Pose, t)
		}
		return s, q
	}
	return nil, -1
}

// sectionSkin is what a mesh section adds for skinning: its vertices and the bones its
// weights refer to (section bone index -> mesh bone).
type sectionSkin struct {
	baseVertex, numVertices int
	boneMap                 []uint16
}

// readSectionSkin reads a section record past its index range (rec: where its first index
// is): flags, first vertex, cloth mapping, bone map, vertex count.
func readSectionSkin(d []byte, rec int) (sectionSkin, error) {
	le := binary.LittleEndian
	var s sectionSkin
	p := rec + 8 + 4 + 1 + 4 + 4 // indices, recompute tangents, mask channel, shadow, ray tracing
	if p+8 > len(d) {
		return s, errors.New("short section")
	}
	s.baseVertex = int(le.Uint32(d[p:]))
	p += 4
	lods := int(le.Uint32(d[p:]))
	p += 4
	if lods < 0 || lods > 8 {
		return s, errors.New("bad cloth data")
	}
	for i := 0; i < lods; i++ {
		if p+4 > len(d) {
			return s, errors.New("short section")
		}
		n := int(le.Uint32(d[p:]))
		p += 4 + 64*n
	}
	if p+4 > len(d) {
		return s, errors.New("short section")
	}
	n := int(le.Uint32(d[p:]))
	p += 4
	if n < 0 || n > 65535 || p+2*n+4 > len(d) {
		return s, errors.New("bad bone map")
	}
	for i := 0; i < n; i++ {
		s.boneMap = append(s.boneMap, le.Uint16(d[p+2*i:]))
	}
	p += 2 * n
	s.numVertices = int(le.Uint32(d[p:]))
	return s, nil
}

// skinInfluences is the bones per vertex the viewer uses: the strongest ones.
const skinInfluences = 8

// readSkinWeights finds the skin weight buffer for nv vertices (from: where to start
// looking) and gives each vertex's strongest influences as section bone indices and
// weights (0-255).
func readSkinWeights(d []byte, from, nv int) (idx []uint16, w []uint8, err error) {
	le := binary.LittleEndian
	for q := from; q+40 <= len(d); q++ {
		variable, maxInf, total := le.Uint32(d[q:]), int(le.Uint32(d[q+4:])), int(le.Uint32(d[q+8:]))
		if variable > 1 || maxInf < 1 || maxInf > 16 || int(le.Uint32(d[q+12:])) != nv {
			continue
		}
		wide, wideW := le.Uint32(d[q+16:]), le.Uint32(d[q+20:])
		elem, count := int(le.Uint32(d[q+24:])), int(le.Uint32(d[q+28:]))
		if wide > 1 || wideW > 1 || elem != 1 {
			continue
		}
		is, ws := 1+int(wide), 1+int(wideW)
		per := is + ws
		if variable == 1 && count != total*per || variable == 0 && count != nv*maxInf*per {
			continue
		}
		data := q + 32
		if data+count > len(d) {
			continue
		}
		// variable influences: a lookup per vertex (offset << 8 | count) follows
		var look []uint32
		if variable == 1 {
			at := -1
			for k := data + count; k+12 <= data+count+16 && k+12 <= len(d); k++ {
				if int(le.Uint32(d[k:])) == nv && le.Uint32(d[k+4:]) == 4 && int(le.Uint32(d[k+8:])) == nv {
					at = k + 12
					break
				}
			}
			if at < 0 || at+4*nv > len(d) {
				continue
			}
			look = make([]uint32, nv)
			for i := range look {
				look[i] = le.Uint32(d[at+4*i:])
			}
		}
		idx = make([]uint16, skinInfluences*nv)
		w = make([]uint8, skinInfluences*nv)
		type inf struct {
			b uint16
			w int
		}
		var tmp []inf
		for v := 0; v < nv; v++ {
			off, k := data+v*maxInf*per, maxInf
			if look != nil {
				off, k = data+int(look[v]>>8), int(look[v]&0xff)
			}
			if off+k*per > data+count {
				return nil, nil, errors.New("skin weights out of range")
			}
			tmp = tmp[:0]
			for j := 0; j < k; j++ {
				var b uint16
				if is == 2 {
					b = le.Uint16(d[off+2*j:])
				} else {
					b = uint16(d[off+j])
				}
				var wt int
				if ws == 2 {
					wt = int(le.Uint16(d[off+k*is+2*j:])) >> 8
				} else {
					wt = int(d[off+k*is+j])
				}
				if wt > 0 {
					tmp = append(tmp, inf{b, wt})
				}
			}
			sort.Slice(tmp, func(a, b int) bool { return tmp[a].w > tmp[b].w })
			tmp = tmp[:min(len(tmp), skinInfluences)]
			sum := 0
			for _, x := range tmp {
				sum += x.w
			}
			left := 255
			for j, x := range tmp {
				wt := x.w * 255 / max(sum, 1)
				if j == len(tmp)-1 {
					wt = left // the weights add up to exactly 255
				}
				left -= wt
				idx[skinInfluences*v+j] = x.b
				w[skinInfluences*v+j] = uint8(wt)
			}
		}
		return idx, w, nil
	}
	return nil, nil, errors.New("skin weights not found")
}

// previewSkin is what the viewer needs to bend a mesh: its bones and rest pose, and per
// vertex the mesh bones that move it and how much.
type previewSkin struct {
	Bones   []string `json:"bones"`
	Parents []int    `json:"parents"`
	Pose    string   `json:"pose"`    // base64 float32 x10 per bone (rotation, translation, scale)
	Joints  string   `json:"joints"`  // base64 uint16 x8 per vertex
	Weights string   `json:"weights"` // base64 uint8 x8 per vertex
}

// meshSkin reads a skeletal mesh's skinning: nil when it can't.
func meshSkin(d []byte, g *meshGeometry, name nameFunc) (*previewSkin, error) {
	skel, _ := readRefSkeleton(d, name)
	if skel == nil {
		return nil, errors.New("no skeleton")
	}
	nv := len(g.pos) / 3
	idx, w, err := readSkinWeights(d, g.posAt, nv)
	if err != nil {
		return nil, err
	}
	// section bone indices -> mesh bones, by the vertices each section has
	secOf := make([]int16, nv)
	for i := range secOf {
		secOf[i] = -1
	}
	var secs []sectionSkin
	for _, s := range g.sections {
		if s.rec == 0 {
			return nil, errors.New("sections not found")
		}
		ss, err := readSectionSkin(d, s.rec)
		if err != nil {
			return nil, err
		}
		if ss.baseVertex < 0 || ss.baseVertex+ss.numVertices > nv {
			return nil, errors.New("section vertices out of range")
		}
		for v := ss.baseVertex; v < ss.baseVertex+ss.numVertices; v++ {
			secOf[v] = int16(len(secs))
		}
		secs = append(secs, ss)
	}
	joints := make([]byte, 2*len(idx))
	for v := 0; v < nv; v++ {
		for j := 0; j < skinInfluences; j++ {
			k := skinInfluences*v + j
			b := 0
			if s := secOf[v]; s >= 0 && w[k] > 0 {
				bm := secs[s].boneMap
				if int(idx[k]) >= len(bm) || int(bm[idx[k]]) >= len(skel.Names) {
					return nil, fmt.Errorf("vertex %d's bone is out of range", v)
				}
				b = int(bm[idx[k]])
			} else if s < 0 && w[k] > 0 && int(idx[k]) < len(skel.Names) {
				b = int(idx[k])
			}
			binary.LittleEndian.PutUint16(joints[2*k:], uint16(b))
		}
	}
	pose := make([]float32, 0, 10*len(skel.Pose))
	for _, p := range skel.Pose {
		pose = append(pose, p[:]...)
	}
	return &previewSkin{
		Bones:   skel.Names,
		Parents: skel.Parents,
		Pose:    b64f(pose),
		Joints:  base64.StdEncoding.EncodeToString(joints),
		Weights: base64.StdEncoding.EncodeToString(w),
	}, nil
}

// zenImportPath gives a zen package's imported packages (import index -> /Game/... path).
func zenImportPaths(d []byte) map[int]string {
	le := binary.LittleEndian
	nb, nums, _ := zenImportedNames(d)
	z := &zenPkg{d: d}
	from, to := z.u32(zenImportsAt), z.u32(zenExportsAt)
	out := map[int]string{}
	for i, q := 0, from; q+8 <= to; i, q = i+1, q+8 {
		v := le.Uint64(d[q:])
		if v>>62 == 2 && nb != nil {
			pi := int(v >> 32 & 0x3fffffff)
			if pi < len(nb.names) {
				out[i+1] = fullFName(nb.names[pi], nums[pi])
			}
		}
	}
	return out
}

func zenNameFunc(names []string) nameFunc {
	return func(idx, num int32) (string, bool) {
		if idx < 0 || int(idx) >= len(names) || names[idx] == "" || num < 0 || num > 1000 {
			return "", false
		}
		return fullFName(names[idx], uint32(num)), true
	}
}

// zenMainExport is a zen package's export named like the package.
func zenMainExport(d []byte, pkg string) ([]string, []byte, error) {
	names, exps, err := zenExportData(d)
	if err != nil {
		return nil, nil, err
	}
	for _, e := range exps {
		if strings.EqualFold(e.Name, path.Base(pkg)) {
			return names, e.Data, nil
		}
	}
	return nil, nil, fmt.Errorf("%s has no main export", path.Base(pkg))
}

// PreviewAnim is an animation for the viewer: per track (a skeleton bone, by name) and
// sample, its pose relative to its parent.
type PreviewAnim struct {
	Name    string   `json:"name"`
	Rate    float32  `json:"rate"`
	Samples int      `json:"samples"`
	Loops   bool     `json:"loops"`
	Bones   []string `json:"bones"` // track -> bone name
	Rot     string   `json:"rot"`   // base64 int16 x4 per sample per track (/32767)
	Pos     string   `json:"pos"`   // base64 float32 x3 per sample per track
	Scale   string   `json:"scale"` // base64 float32 x3 per sample per track; "" when all are 1
	// another hero's emote played through a swap: the emote played, and how the body keeps
	// its own build ("" as the game's own, "fit" or "follow", see fitModes) with the
	// animation's skeleton's rest translations (base64 float32 x3 per track)
	From string `json:"from,omitempty"`
	Fit  string `json:"fit,omitempty"`
	Rest string `json:"rest,omitempty"`

	rest []float32 // the animation's skeleton's rest translation per track
}

// readAnimData reads an animation sequence package (load: reads another package, for its
// skeleton).
func readAnimData(d []byte, pkg string, load func(string) ([]byte, error)) (*PreviewAnim, error) {
	le := binary.LittleEndian
	_, data, err := zenMainExport(d, pkg)
	if err != nil {
		return nil, err
	}
	buf, err := aclFind(data)
	if err != nil {
		return nil, err
	}
	clip, err := aclDecode(buf)
	if err != nil {
		return nil, err
	}
	// its skeleton
	var skelPkg string
	for _, p := range zenImportPaths(d) {
		if strings.HasSuffix(p, "_Skeleton") {
			skelPkg = p
		}
	}
	if skelPkg == "" {
		return nil, errors.New("the animation's skeleton isn't named")
	}
	sd, err := load(skelPkg)
	if err != nil {
		return nil, err
	}
	snames, sdata, err := zenMainExport(sd, skelPkg)
	if err != nil {
		return nil, err
	}
	skel, _ := readRefSkeleton(sdata, zenNameFunc(snames))
	if skel == nil {
		return nil, errors.New("the animation's skeleton has no bones")
	}
	// track -> skeleton bone: a count (the tracks) and an index per track, before the clip
	end := len(data) - len(buf)
	for i := range data {
		if &data[i] == &buf[0] {
			end = i
			break
		}
	}
	var table []int
	for q := 0; q+4+4*clip.Tracks <= end && table == nil; q++ {
		if int(le.Uint32(data[q:])) != clip.Tracks {
			continue
		}
		t := make([]int, clip.Tracks)
		ok := true
		for i := range t {
			t[i] = int(int32(le.Uint32(data[q+4+4*i:])))
			// past the skeleton's own bones: its virtual bones (made in the editor, not skinned)
			if t[i] < 0 || t[i] >= len(skel.Names)+1024 {
				ok = false
				break
			}
		}
		if ok {
			table = t
		}
	}
	if table == nil {
		return nil, errors.New("the animation's bone table wasn't found")
	}
	a := &PreviewAnim{Name: path.Base(pkg), Rate: clip.Rate, Samples: clip.Samples, Loops: clip.Loops}
	for _, b := range table {
		n := ""
		var t [3]float32
		if b < len(skel.Names) {
			n = skel.Names[b]
			t = [3]float32{skel.Pose[b][4], skel.Pose[b][5], skel.Pose[b][6]}
		}
		a.Bones = append(a.Bones, n)
		a.rest = append(a.rest, t[:]...)
	}
	// defaults that aren't trivial are the skeleton's own pose
	if !clip.TrivialDefault {
		for t, b := range table {
			if clip.Default[t] == 0 || b >= len(skel.Pose) {
				continue
			}
			p := skel.Pose[b]
			for s := 0; s < clip.Samples; s++ {
				o := s*clip.Tracks + t
				if clip.Default[t]&1 != 0 {
					clip.Rot[o] = [4]float32{p[0], p[1], p[2], p[3]}
				}
				if clip.Default[t]&2 != 0 {
					clip.Pos[o] = [3]float32{p[4], p[5], p[6]}
				}
				if clip.Default[t]&4 != 0 {
					clip.Scale[o] = [3]float32{p[7], p[8], p[9]}
				}
			}
		}
	}
	rot := make([]byte, 8*len(clip.Rot))
	pos := make([]float32, 0, 3*len(clip.Pos))
	scale := make([]float32, 0, 3*len(clip.Scale))
	unit := true
	for i, q := range clip.Rot {
		for k := 0; k < 4; k++ {
			le.PutUint16(rot[8*i+2*k:], uint16(int16(math.Round(float64(q[k])*32767))))
		}
		pos = append(pos, clip.Pos[i][:]...)
		scale = append(scale, clip.Scale[i][:]...)
		for k := 0; k < 3; k++ {
			unit = unit && math.Abs(float64(clip.Scale[i][k]-1)) < 1e-4
		}
	}
	a.Rot = base64.StdEncoding.EncodeToString(rot)
	a.Pos = b64f(pos)
	if !unit {
		a.Scale = b64f(scale)
	}
	return a, nil
}

// lobbyIdlePackages lists where a body's lobby idle may be, the skin's own first: single-body
// heroes keep it in Animations/HeroDetails, others per body (Animations/10250/HeroDetails),
// Jeff-and-Penni style second figures in their own folder (1042_Girl/Animations).
func lobbyIdlePackages(skin, body string) []string {
	hero := skin[:4]
	var out []string
	for _, s := range []string{skin, hero + "001"} {
		base := "/Game/Marvel/Characters/" + hero + "/" + s + "/"
		switch {
		case body == "" || body == hero:
			out = append(out, base+"Animations/HeroDetails/Lobby_Stand_Idle")
		case len(body) == 5 && strings.HasPrefix(body, hero):
			out = append(out, base+"Animations/"+body+"/HeroDetails/Lobby_Stand_Idle")
		default:
			out = append(out, base+body+"/Animations/HeroDetails/Lobby_Stand_Idle")
		}
	}
	if out[0] == out[1] {
		out = out[1:]
	}
	return out
}

// emoteBody is the body an emote file names for a mesh's body (single-body heroes' emotes
// say 10170 for 1017).
func emoteBody(body string) string {
	if len(body) == 4 {
		return body + "0"
	}
	return body
}

// emoteAnimPackages lists where an emote's animation for a body may be: its hero-screen
// sequence, its in-match one, then its montages (which only name sequences).
func emoteAnimPackages(files []string, id, body string) (seqs, montages []string) {
	fs := heroEmotes(files)[id]
	sort.Slice(fs, func(i, j int) bool { return fs[i].Path < fs[j].Path })
	for _, kind := range []string{"_Lobby", "", "_Lobby_MT", "_MT"} {
		for _, f := range fs {
			if f.Kind != kind || f.Body != emoteBody(body) {
				continue
			}
			if strings.HasSuffix(kind, "_MT") {
				montages = append(montages, relPackage(f.Path))
			} else {
				seqs = append(seqs, relPackage(f.Path))
			}
		}
	}
	return seqs, montages
}

// montageSequences lists the animation sequences a montage plays (its imports under an
// Animations folder), the emote's own first.
func montageSequences(d []byte) []string {
	var out []string
	imps := zenImportPaths(d)
	keys := make([]int, 0, len(imps))
	for k := range imps {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	var other []string
	for _, k := range keys {
		p := imps[k]
		if !strings.Contains(p, "/Animations/") || strings.HasSuffix(p, "_MT") || strings.HasSuffix(p, "_Skeleton") {
			continue
		}
		// the emote's own sequences first (a montage can also blend from the idle)
		if strings.HasPrefix(path.Base(p), "Emote_") {
			out = append(out, p)
		} else {
			other = append(other, p)
		}
	}
	return append(out, other...)
}

var animCache = struct {
	sync.Mutex
	m map[string]*PreviewAnim
}{m: map[string]*PreviewAnim{}}

// previewAnimFor gives a skin's body's lobby idle, or one of its hero's emotes (files: the
// hero's emote files from the game index).
func previewAnimFor(paks, skin, body, emote string, files []string) (*PreviewAnim, error) {
	if len(skin) != 7 {
		return nil, errors.New("bad skin")
	}
	key := gameFingerprint(paks) + "|" + skin + "|" + body + "|" + emote
	animCache.Lock()
	a := animCache.m[key]
	animCache.Unlock()
	if a != nil {
		return a, nil
	}
	load := func(p string) ([]byte, error) { return gamePackage(paks, defaultAES, p) }
	if dir := os.Getenv("RSC_DEV_PKGS"); dir != "" { // development: dumped packages
		load = func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, path.Base(p)+".bin")) }
	}
	cands := lobbyIdlePackages(skin, body)
	if emote != "" {
		seqs, montages := emoteAnimPackages(files, emote, body)
		cands = seqs
		for _, mt := range montages {
			if d, err := load(mt); err == nil {
				cands = append(cands, montageSequences(d)...)
			}
		}
		if len(cands) == 0 {
			return nil, errors.New("this emote has no animation for this figure")
		}
	}
	var last error
	for _, p := range cands {
		d, err := load(p)
		if err != nil {
			last = err
			continue
		}
		a, err := readAnimData(d, p, load)
		if err != nil {
			last = err
			continue
		}
		animCache.Lock()
		if len(animCache.m) > 24 {
			animCache.m = map[string]*PreviewAnim{}
		}
		animCache.m[key] = a
		animCache.Unlock()
		return a, nil
	}
	return nil, fmt.Errorf("no animation found (%v)", last)
}

// emoteSwapFor is the built, switched-on emote swap that plays something else when the
// hero uses an emote.
func emoteSwapFor(swaps []Swap, hero, emote string) *Swap {
	for i := range swaps {
		sw := &swaps[i]
		if sw.Kind == "emote" && sw.Enabled && sw.BuiltAt > 0 && sw.Dst == emote && sw.EmoteHero() == hero && len(sw.Src) >= 4 {
			return sw
		}
	}
	return nil
}

// firstEmoteBody is the first figure an emote has an animation for (the one another
// hero's swap plays).
func firstEmoteBody(files []string, id string) string {
	best := ""
	for _, f := range heroEmotes(files)[id] {
		if best == "" || f.Body < best {
			best = f.Body
		}
	}
	return best
}
