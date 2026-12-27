package placement

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync/atomic"
)

// work is the per-goroutine state of the CRUSH interpreter (SPEC.md 8–12).
// It is not safe for concurrent use; every worker owns one.
type work struct {
	m    *CrushMap
	ln   *[65536]uint64
	args map[int32]*bucketArgs // active choose_args, nil if none

	rw        []uint32 // reweight per OSD id (16.16)
	rwUnknown []bool   // nil, or true where rw is assumed (non-existent OSD not in the osd tree)
	// pgDraws counts the straw2 item evaluations since the caller reset it
	// (once per PG); maxPGDraws (0: none) aborts with errPGDraws.
	pgDraws    int64
	maxPGDraws int64
	// pgReads lists the assumed reweights read while computing one PG.
	pgReads []AssumedRead
	// alt makes every assumed reweight read as 1.0 instead of 0, to test
	// whether a result depends on the assumption.
	alt    bool
	altOut pgOut

	// per-rule run state (tunables copies)
	tries, leafTries   int
	localRetries       int
	varyR              int
	stable             bool
	bufs               [3][]int32
	ctx                context.Context
	tick               int
	resultMaxAllocated int
}

// errAbort is used with panic to unwind the interpreter when the context is
// cancelled; it never leaves this package.
type errAbort struct{ err error }

const ctxCheckInterval = 1 << 14

func newWork(m *CrushMap, ln *[65536]uint64) *work {
	return &work{m: m, ln: ln}
}

func (w *work) ensureBufs(n int) {
	if w.resultMaxAllocated >= n {
		return
	}
	for i := range w.bufs {
		w.bufs[i] = make([]int32, n)
	}
	w.resultMaxAllocated = n
}

// Work limits (SPEC has none; they bound hostile or degenerate maps, for
// example an erasure-coded rule with thousands of tries and too few failure
// domains). One draw is one item evaluated by straw2.
const (
	defaultMaxDrawsPerPG   = 1 << 20 // about 0.1 s of CRUSH work
	defaultMaxDrawsPerCall = 1 << 29 // about a minute of CRUSH work on one core
)

// errPGDraws aborts a PG whose CRUSH work exceeds the per-PG limit; callers
// turn it into an *UnsupportedError naming the pool and PG.
var errPGDraws = errors.New("placement: CRUSH work limit per PG exceeded")

// drawBudget is the draw limit of one call (MapPool, Derive), shared by its
// workers.
type drawBudget struct {
	limit int64
	used  atomic.Int64
}

// charge adds the draws of one PG; it reports false once the call's limit is
// exceeded.
func (b *drawBudget) charge(n int64) bool {
	return b == nil || b.used.Add(n) <= b.limit
}

func (w *work) checkCtx() {
	w.tick++
	if w.tick < ctxCheckInterval {
		return
	}
	w.tick = 0
	if w.ctx != nil {
		if err := w.ctx.Err(); err != nil {
			panic(errAbort{err})
		}
	}
}

// doRule evaluates rule r for seed x with result_max resultMax and appends
// the result to out. It returns the result or the context error.
func (w *work) doRule(ctx context.Context, r *rule, x uint32, resultMax int, out []int32) (res []int32, err error) {
	w.ctx = ctx
	defer func() {
		if p := recover(); p != nil {
			a, ok := p.(errAbort)
			if !ok {
				panic(p)
			}
			res, err = nil, a.err
		}
	}()
	return w.run(r, x, resultMax, out), nil
}

