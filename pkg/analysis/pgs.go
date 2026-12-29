package analysis

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// PG causes, in the order they are tested (the first that applies wins).
const (
	CauseUnknown      = "unknown"        // the manager has no report for the PG
	CauseStale        = "stale"          // the primary stopped reporting
	CauseBelowMinSize = "below_min_size" // fewer OSDs than min_size: I/O blocked
	CauseInactive     = "inactive"       // not active for another reason (peering, incomplete, ...)
	CauseInconsistent = "inconsistent"   // scrub found damage
	CauseTooFull      = "too_full"       // backfill or recovery target too full
	CauseFlags        = "flags"          // nobackfill, norecover or norebalance hold it
	CauseRuleCannot   = "rule_cannot"    // the rule finds fewer OSDs than size
	CauseOSDDown      = "osd_down"       // OSDs of its set are down
	CauseWaiting      = "waiting"        // waiting for a backfill or recovery slot
	CauseMoving       = "moving"         // backfilling, recovering or remapped
	CauseMaintenance  = "maintenance"    // scrubbing, snaptrim and similar normal work
	CauseOther        = "other"
)

var causeTitles = map[string]string{
	CauseUnknown:      "No report from the manager",
	CauseStale:        "Primary OSD stopped reporting",
	CauseBelowMinSize: "Fewer copies than min_size: I/O blocked",
	CauseInactive:     "Not active",
	CauseInconsistent: "Damaged (scrub errors)",
	CauseTooFull:      "Target OSD too full to receive data",
	CauseFlags:        "Held by a cluster flag",
	CauseRuleCannot:   "The CRUSH rule cannot place all copies",
	CauseOSDDown:      "OSDs of the set are down",
	CauseWaiting:      "Waiting for a recovery or backfill slot",
	CauseMoving:       "Data is moving",
	CauseMaintenance:  "Routine work (scrub, snapshot trim)",
	CauseOther:        "Other state",
}

var causeOrder = []string{CauseUnknown, CauseStale, CauseBelowMinSize, CauseInactive, CauseInconsistent, CauseTooFull,
	CauseFlags, CauseRuleCannot, CauseOSDDown, CauseWaiting, CauseMoving, CauseMaintenance, CauseOther}

// PGCause is a group of PGs with one cause.
type PGCause struct {
	Cause    string   `json:"cause"`
	Title    string   `json:"title"`
	Count    int      `json:"count"`
	Pools    []string `json:"pools"`    // names, sorted
	OSDs     []int32  `json:"osds"`     // OSDs named by the cause (down members, too-full targets), at most MaxExamples
	Examples []string `json:"examples"` // PG ids, at most MaxExamples
	States   []string `json:"states"`   // distinct states, at most MaxExamples
}

// PGReport groups the PGs that are not active+clean by cause.
type PGReport struct {
	// Source is "pgs_brief" (per PG) or "status" (state counts only).
	Source string    `json:"source"`
	Total  int       `json:"total"`
	Causes []PGCause `json:"causes"`
	// ByState is the count per state (from status when there is no PG
	// list).
	ByState []cluster.StateCount `json:"by_state"`
	Missing string               `json:"missing,omitempty"`
}

func live(set []int32) int {
	n := 0
	for _, o := range set {
		if o != cephcmd.NoOSD {
			n++
		}
	}
	return n
}

// rawSets gives the CRUSH result (before down OSDs are removed) of a PG,
// from the engine when its maps are of the same epoch as the PG list.
type rawSets struct {
	ctx  context.Context
	snap *cluster.Snapshot
	maps map[int64]*placement.PoolMapping
	ok   bool
}

func newRawSets(ctx context.Context, snap *cluster.Snapshot) *rawSets {
	r := &rawSets{ctx: ctx, snap: snap, maps: map[int64]*placement.PoolMapping{}}
	_, ep := snap.PGBriefs()
	r.ok = snap.Placement() != nil && snap.Placement().Key().Epoch == ep
	return r
}

// raw returns the CRUSH result of a PG; ok false when unknown.
func (r *rawSets) raw(pg cephcmd.PGID) ([]int32, bool) {
	if !r.ok {
		return nil, false
	}
	pm, seen := r.maps[pg.Pool]
	if !seen {
		var err error
		if pm, err = r.snap.Placement().MapPool(r.ctx, pg.Pool); err != nil {
			pm = nil
		}
		r.maps[pg.Pool] = pm
	}
	if pm == nil {
		return nil, false
	}
	m, err := pm.PG(pg.PS)
	if err != nil {
		return nil, false
	}
	return m.Raw, true
}

