package placement

import (
	"context"
	"errors"
	"slices"
)

// AssumedPath says where an assumed reweight was read.
type AssumedPath string

const (
	// PathCRUSH: CRUSH selected the OSD and tested whether it is out.
	PathCRUSH AssumedPath = "crush"
	// PathUpmap: the OSD is a target of pg_upmap or pg_upmap_items, or the
	// requested primary of pg_upmap_primaries, and the entry is skipped when
	// the OSD is out.
	PathUpmap AssumedPath = "upmap"
	// PathUpmapCleanup: the upmap cleanup after a derived change tested
	// whether the OSD is out (SPEC.md 18.3 checks 5 and 7).
	PathUpmapCleanup AssumedPath = "upmap-cleanup"
)

// AssumedRead names an OSD whose reweight was unknown and assumed 0 (it does
// not exist and is not in the osd tree, or no tree was given), and where the
// assumption decided something.
type AssumedRead struct {
	OSD  int32
	Path AssumedPath
}

// pgEntries are the upmap entries of one PG.
type pgEntries struct {
	upmap    []int32
	hasUpmap bool
	items    [][2]int32
	hasItems bool
	prim     int32
	hasPrim  bool
}

func (s *Snapshot) entries(pg PGID) pgEntries {
	var e pgEntries
	e.upmap, e.hasUpmap = s.upmap[pg]
	e.items, e.hasItems = s.upmapItems[pg]
	e.prim, e.hasPrim = s.upmapPrimaries[pg]
	return e
}

func (e pgEntries) equal(o pgEntries) bool {
	return e.hasUpmap == o.hasUpmap && slices.Equal(e.upmap, o.upmap) &&
		e.hasItems == o.hasItems && slices.Equal(e.items, o.items) &&
		e.hasPrim == o.hasPrim && (!e.hasPrim || e.prim == o.prim)
}

// ConfirmReport is the result of ConfirmAssumedReweights.
type ConfirmReport struct {
	// Confirmed: the reported PG sets show that the OSD's reweight is 0.
	Confirmed []int32
	// Contradicted: a PG that depends on the OSD is reported with another
	// set than computed; the assumption (or the snapshot) is wrong.
	Contradicted []int32
	// Unconfirmed: no reported PG decides the value (not reported, only
	// PGs that depend on several assumed OSDs, or a CRUSH read whose partial
	// values a single observation cannot rule out).
	Unconfirmed []int32
}

// ConfirmAssumedReweights checks the assumed reweights (0) against the PG
// sets the cluster reports (for example `ceph pg dump pgs_brief` of the same
// epoch; PGStatus.Acting is required, PGStatus.Up is compared when given).
// An OSD is confirmed when at least one PG depends on it alone through an
// upmap test (a zero/non-zero decision), every such PG is reported with
// exactly the computed sets, and no PG that depends on it is reported
// differently: with any non-zero reweight those PGs would have other sets.
// The returned snapshot treats confirmed OSDs as known (reweight 0); its
// results no longer depend on them. The receiver is not changed.
func (s *Snapshot) ConfirmAssumedReweights(ctx context.Context, observed map[PGID]PGStatus) (*Snapshot, ConfirmReport, error) {
	var rep ConfirmReport
	if s.rwUnknown == nil {
		return s, rep, nil
	}
	evidence := map[int32]int{}
	contradicted := map[int32]bool{}
	blocked := map[int32]bool{} // read via CRUSH: not confirmable
	seen := map[int32]bool{}
	for _, p := range s.pools {
		r, err := s.poolResult(ctx, p.id)
		if err != nil {
			return nil, rep, err
		}
		if r.err != nil {
			continue
		}
		for ps, reads := range r.depends {
			osds := map[int32]bool{}
			crush := false
			for _, a := range reads {
				osds[a.OSD] = true
				seen[a.OSD] = true
				if a.Path == PathCRUSH {
					crush = true
					blocked[a.OSD] = true
				}
			}
			st, ok := observed[PGID{p.id, ps}]
			if !ok || st.Acting == nil {
				continue
			}
			match := slices.Equal(st.Acting, r.set(2, ps)) && (st.Up == nil || slices.Equal(st.Up, r.set(1, ps)))
			if !match {
				for o := range osds {
					contradicted[o] = true
				}
				continue
			}
			if len(osds) == 1 && !crush {
				for o := range osds {
					evidence[o]++
				}
			}
		}
	}
	n := *s
	unknown := slices.Clone(s.rwUnknown)
	for o := range seen {
		switch {
		case contradicted[o]:
			rep.Contradicted = append(rep.Contradicted, o)
		case evidence[o] > 0 && !blocked[o]:
			rep.Confirmed = append(rep.Confirmed, o)
			unknown[o] = false
		default:
			rep.Unconfirmed = append(rep.Unconfirmed, o)
		}
	}
	slices.Sort(rep.Confirmed)
	slices.Sort(rep.Contradicted)
	slices.Sort(rep.Unconfirmed)
	if len(rep.Confirmed) == 0 {
		return s, rep, nil
	}
	if !slices.Contains(unknown, true) {
		unknown = nil
	}
	n.rwUnknown = unknown
	n.slots = make([]*poolSlot, len(n.pools))
	for i := range n.slots {
		n.slots[i] = newSlot()
	}
	return &n, rep, nil
}

