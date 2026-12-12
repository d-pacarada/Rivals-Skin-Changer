package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// The game's animations are compressed with ACL 2.1 (the Animation Compression Library
// that Unreal ships as a plugin): uniformly sampled transform tracks. aclDecode unpacks
// every sample of every track.
//
// Layout (offsets from the start of the buffer):
//   raw buffer header: size, hash
//   tracks header: tag 0xac11ac11, version, algorithm, track type, tracks, samples, rate, flags
//   transform header (at 32): segment count, sub-track counts, offsets (relative to it)
//   segment start indices (more than one segment), segment headers, sub-track types (2 bits
//   per track: default, constant or animated), constant samples, clip ranges, and per
//   segment: bits per animated sub-track, segment ranges and the packed samples.
// Animated sub-tracks come in groups of 4: every rotation group, then translations, then
// scales. Values are normalized within the segment's range, then the clip's.

const aclTag = 0xac11ac11

type aclClip struct {
	Tracks, Samples int
	Rate            float32
	Loops           bool // plays round: after the last sample comes the first (wrap optimized)
	// per sample, per track (index sample*Tracks+track)
	Rot   [][4]float32
	Pos   [][3]float32
	Scale [][3]float32
	// tracks whose rotation/translation/scale is the default (1, 2, 4): when the clip's
	// defaults aren't trivial, those are the bind pose's
	Default        []uint8
	TrivialDefault bool
}

// aclFind finds a compressed clip in package data: its buffer.
func aclFind(d []byte) ([]byte, error) {
	le := binary.LittleEndian
	for i := 8; i+28 <= len(d); i++ {
		if le.Uint32(d[i:]) != aclTag {
			continue
		}
		size := int(le.Uint32(d[i-8:]))
		if size < 32 || i-8+size > len(d) {
			continue
		}
		return d[i-8 : i-8+size], nil
	}
	return nil, errors.New("no compressed animation found")
}

// aclBits reads n bits (big-endian bit order) at a bit offset.
func aclBits(d []byte, off, n int) uint32 {
	if n == 0 {
		return 0
	}
	b := off >> 3
	var w [8]byte
	copy(w[:], d[min(b, len(d)):])
	v := binary.BigEndian.Uint64(w[:]) << uint(off&7)
	return uint32(v >> uint(64-n))
}

