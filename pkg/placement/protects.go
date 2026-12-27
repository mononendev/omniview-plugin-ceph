package placement

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
)

// Grouping assigns OSDs to failure groups for Protects.
type Grouping struct {
	bucketType string
	osdGroups  map[int32]string
}

// GroupByBucketType groups OSDs by their ancestor of a CRUSH bucket type
// (for example "host", "shelf", "rack"; "osd" makes every OSD its own group).
// Shadow (device class) buckets are ignored. An OSD linked under two
// different buckets of that type is an error.
func GroupByBucketType(typeName string) Grouping { return Grouping{bucketType: typeName} }

// GroupByOSD uses a caller-supplied grouping, for example a physical shelf
// that holds the disks of several hosts. Every OSD that holds a PG of the
// pool must be assigned.
func GroupByOSD(groups map[int32]string) Grouping {
	c := make(map[int32]string, len(groups))
	for k, v := range groups {
		c[k] = v
	}
	return Grouping{osdGroups: c}
}

func (g Grouping) String() string {
	if g.osdGroups != nil {
		return "custom"
	}
	return "type " + g.bucketType
}

// ProtectOptions configure Protects.
type ProtectOptions struct {
	// Set is the set whose OSDs count as holding the PG; DefaultSet means
	// ActingSet (where the data is served from now).
	Set SetKind
	// DataShards overrides k, the number of shards needed to read the data
	// of an erasure-coded pool. 0: taken from the pool's erasure code profile
	// (plugins jerasure, isa and clay only); otherwise Protects refuses.
	DataShards int
}

// GroupImpact is the effect of losing one group.
type GroupImpact struct {
	Group string
	PGs   int // PGs with at least one OSD in the group
	// LoseAvailability: PGs that have at least min_size OSDs now and fewer
	// without this group.
	LoseAvailability []PGID
	// LoseData: PGs that have at least DataShards OSDs now and fewer without
	// this group (for replicated pools: no copy left).
	LoseData []PGID
}

// Protection is the result of Protects.
type Protection struct {
	Pool       int64
	Grouping   string
	Set        SetKind
	PGs        int
	MinSize    int
	DataShards int // k; 1 for replicated pools
	// MinDistinctGroups is the smallest number of distinct groups holding
	// a PG (over all PGs of the pool; PGs without OSDs count as 0).
	MinDistinctGroups int
	// LeastProtected lists the PGs held by MinDistinctGroups groups.
	LeastProtected []PGID
	// DistinctGroups maps a number of distinct groups to the number of PGs.
	DistinctGroups     map[int]int
	AlreadyUnavailable []PGID // fewer than min_size OSDs now
	AlreadyNoData      []PGID // fewer than DataShards OSDs now
	Groups             []GroupImpact
	Uncertain          int
	Approximate        bool
}

// Protects computes, from the actual placement of every PG of a pool, how
// many distinct groups hold each PG and which PGs lose availability or data
// if one group fails.
func (s *Snapshot) Protects(ctx context.Context, poolID int64, g Grouping, opts ProtectOptions) (*Protection, error) {
	kind := opts.Set
	if kind == DefaultSet {
		kind = ActingSet
	}
	r, err := s.poolResult(ctx, poolID)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	p := r.pool
	if kind == ActingSet && r.actingRefs > 0 {
		for ps, f := range r.flags {
			if f&pgFlagActingRefused != 0 {
				return nil, actingRefusal(p, uint32(ps))
			}
		}
	}
	k := 1
	if p.erasure() {
		if k, err = s.dataShards(p, opts.DataShards); err != nil {
			return nil, err
		}
	}
	groupOf, err := s.groupFunc(g)
	if err != nil {
		return nil, err
	}

	out := &Protection{
		Pool: p.id, Grouping: g.String(), Set: kind, PGs: int(r.n), MinSize: p.minSize, DataShards: k,
		MinDistinctGroups: -1, DistinctGroups: map[int]int{},
		Uncertain: r.uncertain, Approximate: r.approximate || len(s.approx) > 0,
	}
	groupIdx := map[string]int{}
	var impacts []GroupImpact
	ki := kind.index()
	type gc struct{ g, n int }
	var counts []gc
	for ps := range r.n {
		if ps%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		pg := PGID{Pool: p.id, PS: ps}
		set := r.set(ki, ps)
		counts = counts[:0]
		total := 0
		for _, o := range set {
			if o == NoOSD {
				continue
			}
			total++
			name, err := groupOf(o)
			if err != nil {
				return nil, err
			}
			gi, ok := groupIdx[name]
			if !ok {
				gi = len(impacts)
				groupIdx[name] = gi
				impacts = append(impacts, GroupImpact{Group: name})
			}
			found := false
			for j := range counts {
				if counts[j].g == gi {
					counts[j].n++
					found = true
					break
				}
			}
			if !found {
				counts = append(counts, gc{gi, 1})
			}
		}
		distinct := len(counts)
		out.DistinctGroups[distinct]++
		switch {
		case out.MinDistinctGroups < 0 || distinct < out.MinDistinctGroups:
			out.MinDistinctGroups = distinct
			out.LeastProtected = append(out.LeastProtected[:0], pg)
		case distinct == out.MinDistinctGroups:
			out.LeastProtected = append(out.LeastProtected, pg)
		}
		if total < p.minSize {
			out.AlreadyUnavailable = append(out.AlreadyUnavailable, pg)
		}
		if total < k {
			out.AlreadyNoData = append(out.AlreadyNoData, pg)
		}
		for _, c := range counts {
			im := &impacts[c.g]
			im.PGs++
			left := total - c.n
			if total >= p.minSize && left < p.minSize {
				im.LoseAvailability = append(im.LoseAvailability, pg)
			}
			if total >= k && left < k {
				im.LoseData = append(im.LoseData, pg)
			}
		}
	}
	if out.MinDistinctGroups < 0 {
		out.MinDistinctGroups = 0
	}
	sort.Slice(impacts, func(i, j int) bool { return impacts[i].Group < impacts[j].Group })
	out.Groups = impacts
	return out, nil
}