func (w *work) run(r *rule, x uint32, resultMax int, out []int32) []int32 {
	m := w.m
	w.ensureBufs(resultMax)
	w.tries = int(m.tun.totalTries) + 1
	w.leafTries = 0
	w.localRetries = int(m.tun.localTries)
	w.varyR = int(m.tun.varyR)
	w.stable = m.tun.stable != 0

	// three rotating buffers: current working list, chosen items, chosen leaves
	cur, items, leaves := 0, 1, 2
	wl := w.bufs[cur][:0]
	res := out
	start := len(out)

	for _, s := range r.steps {
		switch s.op {
		case opNoop:
		case opTake:
			// validated: the item is a device < max_devices or an existing bucket
			wl = w.bufs[cur][:1]
			wl[0] = s.arg
		case opSetChooseTries:
			if s.arg > 0 {
				w.tries = int(s.arg)
			}
		case opSetChooseLeafTries:
			if s.arg > 0 {
				w.leafTries = int(s.arg)
			}
		case opSetLocalTries:
			if s.arg >= 0 {
				w.localRetries = int(s.arg)
			}
		case opSetLocalFallback:
			// validated: values > 0 are refused (R2); 0 or negative change nothing usable
		case opSetVaryR:
			if s.arg >= 0 {
				w.varyR = int(s.arg)
			}
		case opSetStable:
			if s.arg >= 0 {
				w.stable = s.arg != 0
			}
		case opEmit:
			for _, it := range wl {
				if len(res)-start >= resultMax {
					break
				}
				res = append(res, it)
			}
			wl = w.bufs[cur][:0]
		case opChooseFirstN, opChooseLeafFirstN, opChooseIndep, opChooseLeafIndep:
			if len(wl) == 0 {
				continue
			}
			leaf := s.op == opChooseLeafFirstN || s.op == opChooseLeafIndep
			firstn := s.op == opChooseFirstN || s.op == opChooseLeafFirstN
			ib := w.bufs[items]
			lb := w.bufs[leaves]
			osize := 0
			for _, wi := range wl {
				n := int(s.arg)
				if n <= 0 {
					n += resultMax
					if n <= 0 {
						continue
					}
				}
				if wi >= 0 { // device or NONE: skipped silently
					continue
				}
				b := m.bucket(wi)
				if firstn {
					rtries := w.leafTries
					if rtries == 0 {
						if m.tun.descendOnce != 0 {
							rtries = 1
						} else {
							rtries = w.tries
						}
					}
					var l2 []int32
					if leaf {
						l2 = lb[osize:]
					}
					got := w.firstn(b, x, n, s.typ, ib[osize:], 0, l2, resultMax-osize, w.tries, rtries, leaf, 0)
					osize += got
				} else {
					mm := min(n, resultMax-osize)
					if mm <= 0 {
						continue
					}
					rtries := w.leafTries
					if rtries == 0 {
						rtries = 1
					}
					var l2 []int32
					if leaf {
						l2 = lb[osize : osize+mm]
					}
					w.indep(b, x, ib[osize:osize+mm], l2, n, s.typ, w.tries, rtries, leaf, 0, 0, 0)
					osize += mm
				}
			}
			if leaf {
				cur, leaves = leaves, cur
			} else {
				cur, items = items, cur
			}
			wl = w.bufs[cur][:osize]
		}
	}
	return res
}

// straw2 selects one item of b (SPEC.md 6.1). p is the choose_args position.
func (w *work) straw2(b *bucket, x, r uint32, p int) int32 {
	w.checkCtx()
	w.pgDraws += int64(len(b.items))
	if w.maxPGDraws > 0 && w.pgDraws > w.maxPGDraws {
		panic(errAbort{errPGDraws})
	}
	items := b.items
	weights := b.weights
	ids := b.items
	if w.args != nil {
		if a := w.args[b.id]; a != nil {
			if n := len(a.weightSets); n > 0 {
				weights = a.weightSets[min(p, n-1)]
			}
			if a.ids != nil {
				ids = a.ids
			}
		}
	}
	ln := w.ln
	best := 0
	bestDraw := int64(math.MinInt64)
	n := len(items)
	i := 0
	// Two items per step: hash3x2 runs both hash chains in parallel.
	for ; i+1 < n; i += 2 {
		h0, h1 := hash3x2(x, uint32(ids[i]), uint32(ids[i+1]), r)
		d0 := int64(math.MinInt64)
		if wt := int32(weights[i]); wt != 0 {
			d0 = truncDiv(int64(ln[h0&0xffff])-1<<48, int64(wt))
		}
		d1 := int64(math.MinInt64)
		if wt := int32(weights[i+1]); wt != 0 {
			d1 = truncDiv(int64(ln[h1&0xffff])-1<<48, int64(wt))
		}
		if i == 0 || d0 > bestDraw {
			best, bestDraw = i, d0
		}
		if d1 > bestDraw {
			best, bestDraw = i+1, d1
		}
	}
	if i < n {
		d := int64(math.MinInt64)
		if wt := int32(weights[i]); wt != 0 {
			d = truncDiv(int64(ln[hash3(x, uint32(ids[i]), r)&0xffff])-1<<48, int64(wt))
		}
		if i == 0 || d > bestDraw {
			best = i
		}
	}
	return items[best]
}

