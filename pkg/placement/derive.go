package placement

import (
	"context"
	"fmt"
	"math"
	"strings"
)

// Change is one simulated modification applied by Snapshot.Derive. Use the
// constructors in this file.
type Change interface {
	// String is the canonical description used in Key.Changes.
	String() string
	apply(d *deriver) error
}

type deriver struct {
	s          *Snapshot
	osdCopied  bool
	poolCopied bool
	crushNew   bool
	allPools   bool
	pools      map[int64]bool
}

// Derive returns a new snapshot with the changes applied in order. The
// receiver is not modified and no JSON is decoded again. Cached results of
// pools that a change cannot affect are shared.
//
// One Derive call is one map epoch: all its changes are applied, then the
// monitor's upmap cleanup (SPEC.md 18) runs once, as when Ceph applies them
// in one incremental (for example `ceph osd out 1 2 3`, or the monitor
// marking every eligible down OSD out in one tick). Administrator commands
// run one after another are separate epochs, each cleaned, and can give a
// different result: model them with one Derive per command,
// s.Derive(ctx, a) and then .Derive(ctx, b).
//
// The cleanup's CRUSH work is bounded by Options.MaxDrawsPerPG and
// MaxDrawsPerCall (refused with ReasonLimit) and stops when ctx ends.
func (s *Snapshot) Derive(ctx context.Context, changes ...Change) (*Snapshot, error) {
	n := *s
	n.approx = append([]string(nil), s.approx...)
	n.approxPool = s.approxPool
	d := &deriver{s: &n, pools: map[int64]bool{}}
	desc := make([]string, 0, len(changes))
	for _, c := range changes {
		if c == nil {
			return nil, fmt.Errorf("placement: nil change")
		}
		if err := c.apply(d); err != nil {
			return nil, err
		}
		desc = append(desc, c.String())
	}
	if d.crushNew {
		n.crush.validateRules()
	}
	if err := n.checkShards(); err != nil {
		return nil, err
	}
	if len(changes) > 0 {
		// The monitor cleans the upmap tables in the epoch of every change
		// (SPEC.md 18.1).
		cleaned, err := n.cleanUpmaps(ctx)
		if err != nil {
			return nil, err
		}
		for id := range cleaned {
			d.pools[id] = true
		}
		n.approxPool = n.cleanupApproximations()
		for id, why := range s.approxPool {
			if _, ok := n.approxPool[id]; !ok {
				n.approxPool[id] = why
			}
		}
		for pg := range n.osd.pgTemp {
			addApprox(n.approxPool, pg.Pool, tempNotModelled)
		}
		for pg := range n.osd.primaryTemp {
			addApprox(n.approxPool, pg.Pool, tempNotModelled)
		}
	}
	all := strings.Join(desc, "; ")
	if s.key.Changes != "" && all != "" {
		all = s.key.Changes + "; " + all
	} else if all == "" {
		all = s.key.Changes
	}
	n.key.Changes = all
	n.slots = make([]*poolSlot, len(n.pools))
	for i, p := range n.pools {
		if d.allPools || d.pools[p.id] {
			n.slots[i] = newSlot()
		} else {
			n.slots[i] = s.slots[i]
		}
	}
	return &n, nil
}

const tempNotModelled = "the monitor's pg_temp/primary_temp cleanup after a change is not modelled; acting sets keep the old entries"

func addApprox(m map[int64]string, pool int64, why string) {
	if old, ok := m[pool]; ok {
		if !strings.Contains(old, why) {
			m[pool] = old + "; " + why
		}
		return
	}
	m[pool] = why
}

func (d *deriver) copyOSD() {
	if d.osdCopied {
		return
	}
	s := d.s
	s.up = append([]bool(nil), s.up...)
	s.rw = append([]uint32(nil), s.rw...)
	s.affinity = append([]uint32(nil), s.affinity...)
	s.oldWeight = append([]uint32(nil), s.oldWeight...)
	d.osdCopied = true
	d.allPools = true
}

func (d *deriver) existing(osd int32) error {
	if !d.s.existsOSD(osd) {
		return fmt.Errorf("%w: osd.%d does not exist", ErrNotFound, osd)
	}
	return nil
}

type osdChange struct {
	what  string
	osd   int32
	value float64
}

func (c osdChange) String() string {
	switch c.what {
	case "reweight", "primary-affinity":
		return fmt.Sprintf("osd.%d %s %g", c.osd, c.what, c.value)
	}
	return fmt.Sprintf("osd.%d %s", c.osd, c.what)
}

