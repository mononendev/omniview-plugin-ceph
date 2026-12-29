package placement

import (
	"context"
	"sort"
)

// CompareOptions configure Compare.
type CompareOptions struct {
	// ShardBytes gives, per PG, the bytes one OSD stores for one replica or
	// shard of that PG (for an erasure-coded pool: the PG's bytes divided by
	// k). Moved PGs without an entry are counted in PGsWithoutSize.
	ShardBytes map[PGID]uint64
	// Pools restricts the comparison; nil means every pool of either snapshot.
	Pools []int64
}

// PGMove describes one PG whose target set holds OSDs that must receive
// data.
type PGMove struct {
	PG PGID
	// Source is the acting set in the first snapshot: the OSDs that serve
	// the data now and are the source of the copy.
	Source []int32
	// Target is the up set in the second snapshot: where the data ends up.
	Target      []int32
	ShardsMoved int
	Bytes       uint64 // ShardsMoved * ShardBytes[PG]; 0 if unknown
	SizeKnown   bool
}

// PGShortfall is a PG whose target set (up set in the second snapshot)
// holds fewer copies or chunks than a threshold (size or min_size of the pool
// in the second snapshot).
type PGShortfall struct {
	PG PGID
	// Before and After count copies (distinct OSDs, replicated) or chunks
	// (positions with an OSD, erasure-coded) in the acting set of the first
	// snapshot and the up set of the second.
	Before int
	After  int
	// Newly: the PG met the threshold in the first snapshot.
	Newly bool
}

// PoolComparison is the result for one pool.
type PoolComparison struct {
	Pool int64
	Name string
	// Err is set when the pool cannot be compared (refused in either
	// snapshot, different pg_num or type, only present in one snapshot, R7);
	// the other fields are then zero.
	Err         error
	PGs         int
	PGsMoved    int
	ShardsMoved int
	// ShardsPendingBefore counts the shards that already had to move in the
	// first snapshot (its up set holds OSDs not in its acting set: backfill
	// in progress). They are included in ShardsMoved when the second
	// snapshot still places them there.
	ShardsPendingBefore int
	BytesMoved          uint64
	PGsWithoutSize      int // moved PGs without ShardBytes entry
	Moved               []PGMove
	BelowSize           []PGShortfall
	// BelowMinSize is nil and MinSizeErr set (ReasonStretchPool) for stretch
	// pools, whose availability does not follow min_size alone.
	BelowMinSize       []PGShortfall
	MinSizeErr         error
	AssumedReweightPGs int // PGs that read an assumed reweight (either snapshot)
	Approximate        bool
	Unverified         bool
}

// CompareTotals sums the comparable pools.
type CompareTotals struct {
	PGs                 int
	PGsMoved            int
	ShardsMoved         int
	ShardsPendingBefore int
	BytesMoved          uint64
	PGsWithoutSize      int
	BelowSize           int
	NewlyBelowSize      int
	BelowMinSize        int
	NewlyBelowMinSize   int
	AssumedReweightPGs  int
	RefusedPools        int
}

// Comparison is the result of Compare.
type Comparison struct {
	Pools       []PoolComparison // by pool id
	Total       CompareTotals
	Approximate bool
	// Unverified: either snapshot had no osd tree.
	Unverified bool
}

