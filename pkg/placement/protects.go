package placement

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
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

// FailureMode says what happens to the OSDs of the group that fails.
type FailureMode int

const (
	// Outage: the group is down (power, network, maintenance); its copies
	// come back with it. PGs left without enough reachable copies are "no
	// copy reachable", not lost.
	Outage FailureMode = 1
	// PermanentLoss: the group is destroyed; its copies are gone. PGs left
	// without enough copies are lost.
	PermanentLoss FailureMode = 2
)

func (m FailureMode) String() string {
	switch m {
	case Outage:
		return "outage"
	case PermanentLoss:
		return "permanent loss"
	}
	return fmt.Sprintf("FailureMode(%d)", int(m))
}

// PGStatus is the state of one PG as the cluster reports it (for example a
// row of `ceph pg dump pgs_brief`).
type PGStatus struct {
	// State such as "active+clean" or "active+undersized+degraded".
	State string
	// Acting is the acting set the cluster reports; nil when not known. When
	// set, a PG whose computed acting set differs is reported uncertain.
	Acting []int32
	// Up is the up set the cluster reports; nil when not known. Only
	// ConfirmAssumedReweights reads it.
	Up []int32
}

// ProtectOptions configure Protects.
type ProtectOptions struct {
	// Mode is required.
	Mode FailureMode
	// PGStates are the cluster's PG states. Only PGs reported clean (every
	// acting member holds a complete copy) count as protected; all others,
	// and every PG when PGStates is nil, are reported in
	// Protection.Uncertain.
	PGStates map[PGID]PGStatus
	// DataShards overrides k, the number of shards needed to read the data
	// of an erasure-coded pool. 0: taken from the pool's erasure code profile
	// (plugins jerasure, isa and clay only); otherwise Protects refuses.
	DataShards int
}

// GroupImpact is the effect of the failure of one group on the clean PGs.
type GroupImpact struct {
	Group string
	PGs   int // clean PGs with at least one OSD in the group
	// Unavailable: clean PGs with at least min_size OSDs now and fewer
	// without this group (I/O stops). Nil when Protection.AvailabilityErr
	// is set.
	Unavailable []PGID
	// NoCopyReachable (Mode Outage): clean PGs with at least DataShards OSDs
	// now and fewer reachable without this group. The data returns with the
	// group.
	NoCopyReachable []PGID
	// Lost (Mode PermanentLoss): clean PGs with at least DataShards OSDs now
	// and fewer without this group.
	Lost []PGID
	// UncertainPGs: PGs that are not known clean and have an OSD in the
	// group.
	UncertainPGs int
}

// PGUncertainty names a PG that Protects cannot count as protected.
type PGUncertainty struct {
	PG     PGID
	Reason string
}

// Protection is the result of Protects. It is computed from the acting set
// of every PG.
type Protection struct {
	Pool       int64
	Grouping   string
	Mode       FailureMode
	PGs        int
	MinSize    int
	DataShards int // k; 1 for replicated pools
	// CleanPGs are the PGs counted as protected (state clean and, when the
	// caller gave one, the same acting set).
	CleanPGs int
	// Uncertain lists the other PGs with the reason.
	Uncertain []PGUncertainty
	// MinDistinctGroups is the smallest number of distinct groups holding a
	// clean PG (0 when there is none).
	MinDistinctGroups int
	// LeastProtected lists the clean PGs held by MinDistinctGroups groups.
	LeastProtected []PGID
	// DistinctGroups maps a number of distinct groups to the number of clean
	// PGs.
	DistinctGroups map[int]int
	// AlreadyUnavailable: PGs (any state) whose acting set holds fewer than
	// min_size copies (distinct OSDs) or chunks (positions with an OSD) now.
	// Nil when AvailabilityErr is set.
	AlreadyUnavailable []PGID
	// AlreadyNoCopyReachable: PGs whose acting set holds fewer than
	// DataShards copies or chunks now.
	AlreadyNoCopyReachable []PGID
	Groups                 []GroupImpact
	// AvailabilityErr (ReasonStretchPool) is set for stretch pools; the
	// availability fields are then not computed.
	AvailabilityErr    error
	AssumedReweightPGs int
	Approximate        bool
	Unverified         bool
}