func (c osdChange) apply(d *deriver) error {
	if err := d.existing(c.osd); err != nil {
		return err
	}
	d.copyOSD()
	s := d.s
	switch c.what {
	case "out":
		// `ceph osd out` saves the reweight so that `ceph osd in` restores it.
		if s.rw[c.osd] != 0 {
			s.oldWeight[c.osd] = s.rw[c.osd]
		}
		s.rw[c.osd] = 0
	case "in":
		// `ceph osd in` restores the saved weight (osd_xinfo old_weight) when
		// there is one, else 1.0.
		if s.rw[c.osd] == 0 {
			s.rw[c.osd] = 0x10000
			if old := s.oldWeight[c.osd]; old != 0 {
				s.rw[c.osd] = old
				s.oldWeight[c.osd] = 0
			}
		}
	case "down":
		s.up[c.osd] = false
	case "up":
		s.up[c.osd] = true
	case "reweight":
		v, ok := input16(c.value)
		if !ok || v > 0x10000 {
			return fmt.Errorf("placement: reweight %v outside 0..1", c.value)
		}
		s.rw[c.osd] = v
		if v != 0 {
			s.oldWeight[c.osd] = 0 // a non-zero weight clears the saved one
		}
	case "primary-affinity":
		v, ok := input16(c.value)
		if ok && v > 0x10000 {
			ok = false
		}
		if !ok {
			return fmt.Errorf("placement: primary affinity %v outside 0..1", c.value)
		}
		s.affinity[c.osd] = v
	}
	return nil
}

// MarkOut sets the reweight of an existing OSD to 0 (`ceph osd out`) and
// saves the previous reweight for MarkIn.
func MarkOut(osd int32) Change { return osdChange{what: "out", osd: osd} }

// MarkIn marks an out OSD in (`ceph osd in`): its reweight becomes the
// weight saved when it was marked out (osd_xinfo old_weight) or 1.0 when none
// was saved. An OSD that is in is not changed.
func MarkIn(osd int32) Change { return osdChange{what: "in", osd: osd} }

// MarkDown marks an existing OSD down.
func MarkDown(osd int32) Change { return osdChange{what: "down", osd: osd} }

// MarkUp marks an existing OSD up.
func MarkUp(osd int32) Change { return osdChange{what: "up", osd: osd} }

// SetReweight sets the reweight (0..1) of an existing OSD (`ceph osd reweight`).
// The value is truncated to 16.16 as Ceph does.
func SetReweight(osd int32, reweight float64) Change {
	return osdChange{what: "reweight", osd: osd, value: reweight}
}

// SetPrimaryAffinity sets the primary affinity (0..1) of an existing OSD,
// truncated to 16.16.
func SetPrimaryAffinity(osd int32, affinity float64) Change {
	return osdChange{what: "primary-affinity", osd: osd, value: affinity}
}

// ---- pool changes ----------------------------------------------------------

func (d *deriver) poolForEdit(id int64) (*pool, error) {
	s := d.s
	i, ok := s.poolIndex[id]
	if !ok {
		return nil, fmt.Errorf("%w: pool %d", ErrNotFound, id)
	}
	if !d.poolCopied {
		s.pools = append([]*pool(nil), s.pools...)
		d.poolCopied = true
	}
	c := *s.pools[i]
	s.pools[i] = &c
	d.pools[id] = true
	return &c, nil
}

type poolRuleChange struct {
	pool int64
	rule int64
}

func (c poolRuleChange) String() string { return fmt.Sprintf("pool %d crush_rule %d", c.pool, c.rule) }

func (c poolRuleChange) apply(d *deriver) error {
	if _, ok := d.s.crush.rules[c.rule]; !ok {
		return fmt.Errorf("%w: rule %d", ErrNotFound, c.rule)
	}
	p, err := d.poolForEdit(c.pool)
	if err != nil {
		return err
	}
	p.crushRule = c.rule
	return nil
}

// SetPoolRule makes a pool use another CRUSH rule.
func SetPoolRule(pool, rule int64) Change { return poolRuleChange{pool: pool, rule: rule} }

type poolSizeChange struct {
	pool          int64
	size, minSize int
}

func (c poolSizeChange) String() string {
	if c.minSize <= 0 {
		return fmt.Sprintf("pool %d size %d", c.pool, c.size)
	}
	return fmt.Sprintf("pool %d size %d min_size %d", c.pool, c.size, c.minSize)
}

func (c poolSizeChange) apply(d *deriver) error {
	minSize := c.minSize
	if minSize <= 0 {
		// `ceph osd pool set size N` resets min_size to the default for N
		// (osd_pool_default_min_size = 0): N - N/2.
		minSize = c.size - c.size/2
	}
	if c.size < 1 || c.size > maxResult || minSize > c.size {
		return fmt.Errorf("placement: invalid size %d / min_size %d", c.size, minSize)
	}
	p, err := d.poolForEdit(c.pool)
	if err != nil {
		return err
	}
	if p.erasure() {
		return fmt.Errorf("placement: the size of erasure-coded pool %d cannot be changed", c.pool)
	}
	p.size, p.minSize = c.size, minSize
	return nil
}

