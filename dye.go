package main

// Colour variants (chromas, recolors) in Marvel Rivals keep the base skin's colour textures
// and recolor them in the material: a dye mask (T_<skin>_<part>_ColorID) marks regions in
// its alpha (region k at k/7, 0 for none) and the material instance tints each region: its
// colour is adjusted (Region k - HSV: hue turn, saturation scale, value), then multiplied
// by a colour between Region k - ColorA (dark parts) and ColorB (light parts). White
// leaves a region as it is. The preview bakes that into the colour texture.

import (
	"encoding/binary"
	"image"
	"math"
	"regexp"
	"strings"
)

// tintParamRe: the colours a material multiplies its colour texture by (hair keeps a grey
// texture and its colour here)
var tintParamRe = regexp.MustCompile(`^(BaseTint|BaseColor|BaseColorTint|HairColor|HairTint|Tint|CubeMap_RelectionTint|CubeMap_ReflectionTint|ExtraSpecularTint|EmissiveColor|BaseGlowColor)$`)

// scalarParams: single numbers read from materials (see-through, glow strength)
var scalarParams = map[string]bool{"Opacity": true, "OpacityMultiplier": true, "EmissiveStrength": true, "BaseGlowPower": true}

// dyeTexRe: a material's dye mask among the textures it uses.
var dyeTexRe = regexp.MustCompile(`(?i)_ColorID(_\d+)*$`)

// materialParams reads a material instance's region parameters from its export data
// (unversioned): each entry is a struct header, the parameter info's header, its name,
// association (a byte) and index (-1), then the value (4 bytes, or 16 for a colour), which
// is left out when it is zero (the struct header then says so).
func materialParams(d []byte, names []string) map[string][4]float32 {
	le := binary.LittleEndian
	out := map[string][4]float32{}
	for p := 5; p+13 <= len(d); p++ {
		ni := int(le.Uint32(d[p:]))
		if ni >= len(names) || le.Uint32(d[p+4:]) != 0 {
			continue
		}
		nm := names[ni]
		tint := tintParamRe.MatchString(nm) // a colour the material multiplies its texture by
		if !strings.HasPrefix(nm, "Region ") && nm != "UseDyeingGBChannel" && !tint && !scalarParams[nm] {
			continue
		}
		if _, ok := out[nm]; ok || d[p+8] > 2 || le.Uint32(d[p+9:]) != 0xffffffff || d[p-2] != 0x00 || d[p-1] != 0x07 {
			continue
		}
		vec := tint || strings.HasSuffix(nm, "ColorA") || strings.HasSuffix(nm, "ColorB") || strings.HasSuffix(nm, "Channel") || strings.HasSuffix(nm, "HSV")
		switch {
		case d[p-4] == 0x00 && d[p-3] == 0x07: // the value is there
			var v [4]float32
			n := 1
			if vec {
				n = 4
			}
			if p+13+4*n > len(d) {
				continue
			}
			ok := true
			for k := 0; k < n; k++ {
				v[k] = math.Float32frombits(le.Uint32(d[p+13+4*k:]))
				ok = ok && !math.IsNaN(float64(v[k])) && v[k] > -0.01 && v[k] < 64
			}
			if tint && !ok {
				continue // a texture parameter of that name, not a colour
			}
			out[nm] = v
		case d[p-5] == 0x80 && d[p-4] == 0x07 && d[p-3] == 0x02: // zero, left out
			out[nm] = [4]float32{}
		}
	}
	return out
}

// regionColors gives each region's gradient (linear colour), and whether it recolors.
func regionColors(params dyeParams) (a, b [8][3]float32, on [8]bool) {
	for k := 1; k <= 7; k++ {
		ca, okA := params[regionKey(k, "ColorA")]
		cb, okB := params[regionKey(k, "ColorB")]
		if !okA && !okB {
			continue
		}
		if !okA {
			ca = cb
		}
		if !okB {
			cb = ca
		}
		white := true
		for i := 0; i < 3; i++ {
			a[k][i], b[k][i] = ca[i], cb[i]
			white = white && ca[i] >= 0.999 && cb[i] >= 0.999
		}
		on[k] = !white
	}
	return
}