// LeftoverUpmap is an upmap entry that names an OSD that does not exist.
// Ceph keeps such entries (SPEC.md 18.5: existence is not checked).
type LeftoverUpmap struct {
	PG PGID
	// Table is "pg_upmap", "pg_upmap_items" or "pg_upmap_primaries".
	Table string
	// OSDs are the named OSDs that do not exist.
	OSDs []int32
	// Effect says whether removing the entry would change the PG's raw, up
	// or acting set or a primary. Leftovers usually have none: a target that
	// is out (reweight 0) makes the entry or pair be skipped. EffectUnknown
	// means the engine could not compute it (EffectErr says why); never
	// treat it as "no effect".
	Effect    Effect
	EffectErr error
	// AssumedReweight: the answer depends on an assumed reweight.
	AssumedReweight bool
}

// Effect is the effect of removing an upmap entry.
type Effect int

const (
	// EffectUnknown: not computed (for example the pool is refused or the
	// work limit was reached); see LeftoverUpmap.EffectErr.
	EffectUnknown Effect = iota
	// EffectNone: removing the entry changes nothing (the PG does not exist,
	// or its sets and primaries stay the same).
	EffectNone
	// EffectPresent: removing the entry changes the PG's placement.
	EffectPresent
)

func (e Effect) String() string {
	switch e {
	case EffectNone:
		return "none"
	case EffectPresent:
		return "present"
	}
	return "unknown"
}

// UpmapEntry is the whole entry of an upmap table for a PG, flattened: the OSDs of pg_upmap, the from and to pairs of
// pg_upmap_items, the primary of pg_upmap_primaries. ok is false when the table has none for the PG.
func (s *Snapshot) UpmapEntry(pg PGID, table string) (osds []int32, ok bool) {
	switch table {
	case "pg_upmap":
		l, ok := s.upmap[pg]
		return slices.Clone(l), ok
	case "pg_upmap_items":
		pairs, ok := s.upmapItems[pg]
		for _, p := range pairs {
			osds = append(osds, p[0], p[1])
		}
		return osds, ok
	case "pg_upmap_primaries":
		q, ok := s.upmapPrimaries[pg]
		if !ok {
			return nil, false
		}
		return []int32{q}, true
	}
	return nil, false
}