// SetPoolSize changes the size of a replicated pool. minSize <= 0 applies
// what `ceph osd pool set size` does: min_size becomes size - size/2 (the
// default when osd_pool_default_min_size is 0; a cluster with that option
// set would use it instead). A positive minSize sets min_size explicitly, as
// a following `ceph osd pool set min_size` would.
func SetPoolSize(pool int64, size, minSize int) Change {
	return poolSizeChange{pool: pool, size: size, minSize: minSize}
}

// ---- CRUSH changes ---------------------------------------------------------

type replaceCrush struct{ m *CrushMap }

func (c replaceCrush) String() string { return "crush map replaced" }

func (c replaceCrush) apply(d *deriver) error {
	if c.m == nil {
		return fmt.Errorf("placement: nil crush map")
	}
	d.s.crush = c.m
	d.crushNew = false // already validated by ParseCrushMap
	d.allPools = true
	return nil
}

// ReplaceCrushMap replaces the whole CRUSH map, for example with the dump
// of a map edited and compiled by crushtool. This is the exact way to preview
// CRUSH edits. The map was validated by ParseCrushMap; the CRUSH work it
// causes (upmap cleanup, mapping) runs in Derive and MapPool, which take the
// context and enforce the work limits.
func ReplaceCrushMap(m *CrushMap) Change { return replaceCrush{m: m} }

func (d *deriver) crushForEdit() (*CrushMap, error) {
	if len(d.s.crush.chooseArgs) > 0 {
		return nil, unsupported(ReasonUnverifiedEdit,
			"the crush map has choose_args; their change after a CRUSH edit is not specified (use ReplaceCrushMap)")
	}
	if !d.crushNew {
		d.s.crush = d.s.crush.clone()
		d.crushNew = true
	}
	d.allPools = true
	return d.s.crush, nil
}

// editBucket returns a private copy of bucket index i.
func editBucket(m *CrushMap, i int, edited map[int]bool) *bucket {
	if !edited[i] {
		m.buckets[i] = m.buckets[i].clone()
		edited[i] = true
	}
	return m.buckets[i]
}

// recomputeAncestors sets, for every bucket in dirty and all their
// ancestors, the parent's entry to the sum of the child's item weights.
func recomputeAncestors(m *CrushMap, dirty []int, edited map[int]bool) error {
	parents := map[int32][]int{}
	for i, b := range m.buckets {
		if b == nil {
			continue
		}
		for _, it := range b.items {
			if it < 0 {
				parents[it] = append(parents[it], i)
			}
		}
	}
	for round := 0; len(dirty) > 0; round++ {
		if round > len(m.buckets) {
			return unsupported(ReasonInvalidMap, "bucket graph has a cycle")
		}
		var next []int
		seen := map[int]bool{}
		for _, ci := range dirty {
			child := m.buckets[ci]
			var sum uint64
			for _, w := range child.weights {
				sum += uint64(w)
			}
			if sum > math.MaxUint32 {
				return unsupported(ReasonLimit, "weight of bucket %q exceeds 2^32-1", child.name)
			}
			for _, pi := range parents[child.id] {
				p := editBucket(m, pi, edited)
				for j, it := range p.items {
					if it == child.id && p.weights[j] != uint32(sum) {
						p.weights[j] = uint32(sum)
						if !seen[pi] {
							seen[pi] = true
							next = append(next, pi)
						}
					}
				}
			}
		}
		dirty = next
	}
	return nil
}

type crushWeightChange struct {
	osd    int32
	weight float64
}

func (c crushWeightChange) String() string {
	return fmt.Sprintf("osd.%d crush weight %g", c.osd, c.weight)
}

func (c crushWeightChange) apply(d *deriver) error {
	if math.IsNaN(c.weight) || c.weight < 0 || c.weight*65536 > math.MaxUint32 {
		return fmt.Errorf("placement: crush weight %v out of range", c.weight)
	}
	m, err := d.crushForEdit()
	if err != nil {
		return err
	}
	if c.osd < 0 || c.osd >= m.maxDevices {
		return fmt.Errorf("%w: device %d", ErrNotFound, c.osd)
	}
	// `ceph osd crush reweight` truncates w × 65536 computed in 32-bit float.
	raw := uint32(float32(c.weight) * float32(65536))
	edited := map[int]bool{}
	var dirty []int
	for i, b := range m.buckets {
		if b == nil || !contains(b.items, c.osd) {
			continue
		}
		nb := editBucket(m, i, edited)
		for j, it := range nb.items {
			if it == c.osd {
				nb.weights[j] = raw
			}
		}
		dirty = append(dirty, i)
	}
	if len(dirty) == 0 {
		return fmt.Errorf("%w: device %d is in no bucket", ErrNotFound, c.osd)
	}
	if err := recomputeAncestors(m, dirty, edited); err != nil {
		return err
	}
	return nil
}