// cleanState reports whether a PG state guarantees that every acting member
// holds a complete copy.
func cleanState(state string) (bool, string) {
	var active, clean bool
	for tok := range strings.SplitSeq(state, "+") {
		switch tok {
		case "active":
			active = true
		case "clean":
			clean = true
		case "stale", "degraded", "undersized", "inconsistent", "incomplete", "down", "peering",
			"unknown", "recovering", "recovery_wait", "recovery_unfound", "recovery_toofull",
			"backfilling", "backfill_wait", "backfill_unfound", "backfill_toofull", "repair",
			"failed_repair", "creating", "inactive":
			return false, "state " + state
		}
	}
	if !active || !clean {
		return false, "state " + state
	}
	return true, ""
}

// Protects computes, from the acting set of every PG of a pool, how many
// distinct groups hold each clean PG and which clean PGs become unavailable,
// unreachable (Outage) or lost (PermanentLoss) if one group fails.
func (s *Snapshot) Protects(ctx context.Context, poolID int64, g Grouping, opts ProtectOptions) (*Protection, error) {
	if opts.Mode != Outage && opts.Mode != PermanentLoss {
		return nil, fmt.Errorf("placement: ProtectOptions.Mode %d is not Outage or PermanentLoss", opts.Mode)
	}
	r, err := s.poolResult(ctx, poolID)
	if err != nil {
		return nil, err
	}
	if r.err != nil {
		return nil, r.err
	}
	p := r.pool
	if e := firstActingRefused(r); e != nil {
		return nil, e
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
		Pool: p.id, Grouping: g.String(), Mode: opts.Mode, PGs: int(r.n), MinSize: p.minSize, DataShards: k,
		DistinctGroups: map[int]int{}, AssumedReweightPGs: r.assumedRW,
		Approximate: r.approximate || s.poolApprox(p.id), Unverified: s.unverified,
	}
	availability := true
	if p.stretch || s.osd.stretchMode {
		e := unsupported(ReasonStretchPool, "pool %q is a stretch pool; availability depends on peering rules that are not modelled", p.name)
		e.Pool = p.id
		out.AvailabilityErr = e
		availability = false
	}
	minDistinct := -1
	groupIdx := map[string]int{}
	var impacts []GroupImpact
	type gc struct{ g, n int }
	var counts []gc
	erasure := p.erasure()
	for ps := range r.n {
		if ps%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		pg := PGID{Pool: p.id, PS: ps}
		set := r.set(2, ps)
		counts = counts[:0]
		total := 0
		for i, o := range set {
			// Erasure-coded: every position is a different chunk, even when
			// one OSD holds two positions. Replicated: a repeated OSD is one
			// copy.
			if o == NoOSD || !erasure && contains(set[:i], o) {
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
		if availability && total < p.minSize {
			out.AlreadyUnavailable = append(out.AlreadyUnavailable, pg)
		}
		if total < k {
			out.AlreadyNoCopyReachable = append(out.AlreadyNoCopyReachable, pg)
		}
		clean, why := false, "no state reported"
		if st, ok := opts.PGStates[pg]; ok {
			clean, why = cleanState(st.State)
			if clean && st.Acting != nil && !slices.Equal(st.Acting, set) {
				clean, why = false, "acting set reported by the cluster differs from the computed one"
			}
		}
		if !clean {
			out.Uncertain = append(out.Uncertain, PGUncertainty{PG: pg, Reason: why})
			for _, c := range counts {
				impacts[c.g].UncertainPGs++
			}
			continue
		}
		out.CleanPGs++
		distinct := len(counts)
		out.DistinctGroups[distinct]++
		switch {
		case minDistinct < 0 || distinct < minDistinct:
			minDistinct = distinct
			out.LeastProtected = append(out.LeastProtected[:0], pg)
		case distinct == minDistinct:
			out.LeastProtected = append(out.LeastProtected, pg)
		}
		for _, c := range counts {
			im := &impacts[c.g]
			im.PGs++
			left := total - c.n
			if availability && total >= p.minSize && left < p.minSize {
				im.Unavailable = append(im.Unavailable, pg)
			}
			if total >= k && left < k {
				if opts.Mode == Outage {
					im.NoCopyReachable = append(im.NoCopyReachable, pg)
				} else {
					im.Lost = append(im.Lost, pg)
				}
			}
		}
	}
	out.MinDistinctGroups = max(minDistinct, 0)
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
