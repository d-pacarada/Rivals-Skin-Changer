package main

// CityHash64 (Google CityHash v1.1), the hash Unreal uses for package IDs.

import (
	"encoding/binary"
	"math/bits"
)

const (
	chK0   uint64 = 0xc3a5c85c97cb3127
	chK1   uint64 = 0xb492b66fbe98f273
	chK2   uint64 = 0x9ae16a3b2f90404f
	chKMul uint64 = 0x9ddfea08eb382d69
)

func chF64(b []byte, i int) uint64 { return binary.LittleEndian.Uint64(b[i:]) }
func chF32(b []byte, i int) uint64 { return uint64(binary.LittleEndian.Uint32(b[i:])) }
func chRot(v uint64, s uint) uint64 {
	if s == 0 {
		return v
	}
	return v>>s | v<<(64-s)
}
func chShiftMix(v uint64) uint64 { return v ^ v>>47 }

func chHashLen16Mul(u, v, mul uint64) uint64 {
	a := (u ^ v) * mul
	a ^= a >> 47
	b := (v ^ a) * mul
	b ^= b >> 47
	return b * mul
}

func chHashLen16(u, v uint64) uint64 { return chHashLen16Mul(u, v, chKMul) }

func chHashLen0to16(s []byte) uint64 {
	n := len(s)
	if n >= 8 {
		mul := chK2 + uint64(n)*2
		a := chF64(s, 0) + chK2
		b := chF64(s, n-8)
		c := chRot(b, 37)*mul + a
		d := (chRot(a, 25) + b) * mul
		return chHashLen16Mul(c, d, mul)
	}
	if n >= 4 {
		mul := chK2 + uint64(n)*2
		a := chF32(s, 0)
		return chHashLen16Mul(uint64(n)+(a<<3), chF32(s, n-4), mul)
	}
	if n > 0 {
		a, b, c := uint64(s[0]), uint64(s[n>>1]), uint64(s[n-1])
		y := a + b<<8
		z := uint64(n) + c<<2
		return chShiftMix(y*chK2^z*chK0) * chK2
	}
	return chK2
}

func chHashLen17to32(s []byte) uint64 {
	n := len(s)
	mul := chK2 + uint64(n)*2
	a := chF64(s, 0) * chK1
	b := chF64(s, 8)
	c := chF64(s, n-8) * mul
	d := chF64(s, n-16) * chK2
	return chHashLen16Mul(chRot(a+b, 43)+chRot(c, 30)+d, a+chRot(b+chK2, 18)+c, mul)
}

func chWeak32(w, x, y, z, a, b uint64) (uint64, uint64) {
	a += w
	b = chRot(b+a+z, 21)
	c := a
	a += x
	a += y
	b += chRot(a, 44)
	return a + z, b + c
}

func chWeak32At(s []byte, i int, a, b uint64) (uint64, uint64) {
	return chWeak32(chF64(s, i), chF64(s, i+8), chF64(s, i+16), chF64(s, i+24), a, b)
}

func chHashLen33to64(s []byte) uint64 {
	n := len(s)
	mul := chK2 + uint64(n)*2
	a := chF64(s, 0) * chK2
	b := chF64(s, 8)
	c := chF64(s, n-24)
	d := chF64(s, n-32)
	e := chF64(s, 16) * chK2
	f := chF64(s, 24) * 9
	g := chF64(s, n-8)
	h := chF64(s, n-16) * mul
	u := chRot(a+g, 43) + (chRot(b, 30)+c)*9
	v := ((a + g) ^ d) + f + 1
	w := bits.ReverseBytes64((u+v)*mul) + h
	x := chRot(e+f, 42) + c
	y := (bits.ReverseBytes64((v+w)*mul) + g) * mul
	z := e + f + c
	a = bits.ReverseBytes64((x+z)*mul+y) + b
	b = chShiftMix((z+a)*mul+d+h) * mul
	return b + x
}

func cityHash64(s []byte) uint64 {
	n := len(s)
	if n <= 32 {
		if n <= 16 {
			return chHashLen0to16(s)
		}
		return chHashLen17to32(s)
	}
	if n <= 64 {
		return chHashLen33to64(s)
	}
	x := chF64(s, n-40)
	y := chF64(s, n-16) + chF64(s, n-56)
	z := chHashLen16(chF64(s, n-48)+uint64(n), chF64(s, n-24))
	v1, v2 := chWeak32At(s, n-64, uint64(n), z)
	w1, w2 := chWeak32At(s, n-32, y+chK1, x)
	x = x*chK1 + chF64(s, 0)
	left := (n - 1) &^ 63
	i := 0
	for {
		x = chRot(x+y+v1+chF64(s, i+8), 37) * chK1
		y = chRot(y+v2+chF64(s, i+48), 42) * chK1
		x ^= w2
		y += v1 + chF64(s, i+40)
		z = chRot(z+w1, 33) * chK1
		v1, v2 = chWeak32At(s, i, v2*chK1, x+w1)
		w1, w2 = chWeak32At(s, i+32, z+w2, y+chF64(s, i+16))
		z, x = x, z
		i += 64
		left -= 64
		if left == 0 {
			break
		}
	}
	return chHashLen16(chHashLen16(v1, w1)+chShiftMix(y)*chK1+z, chHashLen16(v2, w2)+x)
}
