package placement

import (
	"context"
	"fmt"
	"math/bits"
	"strings"
)

// Upmap cleanup at epoch change (docs/placement/SPEC.md section 18).
//
// The monitor re-validates every PG that has an entry in pg_upmap,
// pg_upmap_items or pg_upmap_primaries, in every pool, whenever it builds a
// new epoch, and publishes the cleaned tables in the same epoch. A snapshot
// decoded from the cluster is therefore already clean; Derive runs the same
// cleanup after its changes. Semantics are those of Squid and Tentacle; a
// Reef monitor does not clean pg_upmap_primaries (section 18.8).

// ruleCheck holds what the structure and weight checks need of a rule.
type ruleCheck struct {
	r       *rule
	takes   []int32                   // every take item of the rule, in order
	under   map[int32]map[int32]bool  // take item -> devices in its subtree
	anc     map[int32]map[int32]int32 // type -> device -> ancestor of that type
	weights map[int32]uint32          // device -> stored CRUSH weight below a take
}

func (s *Snapshot) newRuleCheck(r *rule) *ruleCheck {
	m := s.crush
	rc := &ruleCheck{r: r, under: map[int32]map[int32]bool{}, anc: map[int32]map[int32]int32{}, weights: map[int32]uint32{}}
	types := map[int32]bool{}
	for _, st := range r.steps {
		switch st.op {
		case opTake:
			rc.takes = append(rc.takes, st.arg)
		case opChooseFirstN, opChooseIndep, opChooseLeafFirstN, opChooseLeafIndep:
			if st.typ != 0 {
				types[st.typ] = true
			}
		}
	}
	for t := range types {
		rc.anc[t] = map[int32]int32{}
	}
	type frame struct {
		id  int32
		anc map[int32]int32 // type -> ancestor on the path
	}
	for _, take := range rc.takes {
		if _, done := rc.under[take]; done {
			continue
		}
		set := map[int32]bool{}
		rc.under[take] = set
		if take >= 0 {
			set[take] = true
			if _, ok := rc.weights[take]; !ok {
				rc.weights[take] = 0x10000
			}
			continue
		}
		seen := map[int32]bool{}
		stack := []frame{{id: take, anc: map[int32]int32{}}}
		for len(stack) > 0 {
			f := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			b := m.bucket(f.id)
			if b == nil || seen[f.id] {
				continue
			}
			seen[f.id] = true
			anc := f.anc
			if types[b.typ] {
				if _, ok := anc[b.typ]; !ok {
					anc = cloneAnc(anc)
					anc[b.typ] = b.id
				}
			}
			// push children in reverse so that items are visited in order
			for i := len(b.items) - 1; i >= 0; i-- {
				if it := b.items[i]; it < 0 {
					stack = append(stack, frame{id: it, anc: anc})
				}
			}
			for i, it := range b.items {
				if it < 0 {
					continue
				}
				set[it] = true
				if _, ok := rc.weights[it]; !ok {
					rc.weights[it] = b.weights[i]
				}
				for t, a := range anc {
					if _, ok := rc.anc[t][it]; !ok {
						rc.anc[t][it] = a
					}
				}
			}
		}
	}
	return rc
}

func cloneAnc(a map[int32]int32) map[int32]int32 {
	c := make(map[int32]int32, len(a)+1)
	for k, v := range a {
		c[k] = v
	}
	return c
}

