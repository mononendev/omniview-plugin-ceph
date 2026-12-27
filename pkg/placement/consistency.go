package placement

import (
	"math"
	"slices"
)

// crossCheck verifies that the CRUSH dump, the OSD dump and the OSD tree
// describe the same map: the same non-shadow hierarchy (bucket ids, names,
// types and members), the same device weights (within the precision the tree
// prints) and the same set of OSDs. A mismatch usually means the documents
// were fetched at different epochs; the engine refuses rather than mixing
// them.
func crossCheck(m *CrushMap, om *OSDMap, t *OSDTree) error {
	refuse := func(format string, args ...any) error {
		return unsupported(ReasonInconsistentDumps, format, args...)
	}
	inBuckets := map[int32][]uint32{} // device -> weights in non-shadow buckets
	crushBuckets := 0
	for _, b := range m.buckets {
		if b == nil || isShadow(b) {
			continue
		}
		crushBuckets++
		tb, ok := t.buckets[b.id]
		if !ok {
			return refuse("bucket %q (%d) is in the crush dump but not in the osd tree", b.name, b.id)
		}
		if tb.name != b.name || tb.typeID != b.typ {
			return refuse("bucket %d is %q type %d in the crush dump, %q type %d in the osd tree", b.id, b.name, b.typ, tb.name, tb.typeID)
		}
		a := slices.Clone(b.items)
		c := slices.Clone(tb.children)
		slices.Sort(a)
		slices.Sort(c)
		if !slices.Equal(a, c) {
			return refuse("bucket %q (%d) has members %v in the crush dump, %v in the osd tree", b.name, b.id, a, c)
		}
		for i, it := range b.items {
			if it >= 0 {
				inBuckets[it] = append(inBuckets[it], b.weights[i])
			}
		}
	}
	if len(t.buckets) != crushBuckets {
		for id, tb := range t.buckets {
			if b := m.bucket(id); b == nil || isShadow(b) {
				return refuse("bucket %q (%d) is in the osd tree but not in the crush dump", tb.name, id)
			}
		}
	}
	for id, weights := range inBuckets {
		d, ok := t.devices[id]
		if !ok || !d.inCrush {
			return refuse("osd.%d is in a crush bucket but not in the osd tree hierarchy", id)
		}
		printed := t.crushWeights[id]
		for _, w := range weights {
			exact := float64(w) / 65536
			if !slices.ContainsFunc(printed, func(p float64) bool {
				return math.Abs(p-exact) <= 5e-5*math.Max(1, exact)
			}) {
				return refuse("osd.%d has crush weight %v in the crush dump, %v in the osd tree", id, exact, printed)
			}
		}
	}
	for id, d := range t.devices {
		if d.inCrush {
			if _, ok := inBuckets[id]; !ok {
				return refuse("osd.%d is in the osd tree hierarchy but in no crush bucket", id)
			}
		} else if int(id) >= len(om.exists) || !om.exists[id] {
			return refuse("osd.%d is a stray OSD in the osd tree but does not exist in the osd dump", id)
		}
	}
	for o, ex := range om.exists {
		if !ex {
			continue
		}
		if _, ok := t.devices[int32(o)]; !ok {
			return refuse("osd.%d exists in the osd dump but not in the osd tree", o)
		}
	}
	if len(om.exists) > 0 {
		hi := int32(-1)
		for id := range t.devices {
			hi = max(hi, id)
		}
		if int(hi) >= len(om.exists) && t.devices[hi].exists {
			return refuse("osd.%d exists in the osd tree but max_osd is %d", hi, len(om.exists))
		}
	}
	return nil
}