func (w *work) itemType(item int32) int32 {
	if item >= 0 {
		return 0
	}
	return w.m.bucket(item).typ
}

// isOut implements SPEC.md 11.
func (w *work) isOut(o int32, x uint32) bool {
	if int(o) >= len(w.rw) {
		return true
	}
	if w.rwUnknown != nil && w.rwUnknown[o] {
		w.noteAssumed(o, PathCRUSH)
		if w.alt {
			return false
		}
	}
	wt := w.rw[o]
	if wt >= 0x10000 {
		return false
	}
	if wt == 0 {
		return true
	}
	return hash2(x, uint32(o))&0xffff >= wt
}

func contains(list []int32, v int32) bool {
	for _, e := range list {
		if e == v {
			return true
		}
	}
	return false
}

// firstn is SELECT-ORDERED (SPEC.md 9). out[:k] holds the items accepted so
// far; out2 (nil unless leaf) receives the leaf of each accepted item at the
// same index. It returns the new length.
func (w *work) firstn(B *bucket, x uint32, n int, T int32, out []int32, k int, out2 []int32,
	limit, tries, rtries int, leaf bool, parentR uint32,
) int {
	length := k
	count := 0
	i0 := k
	if w.stable {
		i0 = 0
	}
	for i := i0; i < n && count < limit; i++ {
		ftotal := 0
		b := B
		flocal := 0
		for {
			r := uint32(i) + parentR + uint32(ftotal)
			collide, failed := false, false
			var item int32
			if len(b.items) == 0 {
				failed = true
			} else {
				item = w.straw2(b, x, r, length)
				t := w.itemType(item)
				if t != T {
					if item >= 0 {
						break // abandon i
					}
					b = w.m.bucket(item)
					continue // descent; same r
				}
				collide = contains(out[:length], item)
				if !collide {
					if leaf {
						if item >= 0 {
							out2[length] = item
						} else {
							n2 := length + 1
							if w.stable {
								n2 = 1
							}
							var pr uint32
							if w.varyR != 0 {
								pr = r >> (w.varyR - 1)
							}
							got := w.firstn(w.m.bucket(item), x, n2, 0, out2, length, nil,
								limit-count, rtries, 0, false, pr)
							if got == length {
								failed = true
							}
						}
					}
					if !failed && t == 0 && w.isOut(item, x) {
						failed = true
					}
				}
			}
			if !collide && !failed {
				out[length] = item
				length++
				count++
				break
			}
			ftotal++
			flocal++
			if collide && flocal <= w.localRetries {
				continue // same bucket
			}
			if ftotal < tries {
				b = B
				flocal = 0
				continue
			}
			break // abandon i
		}
	}
	return length
}

// indep is SELECT-POSITIONAL (SPEC.md 10). slots has m entries; leafslots
// (nil unless leaf) has m entries too.
func (w *work) indep(B *bucket, x uint32, slots, leafslots []int32, n int, T int32,
	tries, rtries int, leaf bool, parentR uint32, s0, p int,
) {
	m := len(slots)
	for i := range slots {
		slots[i] = undef
		if leaf {
			leafslots[i] = undef
		}
	}
	left := m
	for f := 0; left > 0 && f < tries; f++ {
		for i := range m {
			if slots[i] != undef {
				continue
			}
			b := B
			for {
				r := uint32(s0+i) + parentR + uint32(n)*uint32(f)
				if len(b.items) == 0 {
					break // stays undef
				}
				item := w.straw2(b, x, r, p)
				t := w.itemType(item)
				if t != T {
					if item >= 0 {
						slots[i] = NoOSD
						if leaf {
							leafslots[i] = NoOSD
						}
						left--
						break
					}
					b = w.m.bucket(item)
					continue
				}
				if contains(slots, item) {
					break
				}
				if leaf {
					if item >= 0 {
						leafslots[i] = item
					} else {
						w.indep(w.m.bucket(item), x, leafslots[i:i+1], nil, n, 0, rtries, 0, false, r, s0+i, s0+i)
						if leafslots[i] == NoOSD {
							break
						}
					}
				}
				if t == 0 && w.isOut(item, x) {
					break
				}
				slots[i] = item
				left--
				break
			}
		}
	}
	for i := range slots {
		if slots[i] == undef {
			slots[i] = NoOSD
		}
		if leaf && leafslots[i] == undef {
			leafslots[i] = NoOSD
		}
	}
}