func regionKey(k int, what string) string {
	return "Region " + string(rune('0'+k)) + " - " + what
}

func srgbToLinear(c float32) float32 {
	if c <= 0.04045 {
		return c / 12.92
	}
	return float32(math.Pow(float64((c+0.055)/1.055), 2.4))
}

func linearToSRGB(c float32) float32 {
	if c <= 0 {
		return 0
	}
	if c >= 1 {
		return 1
	}
	if c <= 0.0031308 {
		return c * 12.92
	}
	return float32(1.055*math.Pow(float64(c), 1/2.4) - 0.055)
}

// toNRGBA gives img as NRGBA (a copy only when it isn't one).
func toNRGBA(img image.Image) *image.NRGBA {
	if n, ok := img.(*image.NRGBA); ok && n.Rect.Min == (image.Point{}) {
		return n
	}
	b := img.Bounds()
	n := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			n.Set(x, y, img.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return n
}

// applyDye recolors a colour texture with its dye mask and the material's regions.
func applyDye(base, mask image.Image, params dyeParams) (image.Image, bool) {
	ca, cb, on := regionColors(params)
	var hsv [8][3]float32
	var hsvOn [8]bool
	for k := 1; k <= 7; k++ {
		if v, ok := params[regionKey(k, "HSV")]; ok && (v[0] != 0 || v[1] != 1 || v[2] != 0) {
			// a zero saturation scale left out of the file reads as 0: only trust it with the rest
			if v[1] == 0 && v[0] == 0 && v[2] == 0 {
				continue
			}
			hsv[k], hsvOn[k] = [3]float32{v[0], v[1], v[2]}, true
			on[k] = true
			if !params.hasColors(k) {
				ca[k], cb[k] = [3]float32{1, 1, 1}, [3]float32{1, 1, 1}
			}
		}
	}
	any := false
	for _, x := range on {
		any = any || x
	}
	if !any {
		return base, false
	}
	gb := params["UseDyeingGBChannel"][0] > 0.5
	var cg, cbl [8][3]float32
	var gOn, bOn [8]bool
	if gb {
		for k := 1; k <= 7; k++ {
			if v, ok := params[regionKey(k, "ColorGChannel")]; ok && !(v[0] >= 0.999 && v[1] >= 0.999 && v[2] >= 0.999) {
				cg[k], gOn[k] = [3]float32{v[0], v[1], v[2]}, true
			}
			if v, ok := params[regionKey(k, "ColorBChannel")]; ok && !(v[0] >= 0.999 && v[1] >= 0.999 && v[2] >= 0.999) {
				cbl[k], bOn[k] = [3]float32{v[0], v[1], v[2]}, true
			}
		}
	}
	src, m := toNRGBA(base), toNRGBA(mask)
	w, h := src.Rect.Dx(), src.Rect.Dy()
	mw, mh := m.Rect.Dx(), m.Rect.Dy()
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	copy(out.Pix, src.Pix)
	var lin [256]float32
	for i := range lin {
		lin[i] = srgbToLinear(float32(i) / 255)
	}
	for y := 0; y < h; y++ {
		my := y * mh / h
		for x := 0; x < w; x++ {
			mx := x * mw / w
			mi := my*m.Stride + mx*4
			k := int(float32(m.Pix[mi+3])*7/255 + 0.5)
			if k <= 0 || k > 7 || !on[k] && !gOn[k] && !bOn[k] {
				continue
			}
			o := y*out.Stride + x*4
			c := [3]float32{lin[src.Pix[o]], lin[src.Pix[o+1]], lin[src.Pix[o+2]]}
			// where along the region's colours: the texture's brightness
			t := (0.2126*float32(src.Pix[o]) + 0.7152*float32(src.Pix[o+1]) + 0.0722*float32(src.Pix[o+2])) / 255
			if hsvOn[k] {
				c = adjustHSV(c, hsv[k])
			}
			if on[k] {
				for i := 0; i < 3; i++ {
					c[i] *= ca[k][i] + (cb[k][i]-ca[k][i])*t
				}
			}
			if gOn[k] {
				f := float32(m.Pix[mi+1]) / 255
				for i := 0; i < 3; i++ {
					c[i] += (c[i]*cg[k][i] - c[i]) * f
				}
			}
			if bOn[k] {
				f := float32(m.Pix[mi+2]) / 255
				for i := 0; i < 3; i++ {
					c[i] += (c[i]*cbl[k][i] - c[i]) * f
				}
			}
			for i := 0; i < 3; i++ {
				out.Pix[o+i] = uint8(linearToSRGB(c[i])*255 + 0.5)
			}
		}
	}
	return out, true
}

// dyeParams are a material's region parameters.
type dyeParams map[string][4]float32

func (p dyeParams) hasColors(k int) bool {
	_, a := p[regionKey(k, "ColorA")]
	_, b := p[regionKey(k, "ColorB")]
	return a || b
}

// adjustHSV turns a linear colour's hue by v[0] (turns), scales its saturation by v[1]
// and adds v[2] to its value.
func adjustHSV(c [3]float32, v [3]float32) [3]float32 {
	r, g, b := float64(c[0]), float64(c[1]), float64(c[2])
	mx, mn := math.Max(r, math.Max(g, b)), math.Min(r, math.Min(g, b))
	val, d := mx, mx-mn
	sat, hue := 0.0, 0.0
	if mx > 0 {
		sat = d / mx
	}
	if d > 0 {
		switch mx {
		case r:
			hue = math.Mod((g-b)/d, 6)
		case g:
			hue = (b-r)/d + 2
		default:
			hue = (r-g)/d + 4
		}
		hue /= 6
	}
	hue = math.Mod(hue+float64(v[0])+1, 1)
	sat = math.Max(0, math.Min(1, sat*float64(v[1])))
	val = math.Max(0, val+float64(v[2]))
	// back to rgb
	i := math.Floor(hue * 6)
	f := hue*6 - i
	p, q, t := val*(1-sat), val*(1-f*sat), val*(1-(1-f)*sat)
	var o [3]float64
	switch int(i) % 6 {
	case 0:
		o = [3]float64{val, t, p}
	case 1:
		o = [3]float64{q, val, p}
	case 2:
		o = [3]float64{p, val, t}
	case 3:
		o = [3]float64{p, q, val}
	case 4:
		o = [3]float64{t, p, val}
	default:
		o = [3]float64{val, p, q}
	}
	return [3]float32{float32(o[0]), float32(o[1]), float32(o[2])}
}

// eyeTexture puts an iris texture (centred, reaching the edges) on the eye's white: the
// eye's texture coordinates cover the whole eyeball, and the game's eye material shrinks
// the iris onto its front.
func eyeTexture(iris, sclera image.Image, n int) image.Image {
	if sclera == nil {
		// a plain white
		w := image.NewNRGBA(image.Rect(0, 0, 1, 1))
		w.Pix[0], w.Pix[1], w.Pix[2], w.Pix[3] = 232, 222, 216, 255
		sclera = w
	}
	ir, sc := toNRGBA(iris), toNRGBA(sclera)
	out := image.NewNRGBA(image.Rect(0, 0, n, n))
	const radius = 0.15 // the iris on the eyeball, in texture units (the eyeball is 1)
	iw, ih, sw, sh := ir.Rect.Dx(), ir.Rect.Dy(), sc.Rect.Dx(), sc.Rect.Dy()
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			u, v := (float64(x)+0.5)/float64(n), (float64(y)+0.5)/float64(n)
			so := min(sh-1, int(v*float64(sh)))*sc.Stride + 4*min(sw-1, int(u*float64(sw)))
			col := [3]float64{float64(sc.Pix[so]), float64(sc.Pix[so+1]), float64(sc.Pix[so+2])}
			du, dv := u-0.5, v-0.5
			dist := math.Sqrt(du*du + dv*dv)
			if dist < radius*1.08 {
				// the iris texture's disc (radius 0.5) scaled onto the eye's
				tu, tv := 0.5+du*0.5/radius, 0.5+dv*0.5/radius
				tu, tv = math.Max(0, math.Min(0.9999, tu)), math.Max(0, math.Min(0.9999, tv))
				io := int(tv*float64(ih))*ir.Stride + 4*int(tu*float64(iw))
				ic := [3]float64{float64(ir.Pix[io]), float64(ir.Pix[io+1]), float64(ir.Pix[io+2])}
				// a soft dark ring where the iris meets the white
				a := math.Max(0, math.Min(1, (radius*1.08-dist)/(radius*0.08)))
				ring := 1 - 0.55*math.Max(0, 1-math.Abs(dist-radius)/(radius*0.12))
				for i := 0; i < 3; i++ {
					col[i] = (col[i]*(1-a) + ic[i]*a) * ring
				}
			}
			o := y*out.Stride + 4*x
			out.Pix[o], out.Pix[o+1], out.Pix[o+2], out.Pix[o+3] = uint8(col[0]), uint8(col[1]), uint8(col[2]), 255
		}
	}
	return out
}

