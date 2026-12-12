package main

// A minimal BLAKE3 (default hash mode) for inputs up to one chunk (1024 bytes),
// which is all the pak reader needs: it hashes file paths.

import (
	"encoding/binary"
	"math/bits"
)

var blake3IV = [8]uint32{0x6A09E667, 0xBB67AE85, 0x3C6EF372, 0xA54FF53A, 0x510E527F, 0x9B05688C, 0x1F83D9AB, 0x5BE0CD19}

var blake3Perm = [16]int{2, 6, 3, 10, 7, 0, 4, 13, 1, 11, 12, 5, 9, 14, 15, 8}

const (
	b3ChunkStart = 1 << 0
	b3ChunkEnd   = 1 << 1
	b3Root       = 1 << 3
)

func b3g(s *[16]uint32, a, b, c, d int, x, y uint32) {
	s[a] = s[a] + s[b] + x
	s[d] = bits.RotateLeft32(s[d]^s[a], -16)
	s[c] = s[c] + s[d]
	s[b] = bits.RotateLeft32(s[b]^s[c], -12)
	s[a] = s[a] + s[b] + y
	s[d] = bits.RotateLeft32(s[d]^s[a], -8)
	s[c] = s[c] + s[d]
	s[b] = bits.RotateLeft32(s[b]^s[c], -7)
}

func b3compress(cv [8]uint32, m [16]uint32, counter uint64, blockLen, flags uint32) [16]uint32 {
	s := [16]uint32{cv[0], cv[1], cv[2], cv[3], cv[4], cv[5], cv[6], cv[7],
		blake3IV[0], blake3IV[1], blake3IV[2], blake3IV[3],
		uint32(counter), uint32(counter >> 32), blockLen, flags}
	for r := 0; r < 7; r++ {
		b3g(&s, 0, 4, 8, 12, m[0], m[1])
		b3g(&s, 1, 5, 9, 13, m[2], m[3])
		b3g(&s, 2, 6, 10, 14, m[4], m[5])
		b3g(&s, 3, 7, 11, 15, m[6], m[7])
		b3g(&s, 0, 5, 10, 15, m[8], m[9])
		b3g(&s, 1, 6, 11, 12, m[10], m[11])
		b3g(&s, 2, 7, 8, 13, m[12], m[13])
		b3g(&s, 3, 4, 9, 14, m[14], m[15])
		var p [16]uint32
		for i := range p {
			p[i] = m[blake3Perm[i]]
		}
		m = p
	}
	for i := 0; i < 8; i++ {
		s[i] ^= s[i+8]
		s[i+8] ^= cv[i]
	}
	return s
}

// blake3Sum32 returns the 32-byte BLAKE3 hash of data (len(data) <= 1024).
func blake3Sum32(data []byte) [32]byte {
	cv := blake3IV
	n := (len(data) + 63) / 64
	if n == 0 {
		n = 1
	}
	var out [16]uint32
	for i := 0; i < n; i++ {
		var blk [64]byte
		end := (i + 1) * 64
		if end > len(data) {
			end = len(data)
		}
		bl := copy(blk[:], data[i*64:end])
		var m [16]uint32
		for j := range m {
			m[j] = binary.LittleEndian.Uint32(blk[4*j:])
		}
		var f uint32
		if i == 0 {
			f |= b3ChunkStart
		}
		if i == n-1 {
			f |= b3ChunkEnd | b3Root
		}
		out = b3compress(cv, m, 0, uint32(bl), f)
		copy(cv[:], out[:8])
	}
	var h [32]byte
	for i := 0; i < 8; i++ {
		binary.LittleEndian.PutUint32(h[4*i:], out[i])
	}
	return h
}

const b3Parent = 1 << 2

func b3words(b []byte) (m [16]uint32, n int) {
	var blk [64]byte
	n = copy(blk[:], b)
	for j := range m {
		m[j] = binary.LittleEndian.Uint32(blk[4*j:])
	}
	return m, n
}

// b3chunkCV is the chaining value of one (non-root) 1024-byte chunk.
func b3chunkCV(chunk []byte, counter uint64) [8]uint32 {
	cv := blake3IV
	n := (len(chunk) + 63) / 64
	for i := 0; i < n; i++ {
		end := (i + 1) * 64
		if end > len(chunk) {
			end = len(chunk)
		}
		m, bl := b3words(chunk[i*64 : end])
		var f uint32
		if i == 0 {
			f |= b3ChunkStart
		}
		if i == n-1 {
			f |= b3ChunkEnd
		}
		out := b3compress(cv, m, counter, uint32(bl), f)
		copy(cv[:], out[:8])
	}
	return cv
}

func b3parentCV(l, r [8]uint32, flags uint32) [8]uint32 {
	var m [16]uint32
	copy(m[:8], l[:])
	copy(m[8:], r[:])
	out := b3compress(blake3IV, m, 0, 64, b3Parent|flags)
	var cv [8]uint32
	copy(cv[:], out[:8])
	return cv
}

// blake3Sum returns the 32-byte BLAKE3 hash of data of any length. IoStore keeps one
// per chunk in the .utoc (FIoChunkHash).
func blake3Sum(data []byte) [32]byte {
	if len(data) <= 1024 {
		return blake3Sum32(data)
	}
	n := (len(data) + 1023) / 1024
	var stack [][8]uint32
	for ci := 0; ci < n-1; ci++ {
		cv := b3chunkCV(data[ci*1024:(ci+1)*1024], uint64(ci))
		for total := ci + 1; total&1 == 0; total >>= 1 {
			cv = b3parentCV(stack[len(stack)-1], cv, 0)
			stack = stack[:len(stack)-1]
		}
		stack = append(stack, cv)
	}
	cv := b3chunkCV(data[(n-1)*1024:], uint64(n-1))
	for i := len(stack) - 1; i >= 1; i-- {
		cv = b3parentCV(stack[i], cv, 0)
	}
	cv = b3parentCV(stack[0], cv, b3Root)
	var h [32]byte
	for i := 0; i < 8; i++ {
		binary.LittleEndian.PutUint32(h[4*i:], cv[i])
	}
	return h
}
