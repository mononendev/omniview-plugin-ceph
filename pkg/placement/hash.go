package placement

// Hash functions of SPEC.md sections 2.1 and 4. All arithmetic is unsigned
// 32-bit and wraps.

func mix(a, b, c uint32) (uint32, uint32, uint32) {
	a -= b
	a -= c
	a ^= c >> 13
	b -= c
	b -= a
	b ^= a << 8
	c -= a
	c -= b
	c ^= b >> 13
	a -= b
	a -= c
	a ^= c >> 12
	b -= c
	b -= a
	b ^= a << 16
	c -= a
	c -= b
	c ^= b >> 5
	a -= b
	a -= c
	a ^= c >> 3
	b -= c
	b -= a
	b ^= a << 10
	c -= a
	c -= b
	c ^= b >> 15
	return a, b, c
}

const (
	hashSeed = 1315423911
	hashX0   = 231232
	hashY0   = 1232
)

func hash1(a uint32) uint32 {
	h := hashSeed ^ a
	_, _, h = mix(a, hashX0, h)
	_, _, h = mix(hashY0, a, h)
	return h
}

// hash2 and hash3 are used in the inner loops; mix is expanded by hand so
// that they compile to straight-line code (mix itself is not inlined).

func hash2(a, b uint32) uint32 {
	h := hashSeed ^ a ^ b
	x, y := uint32(hashX0), uint32(hashY0)
	// mix(a, b, h)
	a -= b
	a -= h
	a ^= h >> 13
	b -= h
	b -= a
	b ^= a << 8
	h -= a
	h -= b
	h ^= b >> 13
	a -= b
	a -= h
	a ^= h >> 12
	b -= h
	b -= a
	b ^= a << 16
	h -= a
	h -= b
	h ^= b >> 5
	a -= b
	a -= h
	a ^= h >> 3
	b -= h
	b -= a
	b ^= a << 10
	h -= a
	h -= b
	h ^= b >> 15
	// mix(x, a, h)
	x -= a
	x -= h
	x ^= h >> 13
	a -= h
	a -= x
	a ^= x << 8
	h -= x
	h -= a
	h ^= a >> 13
	x -= a
	x -= h
	x ^= h >> 12
	a -= h
	a -= x
	a ^= x << 16
	h -= x
	h -= a
	h ^= a >> 5
	x -= a
	x -= h
	x ^= h >> 3
	a -= h
	a -= x
	a ^= x << 10
	h -= x
	h -= a
	h ^= a >> 15
	// mix(b, y, h)
	b -= y
	b -= h
	b ^= h >> 13
	y -= h
	y -= b
	y ^= b << 8
	h -= b
	h -= y
	h ^= y >> 13
	b -= y
	b -= h
	b ^= h >> 12
	y -= h
	y -= b
	y ^= b << 16
	h -= b
	h -= y
	h ^= y >> 5
	b -= y
	b -= h
	b ^= h >> 3
	y -= h
	y -= b
	y ^= b << 10
	h -= b
	h -= y
	h ^= y >> 15
	return h
}

