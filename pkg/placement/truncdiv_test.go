package placement

import (
	"math"
	"math/rand/v2"
	"testing"
)

// truncDiv must equal Go's integer division (truncation toward zero) on the
// whole domain the straw2 draw uses: n in [-2^48, -2^28] (and 0), any
// non-zero 32-bit signed weight.
func TestTruncDiv(t *testing.T) {
	ns := []int64{0, -1 << 48, -(1 << 28), -(1<<48 - 1<<28), -281474708275200 + 1}
	ds := []int64{1, -1, 2, -2, 3, 65536, 65535, 65537, math.MaxInt32, math.MinInt32, math.MinInt32 + 1, 7919}
	for _, n := range ns {
		for _, d := range ds {
			if got, want := truncDiv(n, d), n/d; got != want {
				t.Fatalf("%d/%d = %d want %d", n, d, got, want)
			}
		}
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for range 2_000_000 {
		n := -rng.Int64N(1<<48 + 1)
		d := int64(int32(rng.Uint32()))
		if d == 0 {
			continue
		}
		// also exact multiples and neighbours
		switch rng.IntN(4) {
		case 0:
			q := n / d
			n = q * d
			if n > 0 || n < -1<<48 {
				continue
			}
		case 1:
			n = (n/d)*d - 1
			if n > 0 || n < -1<<48 {
				continue
			}
		}
		if got, want := truncDiv(n, d), n/d; got != want {
			t.Fatalf("%d/%d = %d want %d", n, d, got, want)
		}
	}
}