// Compare reports, per pool and in total, which PGs and shards move from
// snapshot a to snapshot b, the bytes that move, and the PGs whose target
// set in b is below size or min_size.
//
// Data moves from where it is served now (a's acting set) to where it will
// be (b's up set). A shard moves when an OSD of b's up set does not hold it
// in a's acting set: for replicated pools every OSD of b's up set not in a's
// acting set; for erasure-coded pools every position whose OSD differs
// (holes in b are not moves; they appear in BelowSize).
func Compare(ctx context.Context, a, b *Snapshot, opts CompareOptions) (*Comparison, error) {
	if a.key.FSID != b.key.FSID {
		return nil, unsupported(ReasonIncomparable, "snapshots of different clusters (%s, %s)", a.key.FSID, b.key.FSID)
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
	out := &Comparison{Unverified: a.unverified || b.unverified}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pc, err := comparePool(ctx, a, b, id, opts.ShardBytes)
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
			t.ShardsPendingBefore += pc.ShardsPendingBefore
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
			t.AssumedReweightPGs += pc.AssumedReweightPGs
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

// countHolders counts what a set holds: for erasure-coded pools every
// position is a different chunk, so positions with an OSD are counted (an
// OSD may hold two positions); for replicated pools an OSD repeated in the
// set is one copy.
func countHolders(l []int32, erasure bool) int {
	if erasure {
		return countReal(l)
	}
	return countDistinct(l)
}

// countDistinct counts the distinct OSDs of a set (holes excluded). Sets
// are short; a quadratic scan avoids allocation.
func countDistinct(l []int32) int {
	n := 0
	for i, o := range l {
		if o == NoOSD {
			continue
		}
		dup := false
		for _, p := range l[:i] {
			if p == o {
				dup = true
				break
			}
		}
		if !dup {
			n++
		}
	}
	return n
}

// shardsMissing counts the shards of target that source does not hold.
func shardsMissing(source, target []int32, erasure bool) int {
	moved := 0
	if erasure {
		for i, o := range target {
			if o != NoOSD && (i >= len(source) || source[i] != o) {
				moved++
			}
		}
		return moved
	}
	for i, o := range target {
		if o != NoOSD && !contains(source, o) && !contains(target[:i], o) {
			moved++
		}
	}
	return moved
}

// firstActingRefused returns the R7 refusal of the first PG whose acting
// set is refused, or nil.
func firstActingRefused(r *poolResult) error {
	if r.actingRefs == 0 {
		return nil
	}
	for ps, f := range r.flags {
		if f&pgFlagActingRefused != 0 {
			return actingRefusal(r.pool, uint32(ps))
		}
	}
	return nil
}

func comparePool(ctx context.Context, a, b *Snapshot, id int64, sizes map[PGID]uint64) (PoolComparison, error) {
	pc := PoolComparison{Pool: id, Unverified: a.unverified || b.unverified}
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
	// The source is a's acting set: refused acting sets (R7) refuse the pool.
	if e := firstActingRefused(ra); e != nil {
		pc.Err = e
		return pc, nil
	}
	pa, pb := ra.pool, rb.pool
	erasure := pb.erasure()
	stretch := pa.stretch || pb.stretch || a.osd.stretchMode || b.osd.stretchMode
	if stretch {
		e := unsupported(ReasonStretchPool, "pool %q is a stretch pool; availability does not follow min_size", pb.name)
		e.Pool = id
		pc.MinSizeErr = e
	}
	pc.PGs = int(ra.n)
	pc.Approximate = ra.approximate || rb.approximate || a.poolApprox(id) || b.poolApprox(id)
	for ps := range ra.n {
		if ps%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return pc, err
			}
		}
		source, target := ra.set(2, ps), rb.set(1, ps)
		if ra.flags[ps]&pgFlagAssumedRW != 0 || rb.flags[ps]&pgFlagAssumedRW != 0 {
			pc.AssumedReweightPGs++
		}
		pc.ShardsPendingBefore += shardsMissing(source, ra.set(1, ps), erasure)
		moved := shardsMissing(source, target, erasure)
		pg := PGID{Pool: id, PS: ps}
		if moved > 0 {
			mv := PGMove{
				PG: pg, Source: append([]int32{}, source...), Target: append([]int32{}, target...),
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
		nb, na := countHolders(source, erasure), countHolders(target, erasure)
		if na < pb.size {
			pc.BelowSize = append(pc.BelowSize, PGShortfall{PG: pg, Before: nb, After: na, Newly: nb >= pa.size})
		}
		if !stretch && na < pb.minSize {
			pc.BelowMinSize = append(pc.BelowMinSize, PGShortfall{PG: pg, Before: nb, After: na, Newly: nb >= pa.minSize})
		}
	}
	return pc, nil
}