// withOpacity gives a colour texture the see-through parts of strands and lashes: its own
// alpha when that cuts anything out, else a separate mask's (its alpha, or its red channel
// when it has none). ok is false when nothing would be cut out.
func withOpacity(base image.Image, baseAlpha bool, mask image.Image, maskAlpha bool) (image.Image, bool) {
	holes := func(n *image.NRGBA, ch int) bool {
		low, seen, px := 0, 0, n.Rect.Dx()*n.Rect.Dy()
		step := max(1, px/8192)
		for i := 0; i < px; i += step {
			seen++
			if n.Pix[4*i+ch] < 90 {
				low++
			}
		}
		return low*100 >= seen*3 // 3% or more
	}
	b := toNRGBA(base)
	if baseAlpha && holes(b, 3) {
		return b, true
	}
	if mask == nil {
		return base, false
	}
	m := toNRGBA(mask)
	ch := 0
	if maskAlpha {
		ch = 3
	}
	if !holes(m, ch) {
		return base, false
	}
	w, h, mw, mh := b.Rect.Dx(), b.Rect.Dy(), m.Rect.Dx(), m.Rect.Dy()
	out := image.NewNRGBA(image.Rect(0, 0, w, h))
	copy(out.Pix, b.Pix)
	for y := 0; y < h; y++ {
		my := y * mh / h
		for x := 0; x < w; x++ {
			out.Pix[y*out.Stride+4*x+3] = m.Pix[my*m.Stride+4*(x*mw/w)+ch]
		}
	}
	return out, true
}

