package analysis

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// PullVerdict says what pulling a drive does to the data of the cluster, worst first.
type PullVerdict string

const (
	// PullLastCopy: placement groups keep too few copies or chunks to read their data without the OSDs of the drive.
	// Do not pull it.
	PullLastCopy PullVerdict = "last_copy"
	// PullMaybeLast: nothing proves it, but the drive may hold the only copy: placement groups that are not active,
	// or that have unfound objects, may need it.
	PullMaybeLast PullVerdict = "maybe_last"
	// PullStopsIO: placement groups keep their data but fall below min_size, so their I/O stops. Do not pull it now.
	PullStopsIO PullVerdict = "stops_io"
	// PullMissing: another complete copy exists, but copies are missing or data still moves. Pull it only after
	// recovery.
	PullMissing PullVerdict = "missing"
	// PullInUse: the placement groups on the drive are clean and keep another copy and min_size without it: no data
	// is lost, but they have a copy fewer until Ceph rebuilds them.
	PullInUse PullVerdict = "in_use"
	// PullElsewhere: no placement group has a copy on the drive.
	PullElsewhere PullVerdict = "elsewhere"
	// PullUnknown: it is not known whether data would be lost: Reason.
	PullUnknown PullVerdict = "unknown"
)

// Alone is said of every verdict: it is for one drive pulled while every other OSD stays.
const Alone = "This holds for this drive alone: once another drive is pulled, it changes."

