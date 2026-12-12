package main

// Reads an Unreal Texture2D from a legacy .uasset/.uexp/.ubulk export and decodes it to an
// image. Handles the formats PC UI textures use: B8G8R8A8, R8G8B8A8, G8, BC1, BC3, BC4,
// BC5, BC7. BC7 tables come from the BC7 specification (as used by Pillow's decoder).

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"os"
	"strings"
)

type texMip struct {
	w, h int
	data []byte
}

const (
	bulkInline   = 0x40
	bulkSeparate = 0x100
	bulkUnused   = 0x20
	bulkOptional = 0x800
	bulkSize64   = 0x2000
)

// LoadTexture decodes the largest available mip of a texture export.
func LoadTexture(base string) (image.Image, string, error) {
	uasset, _ := os.ReadFile(base + ".uasset")
	uexp, err := os.ReadFile(base + ".uexp")
	if err != nil {
		return nil, "", err
	}
	ubulk, _ := os.ReadFile(base + ".ubulk")
	uptnl, _ := os.ReadFile(base + ".uptnl")
	fmtName, mips, err := parseTexture(uasset, uexp, ubulk, uptnl)
	if err != nil {
		return nil, fmtName, err
	}
	var lastErr error
	for _, m := range mips {
		img, err := decodePixels(fmtName, m.w, m.h, m.data)
		if err == nil {
			return img, fmtName, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no mip with pixel data")
	}
	return nil, fmtName, lastErr
}

// dataResource is one entry of the UE5 package data-resource table (bulk data headers).
type dataResource struct {
	offset, size int64
	legacyFlags  uint32
}

// findDataResources locates the version-1 data-resource table at the end of a legacy .uasset.
func findDataResources(a []byte) []dataResource {
	for _, es := range []int{44, 48} {
		for cnt := 1; cnt <= 64; cnt++ {
			off := len(a) - (8 + cnt*es)
			if off < 0 {
				break
			}
			v := int32(binary.LittleEndian.Uint32(a[off:]))
			c := int32(binary.LittleEndian.Uint32(a[off+4:]))
			if v < 1 || v > 3 || int(c) != cnt {
				continue
			}
			var out []dataResource
			ok := true
			for k := 0; k < cnt; k++ {
				e := a[off+8+k*es:]
				so := int64(binary.LittleEndian.Uint64(e[4:]))
				ss := int64(binary.LittleEndian.Uint64(e[20:]))
				if so < 0 || ss < 0 || ss > 1<<31 {
					ok = false
					break
				}
				out = append(out, dataResource{so, ss, binary.LittleEndian.Uint32(e[40:])})
			}
			if ok {
				return out
			}
		}
	}
	return nil
}

func parseTexture(uasset, uexp, ubulk, uptnl []byte) (string, []texMip, error) {
	res := findDataResources(uasset)
	idx := 0
	for {
		i := bytes.Index(uexp[idx:], []byte("PF_"))
		if i < 0 {
			return "", nil, errors.New("not a texture (no pixel format found)")
		}
		i += idx
		idx = i + 3
		if i < 16 {
			continue
		}
		n := int(int32(binary.LittleEndian.Uint32(uexp[i-4:])))
		if n < 4 || n > 64 || i+n > len(uexp) || uexp[i+n-1] != 0 {
			continue
		}
		pf := string(uexp[i : i+n-1])
		sx := int(int32(binary.LittleEndian.Uint32(uexp[i-16:])))
		sy := int(int32(binary.LittleEndian.Uint32(uexp[i-12:])))
		packed := binary.LittleEndian.Uint32(uexp[i-8:])
		if sx <= 0 || sy <= 0 || sx > 16384 || sy > 16384 {
			continue
		}
		starts := []int{i + n}
		if packed&(1<<30) != 0 { // HasOptData
			starts = []int{i + n + 8, i + n}
		}
		var lastErr error
		for _, p := range starts {
			var mips []texMip
			var err error
			if res != nil {
				mips, err = readMipsRes(uexp, p, res, ubulk, uptnl)
			} else {
				mips, err = readMips(uexp, p, ubulk, uptnl)
			}
			if err == nil && len(mips) > 0 {
				return pf, mips, nil
			}
			lastErr = err
		}
		return pf, nil, fmt.Errorf("texture %s %dx%d: %v", pf, sx, sy, lastErr)
	}
}

// readMipsRes reads the mip list when bulk data headers live in the data-resource table:
// each mip is an int32 index, the inline payload if that resource is inline, then SizeX/Y/Z.
func readMipsRes(d []byte, p int, res []dataResource, ubulk, uptnl []byte) ([]texMip, error) {
	i32 := func() (int, bool) {
		if p+4 > len(d) {
			return 0, false
		}
		v := int(int32(binary.LittleEndian.Uint32(d[p:])))
		p += 4
		return v, true
	}
	if _, ok := i32(); !ok { // FirstMipToSerialize
		return nil, errors.New("truncated")
	}
	count, ok := i32()
	if !ok || count <= 0 || count > 20 {
		return nil, fmt.Errorf("bad mip count %d", count)
	}
	var out []texMip
	for m := 0; m < count; m++ {
		ri, ok := i32()
		if !ok || ri < 0 || ri >= len(res) {
			return out, fmt.Errorf("bad data index %d", ri)
		}
		r := res[ri]
		var data []byte
		switch {
		case r.legacyFlags&bulkInline != 0:
			if p+int(r.size) > len(d) {
				return out, errors.New("inline data past end")
			}
			data = d[p : p+int(r.size)]
			p += int(r.size)
		case r.legacyFlags&bulkUnused != 0 || r.size == 0:
		default:
			src := ubulk
			if r.legacyFlags&bulkOptional != 0 {
				src = uptnl
			}
			if r.offset+r.size <= int64(len(src)) {
				data = src[r.offset : r.offset+r.size]
			}
		}
		w, _ := i32()
		h, _ := i32()
		_, _ = i32()
		if w <= 0 || h <= 0 || w > 16384 || h > 16384 {
			return out, fmt.Errorf("bad mip size %dx%d", w, h)
		}
		if data != nil {
			out = append(out, texMip{w, h, data})
		}
	}
	return out, nil
}

func readMips(d []byte, p int, ubulk, uptnl []byte) ([]texMip, error) {
	rd := func(n int) (int64, bool) {
		if p+n > len(d) {
			return 0, false
		}
		var v int64
		if n == 4 {
			v = int64(int32(binary.LittleEndian.Uint32(d[p:])))
		} else {
			v = int64(binary.LittleEndian.Uint64(d[p:]))
		}
		p += n
		return v, true
	}
	_, ok := rd(4) // FirstMipToSerialize
	if !ok {
		return nil, errors.New("truncated")
	}
	count, ok := rd(4)
	if !ok || count <= 0 || count > 20 {
		return nil, fmt.Errorf("bad mip count %d", count)
	}
	var out []texMip
	for m := 0; m < int(count); m++ {
		flags64, ok := rd(4)
		if !ok {
			return out, nil
		}
		flags := uint32(flags64)
		var elem, size int64
		if flags&bulkSize64 != 0 {
			elem, _ = rd(8)
			size, _ = rd(8)
		} else {
			elem, _ = rd(4)
			size, _ = rd(4)
		}
		offset, ok := rd(8)
		if !ok || size < 0 || elem < 0 {
			return out, errors.New("bad bulk header")
		}
		var data []byte
		switch {
		case flags&bulkUnused != 0 || size == 0:
		case flags&bulkInline != 0:
			if p+int(size) > len(d) {
				return out, errors.New("inline data past end")
			}
			data = d[p : p+int(size)]
			p += int(size)
		case flags&bulkSeparate != 0:
			src := ubulk
			if flags&bulkOptional != 0 && len(uptnl) > 0 {
				src = uptnl
			}
			if offset >= 0 && offset+size <= int64(len(src)) {
				data = src[offset : offset+size]
			}
		}
		w, _ := rd(4)
		h, _ := rd(4)
		_, _ = rd(4) // SizeZ
		if w <= 0 || h <= 0 || w > 16384 || h > 16384 {
			return out, fmt.Errorf("bad mip size %dx%d", w, h)
		}
		if data != nil {
			out = append(out, texMip{int(w), int(h), data})
		}
	}
	return out, nil
}

func decodePixels(pf string, w, h int, data []byte) (image.Image, error) {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	need := func(n int) error {
		if len(data) < n {
			return fmt.Errorf("%s: %d bytes, need %d", pf, len(data), n)
		}
		return nil
	}
	bw, bh := (w+3)/4, (h+3)/4
	switch strings.ToUpper(pf) {
	case "PF_B8G8R8A8":
		if err := need(w * h * 4); err != nil {
			return nil, err
		}
		for i := 0; i < w*h; i++ {
			img.Pix[i*4+0], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = data[i*4+2], data[i*4+1], data[i*4+0], data[i*4+3]
		}
	case "PF_R8G8B8A8":
		if err := need(w * h * 4); err != nil {
			return nil, err
		}
		copy(img.Pix, data[:w*h*4])
	case "PF_G8":
		if err := need(w * h); err != nil {
			return nil, err
		}
		for i := 0; i < w*h; i++ {
			img.Pix[i*4+0], img.Pix[i*4+1], img.Pix[i*4+2], img.Pix[i*4+3] = data[i], data[i], data[i], 255
		}
	case "PF_DXT1", "PF_BC1":
		if err := need(bw * bh * 8); err != nil {
			return nil, err
		}
		blocks(img, bw, bh, 8, data, func(b []byte, px *[16]color.NRGBA) { decodeBC1(b, px, true) })
	case "PF_DXT5", "PF_BC3":
		if err := need(bw * bh * 16); err != nil {
			return nil, err
		}
		blocks(img, bw, bh, 16, data, func(b []byte, px *[16]color.NRGBA) {
			decodeBC1(b[8:], px, false)
			var a [16]uint8
			decodeBC4(b[:8], &a)
			for i := range px {
				px[i].A = a[i]
			}
		})
	case "PF_BC4":
		if err := need(bw * bh * 8); err != nil {
			return nil, err
		}
		blocks(img, bw, bh, 8, data, func(b []byte, px *[16]color.NRGBA) {
			var r [16]uint8
			decodeBC4(b, &r)
			for i := range px {
				px[i] = color.NRGBA{r[i], r[i], r[i], 255}
			}
		})
	case "PF_BC5":
		if err := need(bw * bh * 16); err != nil {
			return nil, err
		}
		blocks(img, bw, bh, 16, data, func(b []byte, px *[16]color.NRGBA) {
			var r, g [16]uint8
			decodeBC4(b[:8], &r)
			decodeBC4(b[8:], &g)
			for i := range px {
				px[i] = color.NRGBA{r[i], g[i], 0, 255}
			}
		})
	case "PF_BC7":
		if err := need(bw * bh * 16); err != nil {
			return nil, err
		}
		blocks(img, bw, bh, 16, data, decodeBC7)
	default:
		return nil, fmt.Errorf("pixel format %s is not supported yet", pf)
	}
	return img, nil
}

func blocks(img *image.NRGBA, bw, bh, size int, data []byte, dec func([]byte, *[16]color.NRGBA)) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	var px [16]color.NRGBA
	for by := 0; by < bh; by++ {
		for bx := 0; bx < bw; bx++ {
			o := (by*bw + bx) * size
			dec(data[o:o+size], &px)
			for y := 0; y < 4; y++ {
				for x := 0; x < 4; x++ {
					X, Y := bx*4+x, by*4+y
					if X < w && Y < h {
						c := px[y*4+x]
						i := (Y*w + X) * 4
						img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
					}
				}
			}
		}
	}
}