// PGCauses groups problem PGs by cause. The engine tells apart PGs short of
// copies because OSDs are down (CRUSH still chooses them) from PGs whose
// rule cannot find enough OSDs.
func PGCauses(ctx context.Context, snap *cluster.Snapshot) *PGReport {
	out := &PGReport{Causes: []PGCause{}, ByState: []cluster.StateCount{}}
	for _, s := range snap.PGStates {
		if s.State != "active+clean" {
			out.ByState = append(out.ByState, s)
		}
	}
	pgs, _ := snap.PGBriefs()
	if pgs == nil {
		out.Source = "status"
		for _, s := range out.ByState {
			out.Total += int(s.Count)
		}
		if snap.Health == nil {
			out.Missing = "no status"
		} else {
			out.Missing = "no placement group list (" + string(snap.Part(cluster.PartPGs).State) + "): causes need it"
		}
		return out
	}
	out.Source = "pgs_brief"
	osds := osdIndex(snap)
	pools := map[int64]*cluster.Pool{}
	for i := range snap.Pools {
		pools[snap.Pools[i].ID] = &snap.Pools[i]
	}
	flags := map[string]bool{}
	for _, f := range snap.Flags {
		flags[f] = true
	}
	raws := newRawSets(ctx, snap)
	downIn := false
	for _, o := range snap.OSDs {
		downIn = downIn || (o.Exists && !o.Up && o.In)
	}
	groups := map[string]*PGCause{}
	poolSets := map[string]map[string]bool{}
	osdSets := map[string]map[int32]bool{}
	for _, pg := range pgs {
		if pg.State == "active+clean" {
			continue
		}
		out.Total++
		p := pools[pg.PGID.Pool]
		var named []int32
		has := func(w string) bool { return cephcmd.HasState(pg.State, w) }
		cause := CauseOther
		switch {
		case has("unknown"):
			cause = CauseUnknown
		case has("stale"):
			cause = CauseStale
			// The primary that stopped reporting, when the OSD map says it is down: its host may be the cause.
			if o := osds[pg.ActingPrimary]; o != nil && !o.Up {
				named = []int32{pg.ActingPrimary}
			}
		case !has("active") && p != nil && live(pg.Acting) < p.MinSize:
			cause = CauseBelowMinSize
			named = downMembers(pg, raws, osds)
		case !has("active"):
			cause = CauseInactive
			named = downMembers(pg, raws, osds)
		case has("inconsistent") || has("failed_repair") || has("repair"):
			cause = CauseInconsistent
			if pg.ActingPrimary >= 0 {
				named = []int32{pg.ActingPrimary}
			}
		case has("backfill_toofull") || has("recovery_toofull"):
			cause = CauseTooFull
			for _, o := range pg.Up {
				if o != cephcmd.NoOSD && !slices.Contains(pg.Acting, o) {
					named = append(named, o)
				}
			}
		case (has("backfill_wait") || has("remapped")) && (flags["nobackfill"] || flags["norebalance"]),
			(has("recovery_wait") || has("degraded")) && flags["norecover"]:
			cause = CauseFlags
		case p != nil && live(pg.Up) < p.Size:
			named = downMembers(pg, raws, osds)
			raw, known := raws.raw(pg.PGID)
			switch {
			case len(named) > 0:
				cause = CauseOSDDown
			case known && live(raw) < p.Size:
				cause = CauseRuleCannot
			case !known && downIn:
				cause = CauseOSDDown // likely; the engine cannot confirm
			case !known:
				cause = CauseRuleCannot
			default:
				cause = CauseOther
			}
		case len(downMembers(pg, raws, osds)) > 0:
			cause = CauseOSDDown
			named = downMembers(pg, raws, osds)
		case has("backfill_wait") || has("recovery_wait"):
			cause = CauseWaiting
		case has("backfilling") || has("recovering") || has("remapped") || has("degraded") || has("undersized"):
			cause = CauseMoving
		case has("scrubbing") || has("snaptrim") || has("snaptrim_wait") || has("deep"):
			cause = CauseMaintenance
		}
		g := groups[cause]
		if g == nil {
			g = &PGCause{Cause: cause, Title: causeTitles[cause], Pools: []string{}, OSDs: []int32{}, Examples: []string{}, States: []string{}}
			groups[cause] = g
			poolSets[cause] = map[string]bool{}
			osdSets[cause] = map[int32]bool{}
		}
		g.Count++
		if len(g.Examples) < MaxExamples {
			g.Examples = append(g.Examples, pg.PGID.String())
		}
		if len(g.States) < MaxExamples && !slices.Contains(g.States, pg.State) {
			g.States = append(g.States, pg.State)
		}
		if p != nil {
			poolSets[cause][p.Name] = true
		}
		for _, o := range named {
			osdSets[cause][o] = true
		}
	}
	for _, c := range causeOrder {
		g := groups[c]
		if g == nil {
			continue
		}
		g.Pools = slices.Sorted(maps.Keys(poolSets[c]))
		for o := range osdSets[c] {
			g.OSDs = append(g.OSDs, o)
		}
		slices.Sort(g.OSDs)
		if len(g.OSDs) > MaxExamples {
			g.OSDs = g.OSDs[:MaxExamples]
		}
		slices.Sort(g.States)
		out.Causes = append(out.Causes, *g)
	}
	return out
}

// downMembers lists OSDs of the up, acting or CRUSH set that are down.
func downMembers(pg cephcmd.PGBrief, raws *rawSets, osds map[int32]*cluster.OSD) []int32 {
	var out []int32
	raw, _ := raws.raw(pg.PGID)
	for _, set := range [][]int32{pg.Up, pg.Acting, raw} {
		for _, o := range set {
			if o == cephcmd.NoOSD || slices.Contains(out, o) {
				continue
			}
			if x := osds[o]; x != nil && !x.Up {
				out = append(out, o)
			}
		}
	}
	slices.Sort(out)
	return out
}

func osdName(id int32) string { return fmt.Sprintf("osd.%d", id) }
