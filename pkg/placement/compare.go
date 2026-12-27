package placement

import (
	"context"
	"sort"
)

// SetKind selects which set of a PG an analysis uses.
type SetKind int

const (
	// DefaultSet is UpSet for Compare and ActingSet for Protects.
	DefaultSet SetKind = iota
	// UpSet is where CRUSH, upmap and primary affinity place the PG.
	UpSet
	// ActingSet is the set that serves I/O now (pg_temp applied).
	ActingSet
)

func (k SetKind) String() string {
	switch k {
	case UpSet:
		return "up"
	case ActingSet:
		return "acting"
	}
	return "default"
}

func (k SetKind) index() int {
	if k == ActingSet {
		return 2
	}
	return 1
}

// CompareOptions configure Compare.
type CompareOptions struct {
	// Set is the set to compare; DefaultSet means UpSet.
	Set SetKind
	// ShardBytes gives, per PG, the bytes one OSD stores for one replica or
	// shard of that PG (for an erasure-coded pool: the PG's bytes divided by
	// k). PGs without an entry are counted in PGsWithoutSize.
	ShardBytes map[PGID]uint64
	// Pools restricts the comparison; nil means every pool of either snapshot.
	Pools []int64
}

// PGMove describes one PG whose set gains OSDs that must receive data.
type PGMove struct {
	PG          PGID
	Before      []int32
	After       []int32
	ShardsMoved int
	Bytes       uint64 // ShardsMoved * ShardBytes[PG]; 0 if unknown
	SizeKnown   bool
}

// PGShortfall is a PG whose set in the second snapshot holds fewer OSDs than
// a threshold (size or min_size of the pool in the second snapshot).
type PGShortfall struct {
	PG     PGID
	Before int // OSDs in the set in the first snapshot
	After  int // OSDs in the set in the second snapshot
	// Newly: the PG met the threshold in the first snapshot.
	Newly bool
}

// PoolComparison is the result for one pool.
type PoolComparison struct {
	Pool int64
	Name string
	// Err is set when the pool cannot be compared (refused in either
	// snapshot, different pg_num or type, only present in one snapshot);
	// the other fields are then zero.
	Err            error
	PGs            int
	PGsMoved       int
	ShardsMoved    int
	BytesMoved     uint64
	PGsWithoutSize int // moved PGs without ShardBytes entry
	Moved          []PGMove
	BelowSize      []PGShortfall
	BelowMinSize   []PGShortfall
	Uncertain      int // PGs whose result depends on an assumed reweight
	Approximate    bool
}

// CompareTotals sums the comparable pools.
type CompareTotals struct {
	PGs               int
	PGsMoved          int
	ShardsMoved       int
	BytesMoved        uint64
	PGsWithoutSize    int
	BelowSize         int
	NewlyBelowSize    int
	BelowMinSize      int
	NewlyBelowMinSize int
	Uncertain         int
	RefusedPools      int
}

// Comparison is the result of Compare.
type Comparison struct {
	Set         SetKind
	Pools       []PoolComparison // by pool id
	Total       CompareTotals
	Approximate bool
}

// Compare reports, per pool and in total, which PGs and shards move between
// snapshot a and snapshot b, the bytes that move, and the PGs whose set in b
// is below size or min_size.
//
// A shard moves when an OSD in b's set must receive data it does not have
// in a's set: for replicated pools every OSD of b not in a; for erasure-coded
// pools every position whose OSD differs (holes in b are not moves; they
// appear in BelowSize).
func Compare(ctx context.Context, a, b *Snapshot, opts CompareOptions) (*Comparison, error) {
	if a.key.FSID != b.key.FSID {
		return nil, unsupported(ReasonIncomparable, "snapshots of different clusters (%s, %s)", a.key.FSID, b.key.FSID)
	}
	kind := opts.Set
	if kind == DefaultSet {
		kind = UpSet
	}
	ids := opts.Pools
	if ids == nil {
		seen := map[int64]bool{}
		for _, p := range a.pools {
			seen[p.id] = true
		}
		for _, p := range b.pools {
			seen[p.id] = true
		}
		for id := range seen {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	}
	out := &Comparison{Set: kind}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pc, err := comparePool(ctx, a, b, id, kind, opts.ShardBytes)
		if err != nil {
			return nil, err
		}
		t := &out.Total
		if pc.Err != nil {
			t.RefusedPools++
		} else {
			t.PGs += pc.PGs
			t.PGsMoved += pc.PGsMoved
			t.ShardsMoved += pc.ShardsMoved
			t.BytesMoved += pc.BytesMoved
			t.PGsWithoutSize += pc.PGsWithoutSize
			t.BelowSize += len(pc.BelowSize)
			t.BelowMinSize += len(pc.BelowMinSize)
			for _, s := range pc.BelowSize {
				if s.Newly {
					t.NewlyBelowSize++
				}
			}
			for _, s := range pc.BelowMinSize {
				if s.Newly {
					t.NewlyBelowMinSize++
				}
			}
			t.Uncertain += pc.Uncertain
			out.Approximate = out.Approximate || pc.Approximate
		}
		out.Pools = append(out.Pools, pc)
	}
	return out, nil
}