func rgb565(v uint16) (int, int, int) {
	r := int(v>>11) & 31
	g := int(v>>5) & 63
	b := int(v) & 31
	return (r << 3) | (r >> 2), (g << 2) | (g >> 4), (b << 3) | (b >> 2)
}

func decodeBC1(b []byte, px *[16]color.NRGBA, allowAlpha bool) {
	c0 := binary.LittleEndian.Uint16(b)
	c1 := binary.LittleEndian.Uint16(b[2:])
	r0, g0, b0 := rgb565(c0)
	r1, g1, b1 := rgb565(c1)
	var pal [4]color.NRGBA
	pal[0] = color.NRGBA{uint8(r0), uint8(g0), uint8(b0), 255}
	pal[1] = color.NRGBA{uint8(r1), uint8(g1), uint8(b1), 255}
	if c0 > c1 || !allowAlpha {
		pal[2] = color.NRGBA{uint8((2*r0 + r1) / 3), uint8((2*g0 + g1) / 3), uint8((2*b0 + b1) / 3), 255}
		pal[3] = color.NRGBA{uint8((r0 + 2*r1) / 3), uint8((g0 + 2*g1) / 3), uint8((b0 + 2*b1) / 3), 255}
	} else {
		pal[2] = color.NRGBA{uint8((r0 + r1) / 2), uint8((g0 + g1) / 2), uint8((b0 + b1) / 2), 255}
		pal[3] = color.NRGBA{0, 0, 0, 0}
	}
	idx := binary.LittleEndian.Uint32(b[4:])
	for i := 0; i < 16; i++ {
		px[i] = pal[(idx>>(2*i))&3]
	}
}