// LeftoverUpmaps lists the upmap entries that name OSDs that do not exist,
// in PG and table order. An entry whose effect cannot be computed (refused
// pool, work limit) is listed with EffectUnknown and the reason in
// EffectErr; the call itself fails only when ctx ends.
func (s *Snapshot) LeftoverUpmaps(ctx context.Context) ([]LeftoverUpmap, error) {
	var out []LeftoverUpmap
	gone := func(o int32) bool { return o != NoOSD && !s.existsOSD(o) }
	add := func(pg PGID, table string, osds []int32) {
		if len(osds) > 0 {
			out = append(out, LeftoverUpmap{PG: pg, Table: table, OSDs: osds})
		}
	}
	for pg, l := range s.upmap {
		var osds []int32
		for _, o := range l {
			if gone(o) && !slices.Contains(osds, o) {
				osds = append(osds, o)
			}
		}
		add(pg, "pg_upmap", osds)
	}
	for pg, pairs := range s.upmapItems {
		var osds []int32
		for _, pr := range pairs {
			for _, o := range pr {
				if gone(o) && !slices.Contains(osds, o) {
					osds = append(osds, o)
				}
			}
		}
		add(pg, "pg_upmap_items", osds)
	}
	for pg, q := range s.upmapPrimaries {
		if gone(q) {
			add(pg, "pg_upmap_primaries", []int32{q})
		}
	}
	order := map[string]int{"pg_upmap": 0, "pg_upmap_items": 1, "pg_upmap_primaries": 2}
	slices.SortFunc(out, func(a, b LeftoverUpmap) int {
		switch {
		case a.PG.Pool != b.PG.Pool:
			return cmpInt(a.PG.Pool, b.PG.Pool)
		case a.PG.PS != b.PG.PS:
			return cmpInt(int64(a.PG.PS), int64(b.PG.PS))
		}
		return order[a.Table] - order[b.Table]
	})
	for i := range out {
		lo := &out[i]
		idx, ok := s.poolIndex[lo.PG.Pool]
		if !ok || lo.PG.PS >= s.pools[idx].pgNum {
			lo.Effect = EffectNone // the PG does not exist
			continue
		}
		p := s.pools[idx]
		r, err := s.poolRule(p)
		if err != nil {
			lo.Effect, lo.EffectErr = EffectUnknown, err // the pool is refused
			continue
		}
		w := s.newWork(p)
		full := s.entries(lo.PG)
		without := full
		switch lo.Table {
		case "pg_upmap":
			without.upmap, without.hasUpmap = nil, false
		case "pg_upmap_items":
			without.items, without.hasItems = nil, false
		default:
			without.prim, without.hasPrim = 0, false
		}
		var a, b pgOut
		w.pgReads = w.pgReads[:0]
		w.pgDraws = 0
		err = s.mapPGWith(ctx, w, p, r, lo.PG.PS, full, &a)
		if err == nil {
			err = s.mapPGWith(ctx, w, p, r, lo.PG.PS, without, &b)
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			lo.Effect, lo.EffectErr = EffectUnknown, s.drawRefusal(err, p, lo.PG)
			continue
		}
		hasEffect := !sameOut(&a, &b)
		lo.Effect = EffectNone
		if hasEffect {
			lo.Effect = EffectPresent
		}
		if len(w.pgReads) > 0 {
			// Does the answer change if the assumed reweights were 1.0?
			var a2, b2 pgOut
			w.alt = true
			err1 := s.mapPGWith(ctx, w, p, r, lo.PG.PS, full, &a2)
			err2 := s.mapPGWith(ctx, w, p, r, lo.PG.PS, without, &b2)
			w.alt = false
			if err1 != nil || err2 != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				lo.Effect, lo.EffectErr = EffectUnknown, s.drawRefusal(errors.Join(err1, err2), p, lo.PG)
				continue
			}
			lo.AssumedReweight = sameOut(&a2, &b2) == hasEffect
		}
	}
	return out, nil
}

func cmpInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Stretch says whether the OSD map puts the cluster in stretch mode or has a stretch pool: availability then follows
// peering rules over sites that the engine does not model, not min_size.
func (s *Snapshot) Stretch() bool {
	return s.osd.stretchMode || slices.ContainsFunc(s.pools, func(p *pool) bool { return p.stretch })
}