// dataShards returns k for an erasure-coded pool.
func (s *Snapshot) dataShards(p *pool, override int) (int, error) {
	refuse := func(format string, args ...any) (int, error) {
		e := unsupported(ReasonDataShards, format, args...)
		e.Pool = p.id
		return 0, e
	}
	if override > 0 {
		if override > p.size {
			return refuse("DataShards %d exceeds pool size %d", override, p.size)
		}
		return override, nil
	}
	raw, ok := s.osd.ecProfiles[p.ecProfile]
	if !ok || p.ecProfile == "" {
		return refuse("pool %q: erasure code profile %q not in the osd dump; pass DataShards", p.name, p.ecProfile)
	}
	var prof map[string]any
	if err := json.Unmarshal(raw, &prof); err != nil {
		return refuse("pool %q: erasure code profile %q is not an object", p.name, p.ecProfile)
	}
	num := func(key string) (int, bool) {
		switch v := prof[key].(type) {
		case string:
			n, err := strconv.Atoi(v)
			return n, err == nil
		case float64:
			return int(v), v == float64(int(v))
		}
		return 0, false
	}
	plugin, _ := prof["plugin"].(string)
	switch plugin {
	case "jerasure", "isa", "clay":
	default:
		return refuse("pool %q: plugin %q is not known to recover from any k shards; pass DataShards", p.name, plugin)
	}
	kk, ok1 := num("k")
	mm, ok2 := num("m")
	if !ok1 || !ok2 || kk < 1 || mm < 0 || kk+mm != p.size {
		return refuse("pool %q: profile k=%v m=%v does not match size %d", p.name, prof["k"], prof["m"], p.size)
	}
	return kk, nil
}

func (s *Snapshot) groupFunc(g Grouping) (func(int32) (string, error), error) {
	if g.osdGroups != nil {
		return func(o int32) (string, error) {
			name, ok := g.osdGroups[o]
			if !ok {
				return "", fmt.Errorf("%w: osd.%d is not assigned to a group", ErrNotFound, o)
			}
			return name, nil
		}, nil
	}
	m := s.crush
	t, ok := m.typeByName[g.bucketType]
	if !ok {
		return nil, fmt.Errorf("%w: bucket type %q", ErrNotFound, g.bucketType)
	}
	if t == 0 {
		return func(o int32) (string, error) { return "osd." + strconv.Itoa(int(o)), nil }, nil
	}
	owner := map[int32]string{}
	conflict := map[int32]string{}
	for _, b := range m.buckets {
		if b == nil || b.typ != t || isShadow(b) {
			continue
		}
		// devices below b through non-shadow buckets
		seen := map[int32]bool{}
		stack := []int32{b.id}
		for len(stack) > 0 {
			id := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[id] {
				continue
			}
			seen[id] = true
			for _, it := range m.bucket(id).items {
				if it >= 0 {
					if prev, ok := owner[it]; ok && prev != b.name {
						conflict[it] = prev + ", " + b.name
					}
					owner[it] = b.name
				} else if c := m.bucket(it); c != nil && !isShadow(c) {
					stack = append(stack, it)
				}
			}
		}
	}
	return func(o int32) (string, error) {
		if c, ok := conflict[o]; ok {
			return "", unsupported(ReasonInvalidMap, "osd.%d is below several buckets of type %q (%s)", o, g.bucketType, c)
		}
		name, ok := owner[o]
		if !ok {
			return "", fmt.Errorf("%w: osd.%d has no ancestor of type %q", ErrNotFound, o, g.bucketType)
		}
		return name, nil
	}, nil
}

// OSDsUnder returns the devices below a bucket (non-shadow path), sorted.
// Use it with MarkDown/MarkOut to simulate the failure of a host or shelf.
func (s *Snapshot) OSDsUnder(bucketID int32) ([]int32, error) {
	m := s.crush
	if m.bucket(bucketID) == nil {
		return nil, fmt.Errorf("%w: bucket %d", ErrNotFound, bucketID)
	}
	set := map[int32]bool{}
	seen := map[int32]bool{}
	stack := []int32{bucketID}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		for _, it := range m.bucket(id).items {
			if it >= 0 {
				set[it] = true
			} else if c := m.bucket(it); c != nil {
				stack = append(stack, it)
			}
		}
	}
	out := make([]int32, 0, len(set))
	for o := range set {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}
