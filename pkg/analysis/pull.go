package analysis

import (
	"cmp"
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
	// Partial: which OSDs use the drive is not completely known, so the verdict covers only those known.
	Partial bool `json:"partial,omitempty"`
	// PGs are the placement groups the verdict counts.
	PGs int `json:"pgs,omitempty"`
	// StopsIO are the placement groups that also stop I/O, with a verdict of lost data.
	StopsIO int    `json:"stops_io,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Repair are the commands that repair placement groups whose copies differ, at most MaxRepairs; Reason says how
	// many more there are.
	Repair []string `json:"repair,omitempty"`
	// Assumed are OSDs that are not known to be on the drive and whose presence alone gives the verdict: for OSDs
	// alone it would be better.
	Assumed []int32 `json:"assumed,omitempty"`
}

// MaxRepairs bounds Pull.Repair.
const MaxRepairs = 10

// pullPool is what a pull needs of a pool: copies or chunks to read the data (k, 1 for replicas) and min_size.
type pullPool struct {
	erasure      bool
	k, minSize   int
	known        bool
	name, reason string
}

type pullPG struct {
	id         cephcmd.PGID
	pool       int64
	state      string
	acting, up []int32
	kind       pgKind
	down       bool // the state has the token down
}

// pgKind is what Ceph's documentation (placement group states, peering) says of the members of a PG's reported acting
// set, as far as a pull is concerned. The first kind whose tokens the state has wins, in this order.
type pgKind int

const (
	// kindClean: active+clean, with only tokens that do not touch the copies: every acting member holds a complete copy.
	kindClean pgKind = iota
	// kindComplete: not clean, but the acting members hold complete copies: a member is missing (undersized), or data
	// moves to members of the up set (backfill, remapped with pg_temp).
	kindComplete
	// kindRecovering: log recovery is pending, so some acting members miss objects; which ones is not known.
	kindRecovering
	// kindDiffering: a scrub found copies that differ; recovery does not fix it, a repair does.
	kindDiffering
	// kindUnlisted: a token that Ceph's list of states does not have: nothing is assumed.
	kindUnlisted
	// kindUnfound: objects that no OSD that was asked holds.
	kindUnfound
	// kindInactive: no I/O, and the acting set is not the full story: down, incomplete, peering, activating, peered.
	kindInactive
	// kindUnreported: stale or unknown: the acting set shown is not current, or empty.
	kindUnreported
)

// stateTokens are the tokens of Ceph's list of PG states that are not decided by kindOf before the default.
var stateTokens = map[string]bool{
	"active": true, "clean": true, "scrubbing": true, "deep": true, "snaptrim": true, "snaptrim_wait": true, "snaptrim_error": true,
	"laggy": true, "wait": true, "premerge": true, "degraded": true, "undersized": true, "remapped": true, "backfilling": true,
	"backfill_wait": true, "backfill_toofull": true, "forced_backfill": true, "creating": true, "migrating": true,
	"migration_wait": true, "migration_toofull": true, "migration_error": true, "recovering": true, "recovery_wait": true,
	"recovery_toofull": true, "forced_recovery": true,
}

// notClean are the tokens of kindComplete: a member is missing or data moves, and every acting member is complete.
var notClean = []string{"degraded", "undersized", "remapped", "backfilling", "backfill_wait", "backfill_toofull", "forced_backfill",
	"creating", "migrating", "migration_wait", "migration_toofull", "migration_error"}

// kindOf reads a state as Ceph's documentation describes its tokens.
func kindOf(state string, acting, up []int32) pgKind {
	tokens := map[string]bool{}
	unlisted := false
	for tok := range strings.SplitSeq(state, "+") {
		tokens[tok] = true
		unlisted = unlisted || !stateTokens[tok] && !slices.Contains(decided, tok)
	}
	has := func(list ...string) bool { return slices.ContainsFunc(list, func(t string) bool { return tokens[t] }) }
	switch {
	case has("stale", "unknown"):
		return kindUnreported
	case has("down", "incomplete", "peering", "activating", "peered") || !tokens["active"]:
		return kindInactive
	case has("recovery_unfound", "backfill_unfound", "migration_unfound"):
		return kindUnfound
	case has("inconsistent", "failed_repair", "repair"):
		return kindDiffering
	case unlisted:
		return kindUnlisted
	// Degraded with no member missing: the objects not yet copied enough times sit on acting members. A backfill whose
	// target is in the acting set has acting equal to up.
	case has("recovering", "recovery_wait", "recovery_toofull", "forced_recovery"), tokens["degraded"] && !tokens["undersized"],
		has("backfilling", "backfill_wait", "backfill_toofull", "forced_backfill") && slices.Equal(acting, up):
		return kindRecovering
	case tokens["clean"] && !has(notClean...):
		return kindClean
	}
	return kindComplete
}

// decided are the tokens kindOf decides before it asks whether a token is listed.
var decided = []string{"stale", "unknown", "down", "incomplete", "peering", "activating", "peered", "recovery_unfound",
	"backfill_unfound", "migration_unfound", "inconsistent", "failed_repair", "repair"}

// waits: the PG may wait for an OSD that is not in its shown sets: not active, objects unfound, or no current state.
func (k pgKind) waits() bool { return k == kindInactive || k == kindUnfound || k == kindUnreported }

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
		j.add(pullPG{id: b.PGID, pool: b.PGID.Pool, state: b.State, acting: b.Acting, up: b.Up})
	}
	return j
}

// add indexes one placement group.
func (j *PullJudge) add(pg pullPG) {
	pg.kind = kindOf(pg.state, pg.acting, pg.up)
	pg.down = slices.Contains(strings.Split(pg.state, "+"), "down")
	i := len(j.pgs)
	j.pgs = append(j.pgs, pg)
	for _, o := range slices.Concat(pg.acting, pg.up) {
		if o != cephcmd.NoOSD && !slices.Contains(j.byOSD[o], i) {
			j.byOSD[o] = append(j.byOSD[o], i)
		}
	}
}

// DownMayNeed are placement groups that may need a lost OSD although their shown sets do not name it: they are not
// active, have unfound objects or have no current state, while a lost OSD is down or other OSDs may be lost too. The
// PG list does not say which OSD a PG waits for.
type DownMayNeed struct {
	PGs int `json:"pgs"`
	// OSDs are the lost OSDs that are down, sorted; empty when only the set of lost OSDs is not completely known.
	OSDs []int32 `json:"osds"`
}

// waiting are the placement groups of DownMayNeed, by pool.
type waiting struct {
	byPool  map[int64]int
	pgs     int
	down    []int32 // the lost OSDs that are down
	allDown bool    // every PG counted has the token down
}

// mayNeed is the one rule for a pull and for a permanent loss: the PGs that may need the OSDs of gone without naming
// them. complete: no other OSD is lost.
func (j *PullJudge) mayNeed(gone map[int32]bool, complete bool) waiting {
	w := waiting{byPool: map[int64]int{}, down: []int32{}, allDown: true}
	for id := range gone {
		if o := j.osds[id]; o != nil && !o.Up {
			w.down = append(w.down, id)
		}
	}
	slices.Sort(w.down)
	if complete && len(w.down) == 0 {
		return w
	}
	for _, pg := range j.pgs {
		if !pg.kind.waits() || slices.ContainsFunc(slices.Concat(pg.acting, pg.up), func(o int32) bool { return gone[o] }) {
			continue
		}
		w.byPool[pg.pool]++
		w.pgs++
		w.allDown = w.allDown && pg.down
	}
	return w
}

// effect of a pull on one placement group that has a copy on the drive.
type effect int

const (
	effIntact      effect = iota // clean, and keeps min_size
	effMissing                   // keeps more than k and min_size, but copies are missing or data moves
	effRecovering                // keeps more than k and min_size, but recovery is not done
	effStops                     // keeps k, falls below min_size
	effUnlisted                  // a state token that is not listed
	effUnreported                // no current state
	effInactive                  // not active
	effUnfound                   // objects unfound
	effDiffering                 // copies differ
	effRecoveringK               // recovery is not done and exactly k are left
	effShownLast                 // fewer than k by the shown set, which is not the full story
	effLost                      // fewer than k left
	effUnknownPool               // its pool is not known
)

// effectOf is the effect of losing gone on one placement group, counted from its acting set: positions for erasure
// coding, distinct OSDs for replicas.
func (j *PullJudge) effectOf(pg pullPG, gone map[int32]bool) effect {
	p, ok := j.pools[pg.pool]
	if !ok || !p.known {
		return effUnknownPool
	}
	members, kept := usableCopies(pg.acting, gone, p.erasure)
	onDrive := kept < members
	switch {
	case !onDrive && pg.kind == kindUnreported:
		return effUnreported
	case !onDrive && pg.kind == kindInactive:
		return effInactive
	case !onDrive && pg.kind == kindUnlisted:
		return effUnlisted
	case !onDrive:
		return effMissing // only in the up set: a backfill target, data moves to it
	case pg.kind == kindUnreported:
		return effUnreported
	case kept < p.k && (pg.kind == kindInactive || pg.kind == kindUnlisted):
		return effShownLast
	case kept < p.k:
		return effLost
	case pg.kind == kindUnlisted:
		return effUnlisted
	case pg.kind == kindInactive:
		return effInactive
	case pg.kind == kindUnfound:
		return effUnfound
	case pg.kind == kindDiffering:
		return effDiffering
	case pg.kind == kindRecovering && kept == p.k:
		return effRecoveringK
	case kept < p.minSize:
		return effStops
	case pg.kind == kindRecovering:
		return effRecovering
	case pg.kind == kindComplete:
		return effMissing
	}
	return effIntact
}

// Judge says what pulling a drive does when osds are on it. complete: no other OSD is on it.
func (j *PullJudge) Judge(_ context.Context, osds []int32, complete bool) Pull {
	osds = slices.Compact(slices.Sorted(slices.Values(osds)))
	p := Pull{OSDs: append([]int32{}, osds...), Partial: !complete}
	if !j.read {
		p.Verdict, p.Reason = PullUnknown, "The placement groups are not read, so whether data would be lost is not known."
		return p
	}
	gone := map[int32]bool{}
	var draining []string
	held := map[int]bool{}
	for _, id := range osds {
		gone[id] = true
		if o := j.osds[id]; o != nil && !o.In && len(j.byOSD[id]) > 0 {
			draining = append(draining, osdName(id))
		}
		for _, i := range j.byOSD[id] {
			held[i] = true
		}
	}
	count := map[effect]int{}
	var unknownPools, unlisted []string
	var repair []cephcmd.PGID
	for i := range held {
		pg := j.pgs[i]
		e := j.effectOf(pg, gone)
		count[e]++
		switch e {
		case effUnknownPool:
			unknownPools = append(unknownPools, j.pools[pg.pool].reason)
		case effDiffering:
			repair = append(repair, pg.id)
		case effUnlisted:
			unlisted = append(unlisted, pg.state)
		}
	}
	need := j.mayNeed(gone, complete)
	// The PGs without a copy on the drive that it may still matter to.
	otherMissing, unclean, unreported := 0, 0, 0
	for i, pg := range j.pgs {
		if pg.kind != kindClean {
			unclean++
		}
		switch {
		case held[i]:
		case pg.kind == kindUnreported:
			unreported++
		case !pg.kind.waits() && pg.kind != kindClean && len(need.down) > 0:
			otherMissing++
		}
	}
	var why []string
	part := func(n int, one, many string) {
		if n > 0 {
			why = append(why, pgs(n)+" with a copy on it "+pick(n == 1, one, many))
		}
	}
	part(count[effUnreported], "has no current state (stale or unknown): it may hold the only copy",
		"have no current state (stale or unknown): it may hold the only copy")
	part(count[effShownLast], "keeps too few copies or chunks without it by the set shown, and that PG is not active",
		"keep too few copies or chunks without it by the sets shown, and those PGs are not active")
	part(count[effInactive], "is not active: it may hold what that PG needs", "are not active: it may hold what they need")
	part(count[effUnfound], "has unfound objects: it may hold them", "have unfound objects: it may hold them")
	if n := count[effDiffering]; n > 0 {
		slices.SortFunc(repair, func(a, b cephcmd.PGID) int { return cmp.Or(cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.PS, b.PS)) })
		for _, id := range repair[:min(len(repair), MaxRepairs)] {
			p.Repair = append(p.Repair, "ceph pg repair "+id.String())
		}
		words := "a scrub found copies that differ in " + pgs(n) + " with a copy on it; the copy on this drive may be the good one: repair " +
			pick(n == 1, "it", "them") + " first"
		if n > MaxRepairs {
			words += " (" + strconv.Itoa(MaxRepairs) + " are listed, and " + strconv.Itoa(n-MaxRepairs) + " more)"
		}
		why = append(why, words)
	}
	part(count[effRecoveringK], "is still recovering and keeps exactly the copies or chunks it needs without it: one of them may be the member still recovering",
		"are still recovering and keep exactly the copies or chunks they need without it: one of them may be the member still recovering")
	if need.pgs > 0 {
		words := "data may be lost: " + pgs(need.pgs) + " of the cluster " + pick(need.pgs == 1, "is", "are") + " " +
			pick(need.allDown, "down", "not active, have unfound objects or have no current state") + " and may need "
		if len(need.down) > 0 {
			words += and(names(need.down))
		} else {
			words += "an OSD on this drive that is not known"
		}
		why = append(why, words)
	}
	if !complete && need.pgs > 0 {
		why = append(why, pick(len(osds) == 0, "which OSDs use this drive is not known", "whether other OSDs also use this drive is not known"))
	}
	maybe := count[effUnreported] + count[effShownLast] + count[effInactive] + count[effUnfound] + count[effDiffering] + count[effRecoveringK] + need.pgs
	if count[effRecovering] > 0 {
		n := count[effRecovering]
		why = append(why, "recovery of "+pgs(n)+" with a copy on it is not done: wait; a pull now can lose objects that only this drive holds")
	}
	missing := count[effMissing] + otherMissing
	if missing > 0 {
		why = append(why, pgs(missing)+pick(otherMissing > 0, " of the cluster", " with a copy on it")+" "+pick(missing == 1, "misses copies or moves", "miss copies or move")+" data")
		if len(need.down) > 0 && maybe == 0 {
			why = append(why, and(names(need.down))+" "+pick(len(need.down) == 1, "is", "are")+" down: Ceph has not rebuilt everything without "+pick(len(need.down) == 1, "it", "them")+" yet")
		}
	}
	if len(draining) > 0 {
		why = append(why, and(draining)+" "+pick(len(draining) == 1, "is", "are")+" out and still "+pick(len(draining) == 1, "holds", "hold")+" placement groups: data still moves off")
	}
	if len(unlisted) > 0 {
		slices.Sort(unlisted)
		unlisted = slices.Compact(unlisted)
		why = append(why, pgs(count[effUnlisted])+" with a copy on it "+pick(count[effUnlisted] == 1, "has a state", "have states")+" that this plugin does not know ("+
			strings.Join(unlisted[:min(len(unlisted), 3)], ", ")+pick(len(unlisted) > 3, ", …", "")+")")
	}
	lost, stops, recovering := count[effLost], count[effStops], count[effRecovering]
	stopsWords := ""
	if stops > 0 {
		stopsWords = pgs(stops) + " " + pick(stops == 1, "falls", "fall") + " below min_size and " + pick(stops == 1, "stops", "stop") + " I/O"
	}
	reason := sentence(strings.Join(why, "; "))
	old := ""
	if j.stale != "" {
		old = "The data is not current (" + j.stale + "); when it was read: "
	}
	clean := "every placement group is clean"
	if unclean > 0 {
		clean = "the placement groups on it are clean; " + pgs(unclean) + " of the cluster " + pick(unclean == 1, "is", "are") + " not, without a copy here"
	}
	switch {
	case lost > 0:
		p.Verdict, p.PGs, p.StopsIO = PullLastCopy, lost, stops
		p.Reason = pgs(lost) + " " + pick(lost == 1, "keeps", "keep") + " too few copies to read the data without it"
		if stopsWords != "" {
			p.Reason += "; " + stopsWords
		}
		p.Reason += "."
		if reason != "" {
			p.Reason += " " + reason
		}
		if old != "" {
			p.Verdict, p.Reason = PullMaybeLast, old+p.Reason
		}
	case maybe > 0:
		p.Verdict, p.PGs, p.StopsIO, p.Reason = PullMaybeLast, maybe, stops, old+reason
		if stopsWords != "" {
			p.Reason += " " + sentence(stopsWords)
		}
	case stops > 0:
		p.Verdict, p.PGs, p.Reason = PullStopsIO, stops, old+sentence(stopsWords)
		if reason != "" {
			p.Reason += " " + reason
		}
	case old != "":
		p.Verdict, p.Reason = PullUnknown, "Whether data would be lost is not known: "+j.stale+"."
	case missing > 0 || recovering > 0 || len(draining) > 0:
		p.Verdict, p.PGs, p.Reason = PullMissing, missing+recovering, reason
	case len(unknownPools) > 0:
		slices.Sort(unknownPools)
		p.Verdict, p.Reason = PullUnknown, "Whether data would be lost is not known: "+strings.Join(slices.Compact(unknownPools), "; ")+"."
	case len(unlisted) > 0:
		p.Verdict, p.PGs, p.Reason = PullUnknown, count[effUnlisted], "Whether data would be lost is not known: "+strings.TrimSuffix(reason, ".")+"."
	case !complete:
		p.Verdict, p.Reason = PullUnknown, pick(len(osds) == 0, "Which OSDs use this drive", "Whether other OSDs also use this drive")+" is not known, so whether data would be lost is not known."
	case unreported > 0:
		p.Verdict, p.Reason = PullUnknown, "Whether data would be lost is not known: "+pgs(unreported)+" of the cluster "+
			pick(unreported == 1, "has", "have")+" no current state (stale or unknown), and the set shown may leave out this drive."
	case j.check == nil || j.check.Reliability != Verified:
		p.Verdict, p.Reason = PullUnknown, sentence(clean)+", but the placement is not verified against the cluster"+checkWhy(j.check)+"."
	case len(held) > 0:
		p.Verdict, p.PGs = PullInUse, len(held)
		p.Reason = sentence(clean) + " " + strconv.Itoa(len(held)) + " " + pick(len(held) == 1, "has a copy on this drive and keeps", "have a copy on this drive and keep") +
			" another and min_size without it, with one copy fewer until Ceph rebuilds them. " + Alone
	default:
		p.Verdict, p.Reason = PullElsewhere, "No placement group has a copy on this drive; "+clean+". "+Alone
	}
	if p.Verdict != PullMaybeLast {
		p.Repair = nil
	}
	return p
}

// names are OSD names.
func names(ids []int32) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = osdName(id)
	}
	return out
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