// structureOK is check 4 (section 18.4).
func (rc *ruleCheck) structureOK(applied []int32, size int) bool {
	type rec struct{ typ, n int32 }
	var block []rec
	root := int32(0)
	haveRoot := false
	cursor := 0
	record := func(t, n int32) {
		for _, r := range block {
			if r.typ == t {
				return
			}
		}
		block = append(block, rec{t, n})
	}
	for _, st := range rc.r.steps {
		switch st.op {
		case opTake:
			root, haveRoot = st.arg, true
		case opChooseLeafFirstN, opChooseLeafIndep, opChooseFirstN, opChooseIndep:
			n := st.arg
			if n <= 0 {
				n += int32(size)
			}
			leaf := st.op == opChooseLeafFirstN || st.op == opChooseLeafIndep
			if st.typ != 0 {
				anc := rc.anc[st.typ]
				if leaf {
					for i, o := range applied {
						a, ok := anc[o]
						if o == NoOSD || !ok {
							continue
						}
						for _, p := range applied[:i] {
							if b, ok := anc[p]; ok && p != NoOSD && b == a {
								return false
							}
						}
					}
				} else {
					distinct := map[int32]bool{}
					for _, o := range applied {
						if a, ok := anc[o]; ok && o != NoOSD {
							distinct[a] = true
						}
					}
					if int32(len(distinct)) > n {
						return false
					}
				}
			}
			record(st.typ, n)
		case opEmit:
			want := 1
			for _, r := range block {
				want *= int(r.n)
			}
			for i := 0; i < want && cursor < len(applied); i++ {
				o := applied[cursor]
				cursor++
				if haveRoot && root < 0 && o != NoOSD && !rc.under[root][o] {
					return false
				}
			}
			block = block[:0]
		}
	}
	return true
}

// weightOK is check 5 (section 18.5). It returns refuse when an OSD id at or
// above max_osd is in the CRUSH tree (the monitor's behaviour is undefined).
func (s *Snapshot) weightOK(w *work, rc *ruleCheck, applied []int32) (ok bool, refuse error) {
	for _, o := range applied {
		cw, in := rc.weights[o]
		if o == NoOSD || !in {
			return false, nil
		}
		if o < 0 || int(o) >= len(s.rw) {
			return false, unsupported(ReasonInvalidMap, "osd.%d is in the CRUSH tree but max_osd is %d (upmap cleanup undefined)", o, len(s.rw))
		}
		if cw == 0 || s.rwOf(w, o) == 0 {
			return false, nil
		}
	}
	return true, nil
}

// mergeTarget reports whether ps is the parent of a PG being merged away.
func mergeTarget(ps, pgNum, pending uint32) bool {
	if pending >= pgNum || ps >= pending {
		return false
	}
	for c := pending; c < pgNum; c++ {
		parent := c
		if c != 0 {
			hb := uint32(1) << (31 - bits.LeadingZeros32(c))
			parent = c &^ hb
		}
		if parent == ps {
			return true
		}
	}
	return false
}