// SetCrushWeight changes the CRUSH weight of a device in every bucket that
// lists it (original and shadow trees) and sets every ancestor entry to the
// child's new total, as `ceph osd crush reweight` does (SPEC.md 18.11; the
// weight is truncated after a 32-bit float multiplication). Maps with
// choose_args are refused: their weight sets are not derived.
func SetCrushWeight(osd int32, weight float64) Change {
	return crushWeightChange{osd: osd, weight: weight}
}

type moveBucket struct {
	bucket, parent int32
}

func (c moveBucket) String() string {
	return fmt.Sprintf("move bucket %d under %d", c.bucket, c.parent)
}

func (c moveBucket) apply(d *deriver) error {
	m, err := d.crushForEdit()
	if err != nil {
		return err
	}
	b, p := m.bucket(c.bucket), m.bucket(c.parent)
	if b == nil || p == nil {
		return fmt.Errorf("%w: bucket %d or %d", ErrNotFound, c.bucket, c.parent)
	}
	if isShadow(b) || isShadow(p) {
		return fmt.Errorf("placement: shadow buckets cannot be moved directly")
	}
	if inSubtree(m, c.bucket, c.parent) {
		return unsupported(ReasonInvalidMap, "bucket %d is inside bucket %d", c.parent, c.bucket)
	}
	edited := map[int]bool{}
	var dirty []int
	moveOne := func(child, dst *bucket) error {
		var src []int
		for i, x := range m.buckets {
			if x != nil && contains(x.items, child.id) {
				src = append(src, i)
			}
		}
		if len(src) > 1 {
			return unsupported(ReasonUnverifiedEdit, "bucket %q is linked in %d buckets", child.name, len(src))
		}
		var sum uint64
		for _, w := range child.weights {
			sum += uint64(w)
		}
		if sum > math.MaxUint32 {
			return unsupported(ReasonLimit, "weight of bucket %q exceeds 2^32-1", child.name)
		}
		for _, si := range src {
			sb := editBucket(m, si, edited)
			for j := 0; j < len(sb.items); j++ {
				if sb.items[j] == child.id {
					sb.items = append(sb.items[:j], sb.items[j+1:]...)
					sb.weights = append(sb.weights[:j], sb.weights[j+1:]...)
					j--
				}
			}
			dirty = append(dirty, si)
		}
		di := -1 - int(dst.id)
		db := editBucket(m, di, edited)
		db.items = append(db.items, child.id)
		db.weights = append(db.weights, uint32(sum))
		dirty = append(dirty, di)
		return nil
	}
	if err := moveOne(b, p); err != nil {
		return err
	}
	prefix := b.name + "~"
	for _, sb := range m.buckets {
		if sb == nil || !strings.HasPrefix(sb.name, prefix) {
			continue
		}
		class := strings.TrimPrefix(sb.name, prefix)
		var dst *bucket
		for _, x := range m.buckets {
			if x != nil && x.name == p.name+"~"+class {
				dst = x
			}
		}
		if dst == nil {
			return unsupported(ReasonUnverifiedEdit, "bucket %q has no shadow for class %q; new shadow ids are unknown", p.name, class)
		}
		if err := moveOne(sb, dst); err != nil {
			return err
		}
	}
	if err := recomputeAncestors(m, dirty, edited); err != nil {
		return err
	}
	return nil
}

// inSubtree reports whether item is root or below root.
func inSubtree(m *CrushMap, root, item int32) bool {
	if root == item {
		return true
	}
	seen := map[int32]bool{}
	stack := []int32{root}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		b := m.bucket(id)
		if b == nil {
			continue
		}
		for _, it := range b.items {
			if it == item {
				return true
			}
			if it < 0 {
				stack = append(stack, it)
			}
		}
	}
	return false
}

// MoveBucket moves a (non-shadow) bucket under another bucket as `ceph osd
// crush move` does (SPEC.md 18.11): it is appended as the last item of the new
// parent, its shadow buckets keep their ids and are appended to the new
// parent's shadow buckets, and ancestor weights are recomputed. Refused for
// maps with choose_args, buckets linked in several parents, and a new parent
// without the needed shadow bucket.
func MoveBucket(bucket, newParent int32) Change { return moveBucket{bucket: bucket, parent: newParent} }