func aclDecode(buf []byte) (*aclClip, error) {
	le := binary.LittleEndian
	if len(buf) < 32+52 || le.Uint32(buf[8:]) != aclTag {
		return nil, errors.New("not a compressed animation")
	}
	version := le.Uint16(buf[12:])
	if version < 7 || version > 10 {
		return nil, fmt.Errorf("unsupported animation version %d", version)
	}
	if buf[14] != 0 {
		return nil, errors.New("unsupported animation algorithm")
	}
	if buf[15] != 12 {
		return nil, errors.New("not a transform animation")
	}
	nt, ns := int(le.Uint32(buf[16:])), int(le.Uint32(buf[20:]))
	rate := math.Float32frombits(le.Uint32(buf[24:]))
	misc := le.Uint32(buf[28:])
	if nt <= 0 || nt > 4096 || ns <= 0 || ns > 100000 {
		return nil, errors.New("animation size out of range")
	}
	hasScale := misc&1 != 0
	defScale := float32(misc >> 1 & 1)
	scaleVar := misc>>2&1 != 0
	transVar := misc>>3&1 != 0
	rotFmt := misc >> 4 & 15 // 0 full quat, 2 drop w full, 3 drop w variable
	if misc>>8&1 != 0 {
		return nil, errors.New("animation is split into a database")
	}
	stripped := misc>>10&1 != 0
	c := &aclClip{Tracks: nt, Samples: ns, Rate: rate, Loops: misc>>30&1 != 0, TrivialDefault: misc>>9&1 != 0}
	if rotFmt != 0 && rotFmt != 2 && rotFmt != 3 {
		return nil, fmt.Errorf("unsupported rotation format %d", rotFmt)
	}
	// 31 bits stands for raw 32-bit floats from 2.1 on
	rawBits := 31
	if version < 9 {
		rawBits = 32
	}
	numBits := func(f byte) int {
		if version == 7 { // 2.0 stored bit rates
			v0 := [...]int{0, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 32}
			if int(f) < len(v0) {
				return v0[f]
			}
			return 32
		}
		if int(f) == rawBits {
			return 32
		}
		return int(f)
	}
	if version == 7 {
		rawBits = 32
	}

	const th = 32 // transform header
	u := func(i int) int { return int(le.Uint32(buf[th+4*i:])) }
	nseg := u(0)
	nRot, nTrans, nScale := u(2), u(3), u(4)
	nCRot, nCTrans := u(5), u(6)
	segHdrs, typesAt, constAt, clipAt := th+u(9), th+u(10), th+u(11), th+u(12)
	if nseg <= 0 || nseg > 100000 {
		return nil, errors.New("bad segment count")
	}
	if !hasScale {
		nScale = 0
	}
	in := func(at, n int) bool { return at >= 0 && n >= 0 && at+n <= len(buf) }
	starts := make([]int, nseg+1)
	if nseg > 1 {
		if !in(th+52, 4*nseg) {
			return nil, errors.New("animation cut short")
		}
		for i := 0; i < nseg; i++ {
			starts[i] = int(le.Uint32(buf[th+52+4*i:]))
		}
	}
	starts[nseg] = ns

	// sub-track types
	entries := (nt + 15) / 16
	if !in(typesAt, 12*entries) {
		return nil, errors.New("animation cut short")
	}
	typeOf := func(kind, t int) int {
		e := le.Uint32(buf[typesAt+4*(kind*entries+t/16):])
		return int(e >> uint(30-2*(t%16)) & 3)
	}
	c.Default = make([]uint8, nt)

	// constant samples
	constRot := map[int][4]float32{}
	constTrans := map[int][3]float32{}
	constScale := map[int][3]float32{}
	{
		var rotTracks, transTracks, scaleTracks []int
		for t := 0; t < nt; t++ {
			if typeOf(0, t) == 1 {
				rotTracks = append(rotTracks, t)
			}
			if typeOf(1, t) == 1 {
				transTracks = append(transTracks, t)
			}
			if hasScale && typeOf(2, t) == 1 {
				scaleTracks = append(scaleTracks, t)
			}
		}
		if len(rotTracks) != nCRot || len(transTracks) != nCTrans {
			return nil, errors.New("constant track counts don't match")
		}
		p := constAt
		f := func(at int) float32 { return math.Float32frombits(le.Uint32(buf[at:])) }
		if rotFmt == 0 {
			if !in(p, 16*len(rotTracks)) {
				return nil, errors.New("animation cut short")
			}
			for _, t := range rotTracks {
				constRot[t] = quatNorm([4]float32{f(p), f(p + 4), f(p + 8), f(p + 12)})
				p += 16
			}
		} else {
			if !in(p, 12*len(rotTracks)) {
				return nil, errors.New("animation cut short")
			}
			// groups of 4, each stored x x x x, y y y y, z z z z
			for g := 0; g < len(rotTracks); g += 4 {
				gs := min(4, len(rotTracks)-g)
				for k := 0; k < gs; k++ {
					x, y, z := f(p+4*k), f(p+4*(gs+k)), f(p+4*(2*gs+k))
					constRot[rotTracks[g+k]] = quatFromXYZ(x, y, z)
				}
				p += 12 * gs
			}
		}
		if !in(p, 12*(len(transTracks)+len(scaleTracks))) {
			return nil, errors.New("animation cut short")
		}
		for _, t := range transTracks {
			constTrans[t] = [3]float32{f(p), f(p + 4), f(p + 8)}
			p += 12
		}
		for _, t := range scaleTracks {
			constScale[t] = [3]float32{f(p), f(p + 4), f(p + 8)}
			p += 12
		}
	}

	// animated sub-tracks, in track order per kind
	var animRot, animTrans, animScale []int
	for t := 0; t < nt; t++ {
		switch typeOf(0, t) {
		case 0:
			c.Default[t] |= 1
		case 2:
			animRot = append(animRot, t)
		}
		switch typeOf(1, t) {
		case 0:
			c.Default[t] |= 2
		case 2:
			animTrans = append(animTrans, t)
		}
		if !hasScale {
			c.Default[t] |= 4
		} else {
			switch typeOf(2, t) {
			case 0:
				c.Default[t] |= 4
			case 2:
				animScale = append(animScale, t)
			}
		}
	}
	if len(animRot) != nRot || len(animTrans) != nTrans || len(animScale) != nScale {
		return nil, errors.New("animated track counts don't match")
	}
	rotVar := rotFmt == 3
	nRotPad := (nRot + 3) &^ 3
	// metadata and range sizes per kind
	rotMeta, transMeta, scaleMeta := 0, 0, 0
	if rotVar {
		rotMeta = nRotPad
	}
	if transVar {
		transMeta = nTrans
	}
	if scaleVar {
		scaleMeta = nScale
	}
	clipRot := clipAt
	clipTrans := clipRot
	if rotVar {
		clipTrans += 24 * nRot
	}
	clipScale := clipTrans
	if transVar {
		clipScale += 24 * nTrans
	}
	if !in(clipAt, clipScale-clipAt+boolInt(scaleVar)*24*nScale) {
		return nil, errors.New("animation cut short")
	}
	fl := func(at int) float32 { return math.Float32frombits(le.Uint32(buf[at:])) }

	// the samples each segment stores
	segHdrSize := 16
	if stripped {
		segHdrSize = 20
	}
	if !in(segHdrs, segHdrSize*nseg) {
		return nil, errors.New("animation cut short")
	}
	type stored struct {
		rot   [][4]float32
		trans [][3]float32
		scale [][3]float32
	}
	samples := make([]*stored, ns) // nil: stripped, interpolated afterwards
	for s := 0; s < nseg; s++ {
		h := segHdrs + segHdrSize*s
		poseBits := int(le.Uint32(buf[h:]))
		rotBits := int(le.Uint32(buf[h+4:]))
		transBits := int(le.Uint32(buf[h+8:]))
		segData := th + int(le.Uint32(buf[h+12:]))
		indices := uint32(0xFFFFFFFF)
		if stripped {
			indices = le.Uint32(buf[h+16:])
		}
		format := segData
		rng := (format + rotMeta + transMeta + scaleMeta + 1) &^ 1
		rngSize := 0
		if nseg > 1 {
			rngSize = 6 * (rotMeta + transMeta + scaleMeta)
		}
		anim := (rng + rngSize + 3) &^ 3
		if !in(format, anim-format) {
			return nil, errors.New("animation cut short")
		}
		n := starts[s+1] - starts[s]
		k := 0 // stored sample within the segment
		for i := 0; i < n; i++ {
			if stripped && (i >= 32 || indices&(1<<uint(31-i)) == 0) {
				continue
			}
			base := k * poseBits
			k++
			if !in(anim+(base+poseBits+7)/8, 0) {
				return nil, errors.New("animation cut short")
			}
			st := &stored{rot: make([][4]float32, nRot), trans: make([][3]float32, nTrans), scale: make([][3]float32, nScale)}
			// rotations
			off := base
			for r := 0; r < nRot; r++ {
				var x, y, z float32
				if !rotVar {
					if rotFmt == 0 {
						q := [4]float32{}
						for j := range q {
							q[j] = math.Float32frombits(aclBits(buf[anim:], off+32*j, 32))
						}
						off += 128
						st.rot[r] = quatNorm(q)
						continue
					}
					x = math.Float32frombits(aclBits(buf[anim:], off, 32))
					y = math.Float32frombits(aclBits(buf[anim:], off+32, 32))
					z = math.Float32frombits(aclBits(buf[anim:], off+64, 32))
					off += 96
					st.rot[r] = quatFromXYZ(x, y, z)
					continue
				}
				g, idx := r/4, r%4
				gs := min(4, nRot-4*g)
				f := buf[format+r]
				nb := numBits(f)
				sr := rng + 24*g
				useSeg, useClip := nseg > 1, true
				switch {
				case f == 0: // constant within the segment, 16 bits in its range bytes
					x = float32(uint32(buf[sr+idx])<<8|uint32(buf[sr+4+idx])) / 65535
					y = float32(uint32(buf[sr+8+idx])<<8|uint32(buf[sr+12+idx])) / 65535
					z = float32(uint32(buf[sr+16+idx])<<8|uint32(buf[sr+20+idx])) / 65535
					useSeg = false
				case nb == 32:
					x = math.Float32frombits(aclBits(buf[anim:], off, 32))
					y = math.Float32frombits(aclBits(buf[anim:], off+32, 32))
					z = math.Float32frombits(aclBits(buf[anim:], off+64, 32))
					useSeg, useClip = false, false
				default:
					mx := float32(uint32(1)<<uint(nb) - 1)
					x = float32(aclBits(buf[anim:], off, nb)) / mx
					y = float32(aclBits(buf[anim:], off+nb, nb)) / mx
					z = float32(aclBits(buf[anim:], off+2*nb, nb)) / mx
				}
				off += 3 * nb
				if useSeg {
					x = x*(float32(buf[sr+12+idx])/255) + float32(buf[sr+idx])/255
					y = y*(float32(buf[sr+16+idx])/255) + float32(buf[sr+4+idx])/255
					z = z*(float32(buf[sr+20+idx])/255) + float32(buf[sr+8+idx])/255
				}
				if useClip {
					cr := clipRot + 96*g + 4*idx
					x = x*fl(cr+4*gs*3) + fl(cr)
					y = y*fl(cr+4*gs*4) + fl(cr+4*gs)
					z = z*fl(cr+4*gs*5) + fl(cr+4*gs*2)
				}
				st.rot[r] = quatFromXYZ(x, y, z)
			}
			// translations, then scales
			vec := func(i int, variable bool, meta, rngAt, clip int, off *int) [3]float32 {
				if !variable {
					v := [3]float32{
						math.Float32frombits(aclBits(buf[anim:], *off, 32)),
						math.Float32frombits(aclBits(buf[anim:], *off+32, 32)),
						math.Float32frombits(aclBits(buf[anim:], *off+64, 32)),
					}
					*off += 96
					return v
				}
				f := buf[meta+i]
				nb := numBits(f)
				sr := rngAt + 6*i
				var v [3]float32
				useSeg, useClip := nseg > 1, true
				switch {
				case f == 0:
					for j := 0; j < 3; j++ {
						v[j] = float32(le.Uint16(buf[sr+2*j:])) / 65535
					}
					useSeg = false
				case nb == 32:
					for j := 0; j < 3; j++ {
						v[j] = math.Float32frombits(aclBits(buf[anim:], *off+32*j, 32))
					}
					useSeg, useClip = false, false
				default:
					mx := float32(uint32(1)<<uint(nb) - 1)
					for j := 0; j < 3; j++ {
						v[j] = float32(aclBits(buf[anim:], *off+nb*j, nb)) / mx
					}
				}
				*off += 3 * nb
				for j := 0; j < 3; j++ {
					if useSeg {
						v[j] = v[j]*(float32(buf[sr+3+j])/255) + float32(buf[sr+j])/255
					}
					if useClip {
						cr := clip + 24*i
						v[j] = v[j]*fl(cr+12+4*j) + fl(cr+4*j)
					}
				}
				return v
			}
			off = base + rotBits
			for r := 0; r < nTrans; r++ {
				st.trans[r] = vec(r, transVar, format+rotMeta, rng+6*rotMeta, clipTrans, &off)
			}
			off = base + rotBits + transBits
			for r := 0; r < nScale; r++ {
				st.scale[r] = vec(r, scaleVar, format+rotMeta+transMeta, rng+6*(rotMeta+transMeta), clipScale, &off)
			}
			samples[starts[s]+i] = st
		}
	}
	// stripped samples: blended from the nearest stored ones
	for i := 0; i < ns; i++ {
		if samples[i] != nil {
			continue
		}
		a, b := i-1, i+1
		for a >= 0 && samples[a] == nil {
			a--
		}
		for b < ns && samples[b] == nil {
			b++
		}
		switch {
		case a < 0 && b >= ns:
			return nil, errors.New("animation has no samples")
		case a < 0:
			samples[i] = samples[b]
		case b >= ns:
			samples[i] = samples[a]
		default:
			t := float32(i-a) / float32(b-a)
			sa, sb := samples[a], samples[b]
			st := &stored{rot: make([][4]float32, nRot), trans: make([][3]float32, nTrans), scale: make([][3]float32, nScale)}
			for r := range st.rot {
				st.rot[r] = quatLerp(sa.rot[r], sb.rot[r], t)
			}
			for r := range st.trans {
				for j := 0; j < 3; j++ {
					st.trans[r][j] = sa.trans[r][j] + (sb.trans[r][j]-sa.trans[r][j])*t
				}
			}
			for r := range st.scale {
				for j := 0; j < 3; j++ {
					st.scale[r][j] = sa.scale[r][j] + (sb.scale[r][j]-sa.scale[r][j])*t
				}
			}
			samples[i] = st
		}
	}

	// every sample of every track
	c.Rot = make([][4]float32, ns*nt)
	c.Pos = make([][3]float32, ns*nt)
	c.Scale = make([][3]float32, ns*nt)
	rotIdx, transIdx, scaleIdx := make([]int, nt), make([]int, nt), make([]int, nt)
	for t := range rotIdx {
		rotIdx[t], transIdx[t], scaleIdx[t] = -1, -1, -1
	}
	for i, t := range animRot {
		rotIdx[t] = i
	}
	for i, t := range animTrans {
		transIdx[t] = i
	}
	for i, t := range animScale {
		scaleIdx[t] = i
	}
	for s := 0; s < ns; s++ {
		st := samples[s]
		for t := 0; t < nt; t++ {
			o := s*nt + t
			switch {
			case rotIdx[t] >= 0:
				c.Rot[o] = st.rot[rotIdx[t]]
			case c.Default[t]&1 != 0:
				c.Rot[o] = [4]float32{0, 0, 0, 1}
			default:
				c.Rot[o] = constRot[t]
			}
			switch {
			case transIdx[t] >= 0:
				c.Pos[o] = st.trans[transIdx[t]]
			case c.Default[t]&2 == 0:
				c.Pos[o] = constTrans[t]
			}
			switch {
			case scaleIdx[t] >= 0:
				c.Scale[o] = st.scale[scaleIdx[t]]
			case c.Default[t]&4 != 0:
				c.Scale[o] = [3]float32{defScale, defScale, defScale}
			default:
				c.Scale[o] = constScale[t]
			}
		}
	}
	return c, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// quatFromXYZ rebuilds a rotation stored without its w (always positive).
func quatFromXYZ(x, y, z float32) [4]float32 {
	w := float32(math.Sqrt(math.Abs(float64(1 - x*x - y*y - z*z))))
	return quatNorm([4]float32{x, y, z, w})
}

func quatNorm(q [4]float32) [4]float32 {
	l := float32(math.Sqrt(float64(q[0]*q[0] + q[1]*q[1] + q[2]*q[2] + q[3]*q[3])))
	if l == 0 {
		return [4]float32{0, 0, 0, 1}
	}
	return [4]float32{q[0] / l, q[1] / l, q[2] / l, q[3] / l}
}

// quatLerp blends two rotations the short way round (normalized linear blend, as ACL does).
func quatLerp(a, b [4]float32, t float32) [4]float32 {
	if a[0]*b[0]+a[1]*b[1]+a[2]*b[2]+a[3]*b[3] < 0 {
		b = [4]float32{-b[0], -b[1], -b[2], -b[3]}
	}
	return quatNorm([4]float32{a[0] + (b[0]-a[0])*t, a[1] + (b[1]-a[1])*t, a[2] + (b[2]-a[2])*t, a[3] + (b[3]-a[3])*t})
}