// Pull is what pulling one drive does: the loss of every OSD on it at once (data, DB and WAL). It holds for this
// drive alone (Alone).
type Pull struct {
	Verdict PullVerdict `json:"verdict"`
	// OSDs stop when the drive is pulled; with an unknown set, those known.
	OSDs []int32 `json:"osds"`
	// PGs are the placement groups the verdict counts.
	PGs int `json:"pgs,omitempty"`
	// StopsIO are the placement groups that also stop I/O, with a verdict of lost data.
	StopsIO int    `json:"stops_io,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Assumed are OSDs that are not known to be on the drive and whose presence alone gives the verdict: for OSDs
	// alone it would be better.
	Assumed []int32 `json:"assumed,omitempty"`
}

// pullPool is what a pull needs of a pool: copies or chunks to read the data (k, 1 for replicas) and min_size.
type pullPool struct {
	erasure      bool
	k, minSize   int
	known        bool
	name, reason string
}

type pullPG struct {
	pool       int64
	state      string
	acting, up []int32
	inactive   bool // not active, or objects unfound
	clean      bool
}

// PullJudge judges pulls from one snapshot: the acting set and state of each placement group as the cluster reports
// it, counted by hand.
type PullJudge struct {
	check *PlacementCheck
	pools map[int64]pullPool
	pgs   []pullPG
	read  bool
	// stale says why the PG or OSD map data is not current, or "".
	stale string
	// byOSD are the PGs (indices) whose acting or up set holds an OSD.
	byOSD map[int32][]int
	osds  map[int32]*cluster.OSD
}

// NewPullJudge prepares the judgement of pulls from snap.
func NewPullJudge(snap *cluster.Snapshot, check *PlacementCheck) *PullJudge {
	j := &PullJudge{check: check, pools: map[int64]pullPool{}, byOSD: map[int32][]int{}, osds: osdIndex(snap)}
	if f := snap.Freshness(cluster.PartOSDMap, cluster.PartPGs); f.Stale {
		j.stale = "the OSD map or the placement groups are not current"
	}
	for _, p := range snap.Pools {
		pp := pullPool{erasure: p.Type == "erasure", k: 1, minSize: p.MinSize, known: true, name: p.Name}
		if pp.erasure {
			if p.K == nil || *p.K < 1 {
				pp.known, pp.reason = false, "the erasure code profile of pool "+p.Name+" gives no k"
			} else {
				pp.k = *p.K
			}
		}
		j.pools[p.ID] = pp
	}
	briefs, _ := snap.PGBriefs()
	j.read = briefs != nil
	for _, b := range briefs {
		j.add(pullPG{pool: b.PGID.Pool, state: b.State, acting: b.Acting, up: b.Up})
	}
	return j
}

// add indexes one placement group.
func (j *PullJudge) add(pg pullPG) {
	pg.inactive = inactive(pg.state)
	pg.clean, _ = placementClean(pg.state)
	i := len(j.pgs)
	j.pgs = append(j.pgs, pg)
	for _, o := range slices.Concat(pg.acting, pg.up) {
		if o != cephcmd.NoOSD && !slices.Contains(j.byOSD[o], i) {
			j.byOSD[o] = append(j.byOSD[o], i)
		}
	}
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

// effect of a pull on one placement group that has a copy on the drive.
type effect int

const (
	effIntact  effect = iota // clean, and keeps min_size
	effMissing               // not clean: keeps k and min_size, but copies are missing or data moves
	effStops                 // keeps k, falls below min_size
	effMaybe                 // not active, or has unfound objects
	effLost                  // fewer than k left
	effUnknown               // its pool is not known
)

// effectOf is the effect of losing gone on one placement group, counted from its acting set: positions for erasure
// coding, distinct OSDs for replicas.
func (j *PullJudge) effectOf(pg pullPG, gone map[int32]bool) effect {
	p, ok := j.pools[pg.pool]
	if !ok || !p.known {
		return effUnknown
	}
	_, kept := usableCopies(pg.acting, gone, p.erasure)
	switch {
	case kept < p.k:
		return effLost
	case pg.inactive:
		return effMaybe
	case kept < p.minSize:
		return effStops
	case !pg.clean:
		return effMissing
	}
	return effIntact
}

// Judge says what pulling a drive does when osds are on it. complete: no other OSD is on it.
func (j *PullJudge) Judge(_ context.Context, osds []int32, complete bool) Pull {
	osds = slices.Compact(slices.Sorted(slices.Values(osds)))
	p := Pull{OSDs: append([]int32{}, osds...)}
	if !j.read {
		p.Verdict, p.Reason = PullUnknown, "The placement groups are not read, so whether data would be lost is not known."
		return p
	}
	gone := map[int32]bool{}
	var down, draining []string
	held := map[int]bool{}
	for _, id := range osds {
		gone[id] = true
		o := j.osds[id]
		if o != nil && !o.Up {
			down = append(down, osdName(id))
		}
		if o != nil && !o.In && len(j.byOSD[id]) > 0 {
			draining = append(draining, osdName(id))
		}
		for _, i := range j.byOSD[id] {
			held[i] = true
		}
	}
	count := map[effect]int{}
	var unknownPools []string
	for i := range held {
		e := j.effectOf(j.pgs[i], gone)
		count[e]++
		if e == effUnknown {
			unknownPools = append(unknownPools, j.pools[j.pgs[i].pool].reason)
		}
	}
	// The PGs of the cluster that the drive may matter to: a down OSD of it, or OSDs not known, may hold what PGs that
	// are not active need, and what degraded PGs miss.
	otherMaybe, otherMissing, notClean := 0, 0, 0
	for i, pg := range j.pgs {
		if !pg.clean {
			notClean++
		}
		if held[i] {
			continue
		}
		switch {
		case pg.inactive && (len(down) > 0 || !complete):
			otherMaybe++
		case !pg.clean && len(down) > 0:
			otherMissing++
		}
	}
	lost, maybe, stops, missing := count[effLost], count[effMaybe]+otherMaybe, count[effStops], count[effMissing]+otherMissing
	var why []string
	if maybe > 0 {
		why = append(why, pgs(maybe)+where(otherMaybe, maybe)+" "+pick(maybe == 1, "is not active or has", "are not active or have")+" unfound objects")
		if len(down) > 0 {
			why = append(why, and(down)+" "+pick(len(down) == 1, "is", "are")+" down and may hold what they need")
		}
		if !complete {
			why = append(why, pick(len(osds) == 0, "which OSDs use this drive is not known", "whether other OSDs also use this drive is not known"))
		}
	}
	if missing > 0 {
		why = append(why, pgs(missing)+where(otherMissing, missing)+" "+pick(missing == 1, "misses copies or moves", "miss copies or move")+" data")
		if len(down) > 0 && maybe == 0 {
			why = append(why, and(down)+" "+pick(len(down) == 1, "is", "are")+" down: Ceph has not rebuilt everything without "+pick(len(down) == 1, "it", "them")+" yet")
		}
	}
	if len(draining) > 0 {
		why = append(why, and(draining)+" "+pick(len(draining) == 1, "is", "are")+" out and still "+pick(len(draining) == 1, "holds", "hold")+" placement groups: data still moves off")
	}
	stopsWords := ""
	if stops > 0 {
		stopsWords = pgs(stops) + " " + pick(stops == 1, "falls", "fall") + " below min_size and " + pick(stops == 1, "stops", "stop") + " I/O"
	}
	reason := sentence(strings.Join(why, "; "))
	clean := "every placement group is clean"
	if notClean > 0 {
		clean = "the placement groups on it are clean; " + pgs(notClean) + " of the cluster " + pick(notClean == 1, "is", "are") + " not, without a copy here"
	}
	switch {
	case lost > 0:
		p.Verdict, p.PGs, p.StopsIO = PullLastCopy, lost, stops
		p.Reason = pgs(lost) + " " + pick(lost == 1, "keeps", "keep") + " too few copies to read the data without it"
		if stopsWords != "" {
			p.Reason += "; " + stopsWords
		}
		p.Reason += "."
		if j.stale != "" {
			p.Verdict, p.Reason = PullMaybeLast, "The data is not current ("+j.stale+"); when it was read, "+p.Reason
		}
	case maybe > 0:
		p.Verdict, p.PGs, p.StopsIO, p.Reason = PullMaybeLast, maybe, stops, reason
		if stopsWords != "" {
			p.Reason += " " + sentence(stopsWords)
		}
	case stops > 0:
		p.Verdict, p.PGs, p.Reason = PullStopsIO, stops, sentence(stopsWords)
		if j.stale != "" {
			p.Reason = "The data is not current (" + j.stale + "); when it was read, " + stopsWords + "."
		}
	case j.stale != "":
		p.Verdict, p.Reason = PullUnknown, "Whether data would be lost is not known: "+j.stale+"."
	case missing > 0 || len(draining) > 0:
		p.Verdict, p.PGs, p.Reason = PullMissing, missing, reason
	case len(unknownPools) > 0:
		slices.Sort(unknownPools)
		p.Verdict, p.Reason = PullUnknown, "Whether data would be lost is not known: "+strings.Join(slices.Compact(unknownPools), "; ")+"."
	case !complete:
		p.Verdict, p.Reason = PullUnknown, pick(len(osds) == 0, "Which OSDs use this drive", "Whether other OSDs also use this drive")+" is not known, so whether data would be lost is not known."
	case j.check == nil || j.check.Reliability != Verified:
		p.Verdict, p.Reason = PullUnknown, sentence(clean)+", but the placement is not verified against the cluster"+checkWhy(j.check)+"."
	case len(held) > 0:
		p.Verdict, p.PGs = PullInUse, len(held)
		p.Reason = sentence(clean) + " " + strconv.Itoa(len(held)) + " " + pick(len(held) == 1, "has a copy on this drive and keeps", "have a copy on this drive and keep") +
			" another and min_size without it, with one copy fewer until Ceph rebuilds them. " + Alone
	default:
		p.Verdict, p.Reason = PullElsewhere, "No placement group has a copy on this drive; "+clean+". "+Alone
	}
	return p
}

// where says whether a count includes PGs without a copy on the drive.
func where(others, _ int) string {
	if others > 0 {
		return " of the cluster"
	}
	return " with a copy on it"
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