// RuleResult is the output of CrushMap.DoRule.
type RuleResult struct {
	// Items are the chosen devices in order; NoOSD marks a hole (indep).
	Items []int32
	// Approximate is set when choose_args weights >= 256.0 were read from
	// JSON (float32 rounding, JSON_INPUTS.md 5).
	Approximate bool
}

// DoRule evaluates a rule like `crushtool --test`: x is the placement seed,
// resultMax the number of replicas, reweights the 16.16 reweight per device
// id (nil: every device fully in; ids beyond the slice are out), and
// chooseArgsKey the choose_args set to use (falling back to -1 when absent;
// crushtool uses 0, a pool uses its pool id).
func (m *CrushMap) DoRule(ctx context.Context, ruleID int64, x uint32, resultMax int, reweights []uint32, chooseArgsKey int64) (RuleResult, error) {
	r, ok := m.rules[ruleID]
	if !ok {
		return RuleResult{}, unsupportedRule(ruleID)
	}
	if r.err != nil {
		return RuleResult{}, r.err
	}
	if resultMax < 1 || resultMax > maxResult {
		return RuleResult{}, unsupported(ReasonLimit, "result_max %d outside 1..%d", resultMax, maxResult)
	}
	ln, err := lnTablesOnce()
	if err != nil {
		return RuleResult{}, err
	}
	w := newWork(m, &ln.all)
	w.maxPGDraws = defaultMaxDrawsPerPG
	if reweights == nil {
		reweights = make([]uint32, m.maxDevices)
		for i := range reweights {
			reweights[i] = 0x10000
		}
	}
	w.rw = reweights
	var res RuleResult
	if set := m.chooseArgsFor(chooseArgsKey); set != nil {
		w.args = set.byBucket
		res.Approximate = set.approximate
	}
	items, err := w.doRule(ctx, r, x, resultMax, make([]int32, 0, resultMax))
	if errors.Is(err, errPGDraws) {
		e := unsupported(ReasonLimit, "rule %d for x %d needs more than %d CRUSH draws", ruleID, x, defaultMaxDrawsPerPG)
		e.Rule = ruleID
		return RuleResult{}, e
	}
	if err != nil {
		return RuleResult{}, err
	}
	res.Items = items
	return res, nil
}

func unsupportedRule(id int64) error {
	e := unsupported(ReasonInvalidMap, "rule %d does not exist", id)
	e.Rule = id
	return e
}

// truncDiv returns trunc(n/d) for |n| < 2^52 and 0 < |d| < 2^32. A float64
// division (much faster than a 64-bit integer division on many CPUs) gives
// the quotient within ±1; the integer remainder corrects it exactly.
func truncDiv(n, d int64) int64 {
	q := int64(float64(n) / float64(d))
	r := n - q*d
	ad := d
	if ad < 0 {
		ad = -ad
	}
	switch {
	case n >= 0 && r < 0, n < 0 && r > 0:
		// q is one step too far from zero
		if (n < 0) == (d < 0) {
			q--
		} else {
			q++
		}
	case r >= ad || r <= -ad:
		// q is one step too close to zero
		if (n < 0) == (d < 0) {
			q++
		} else {
			q--
		}
	}
	return q
}

// noteAssumed records that the decision being made reads the assumed
// reweight of OSD o.
func (w *work) noteAssumed(o int32, path AssumedPath) {
	r := AssumedRead{OSD: o, Path: path}
	if !slices.Contains(w.pgReads, r) {
		w.pgReads = append(w.pgReads, r)
	}
}
