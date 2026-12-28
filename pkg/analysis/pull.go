package analysis

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// PullVerdict says what pulling a drive does to the data of the cluster, worst first.
type PullVerdict string

const (
	// PullLastCopy: placement groups have no other complete copy than on the OSDs of the drive. Do not pull it.
	PullLastCopy PullVerdict = "last_copy"
	// PullMaybeLast: nothing proves it, but the drive may hold the only copy: placement groups that are not active,
	// or that have unfound objects, may need it.
	PullMaybeLast PullVerdict = "maybe_last"
	// PullMissing: another complete copy exists, but copies are missing or data still moves off the drive. Pull it
	// only after recovery.
	PullMissing PullVerdict = "missing"
	// PullInUse: every placement group is clean and the drive holds one of their copies: no data is lost, but the
	// placement groups on it have a copy fewer until Ceph rebuilds them.
	PullInUse PullVerdict = "in_use"
	// PullElsewhere: no placement group needs the drive; Ceph holds all its data elsewhere.
	PullElsewhere PullVerdict = "elsewhere"
	// PullUnknown: it is not known whether data would be lost: Reason.
	PullUnknown PullVerdict = "unknown"
)

// Pull is what pulling one drive does: the loss of every OSD on it at once (data, DB and WAL).
type Pull struct {
	Verdict PullVerdict `json:"verdict"`
	// OSDs stop when the drive is pulled; with an unknown set, those known.
	OSDs []int32 `json:"osds"`
	// PGs are the placement groups the verdict counts.
	PGs    int    `json:"pgs,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Assumed are OSDs that are not known to be on the drive and whose presence alone gives the verdict: for OSDs
	// alone it would be better.
	Assumed []int32 `json:"assumed,omitempty"`
}

// PullJudge judges pulls from one snapshot: the placement groups as the cluster reports them, and the placement
// engine for which copies a clean placement group keeps.
type PullJudge struct {
	snap   *cluster.Snapshot
	check  *PlacementCheck
	ps     *placement.Snapshot
	states map[placement.PGID]placement.PGStatus
	// stale says why the PG or OSD map data is not current, or "".
	stale string
	// byOSD are the placement groups whose acting or up set holds an OSD.
	byOSD map[int32][]placement.PGID
	// inactive are the PGs that are not active or have unfound objects; notClean those that are not clean.
	inactive, notClean []placement.PGID
	osds               map[int32]*cluster.OSD
}

// NewPullJudge prepares the judgement of pulls from snap.
func NewPullJudge(snap *cluster.Snapshot, check *PlacementCheck) *PullJudge {
	j := &PullJudge{snap: snap, check: check, ps: snap.Placement(), states: pgStates(snap), byOSD: map[int32][]placement.PGID{},
		osds: osdIndex(snap)}
	if f := snap.Freshness(cluster.PartOSDMap, cluster.PartPGs); f.Stale {
		j.stale = "the OSD map or the placement groups are not current"
	}
	pgs, _ := snap.PGBriefs()
	for _, pg := range pgs {
		id := placement.PGID(pg.PGID)
		for _, o := range slices.Concat(pg.Acting, pg.Up) {
			if o != cephcmd.NoOSD && !slices.Contains(j.byOSD[o], id) {
				j.byOSD[o] = append(j.byOSD[o], id)
			}
		}
		if inactive(pg.State) {
			j.inactive = append(j.inactive, id)
		}
		if clean, _ := placementClean(pg.State); !clean {
			j.notClean = append(j.notClean, id)
		}
	}
	return j
}

// inactive: the state does not serve I/O, or has objects that no copy is known to hold.
func inactive(state string) bool {
	active := false
	for tok := range strings.SplitSeq(state, "+") {
		switch tok {
		case "active":
			active = true
		case "down", "incomplete", "stale", "peering", "unknown", "inactive", "recovery_unfound", "backfill_unfound":
			return true
		}
	}
	return !active
}

// placementClean is the engine's rule of a clean state: every acting member holds a complete copy.
func placementClean(state string) (bool, string) {
	clean, active := false, false
	for tok := range strings.SplitSeq(state, "+") {
		switch tok {
		case "active":
			active = true
		case "clean":
			clean = true
		case "degraded", "undersized", "inconsistent", "recovering", "recovery_wait", "backfilling", "backfill_wait",
			"backfill_toofull", "recovery_toofull", "remapped", "repair", "failed_repair", "creating":
			return false, tok
		}
	}
	return clean && active && !inactive(state), ""
}

// Judge says what pulling a drive does when osds are on it. complete: no other OSD is on it.
func (j *PullJudge) Judge(ctx context.Context, osds []int32, complete bool) Pull {
	osds = slices.Sorted(slices.Values(slices.Compact(slices.Sorted(slices.Values(osds)))))
	p := Pull{OSDs: append([]int32{}, osds...)}
	if j.states == nil {
		p.Verdict, p.Reason = PullUnknown, "The placement groups are not read, so whether data would be lost is not known."
		return p
	}
	gone := map[int32]bool{}
	down := []string{}
	for _, id := range osds {
		gone[id] = true
		if o := j.osds[id]; o != nil && !o.Up {
			down = append(down, osdName(id))
		}
	}
	last, lastWhy := j.lastCopies(ctx, gone)
	maybe, missing := map[placement.PGID]bool{}, map[placement.PGID]bool{}
	var why []string
	held := map[placement.PGID]bool{}
	for _, id := range osds {
		for _, pg := range j.byOSD[id] {
			held[pg] = true
		}
	}
	for _, pg := range j.inactive {
		if held[pg] || len(down) > 0 || !complete {
			maybe[pg] = true
		}
	}
	for _, pg := range j.notClean {
		if !maybe[pg] && (held[pg] || len(down) > 0) {
			missing[pg] = true
		}
	}
	draining := []string{}
	for _, id := range osds {
		if o := j.osds[id]; o != nil && !o.In && len(j.byOSD[id]) > 0 {
			draining = append(draining, osdName(id))
		}
	}
	ofCluster := func(set map[placement.PGID]bool) string {
		for pg := range set {
			if !held[pg] {
				return " of the cluster"
			}
		}
		return " with a copy on these OSDs"
	}
	switch {
	case len(maybe) > 0:
		why = append(why, pgs(len(maybe))+ofCluster(maybe)+" "+pick(len(maybe) == 1, "is not active or has", "are not active or have")+" unfound objects")
		if len(down) > 0 {
			why = append(why, and(down)+" "+pick(len(down) == 1, "is", "are")+" down and may hold what they need")
		}
		if !complete {
			why = append(why, pick(len(osds) == 0, "which OSDs use this drive is not known", "whether other OSDs also use this drive is not known"))
		}
	case len(missing) > 0:
		why = append(why, pgs(len(missing))+ofCluster(missing)+" "+pick(len(missing) == 1, "misses copies or moves", "miss copies or move")+" data")
		if len(down) > 0 {
			why = append(why, and(down)+" "+pick(len(down) == 1, "is", "are")+" down: Ceph has not rebuilt everything without "+pick(len(down) == 1, "it", "them")+" yet")
		}
	}
	if len(draining) > 0 {
		why = append(why, and(draining)+" "+pick(len(draining) == 1, "is", "are")+" out and still "+pick(len(draining) == 1, "holds", "hold")+" placement groups: data still moves off")
	}
	reason := strings.Join(why, "; ")
	switch {
	case last > 0 && j.stale != "":
		p.Verdict, p.PGs, p.Reason = PullMaybeLast, last, "The data is not current ("+j.stale+"); when it was read, "+pgs(last)+" had no other complete copy."
	case last > 0:
		p.Verdict, p.PGs, p.Reason = PullLastCopy, last, pgs(last)+" "+pick(last == 1, "has", "have")+" no other complete copy"+lastWhy+"."
	case len(maybe) > 0:
		p.Verdict, p.PGs, p.Reason = PullMaybeLast, len(maybe), sentence(reason)
	case j.stale != "":
		p.Verdict, p.Reason = PullUnknown, "Whether data would be lost is not known: "+j.stale+"."
	case len(missing) > 0 || len(draining) > 0:
		p.Verdict, p.PGs, p.Reason = PullMissing, len(missing), sentence(reason)
	case lastWhy != "":
		p.Verdict, p.Reason = PullUnknown, "Whether data would be lost is not known:"+lastWhy+"."
	case !complete:
		p.Verdict, p.Reason = PullUnknown, pick(len(osds) == 0, "Which OSDs use this drive", "Whether other OSDs also use this drive")+" is not known, so whether data would be lost is not known."
	case j.check == nil || j.check.Reliability != Verified:
		p.Verdict, p.Reason = PullUnknown, "Every placement group is clean, but the placement is not verified against the cluster"+checkWhy(j.check)+"."
	case len(held) > 0:
		p.Verdict, p.PGs, p.Reason = PullInUse, len(held), "Every placement group is clean and keeps another copy, but "+strconv.Itoa(len(held))+" "+pick(len(held) == 1, "has a copy on this drive: it has", "have a copy on this drive: they have")+" one copy fewer until Ceph rebuilds them."
	default:
		p.Verdict, p.Reason = PullElsewhere, "No placement group has a copy on this drive, and every one is clean."
	}
	return p
}

// pgs counts placement groups in words.
func pgs(n int) string {
	return strconv.Itoa(n) + pick(n == 1, " placement group", " placement groups")
}

func checkWhy(c *PlacementCheck) string {
	if c == nil {
		return " (the placement check has not finished)"
	}
	if c.Reason == "" {
		return ""
	}
	return " (" + c.Reason + ")"
}

func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:] + "."
}

func pick(first bool, a, b string) string {
	if first {
		return a
	}
	return b
}

func and(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// lastCopies counts the placement groups that keep no complete copy without the OSDs of gone: clean ones whose
// remaining acting members are fewer than the copies or chunks needed to read them (the engine's permanent loss), and
// not clean ones whose every acting member is gone. The text says why the count may be short, or is "".
func (j *PullJudge) lastCopies(ctx context.Context, gone map[int32]bool) (int, string) {
	if len(gone) == 0 {
		return 0, ""
	}
	if j.ps == nil {
		return 0, " the placement engine has no maps"
	}
	pools := map[int64]bool{}
	for id := range gone {
		for _, pg := range j.byOSD[id] {
			pools[pg.Pool] = true
		}
	}
	groups := make(map[int32]string, j.ps.MaxOSD())
	for id := range j.ps.MaxOSD() {
		groups[id] = "kept"
	}
	for id := range gone {
		groups[id] = "lost"
	}
	grouping := placement.GroupByOSD(groups)
	n, refused := 0, []string{}
	for _, pool := range slices.Sorted(maps.Keys(pools)) {
		pr, err := j.ps.Protects(ctx, pool, grouping, placement.ProtectOptions{Mode: placement.PermanentLoss, PGStates: j.states})
		if err != nil {
			refused = append(refused, "pool "+strconv.FormatInt(pool, 10)+": "+errReason(err))
			continue
		}
		for _, g := range pr.Groups {
			if g.Group == "lost" {
				n += len(g.Lost)
			}
		}
		all, err := uncertainAllLost(ctx, j.ps, pool, pr.Uncertain, j.states, gone)
		if err != nil {
			refused = append(refused, "pool "+strconv.FormatInt(pool, 10)+": "+errReason(err))
		}
		n += all
	}
	if len(refused) > 0 {
		return n, " the placement engine cannot count " + strings.Join(refused, "; ")
	}
	return n, ""
}