// textureParams reads a material instance's texture parameters: each one's object (a
// negative package index, an import).
func textureParams(d []byte, names []string) map[string]int {
	le := binary.LittleEndian
	out := map[string]int{}
	for p := 5; p+17 <= len(d); p++ {
		ni := int(le.Uint32(d[p:]))
		if ni >= len(names) || le.Uint32(d[p+4:]) != 0 || d[p+8] > 2 || le.Uint32(d[p+9:]) != 0xffffffff {
			continue
		}
		if d[p-2] != 0x00 || d[p-1] != 0x07 || d[p-4] != 0x00 || d[p-3] != 0x07 {
			continue
		}
		nm := names[ni]
		if _, ok := out[nm]; ok || strings.HasPrefix(nm, "/") {
			continue
		}
		if v := int32(le.Uint32(d[p+13:])); v < 0 && v > -100000 {
			out[nm] = int(v)
		}
	}
	if len(out) == 0 {
		return taggedTextureParams(d, names)
	}
	return out
}

// taggedTextureParams reads a material instance's texture parameters as stock Unreal saves
// them, with every property tagged (materials cooked for mods with the engine, like the
// bunny suit's): each entry's "Name" (a NameProperty: the parameter's name), then its
// "ParameterValue" (an ObjectProperty: the texture's import). A property tag is its name and
// type (two names), its size and array index, a flag for an optional GUID, then the value.
func taggedTextureParams(d []byte, names []string) map[string]int {
	le := binary.LittleEndian
	idx := func(s string) int {
		for i, n := range names {
			if n == s {
				return i
			}
		}
		return -1
	}
	nName, nNameProp, nValue, nObjProp := idx("Name"), idx("NameProperty"), idx("ParameterValue"), idx("ObjectProperty")
	out := map[string]int{}
	if nName < 0 || nNameProp < 0 || nValue < 0 || nObjProp < 0 {
		return out
	}
	tag := func(p, name, typ, size int) bool {
		return p+25 <= len(d) && int(le.Uint32(d[p:])) == name && le.Uint32(d[p+4:]) == 0 &&
			int(le.Uint32(d[p+8:])) == typ && le.Uint32(d[p+12:]) == 0 && int(le.Uint32(d[p+16:])) == size && d[p+24] == 0
	}
	current := ""
	for p := 0; p+25 <= len(d); p++ {
		switch {
		case tag(p, nName, nNameProp, 8) && p+33 <= len(d):
			if ni := int(le.Uint32(d[p+25:])); ni < len(names) {
				current = names[ni]
			}
		case tag(p, nValue, nObjProp, 4) && p+29 <= len(d) && current != "":
			if v := int32(le.Uint32(d[p+25:])); v < 0 && v > -100000 {
				if _, ok := out[current]; !ok {
					out[current] = int(v)
				}
			}
			current = ""
		}
	}
	return out
}