func hash3(a, b, c uint32) uint32 {
	h := hashSeed ^ a ^ b ^ c
	x, y := uint32(hashX0), uint32(hashY0)
	// mix(a, b, h)
	a -= b
	a -= h
	a ^= h >> 13
	b -= h
	b -= a
	b ^= a << 8
	h -= a
	h -= b
	h ^= b >> 13
	a -= b
	a -= h
	a ^= h >> 12
	b -= h
	b -= a
	b ^= a << 16
	h -= a
	h -= b
	h ^= b >> 5
	a -= b
	a -= h
	a ^= h >> 3
	b -= h
	b -= a
	b ^= a << 10
	h -= a
	h -= b
	h ^= b >> 15
	// mix(c, x, h)
	c -= x
	c -= h
	c ^= h >> 13
	x -= h
	x -= c
	x ^= c << 8
	h -= c
	h -= x
	h ^= x >> 13
	c -= x
	c -= h
	c ^= h >> 12
	x -= h
	x -= c
	x ^= c << 16
	h -= c
	h -= x
	h ^= x >> 5
	c -= x
	c -= h
	c ^= h >> 3
	x -= h
	x -= c
	x ^= c << 10
	h -= c
	h -= x
	h ^= x >> 15
	// mix(y, a, h)
	y -= a
	y -= h
	y ^= h >> 13
	a -= h
	a -= y
	a ^= y << 8
	h -= y
	h -= a
	h ^= a >> 13
	y -= a
	y -= h
	y ^= h >> 12
	a -= h
	a -= y
	a ^= y << 16
	h -= y
	h -= a
	h ^= a >> 5
	y -= a
	y -= h
	y ^= h >> 3
	a -= h
	a -= y
	a ^= y << 10
	h -= y
	h -= a
	h ^= a >> 15
	// mix(b, x, h)
	b -= x
	b -= h
	b ^= h >> 13
	x -= h
	x -= b
	x ^= b << 8
	h -= b
	h -= x
	h ^= x >> 13
	b -= x
	b -= h
	b ^= h >> 12
	x -= h
	x -= b
	x ^= b << 16
	h -= b
	h -= x
	h ^= x >> 5
	b -= x
	b -= h
	b ^= h >> 3
	x -= h
	x -= b
	x ^= b << 10
	h -= b
	h -= x
	h ^= x >> 15
	// mix(y, c, h)
	y -= c
	y -= h
	y ^= h >> 13
	c -= h
	c -= y
	c ^= y << 8
	h -= y
	h -= c
	h ^= c >> 13
	y -= c
	y -= h
	y ^= h >> 12
	c -= h
	c -= y
	c ^= y << 16
	h -= y
	h -= c
	h ^= c >> 5
	y -= c
	y -= h
	y ^= h >> 3
	c -= h
	c -= y
	c ^= y << 10
	h -= y
	h -= c
	h ^= c >> 15
	return h
}

func hash4(a, b, c, d uint32) uint32 {
	h := hashSeed ^ a ^ b ^ c ^ d
	var x, y uint32
	a, b, h = mix(a, b, h)
	c, d, h = mix(c, d, h)
	_, x, h = mix(a, hashX0, h)
	y, _, h = mix(hashY0, b, h)
	_, _, h = mix(c, x, h)
	_, _, h = mix(y, d, h)
	return h
}

func hash5(a, b, c, d, e uint32) uint32 {
	h := hashSeed ^ a ^ b ^ c ^ d ^ e
	var x, y uint32
	a, b, h = mix(a, b, h)
	c, d, h = mix(c, d, h)
	e, x, h = mix(e, hashX0, h)
	y, _, h = mix(hashY0, a, h)
	_, x, h = mix(b, x, h)
	y, _, h = mix(y, c, h)
	_, _, h = mix(d, x, h)
	_, _, h = mix(y, e, h)
	return h
}

// strHashRjenkins is the object-name hash with pool object_hash = 2.
func strHashRjenkins(s []byte) uint32 {
	a, b := uint32(0x9e3779b9), uint32(0x9e3779b9)
	c := uint32(0)
	n := len(s)
	k := s
	for len(k) >= 12 {
		a += le32(k[0:4])
		b += le32(k[4:8])
		c += le32(k[8:12])
		a, b, c = mix(a, b, c)
		k = k[12:]
	}
	c += uint32(n)
	for i, ch := range k {
		switch {
		case i < 4:
			a += uint32(ch) << (8 * i)
		case i < 8:
			b += uint32(ch) << (8 * (i - 4))
		default:
			c += uint32(ch) << (8 * (i - 7))
		}
	}
	_, _, c = mix(a, b, c)
	return c
}

// strHashLinux is the object-name hash with pool object_hash = 1.
func strHashLinux(s []byte) uint32 {
	var h uint32
	for _, ch := range s {
		c := uint32(ch)
		h = (h + (c << 4) + (c >> 4)) * 11
	}
	return h
}

func le32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