func decodeBC4(b []byte, out *[16]uint8) {
	a0, a1 := int(b[0]), int(b[1])
	var pal [8]int
	pal[0], pal[1] = a0, a1
	if a0 > a1 {
		for i := 1; i < 7; i++ {
			pal[i+1] = ((7-i)*a0 + i*a1) / 7
		}
	} else {
		for i := 1; i < 5; i++ {
			pal[i+1] = ((5-i)*a0 + i*a1) / 5
		}
		pal[6], pal[7] = 0, 255
	}
	var bits uint64
	for i := 0; i < 6; i++ {
		bits |= uint64(b[2+i]) << (8 * i)
	}
	for i := 0; i < 16; i++ {
		out[i] = uint8(pal[(bits>>(3*i))&7])
	}
}

// ---- BC7 ----

type bc7Mode struct{ ns, pb, rb, isb, cb, ab, epb, spb, ib, ib2 int }

var bc7Modes = [8]bc7Mode{
	{3, 4, 0, 0, 4, 0, 1, 0, 3, 0},
	{2, 6, 0, 0, 6, 0, 0, 1, 3, 0},
	{3, 6, 0, 0, 5, 0, 0, 0, 2, 0},
	{2, 6, 0, 0, 7, 0, 1, 0, 2, 0},
	{1, 0, 2, 1, 5, 6, 0, 0, 2, 3},
	{1, 0, 2, 0, 7, 8, 0, 0, 2, 2},
	{1, 0, 0, 0, 7, 7, 1, 0, 4, 0},
	{2, 6, 0, 0, 5, 5, 1, 0, 2, 0},
}