// hairColorAt is the colour a hair's colour map gives at a texture position (its second
// texture channel), as a multiplier of its grey strand texture around 1 (128 = 1).
func hairColorAt(m *image.NRGBA, u, v float32, tint [3]float32) [3]uint8 {
	w, h := m.Rect.Dx(), m.Rect.Dy()
	fu, fv := float64(u)-math.Floor(float64(u)), float64(v)-math.Floor(float64(v))
	x, y := min(w-1, int(fu*float64(w))), min(h-1, int(fv*float64(h)))
	o := y*m.Stride + 4*x
	var out [3]uint8
	for i := 0; i < 3; i++ {
		out[i] = uint8(math.Min(255, float64(m.Pix[o+i])*float64(tint[i])+0.5))
	}
	return out
}

// shineTexture packs a material's shine: its specular colour map in rgb (black without
// one) and, in alpha, the mask of where it mirrors its surroundings (its red channel).
func shineTexture(spec, mask image.Image, n int) image.Image {
	if spec == nil && mask == nil {
		return nil
	}
	out := image.NewNRGBA(image.Rect(0, 0, n, n))
	var sp, mk *image.NRGBA
	if spec != nil {
		sp = toNRGBA(spec)
	}
	if mask != nil {
		mk = toNRGBA(mask)
	}
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			o := y*out.Stride + 4*x
			if sp != nil {
				w, h := sp.Rect.Dx(), sp.Rect.Dy()
				so := (y*h/n)*sp.Stride + 4*(x*w/n)
				copy(out.Pix[o:o+3], sp.Pix[so:so+3])
			}
			if mk != nil {
				w, h := mk.Rect.Dx(), mk.Rect.Dy()
				out.Pix[o+3] = mk.Pix[(y*h/n)*mk.Stride+4*(x*w/n)]
			}
		}
	}
	return out
}

// crystalTexture is the shine of a gem material (the game refracts and mirrors its
// surroundings there): a bright highlight colour, mirroring everywhere.
func crystalTexture() image.Image {
	out := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for i := 0; i < len(out.Pix); i += 4 {
		out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = 150, 150, 160, 140
	}
	return out
}