// hash3x2 computes hash3(a, b0, c) and hash3(a, b1, c) with the two
// dependency chains interleaved so that the CPU executes them in parallel.
func hash3x2(a, b0, b1, c uint32) (uint32, uint32) {
	h0 := hashSeed ^ a ^ b0 ^ c
	a0, c0, x0, y0 := a, c, uint32(hashX0), uint32(hashY0)
	h1 := hashSeed ^ a ^ b1 ^ c
	a1, c1, x1, y1 := a, c, uint32(hashX0), uint32(hashY0)
	// mix(a, b, h)
	a0 -= b0
	a1 -= b1
	a0 -= h0
	a1 -= h1
	a0 ^= h0 >> 13
	a1 ^= h1 >> 13
	b0 -= h0
	b1 -= h1
	b0 -= a0
	b1 -= a1
	b0 ^= a0 << 8
	b1 ^= a1 << 8
	h0 -= a0
	h1 -= a1
	h0 -= b0
	h1 -= b1
	h0 ^= b0 >> 13
	h1 ^= b1 >> 13
	a0 -= b0
	a1 -= b1
	a0 -= h0
	a1 -= h1
	a0 ^= h0 >> 12
	a1 ^= h1 >> 12
	b0 -= h0
	b1 -= h1
	b0 -= a0
	b1 -= a1
	b0 ^= a0 << 16
	b1 ^= a1 << 16
	h0 -= a0
	h1 -= a1
	h0 -= b0
	h1 -= b1
	h0 ^= b0 >> 5
	h1 ^= b1 >> 5
	a0 -= b0
	a1 -= b1
	a0 -= h0
	a1 -= h1
	a0 ^= h0 >> 3
	a1 ^= h1 >> 3
	b0 -= h0
	b1 -= h1
	b0 -= a0
	b1 -= a1
	b0 ^= a0 << 10
	b1 ^= a1 << 10
	h0 -= a0
	h1 -= a1
	h0 -= b0
	h1 -= b1
	h0 ^= b0 >> 15
	h1 ^= b1 >> 15
	// mix(c, x, h)
	c0 -= x0
	c1 -= x1
	c0 -= h0
	c1 -= h1
	c0 ^= h0 >> 13
	c1 ^= h1 >> 13
	x0 -= h0
	x1 -= h1
	x0 -= c0
	x1 -= c1
	x0 ^= c0 << 8
	x1 ^= c1 << 8
	h0 -= c0
	h1 -= c1
	h0 -= x0
	h1 -= x1
	h0 ^= x0 >> 13
	h1 ^= x1 >> 13
	c0 -= x0
	c1 -= x1
	c0 -= h0
	c1 -= h1
	c0 ^= h0 >> 12
	c1 ^= h1 >> 12
	x0 -= h0
	x1 -= h1
	x0 -= c0
	x1 -= c1
	x0 ^= c0 << 16
	x1 ^= c1 << 16
	h0 -= c0
	h1 -= c1
	h0 -= x0
	h1 -= x1
	h0 ^= x0 >> 5
	h1 ^= x1 >> 5
	c0 -= x0
	c1 -= x1
	c0 -= h0
	c1 -= h1
	c0 ^= h0 >> 3
	c1 ^= h1 >> 3
	x0 -= h0
	x1 -= h1
	x0 -= c0
	x1 -= c1
	x0 ^= c0 << 10
	x1 ^= c1 << 10
	h0 -= c0
	h1 -= c1
	h0 -= x0
	h1 -= x1
	h0 ^= x0 >> 15
	h1 ^= x1 >> 15
	// mix(y, a, h)
	y0 -= a0
	y1 -= a1
	y0 -= h0
	y1 -= h1
	y0 ^= h0 >> 13
	y1 ^= h1 >> 13
	a0 -= h0
	a1 -= h1
	a0 -= y0
	a1 -= y1
	a0 ^= y0 << 8
	a1 ^= y1 << 8
	h0 -= y0
	h1 -= y1
	h0 -= a0
	h1 -= a1
	h0 ^= a0 >> 13
	h1 ^= a1 >> 13
	y0 -= a0
	y1 -= a1
	y0 -= h0
	y1 -= h1
	y0 ^= h0 >> 12
	y1 ^= h1 >> 12
	a0 -= h0
	a1 -= h1
	a0 -= y0
	a1 -= y1
	a0 ^= y0 << 16
	a1 ^= y1 << 16
	h0 -= y0
	h1 -= y1
	h0 -= a0
	h1 -= a1
	h0 ^= a0 >> 5
	h1 ^= a1 >> 5
	y0 -= a0
	y1 -= a1
	y0 -= h0
	y1 -= h1
	y0 ^= h0 >> 3
	y1 ^= h1 >> 3
	a0 -= h0
	a1 -= h1
	a0 -= y0
	a1 -= y1
	a0 ^= y0 << 10
	a1 ^= y1 << 10
	h0 -= y0
	h1 -= y1
	h0 -= a0
	h1 -= a1
	h0 ^= a0 >> 15
	h1 ^= a1 >> 15
	// mix(b, x, h)
	b0 -= x0
	b1 -= x1
	b0 -= h0
	b1 -= h1
	b0 ^= h0 >> 13
	b1 ^= h1 >> 13
	x0 -= h0
	x1 -= h1
	x0 -= b0
	x1 -= b1
	x0 ^= b0 << 8
	x1 ^= b1 << 8
	h0 -= b0
	h1 -= b1
	h0 -= x0
	h1 -= x1
	h0 ^= x0 >> 13
	h1 ^= x1 >> 13
	b0 -= x0
	b1 -= x1
	b0 -= h0
	b1 -= h1
	b0 ^= h0 >> 12
	b1 ^= h1 >> 12
	x0 -= h0
	x1 -= h1
	x0 -= b0
	x1 -= b1
	x0 ^= b0 << 16
	x1 ^= b1 << 16
	h0 -= b0
	h1 -= b1
	h0 -= x0
	h1 -= x1
	h0 ^= x0 >> 5
	h1 ^= x1 >> 5
	b0 -= x0
	b1 -= x1
	b0 -= h0
	b1 -= h1
	b0 ^= h0 >> 3
	b1 ^= h1 >> 3
	x0 -= h0
	x1 -= h1
	x0 -= b0
	x1 -= b1
	x0 ^= b0 << 10
	x1 ^= b1 << 10
	h0 -= b0
	h1 -= b1
	h0 -= x0
	h1 -= x1
	h0 ^= x0 >> 15
	h1 ^= x1 >> 15
	// mix(y, c, h)
	y0 -= c0
	y1 -= c1
	y0 -= h0
	y1 -= h1
	y0 ^= h0 >> 13
	y1 ^= h1 >> 13
	c0 -= h0
	c1 -= h1
	c0 -= y0
	c1 -= y1
	c0 ^= y0 << 8
	c1 ^= y1 << 8
	h0 -= y0
	h1 -= y1
	h0 -= c0
	h1 -= c1
	h0 ^= c0 >> 13
	h1 ^= c1 >> 13
	y0 -= c0
	y1 -= c1
	y0 -= h0
	y1 -= h1
	y0 ^= h0 >> 12
	y1 ^= h1 >> 12
	c0 -= h0
	c1 -= h1
	c0 -= y0
	c1 -= y1
	c0 ^= y0 << 16
	c1 ^= y1 << 16
	h0 -= y0
	h1 -= y1
	h0 -= c0
	h1 -= c1
	h0 ^= c0 >> 5
	h1 ^= c1 >> 5
	y0 -= c0
	y1 -= c1
	y0 -= h0
	y1 -= h1
	y0 ^= h0 >> 3
	y1 ^= h1 >> 3
	c0 -= h0
	c1 -= h1
	c0 -= y0
	c1 -= y1
	c0 ^= y0 << 10
	c1 ^= y1 << 10
	h0 -= y0
	h1 -= y1
	h0 -= c0
	h1 -= c1
	h0 ^= c0 >> 15
	h1 ^= c1 >> 15
	return h0, h1
}