var bc7si2 = [64]uint16{
	0xcccc, 0x8888, 0xeeee, 0xecc8, 0xc880, 0xfeec, 0xfec8, 0xec80, 0xc800, 0xffec,
	0xfe80, 0xe800, 0xffe8, 0xff00, 0xfff0, 0xf000, 0xf710, 0x008e, 0x7100, 0x08ce,
	0x008c, 0x7310, 0x3100, 0x8cce, 0x088c, 0x3110, 0x6666, 0x366c, 0x17e8, 0x0ff0,
	0x718e, 0x399c, 0xaaaa, 0xf0f0, 0x5a5a, 0x33cc, 0x3c3c, 0x55aa, 0x9696, 0xa55a,
	0x73ce, 0x13c8, 0x324c, 0x3bdc, 0x6996, 0xc33c, 0x9966, 0x0660, 0x0272, 0x04e4,
	0x4e40, 0x2720, 0xc936, 0x936c, 0x39c6, 0x639c, 0x9336, 0x9cc6, 0x817e, 0xe718,
	0xccf0, 0x0fcc, 0x7744, 0xee22,
}

var bc7si3 = [64]uint32{
	0xaa685050, 0x6a5a5040, 0x5a5a4200, 0x5450a0a8, 0xa5a50000, 0xa0a05050, 0x5555a0a0,
	0x5a5a5050, 0xaa550000, 0xaa555500, 0xaaaa5500, 0x90909090, 0x94949494, 0xa4a4a4a4,
	0xa9a59450, 0x2a0a4250, 0xa5945040, 0x0a425054, 0xa5a5a500, 0x55a0a0a0, 0xa8a85454,
	0x6a6a4040, 0xa4a45000, 0x1a1a0500, 0x0050a4a4, 0xaaa59090, 0x14696914, 0x69691400,
	0xa08585a0, 0xaa821414, 0x50a4a450, 0x6a5a0200, 0xa9a58000, 0x5090a0a8, 0xa8a09050,
	0x24242424, 0x00aa5500, 0x24924924, 0x24499224, 0x50a50a50, 0x500aa550, 0xaaaa4444,
	0x66660000, 0xa5a0a5a0, 0x50a050a0, 0x69286928, 0x44aaaa44, 0x66666600, 0xaa444444,
	0x54a854a8, 0x95809580, 0x96969600, 0xa85454a8, 0x80959580, 0xaa141414, 0x96960000,
	0xaaaa1414, 0xa05050a0, 0xa0a5a5a0, 0x96000000, 0x40804080, 0xa9a8a9a8, 0xaaaaaa44,
	0x2a4a5254,
}

