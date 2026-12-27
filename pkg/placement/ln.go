package placement

import (
	"fmt"
	"math/big"
	"math/bits"
	"sync"

	"github.com/mononendev/omniview-plugin-ceph/pkg/placement/lltable"
)

// Fixed-point logarithm of SPEC.md section 6.2.
//
// RH and LH are computed from their formulas; LL is data (package lltable).
// The complete function ln(u), u in [0, 65535], is tabulated once per process.
// The tables are read-only after construction.

type lnTables struct {
	rh  [129]uint64
	lh  [129]uint64
	ll  [lltable.Size]uint64
	all [65536]uint64 // ln(u)
}

// lnTablesOnce builds the tables on first use. The value is immutable.
var lnTablesOnce = sync.OnceValues(buildLnTables)

func buildLnTables() (*lnTables, error) {
	t := &lnTables{}
	ll, err := lltable.Table()
	if err != nil {
		return nil, err
	}
	t.ll = ll
	two55 := new(big.Int).Lsh(big.NewInt(1), 55)
	for k := range 129 {
		// RH[k] = ceil(2^48 * 128 / (128 + k)) = ceil(2^55 / (128 + k))
		d := big.NewInt(int64(128 + k))
		q, r := new(big.Int).QuoRem(two55, d, new(big.Int))
		if r.Sign() != 0 {
			q.Add(q, big.NewInt(1))
		}
		t.rh[k] = q.Uint64()
	}
	const prec = 320
	ln2 := lnRatio(2, 1, prec)
	scale := new(big.Float).SetPrec(prec).SetMantExp(big.NewFloat(1), 48)
	for k := range 128 {
		// LH[k] = floor(2^48 * log2(1 + k/128))
		v := lnRatio(int64(128+k), 128, prec)
		v.Quo(v, ln2)
		v.Mul(v, scale)
		i, _ := v.Int(nil) // positive: truncation is floor
		if !i.IsUint64() {
			return nil, fmt.Errorf("placement: LH[%d] out of range", k)
		}
		t.lh[k] = i.Uint64()
	}
	t.lh[128] = 1<<48 - 1<<32
	for u := range 65536 {
		t.all[u] = t.compute(uint32(u))
	}
	return t, nil
}

// lnRatio returns the natural logarithm of p/q (p >= q > 0) using
// ln(y) = 2*atanh(z), z = (y-1)/(y+1), summed until the term is negligible.
func lnRatio(p, q int64, prec uint) *big.Float {
	z := new(big.Float).SetPrec(prec).Quo(
		new(big.Float).SetPrec(prec).SetInt64(p-q),
		new(big.Float).SetPrec(prec).SetInt64(p+q))
	z2 := new(big.Float).SetPrec(prec).Mul(z, z)
	sum := new(big.Float).SetPrec(prec)
	pow := new(big.Float).SetPrec(prec).Set(z)
	limit := new(big.Float).SetPrec(prec).SetMantExp(big.NewFloat(1), -int(prec)-8)
	term := new(big.Float).SetPrec(prec)
	for n := int64(0); ; n++ {
		term.Quo(pow, new(big.Float).SetPrec(prec).SetInt64(2*n+1))
		sum.Add(sum, term)
		if term.Sign() == 0 || term.Cmp(limit) < 0 {
			break
		}
		pow.Mul(pow, z2)
	}
	return sum.Mul(sum, big.NewFloat(2))
}

// compute evaluates ln(u) with the steps of SPEC.md 6.2.
func (t *lnTables) compute(u uint32) uint64 {
	v := uint64(u) + 1
	var e uint64
	if v < 1<<15 {
		e = uint64(bits.Len64(v) - 1)
		v <<= 15 - e
	} else {
		e = 15
	}
	k := (v >> 8) - 128
	hi, lo := bits.Mul64(v, t.rh[k])
	tq := hi<<16 | lo>>48
	j := tq & 0xff
	return e<<44 + (t.lh[k]+t.ll[j])/16
}