// cleanUpmaps runs the cleanup on the snapshot's tables (section 18.3) and
// replaces them with the cleaned copies. It returns the pools whose tables
// changed. Pools whose raw sets cannot be computed (refused rule, pool type)
// keep their entries.
func (s *Snapshot) cleanUpmaps() (changed map[int64]bool, err error) {
	changed = map[int64]bool{}
	if len(s.upmap) == 0 && len(s.upmapItems) == 0 && len(s.upmapPrimaries) == 0 {
		return changed, nil
	}
	pgs := map[PGID]bool{}
	for pg := range s.upmap {
		pgs[pg] = true
	}
	for pg := range s.upmapItems {
		pgs[pg] = true
	}
	for pg := range s.upmapPrimaries {
		pgs[pg] = true
	}
	upmap := make(map[PGID][]int32, len(s.upmap))
	items := make(map[PGID][][2]int32, len(s.upmapItems))
	prims := make(map[PGID]int32, len(s.upmapPrimaries))
	resetPrims := map[int64]bool{}
	checks := map[int64]*ruleCheck{}
	works := map[int64]*work{}
	keepAll := func(pg PGID) {
		if v, ok := s.upmap[pg]; ok {
			upmap[pg] = v
		}
		if v, ok := s.upmapItems[pg]; ok {
			items[pg] = v
		}
		if v, ok := s.upmapPrimaries[pg]; ok {
			prims[pg] = v
		}
	}
	for pg := range pgs {
		idx, ok := s.poolIndex[pg.Pool]
		if !ok { // check 1: pool gone
			changed[pg.Pool] = true
			continue
		}
		p := s.pools[idx]
		if pg.PS >= p.pgNumPending || mergeTarget(pg.PS, p.pgNum, p.pgNumPending) { // checks 1, 2
			resetPrims[p.id] = true
			changed[p.id] = true
			continue
		}
		if _, ok := s.crush.rules[p.crushRule]; !ok { // check 3
			changed[p.id] = true
			continue
		}
		r, rerr := s.poolRule(p)
		if rerr != nil || r == nil {
			keepAll(pg) // the pool is refused: nothing to compare with
			continue
		}
		rc := checks[p.id]
		w := works[p.id]
		if rc == nil {
			rc = s.newRuleCheck(r)
			checks[p.id] = rc
			w = s.newWork(p)
			works[p.id] = w
		}
		raw, derr := w.doRule(context.Background(), r, placementSeed(p, pg.PS), p.size, nil)
		if derr != nil {
			return nil, derr
		}
		raw = keep(raw, p.erasure(), s.existsOSD)
		applied := s.applyUpmap(w, pg, append([]int32(nil), raw...))
		whole := !rc.structureOK(applied, p.size) // check 4
		if !whole {
			ok, refuse := s.weightOK(w, rc, applied) // check 5
			if refuse != nil {
				e := refuse.(*UnsupportedError)
				e.Pool = p.id
				e.PG = pg.String()
				return nil, e
			}
			whole = !ok
		}
		if um, ok := s.upmap[pg]; ok && !whole { // check 6
			whole = equalList(um, raw) || len(um) != p.size
		}
		var keptPairs [][2]int32
		if pairs, ok := s.upmapItems[pg]; ok && !whole { // check 7
			for _, pr := range pairs {
				to := pr[1]
				if !contains(raw, pr[0]) || to >= 0 && int(to) < len(s.rw) && to != NoOSD && s.rwOf(w, to) == 0 {
					continue
				}
				keptPairs = append(keptPairs, pr)
			}
			if len(keptPairs) == 0 {
				whole = true
			}
		}
		if whole {
			changed[p.id] = true
			continue
		}
		if um, ok := s.upmap[pg]; ok {
			upmap[pg] = um
		}
		if pairs, ok := s.upmapItems[pg]; ok {
			if len(keptPairs) != len(pairs) {
				changed[p.id] = true
			}
			items[pg] = keptPairs
		}
		if q, ok := s.upmapPrimaries[pg]; ok { // check 8
			if i := indexOf(raw, q); i >= 1 {
				prims[pg] = q
			} else {
				changed[p.id] = true
			}
		}
	}
	for pg := range prims { // step 9
		if resetPrims[pg.Pool] {
			delete(prims, pg)
		}
	}
	s.upmap, s.upmapItems, s.upmapPrimaries = upmap, items, prims
	for _, w := range works {
		if w.assumedRW {
			return changed, errAssumedInCleanup
		}
	}
	return changed, nil
}

// errAssumedInCleanup reports that the cleanup read an assumed reweight.
var errAssumedInCleanup = fmt.Errorf("placement: upmap cleanup read the assumed reweight of a non-existent OSD")

func equalList(a, b []int32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func indexOf(l []int32, v int32) int {
	for i, o := range l {
		if o == v {
			return i
		}
	}
	return -1
}

// cleanupApproximations returns per-pool reasons why the cleanup of a
// derived snapshot may differ from the monitor.
func (s *Snapshot) cleanupApproximations(assumed bool) map[int64]string {
	out := map[int64]string{}
	hasEntries := map[int64]bool{}
	hasPrimaries := map[int64]bool{}
	for pg := range s.osd.upmap {
		hasEntries[pg.Pool] = true
	}
	for pg := range s.osd.upmapItems {
		hasEntries[pg.Pool] = true
	}
	for pg := range s.osd.upmapPrimaries {
		hasEntries[pg.Pool] = true
		hasPrimaries[pg.Pool] = true
	}
	release := strings.ToLower(s.osd.release)
	for id := range hasEntries {
		var why []string
		if len(s.crush.chooseArgs) > 0 {
			why = append(why, "the upmap cleanup of maps with choose_args is not verified")
		}
		if hasPrimaries[id] && (release == "reef" || release == "quincy" || release == "pacific") {
			why = append(why, "pg_upmap_primaries are cleaned as by a Squid or newer monitor; a Reef monitor keeps them")
		}
		if assumed {
			why = append(why, "the upmap cleanup read an assumed reweight (no osd tree)")
		}
		if len(why) > 0 {
			out[id] = strings.Join(why, "; ")
		}
	}
	return out
}