var bc7ai0 = [64]int{15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 2, 8, 2, 2, 8, 8, 15, 2, 8, 2, 2, 8, 8, 2, 2, 15, 15, 6, 8, 2, 8, 15, 15, 2, 8, 2, 2, 2, 15, 15, 6, 6, 2, 6, 8, 15, 15, 2, 2, 15, 15, 15, 15, 15, 2, 2, 15}
var bc7ai1 = [64]int{3, 3, 15, 15, 8, 3, 15, 15, 8, 8, 6, 6, 6, 5, 3, 3, 3, 3, 8, 15, 3, 3, 6, 10, 5, 8, 8, 6, 8, 5, 15, 15, 8, 15, 3, 5, 6, 10, 8, 15, 15, 3, 15, 5, 15, 15, 15, 15, 3, 15, 5, 5, 5, 8, 5, 10, 5, 10, 8, 13, 15, 12, 3, 3}
var bc7ai2 = [64]int{15, 8, 8, 3, 15, 15, 3, 8, 15, 15, 15, 15, 15, 15, 15, 8, 15, 8, 15, 3, 15, 8, 15, 8, 3, 15, 6, 10, 15, 15, 10, 8, 15, 3, 15, 10, 10, 8, 9, 10, 6, 15, 8, 15, 3, 6, 6, 8, 15, 3, 15, 15, 15, 15, 15, 15, 15, 15, 15, 15, 3, 15, 15, 8}

var bc7w = map[int][]int{
	2: {0, 21, 43, 64},
	3: {0, 9, 18, 27, 37, 46, 55, 64},
	4: {0, 4, 9, 13, 17, 21, 26, 30, 34, 38, 43, 47, 51, 55, 60, 64},
}

type bitReader struct {
	b   []byte
	pos int
}

func (r *bitReader) get(n int) int {
	v := 0
	for i := 0; i < n; i++ {
		bit := (r.b[r.pos>>3] >> (r.pos & 7)) & 1
		v |= int(bit) << i
		r.pos++
	}
	return v
}