// poolPair returns the results of both snapshots or a per-pool refusal.
// Context errors are returned as err.
func poolPair(ctx context.Context, a, b *Snapshot, id int64) (ra, rb *poolResult, refusal, err error) {
	pa, errA := a.pool(id)
	pb, errB := b.pool(id)
	if errA != nil && errB != nil {
		return nil, nil, nil, errA
	}
	if errA != nil || errB != nil {
		which := "first"
		if errA != nil {
			which = "second"
		}
		e := unsupported(ReasonIncomparable, "pool exists only in the %s snapshot", which)
		e.Pool = id
		return nil, nil, e, nil
	}
	if pa.pgNum != pb.pgNum || pa.typ != pb.typ {
		e := unsupported(ReasonIncomparable, "pg_num or type differs (%d/%d, %d/%d)", pa.pgNum, pb.pgNum, pa.typ, pb.typ)
		e.Pool = id
		return nil, nil, e, nil
	}
	if ra, err = a.poolResult(ctx, id); err != nil {
		return nil, nil, nil, err
	}
	if rb, err = b.poolResult(ctx, id); err != nil {
		return nil, nil, nil, err
	}
	if ra.err != nil {
		return nil, nil, ra.err, nil
	}
	if rb.err != nil {
		return nil, nil, rb.err, nil
	}
	return ra, rb, nil, nil
}

func countReal(l []int32) int {
	n := 0
	for _, o := range l {
		if o != NoOSD {
			n++
		}
	}
	return n
}

func comparePool(ctx context.Context, a, b *Snapshot, id int64, kind SetKind, sizes map[PGID]uint64) (PoolComparison, error) {
	pc := PoolComparison{Pool: id}
	if p, err := b.pool(id); err == nil {
		pc.Name = p.name
	} else if p, err := a.pool(id); err == nil {
		pc.Name = p.name
	}
	ra, rb, refusal, err := poolPair(ctx, a, b, id)
	if err != nil {
		return pc, err
	}
	if refusal != nil {
		pc.Err = refusal
		return pc, nil
	}
	if kind == ActingSet && (ra.actingRefs > 0 || rb.actingRefs > 0) {
		r := ra
		if r.actingRefs == 0 {
			r = rb
		}
		for ps, f := range r.flags {
			if f&pgFlagActingRefused != 0 {
				pc.Err = actingRefusal(r.pool, uint32(ps))
				return pc, nil
			}
		}
	}
	pa, pb := ra.pool, rb.pool
	erasure := pb.erasure()
	ki := kind.index()
	pc.PGs = int(ra.n)
	pc.Approximate = ra.approximate || rb.approximate || len(a.approx) > 0 || len(b.approx) > 0
	for ps := range ra.n {
		if ps%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return pc, err
			}
		}
		before, after := ra.set(ki, ps), rb.set(ki, ps)
		if ra.flags[ps]&pgFlagUncertain != 0 || rb.flags[ps]&pgFlagUncertain != 0 {
			pc.Uncertain++
		}
		moved := 0
		if erasure {
			for i, o := range after {
				if o != NoOSD && (i >= len(before) || before[i] != o) {
					moved++
				}
			}
		} else {
			for _, o := range after {
				if o != NoOSD && !contains(before, o) {
					moved++
				}
			}
		}
		pg := PGID{Pool: id, PS: ps}
		if moved > 0 {
			mv := PGMove{
				PG: pg, Before: append([]int32{}, before...), After: append([]int32{}, after...),
				ShardsMoved: moved,
			}
			if sz, ok := sizes[pg]; ok {
				mv.SizeKnown = true
				mv.Bytes = sz * uint64(moved)
				pc.BytesMoved += mv.Bytes
			} else {
				pc.PGsWithoutSize++
			}
			pc.PGsMoved++
			pc.ShardsMoved += moved
			pc.Moved = append(pc.Moved, mv)
		}
		nb, na := countReal(before), countReal(after)
		if na < pb.size {
			pc.BelowSize = append(pc.BelowSize, PGShortfall{PG: pg, Before: nb, After: na, Newly: nb >= pa.size})
		}
		if na < pb.minSize {
			pc.BelowMinSize = append(pc.BelowMinSize, PGShortfall{PG: pg, Before: nb, After: na, Newly: nb >= pa.minSize})
		}
	}
	return pc, nil
}
