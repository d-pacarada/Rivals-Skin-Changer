package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Another hero's emote is played on this hero by matching bones by name. Rotations carry
// over well, but the animation also carries its own hero's bone lengths, so this hero is
// stretched to the other's proportions. A skeleton says, per bone, where an animation's
// bone lengths come from (Unreal's translation retargeting): "animation" (the default in
// Marvel Rivals' skeletons), "skeleton" (the playing body's own), "animation scaled" (the
// animation's, scaled to the playing body), "animation relative" (the animation's movement
// from its own body's pose, added to the playing body's pose). Body bones set to
// "skeleton", the pelvis to "animation scaled" and the face (everything under the head) to
// "animation relative" keep each hero's own proportions and face; a hero's own animations
// look the same, since they move those bones from the hero's own pose anyway.

const (
	retargetAnimation         = 0
	retargetSkeleton          = 1
	retargetAnimationScaled   = 2
	retargetAnimationRelative = 3
)

// bodyBoneRe: the mannequin body bones every hero has (not root, ik_ bones, the face, cloth
// or hair, whose animated offsets matter).
var bodyBoneRe = regexp.MustCompile(`^(spine_0\d|neck_0\d|head|clavicle_[lr]|upperarm_[lr]|lowerarm_[lr]|hand_[lr]|thigh_[lr]|calf_[lr]|foot_[lr]|ball_[lr]|(upperarm|lowerarm|thigh|calf)_twist_0\d_[lr]|(thumb|index|middle|ring|pinky)_0\d_[lr]|(index|middle|ring|pinky)_metacarpal_[lr])$`)

// skeletonExport finds the USkeleton export: the one named like the package.
func skeletonExport(a *legacyAsset, pkgName string) int {
	for i, e := range a.Exports {
		if a.Str(e.Name) == pkgName {
			return i
		}
	}
	return -1
}

// boneList reads a skeleton export's BoneTree (its first property) and reference bones:
// where each bone's three bytes start (a struct header and either a zero mask, for the
// default mode, or the mode), each bone's mode and the bone names.
func boneList(a *legacyAsset, data []byte) (at []int, modes []int, bones []string, parents []int, err error) {
	le := binary.LittleEndian
	// unversioned header: fragments until the last; BoneTree is property 0
	p, values, zeros := 0, 0, false
	for i := 0; ; i++ {
		if p+2 > len(data) {
			return nil, nil, nil, nil, errors.New("short skeleton")
		}
		f := le.Uint16(data[p:])
		p += 2
		if i == 0 && (f&0x7f != 0 || f>>9 == 0) {
			return nil, nil, nil, nil, errors.New("skeleton has no bone list first")
		}
		values += int(f >> 9)
		zeros = zeros || f&0x80 != 0
		if f&0x100 != 0 {
			break
		}
	}
	if zeros {
		if p >= len(data) || data[p]&1 != 0 {
			return nil, nil, nil, nil, errors.New("empty bone list")
		}
		switch {
		case values <= 8:
			p++
		case values <= 16:
			p += 2
		default:
			p += 4 * ((values + 31) / 32)
		}
	}
	if p+4 > len(data) {
		return nil, nil, nil, nil, errors.New("short skeleton")
	}
	n := int(int32(le.Uint32(data[p:])))
	p += 4
	if n <= 0 || n > 10000 || p+3*n > len(data) {
		return nil, nil, nil, nil, fmt.Errorf("unexpected bone count %d", n)
	}
	for i := 0; i < n; i++ {
		switch {
		case data[p] == 0x80 && data[p+1] == 0x03 && data[p+2] == 0x01: // the one value, zero
			modes = append(modes, retargetAnimation)
		case data[p] == 0x00 && data[p+1] == 0x03 && data[p+2] <= 4: // the one value
			modes = append(modes, int(data[p+2]))
		default:
			return nil, nil, nil, nil, fmt.Errorf("bone %d is written unexpectedly", i)
		}
		at = append(at, p)
		p += 3
	}
	// the reference skeleton's bones (name, parent), later in the export: the first a
	// root, every other's parent before it. The bone list has them in the same order,
	// then any virtual bones (made in the editor between two others).
	names := len(a.names) + len(a.newNames)
search:
	for q := p; q+4+12 <= len(data); q++ {
		m := int(int32(le.Uint32(data[q:])))
		if m <= 0 || m > n || q+4+12*m > len(data) {
			continue
		}
		e := q + 4
		var bs []string
		var ps []int
		for i := 0; i < m; i++ {
			idx, num, parent := int32(le.Uint32(data[e:])), int32(le.Uint32(data[e+4:])), int32(le.Uint32(data[e+8:]))
			if idx < 0 || int(idx) >= names || num < 0 || num > 1000 || (i == 0 && parent != -1) || (i > 0 && (parent < 0 || int(parent) >= i)) {
				continue search
			}
			bs = append(bs, a.Str(fname{idx, num}))
			ps = append(ps, int(parent))
			e += 12
		}
		return at, modes, bs, ps, nil // bones past these are virtual: left as they are
	}
	return nil, nil, nil, nil, errors.New("bone names not found")
}

// wantModes gives the mode fitSkeleton sets for each bone, or -1 to leave it.
func wantModes(bones []string, parents []int) []int { return fitModes(bones, parents, false) }

// fitModes is wantModes, or with follow the modes that let the animation's build drive the
// body (its bone lengths: hands reach what it holds) and fit only the face.
func fitModes(bones []string, parents []int, follow bool) []int {
	out := make([]int, len(bones))
	underHead := make([]bool, len(bones))
	for i, bone := range bones {
		b := strings.ToLower(bone)
		if p := parents[i]; p >= 0 && p < i {
			underHead[i] = underHead[p] || strings.EqualFold(bones[p], "head")
		}
		switch {
		case follow && underHead[i]:
			out[i] = retargetAnimationRelative
		case follow && (b == "pelvis" || bodyBoneRe.MatchString(b)):
			out[i] = retargetAnimation // the animation's own (back to it, if an earlier fit changed it)
		case follow:
			out[i] = -1
		case b == "pelvis":
			out[i] = retargetAnimationScaled
		case bodyBoneRe.MatchString(b):
			out[i] = retargetSkeleton
		case underHead[i]:
			out[i] = retargetAnimationRelative // the face: its movement on this face
		default:
			out[i] = -1
		}
	}
	return out
}

// fitSkeleton makes a skeleton keep each body's own proportions in animations made for
// other bodies (see the top of this file). It returns how many bones it changed. Each
// bone's three bytes stay three bytes, so nothing moves.
func fitSkeleton(a *legacyAsset, pkgName string) (int, error) {
	return fitSkeletonTo(a, pkgName, false)
}

// fitSkeletonTo is fitSkeleton, or with follow (Swap.Fit "anim") only the face is fitted.
func fitSkeletonTo(a *legacyAsset, pkgName string, follow bool) (int, error) {
	ei := skeletonExport(a, pkgName)
	if ei < 0 {
		return 0, errors.New("not a skeleton")
	}
	data := append([]byte{}, a.exportBytes(ei)...)
	at, modes, bones, parents, err := boneList(a, data)
	if err != nil {
		return 0, err
	}
	changed := 0
	for i, w := range fitModes(bones, parents, follow) {
		if w >= 0 && modes[i] != w {
			data[at[i]], data[at[i]+1], data[at[i]+2] = 0x00, 0x03, byte(w)
			changed++
		}
	}
	if changed == 0 {
		return 0, nil
	}
	return changed, a.SetExportData(ei, data)
}