func bc7Subset(ns, part, i int) int {
	switch ns {
	case 2:
		return int(bc7si2[part]>>i) & 1
	case 3:
		return int(bc7si3[part]>>(2*i)) & 3
	}
	return 0
}

func expandBits(v, n int) int {
	v <<= 8 - n
	return v | (v >> n)
}

func decodeBC7(b []byte, px *[16]color.NRGBA) {
	mode := 0
	for mode < 8 && (b[0]>>mode)&1 == 0 {
		mode++
	}
	if mode == 8 {
		for i := range px {
			px[i] = color.NRGBA{}
		}
		return
	}
	m := bc7Modes[mode]
	r := &bitReader{b: b, pos: mode + 1}
	part := r.get(m.pb)
	rot := r.get(m.rb)
	isb := r.get(m.isb)
	ne := m.ns * 2
	var ep [6][4]int
	for c := 0; c < 3; c++ {
		for e := 0; e < ne; e++ {
			ep[e][c] = r.get(m.cb)
		}
	}
	if m.ab > 0 {
		for e := 0; e < ne; e++ {
			ep[e][3] = r.get(m.ab)
		}
	}
	cb, ab := m.cb, m.ab
	if m.epb > 0 {
		for e := 0; e < ne; e++ {
			p := r.get(1)
			for c := 0; c < 4; c++ {
				ep[e][c] = ep[e][c]<<1 | p
			}
		}
		cb++
		if ab > 0 {
			ab++
		}
	} else if m.spb > 0 {
		for s := 0; s < m.ns; s++ {
			p := r.get(1)
			for _, e := range []int{2 * s, 2*s + 1} {
				for c := 0; c < 4; c++ {
					ep[e][c] = ep[e][c]<<1 | p
				}
			}
		}
		cb++
		if ab > 0 {
			ab++
		}
	}
	for e := 0; e < ne; e++ {
		for c := 0; c < 3; c++ {
			ep[e][c] = expandBits(ep[e][c], cb)
		}
		if ab > 0 {
			ep[e][3] = expandBits(ep[e][3], ab)
		} else {
			ep[e][3] = 255
		}
	}
	anchor := func(i int) bool {
		if i == 0 {
			return true
		}
		switch m.ns {
		case 2:
			return i == bc7ai0[part]
		case 3:
			return i == bc7ai1[part] || i == bc7ai2[part]
		}
		return false
	}
	var idx1, idx2 [16]int
	for i := 0; i < 16; i++ {
		n := m.ib
		if anchor(i) {
			n--
		}
		idx1[i] = r.get(n)
	}
	if m.ib2 > 0 {
		for i := 0; i < 16; i++ {
			n := m.ib2
			if i == 0 {
				n--
			}
			idx2[i] = r.get(n)
		}
	}
	for i := 0; i < 16; i++ {
		s := bc7Subset(m.ns, part, i)
		e0, e1 := ep[2*s], ep[2*s+1]
		var out [4]int
		if m.ib2 == 0 {
			w := bc7w[m.ib][idx1[i]]
			for c := 0; c < 4; c++ {
				out[c] = ((64-w)*e0[c] + w*e1[c] + 32) >> 6
			}
		} else {
			cw, aw := bc7w[m.ib][idx1[i]], bc7w[m.ib2][idx2[i]]
			if isb == 1 {
				cw, aw = bc7w[m.ib2][idx2[i]], bc7w[m.ib][idx1[i]]
			}
			for c := 0; c < 3; c++ {
				out[c] = ((64-cw)*e0[c] + cw*e1[c] + 32) >> 6
			}
			out[3] = ((64-aw)*e0[3] + aw*e1[3] + 32) >> 6
		}
		switch rot {
		case 1:
			out[0], out[3] = out[3], out[0]
		case 2:
			out[1], out[3] = out[3], out[1]
		case 3:
			out[2], out[3] = out[3], out[2]
		}
		px[i] = color.NRGBA{uint8(out[0]), uint8(out[1]), uint8(out[2]), uint8(out[3])}
	}
}
