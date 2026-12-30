package analysis

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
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
	// ReadAgo is how many seconds ago the oldest of Ceph's data that the verdict uses (OSD map, placement groups and
	// their details) was read, at the time of the verdict; also for data that count as current: Ceph reports a change
	// only at its next status read (PullRunner P2-c). 0 when nothing was read.
	ReadAgo int `json:"read_ago_s"`
	// ChangedSinceRead: Ceph reports changes since the read, but none that takes an OSD down, up, in or out, raises a
	// failure or makes more placement groups bad (settled data): the verdict stands as computed.
	ChangedSinceRead bool `json:"changed_since_read,omitempty"`
	// CannotPlace is set on a verdict of missing copies when the rule cannot place every copy with the OSDs that are
	// left: waiting does not bring them back.
	CannotPlace *CannotPlace `json:"cannot_place,omitempty"`
}

// CannotPlace: PGs placement groups of the drive have fewer copies than their pool wants, and waiting does not give them
// back. Down are the OSDs of the cause: those that are down and that their rules take from. StaysIn is set where Ceph
// does not mark a down OSD of their CRUSH result out by itself, with why (the words of osd.down); Room says that with
// those OSDs out the rule would place every copy of them, so that a mark-out by hand is a way on.
type CannotPlace struct {
	PGs     int     `json:"pgs"`
	Down    []int32 `json:"down"`
	StaysIn string  `json:"stays_in,omitempty"`
	Room    bool    `json:"room,omitempty"`
}

// MaxRepairs bounds Pull.Repair.
const MaxRepairs = 10

// pullPool is what a pull needs of a pool: copies or chunks to read the data (k, 1 for replicas) and min_size.
type pullPool struct {
	erasure      bool
	k, minSize   int
	known        bool
	name, reason string
	// size is the copies or chunks the pool wants, and rule its CRUSH rule.
	size int
	rule int64
}

type pullPG struct {
	id         cephcmd.PGID
	pool       int64
	state      string
	acting, up []int32
	kind       pgKind
	down       bool // the state has the token down
	// located is where Ceph says each object of the PG is (pg ls), or nil.
	located *located
	// unread: the state is one that pg ls lists, and its details were not read, or are older and say otherwise, or do
	// not account for every object: which members are complete is not known.
	unread bool
	// unreadWhy says why, for an unread PG.
	unreadWhy string
	// changed: the details are newer than the list and no longer list the PG, and it cannot be judged clean (the list
	// said it was not active, or the two reads may have seen different OSD maps): its state changed between the reads.
	changed bool
	// lastHolders: for a PG that is not active and not located now, the OSDs of Ceph's last locations of its objects at
	// the same up set; nil when there were none.
	lastHolders []int32
}

// holdersUnknown: which OSDs hold the objects of the PG is not known, so an OSD that no set of it names may hold its
// only copy as a stray: Ceph's details were not read for a state pg ls lists, or a state token is not listed and no
// details say where the objects are.
func (pg pullPG) holdersUnknown() bool {
	return (pg.unread || pg.kind == kindUnlisted && pg.located == nil && !pg.changed) && pg.lastHolders == nil
}

// located is where Ceph says the objects of a PG are: the members that miss no object, and each set of members that
// holds the same objects. Ceph tracks each object that a member misses, with the members that hold it; the objects
// that no member misses are on every acting member, and their count is num_objects less the others.
type located struct {
	avail   []cephcmd.PGShard
	sets    []cephcmd.PGLocation
	unfound bool
	// counted: the statistics are valid, so the sets account for every object. Else the count of objects that no
	// member misses may be wrong or left out, and the acting set stands for them.
	counted bool
}

// locatedOf checks a PG of pg ls: nil when Ceph's answer has no locations, or valid statistics that do not add up.
func locatedOf(d cephcmd.PGDetail) *located {
	if !d.Located {
		return nil
	}
	var sum int64
	for _, l := range d.Locations {
		sum += l.Objects
	}
	if !d.StatsInvalid && sum != d.Objects {
		return nil
	}
	l := &located{avail: d.AvailNoMissing, sets: d.Locations, unfound: d.Unfound > 0, counted: !d.StatsInvalid}
	for _, set := range d.Locations {
		l.unfound = l.unfound || len(set.Shards) == 0 && set.Objects > 0
	}
	return l
}

// distinct counts the members of a set that are not in gone: shards for erasure coding, OSDs for replicas.
func distinct(set []cephcmd.PGShard, gone map[int32]bool, erasure bool) int {
	seen := map[int]bool{}
	for _, m := range set {
		if gone[m.OSD] {
			continue
		}
		key := int(m.OSD)
		if erasure {
			key = m.Shard
		}
		seen[key] = true
	}
	return len(seen)
}

// touches says whether a set has a member in gone.
func touches(set []cephcmd.PGShard, gone map[int32]bool) bool {
	return slices.ContainsFunc(set, func(m cephcmd.PGShard) bool { return gone[m.OSD] })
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
	// byOSD are the PGs (indices) whose acting or up set, or whose objects as Ceph locates them, hold an OSD.
	byOSD map[int32][]int
	osds  map[int32]*cluster.OSD
	// flags are the cluster flags.
	flags []string
	// readAgo is the age of settled data (settled): a verdict from them stands as computed. 0: not settled.
	readAgo time.Duration
	// dataAt is when the oldest data it uses were read (zero: none); now is the clock of the verdict.
	dataAt time.Time
	now    func() time.Time
	// lastVerified: the last full placement check of the connection was verified (PlacementMemory).
	lastVerified bool
	// snap is what the judge was made from, for the CRUSH result of the placement groups that miss copies (raws, made
	// once and only for those).
	snap    *cluster.Snapshot
	rawOnce sync.Once
	raws    *rawSets
	// outs are the CRUSH results with the down OSDs that are in taken as out, made once (nil where they cannot be).
	outOnce sync.Once
	outs    *placement.Snapshot
}

// unplacedPG is why one group of the drive does not get its copies back by waiting.
type unplacedPG struct {
	pg pullPG
	// down are the OSDs of the cause; staysIn why Ceph keeps one of them in, room that out they would give room.
	down    []int32
	staysIn string
	room    bool
}

// LastCheck tells the judge whether the last full placement check of the connection was verified
// (PlacementMemory.Verified): with settled data, a check that is unverified only because the data are not current
// then does not block.
func (j *PullJudge) LastCheck(verified bool) { j.lastVerified = verified }

// NewPullJudge prepares the judgement of pulls from snap.
func NewPullJudge(snap *cluster.Snapshot, check *PlacementCheck) *PullJudge {
	j := &PullJudge{check: check, pools: map[int64]pullPool{}, byOSD: map[int32][]int{}, osds: osdIndex(snap), flags: snap.Flags, now: time.Now, snap: snap}
	for _, p := range []cluster.Part{cluster.PartOSDMap, cluster.PartPGs, cluster.PartPGDetails} {
		if at := snap.Part(p).DataAt; !at.IsZero() && (j.dataAt.IsZero() || at.Before(j.dataAt)) {
			j.dataAt = at
		}
	}
	briefs, listed := snap.PGBriefs()
	if f := snap.Freshness(cluster.PartOSDMap, cluster.PartPGs); f.Stale {
		j.stale = "the OSD map or the placement groups are not current"
		if ago, ok := settleOf(snap).settled(); ok {
			j.readAgo = max(ago, time.Second)
		}
	}
	for _, p := range snap.Pools {
		pp := pullPool{erasure: p.Type == "erasure", k: 1, minSize: p.MinSize, known: true, name: p.Name, size: p.Size, rule: p.CrushRule}
		if pp.erasure {
			if p.K == nil || *p.K < 1 {
				pp.known, pp.reason = false, "the erasure code profile of pool "+p.Name+" gives no k"
			} else {
				pp.k = *p.K
			}
		}
		j.pools[p.ID] = pp
	}
	details, read := snap.PGDetails()
	j.addPGs(briefs, details, snap.Part(cluster.PartPGDetails), snap.Part(cluster.PartPGs), listed == read, snap.KnownLocations())
	return j
}

// addPGs indexes the PG list with the details of pg ls (part) read for it (listed: the part of the list). sameEpoch:
// the list and the details were read at the same OSD map epoch. known are the last details that located the objects of
// each PG.
func (j *PullJudge) addPGs(briefs []cephcmd.PGBrief, all []cephcmd.PGDetail, part, listed cluster.Status, sameEpoch bool,
	known map[cephcmd.PGID]cephcmd.PGDetail) {
	j.read = briefs != nil
	details := map[cephcmd.PGID]cephcmd.PGDetail{}
	if part.HasData() {
		for _, d := range all {
			details[d.PGID] = d
		}
	}
	// The newer read wins: details read before the list count only for a PG they show in the same state and sets.
	newer := part.HasData() && !part.DataAt.Before(listed.DataAt)
	// Only an OSD map change moves an up set: a PG of both reads with another up set shows one between them (an OSD
	// down, up or out, CRUSH, upmap, pool size). pg_temp moves only acting, so a finished backfill does not count, though
	// it is a new epoch. Ceph marks a dead OSD down only after its heartbeat grace (about 20 s): until then it looks
	// healthy in both reads, as for any clean PG.
	for _, b := range briefs {
		if d, ok := details[b.PGID]; ok && !slices.Equal(d.Up, b.Up) {
			sameEpoch = false
		}
	}
	for _, b := range briefs {
		pg := pullPG{id: b.PGID, pool: b.PGID.Pool, state: b.State, acting: b.Acting, up: b.Up, unreadWhy: detailsWhy(part)}
		d, ok := details[b.PGID]
		same := ok && d.State == b.State && slices.Equal(d.Acting, b.Acting) && slices.Equal(d.Up, b.Up)
		switch {
		case ok && (newer || same):
			pg.state, pg.acting, pg.up, pg.located = d.State, d.Acting, d.Up, locatedOf(d)
			pg.unreadWhy = pick(d.Located, "do not account for every object", "gave no object locations (this Ceph does not report them)")
		case ok:
			pg.unreadWhy = "are older than the placement group list and say otherwise"
		case newer && cephcmd.InPGLs(b.State):
			// Newer details leave out a PG the list shows in a listed state: by then it had no token that pg ls lists. A
			// PG that was active then finished (backfilling, then peering with acting = up, then active+clean), so at the
			// same OSD map epoch it is judged clean on the up set, whose members are complete: an old pg_temp member is
			// not needed any more. Not judged: one that became active+clean+inconsistent in those seconds (a scrub
			// that ends between the reads).
			if sameEpoch && cephcmd.HasState(b.State, "active") {
				pg.state, pg.acting = "active+clean", slices.Clone(b.Up)
			} else {
				pg.changed = true
			}
		case part.HasData():
			pg.unreadWhy = "do not include it: they were read before it was not clean"
		}
		// A PG that is not active for some seconds (peering) and that pg ls does not locate now: Ceph's last locations at
		// the same up set are its holders, besides its sets (CephReader round 19).
		if k, ok := known[b.PGID]; ok && pg.located == nil && kindOf(pg.state, pg.acting, pg.up) == kindInactive && slices.Equal(k.Up, pg.up) {
			for _, set := range append([]cephcmd.PGLocation{{Shards: k.AvailNoMissing}}, k.Locations...) {
				for _, m := range set.Shards {
					pg.lastHolders = append(pg.lastHolders, m.OSD)
				}
			}
		}
		j.add(pg)
	}
}

// detailsWhy says why the details of PGs in a listed state are not known.
func detailsWhy(s cluster.Status) string {
	switch {
	case s.Cause == cluster.CauseTooLarge:
		return "were too large to read"
	case s.State == cluster.StateDenied:
		return "were refused (the key may not run `pg ls`)"
	}
	return "were not read"
}

// add indexes one placement group.
func (j *PullJudge) add(pg pullPG) {
	pg.kind = kindOf(pg.state, pg.acting, pg.up)
	pg.down = slices.Contains(strings.Split(pg.state, "+"), "down")
	pg.unread = pg.located == nil && cephcmd.InPGLs(pg.state) && !pg.changed
	if pg.located != nil && pg.located.unfound && pg.kind < kindUnfound && pg.kind != kindUnlisted {
		pg.kind = kindUnfound // unfound objects without the state recovery_unfound (norecover, or recovery not there yet)
	}
	i := len(j.pgs)
	j.pgs = append(j.pgs, pg)
	for _, o := range pg.holders() {
		if !slices.Contains(j.byOSD[o], i) {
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
		if j.down(id) {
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

// judgedLoss is the judge's account of a loss of gone in one pool, for the simulator, of the PGs the engine leaves
// uncertain: with the same effect per PG as a pull.
type judgedLoss struct {
	// lost lose their data; stops keep it, but their I/O stops.
	lost, stops []cephcmd.PGID
	// canLose can lose their data: what a pull calls "may be the last copy".
	canLose int
	// known are every PG of the pool the judge knows, which the simulator does not count again.
	known map[cephcmd.PGID]bool
	// decided are the PGs whose effect the judge is sure of: lost, stops, or unharmed. They are not uncertain.
	decided map[cephcmd.PGID]bool
}

// lossCounts judges the loss of gone for the PGs of a pool that the engine leaves uncertain (engine). complete: no
// other OSD is lost (as for mayNeed). A PG that no set names an OSD of gone in is unharmed when its holders are known
// and it does not wait for a lost OSD.
func (j *PullJudge) lossCounts(pool int64, gone map[int32]bool, complete bool, engine map[cephcmd.PGID]bool) judgedLoss {
	out := judgedLoss{known: map[cephcmd.PGID]bool{}, decided: map[cephcmd.PGID]bool{}}
	held := map[int]bool{}
	for o := range gone {
		for _, i := range j.byOSD[o] {
			held[i] = true
		}
	}
	anyDown := slices.ContainsFunc(slices.Collect(maps.Keys(gone)), j.down)
	for i, pg := range j.pgs {
		if pg.pool != pool {
			continue
		}
		out.known[pg.id] = true
		if !engine[pg.id] {
			continue // the engine counts it
		}
		if !held[i] {
			// Waits for a lost OSD (what mayNeed counts), or misses copies while a lost OSD is down: Ceph has not rebuilt
			// everything without it yet, which a pull calls "wait" (PullRunner P3).
			waits := pg.kind.waits() && !complete || anyDown
			if !pg.holdersUnknown() && pg.kind != kindUnreported && !waits {
				out.decided[pg.id] = true
			}
			continue
		}
		switch e, _ := j.effectOf(pg, gone); {
		case e == effLost:
			out.lost = append(out.lost, pg.id)
			out.decided[pg.id] = true
		case e == effStops:
			out.stops = append(out.stops, pg.id)
			out.decided[pg.id] = true
		case slices.Contains(maybeLost, e):
			out.canLose++
			if e == effRecent {
				out.stops = append(out.stops, pg.id) // fewer than k acting members: its I/O stops as well
			}
		case e == effIntact || e == effNone || e == effMoving:
			out.decided[pg.id] = true
		}
	}
	slices.SortFunc(out.lost, cephcmd.PGID.Compare)
	slices.SortFunc(out.stops, cephcmd.PGID.Compare)
	return out
}

// effect of a pull on one placement group that has a copy on the drive.
type effect int

const (
	effIntact         effect = iota // clean, and keeps min_size
	effMissing                      // keeps more than k and min_size, but copies are missing or data moves
	effRecovering                   // keeps more than k and min_size, but recovery is not done
	effStops                        // keeps k, falls below min_size
	effUnlisted                     // a state token that is not listed
	effUnreported                   // no current state
	effInactive                     // not active
	effUnfound                      // objects unfound
	effDiffering                    // copies differ
	effRecoveringK                  // recovery is not done and exactly k are left
	effShownLast                    // fewer than k by the shown set, which is not the full story
	effLost                         // fewer than k left
	effUnknownPool                  // its pool is not known
	effUnread                       // which members are complete is not known: the details were not read
	effNone                         // Ceph locates no object of it on the drive, and it keeps min_size
	effUncounted                    // too few acting members for the objects no member misses, whose count is not valid
	effMoving                       // Ceph locates every object and nothing is missing: data only moves (misplaced objects)
	effRecent                       // fewer than k acting members stay: objects written since Ceph counted have too few copies
	effUnfoundCounted               // unfound objects, and Ceph counts objects only on the drive: unfound ones, or last copies
	effDisagree                     // Ceph counts objects only on the drive, and says another member misses no object
	effChanged                      // its state changed between the PG list and the newer details
)

// maybeLost are the effects that can lose data, which a pull calls "may be the last copy".
var maybeLost = []effect{effUnreported, effShownLast, effInactive, effUnfound, effDiffering, effRecoveringK, effUncounted,
	effRecent, effUnfoundCounted, effDisagree}

// effectOf is the effect of losing gone on one placement group, and the objects it loses. Where Ceph locates the
// objects, it decides; else the acting set is counted: positions for erasure coding, distinct OSDs for replicas.
func (j *PullJudge) effectOf(pg pullPG, gone map[int32]bool) (effect, int64) {
	p, ok := j.pools[pg.pool]
	if !ok || !p.known {
		return effUnknownPool, 0
	}
	if pg.changed {
		return effChanged, 0
	}
	members, kept := usableCopies(pg.acting, gone, p.erasure)
	onDrive := kept < members
	if l := pg.located; l != nil {
		onDrive = onDrive || slices.ContainsFunc(l.sets, func(set cephcmd.PGLocation) bool { return touches(set.Shards, gone) })
	}
	switch {
	case !onDrive && pg.kind == kindUnreported:
		return effUnreported, 0
	case !onDrive && pg.kind == kindInactive:
		return effInactive, 0
	case !onDrive && pg.kind == kindUnlisted:
		return effUnlisted, 0
	case !onDrive && pg.located != nil:
		return effNone, 0 // in a set, but Ceph locates none of its objects there
	case !onDrive:
		return effMissing, 0 // only in the up set: a backfill target, data moves to it
	case pg.kind == kindUnreported:
		return effUnreported, 0
	case kept < p.k && (pg.kind == kindInactive || pg.kind == kindUnlisted):
		return effShownLast, 0
	case pg.kind == kindUnlisted:
		return effUnlisted, 0
	case pg.kind == kindInactive:
		return effInactive, 0
	case pg.located != nil:
		return j.locatedEffect(pg, p, gone)
	case kept < p.k && pg.unread:
		return effShownLast, 0
	case kept < p.k:
		return effLost, 0
	case pg.kind == kindUnfound:
		return effUnfound, 0
	case pg.kind == kindDiffering:
		return effDiffering, 0
	case (pg.kind == kindRecovering || pg.unread && !undersizedOnly(pg.state)) && kept == p.k:
		return effRecoveringK, 0
	case kept < p.minSize:
		return effStops, 0
	case pg.unread:
		return effUnread, 0
	case pg.kind == kindRecovering:
		return effRecovering, 0
	case pg.kind == kindComplete:
		return effMissing, 0
	}
	return effIntact, 0
}

// undersizedOnly: the state is undersized with no recovery pending, so the members left are complete.
func undersizedOnly(state string) bool {
	return cephcmd.HasState(state, "undersized") && !cephcmd.HasState(state, "recovering") && !cephcmd.HasState(state, "recovery_wait") &&
		!cephcmd.HasState(state, "recovery_toofull") && !cephcmd.HasState(state, "forced_recovery")
}

// backfillTarget: the member is in the up set and not in the acting set (for erasure coding, at its shard's position).
func backfillTarget(pg pullPG, m cephcmd.PGShard, erasure bool) bool {
	if erasure {
		at := func(set []int32) bool { return m.Shard >= 0 && m.Shard < len(set) && set[m.Shard] == m.OSD }
		return at(pg.up) && !at(pg.acting)
	}
	return slices.Contains(pg.up, m.OSD) && !slices.Contains(pg.acting, m.OSD)
}

// locatedEffect is the effect on an active PG whose objects Ceph locates.
//   - Data: the holders of a location set are its members and those that Ceph says miss no object (avail, strays
//     included), less backfill targets (only in the up set, never a copy that stays). Objects whose holders keep fewer
//     than k without the drive are lost, unless the PG has unfound objects, which Ceph counts with the primary.
//   - Ceph's counts can be about a minute old, and a write reaches every acting member before Ceph acknowledges it
//     (a member behind gets the object first; backfill and async recovery targets are not acting). So with fewer than
//     k acting members left, objects written since the count have too few copies, whatever the counts say.
//   - I/O: the PG stays active while the acting members that stay, behind or not, are at least min_size; a stray that
//     holds the data serves none.
func (j *PullJudge) locatedEffect(pg pullPG, p pullPool, gone map[int32]bool) (effect, int64) {
	l := pg.located
	target := func(m cephcmd.PGShard) bool { return backfillTarget(pg, m, p.erasure) }
	avail := slices.DeleteFunc(slices.Clone(l.avail), target)
	unfound := l.unfound || pg.kind == kindUnfound
	// lost: the objects of sets that keep too few holders; alone: of sets whose own members keep too few, which avail
	// may contradict.
	var lost, alone int64
	for _, set := range l.sets {
		if len(set.Shards) == 0 || !touches(set.Shards, gone) {
			continue
		}
		members := slices.DeleteFunc(slices.Clone(set.Shards), target)
		if distinct(members, gone, p.erasure) >= p.k {
			continue
		}
		alone += set.Objects
		if distinct(append(members, avail...), gone, p.erasure) < p.k {
			lost += set.Objects
		}
	}
	_, kept := usableCopies(pg.acting, gone, p.erasure)
	switch {
	case lost > 0 && !unfound:
		return effLost, lost
	case !l.counted && kept < p.k:
		return effUncounted, 0
	case kept < p.k:
		return effRecent, 0
	case alone > 0 && unfound:
		return effUnfoundCounted, 0
	case alone > 0:
		return effDisagree, 0
	case unfound && j.downIn(pg, gone):
		return effUnfound, 0 // Ceph probes every up OSD that may hold unfound objects, so only a down one may hold them
	case pg.kind == kindDiffering:
		return effDiffering, 0
	case kept < p.minSize:
		return effStops, 0
	case unfound || cephcmd.HasState(pg.state, "degraded") || cephcmd.HasState(pg.state, "undersized"):
		return effMissing, 0
	}
	return effMoving, 0
}

// down: the OSD map says that the OSD is down.
func (j *PullJudge) down(id int32) bool {
	o := j.osds[id]
	return o != nil && !o.Up
}

// downIn: an OSD of gone that the PG names (its sets, or Ceph's locations of its objects) is down.
func (j *PullJudge) downIn(pg pullPG, gone map[int32]bool) bool {
	for _, o := range pg.holders() {
		if gone[o] && j.down(o) {
			return true
		}
	}
	return false
}

// holders are the OSDs a PG names: its acting and up sets, and Ceph's locations of its objects.
func (pg pullPG) holders() []int32 {
	out := slices.Concat(pg.acting, pg.up, pg.lastHolders)
	if pg.located != nil {
		for _, set := range append([]cephcmd.PGLocation{{Shards: pg.located.avail}}, pg.located.sets...) {
			for _, m := range set.Shards {
				out = append(out, m.OSD)
			}
		}
	}
	return slices.DeleteFunc(out, func(o int32) bool { return o == cephcmd.NoOSD })
}

// othersComplete are the OSDs that Ceph says miss no object of a PG and that stay without gone, less backfill targets.
func (j *PullJudge) othersComplete(pg pullPG, gone map[int32]bool) []int32 {
	var out []int32
	for _, m := range pg.located.avail {
		if !gone[m.OSD] && !backfillTarget(pg, m, j.pools[pg.pool].erasure) && !slices.Contains(out, m.OSD) {
			out = append(out, m.OSD)
		}
	}
	return out
}

// Judge says what pulling a drive does when osds are on it. complete: no other OSD is on it.
func (j *PullJudge) Judge(ctx context.Context, osds []int32, complete bool) Pull {
	osds = slices.Compact(slices.Sorted(slices.Values(osds)))
	p := Pull{OSDs: append([]int32{}, osds...), Partial: !complete}
	if !j.read {
		p.Verdict, p.Reason = PullUnknown, "The placement groups are not read, so whether data would be lost is not known."
		return p
	}
	gone := map[int32]bool{}
	// An OSD that is out and still holds PGs: data moves off it while one of them is backfilling or waits for it;
	// else Ceph has not moved them off (draining). A flag that stops the backfill of an out OSD's PGs stops it
	// (paused); the verdict then follows its PGs, and waiting does not help. norecover pauses the OSDs' recovery queue,
	// which also runs backfill.
	var draining, movingOff, paused []string
	stop := ""
	for _, f := range []string{"nobackfill", "norebalance", "norecover"} {
		if stop == "" && slices.Contains(j.flags, f) {
			stop = f
		}
	}
	held := map[int]bool{}
	for _, id := range osds {
		gone[id] = true
		if o := j.osds[id]; o != nil && !o.In && len(j.byOSD[id]) > 0 {
			switch {
			case stop != "":
				paused = append(paused, osdName(id))
			case slices.ContainsFunc(j.byOSD[id], func(i int) bool {
				return cephcmd.HasState(j.pgs[i].state, "backfilling") || cephcmd.HasState(j.pgs[i].state, "backfill_wait")
			}):
				movingOff = append(movingOff, osdName(id))
			default:
				draining = append(draining, osdName(id))
			}
		}
		for _, i := range j.byOSD[id] {
			held[i] = true
		}
	}
	count := map[effect]int{}
	var unknownPools, unlisted []string
	var repair []cephcmd.PGID
	var lostObjects int64
	chunks := false // objects of erasure coding are lost: too few chunks are left, not one copy
	var unreadWhy []string
	var others []int32        // the OSDs that Ceph says miss no object of a PG whose objects it also counts only on the drive
	var unplaced []unplacedPG // the drive's groups that miss copies or recover and that waiting does not give them back
	for i := range held {
		pg := j.pgs[i]
		e, objects := j.effectOf(pg, gone)
		count[e]++
		if e == effMissing || e == effRecovering {
			if u, ok := j.unplaceable(ctx, pg); ok {
				unplaced = append(unplaced, u)
			}
		}
		lostObjects += objects
		chunks = chunks || objects > 0 && j.pools[pg.pool].erasure
		switch e {
		case effDisagree:
			others = append(others, j.othersComplete(pg, gone)...)
		case effUnread:
			unreadWhy = append(unreadWhy, pg.unreadWhy)
		case effUnknownPool:
			unknownPools = append(unknownPools, j.pools[pg.pool].reason)
		case effDiffering:
			repair = append(repair, pg.id)
		case effUnlisted:
			unlisted = append(unlisted, pg.state)
		}
	}
	need := j.mayNeed(gone, complete)
	// The PGs without a copy on the drive that it may still matter to. strays: PGs whose holders are not known, of which
	// the drive may hold the only copy as a stray.
	otherMissing, unclean, unreported, strays := 0, 0, 0, 0
	var straysWhy []string
	for i, pg := range j.pgs {
		if pg.kind != kindClean && !held[i] {
			unclean++
		}
		switch {
		case held[i]:
		case pg.kind == kindUnreported:
			unreported++
		case pg.kind != kindClean && pg.holdersUnknown():
			strays++
			straysWhy = append(straysWhy, pick(pg.unread, "Ceph's details of which OSDs hold their objects "+cmp.Or(pg.unreadWhy, "were not read"),
				"a state that this plugin does not know ("+pg.state+")"))
		}
		if !held[i] && !pg.kind.waits() && pg.kind != kindClean && len(need.down) > 0 {
			otherMissing++
			// A group that CRUSH still gives an OSD of the drive, which is down, is the drive's own too.
			if j.rawHolds(ctx, pg, gone) {
				if u, ok := j.unplaceable(ctx, pg); ok {
					unplaced = append(unplaced, u)
				}
			}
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
	part(count[effShownLast], "keeps too few copies or chunks without it by the set shown, which may not be the full story (the PG is not active, or which members are complete is not known)",
		"keep too few copies or chunks without it by the sets shown, which may not be the full story (the PGs are not active, or which members are complete is not known)")
	part(count[effUncounted], "keeps too few acting members without it for the objects that no member misses (Ceph's count of them is not valid)",
		"keep too few acting members without it for the objects that no member misses (Ceph's count of them is not valid)")
	part(count[effRecent], "keeps fewer acting members without it than it needs to read its data: objects written since Ceph last counted (its counts can be about a minute old) have too few copies or chunks",
		"keep fewer acting members without it than they need to read their data: objects written since Ceph last counted (its counts can be about a minute old) have too few copies or chunks")
	part(count[effUnfoundCounted], "has unfound objects, and Ceph counts objects of it only on this drive: they may be the unfound ones, which this drive does not hold, or last copies",
		"have unfound objects, and Ceph counts objects of them only on this drive: they may be the unfound ones, which this drive does not hold, or last copies")
	if n := count[effDisagree]; n > 0 {
		slices.Sort(others)
		others = slices.Compact(others)
		why = append(why, pgs(n)+" with a copy on it "+pick(n == 1, "has", "have")+" objects that Ceph counts only on this drive, while it also says that "+
			and(names(others))+" "+pick(len(others) == 1, "misses", "miss")+" no object: which is true is not known")
	}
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
	part(count[effRecoveringK], "keeps exactly the copies or chunks it needs without it, and nothing shows that each is complete: one may be a member still recovering",
		"keep exactly the copies or chunks they need without it, and nothing shows that each is complete: one may be a member still recovering")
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
	maybe := need.pgs
	for _, e := range maybeLost {
		maybe += count[e]
	}
	if count[effRecovering] > 0 {
		n := count[effRecovering]
		why = append(why, "recovery of "+pgs(n)+" with a copy on it is not done: wait; a pull now can lose objects that only this drive holds")
	}
	missing := count[effMissing] + otherMissing
	if missing > 0 {
		why = append(why, pgs(missing)+pick(otherMissing > 0, " of the cluster", " with a copy on it")+" "+pick(missing == 1, "misses copies or moves", "miss copies or move")+" data")
		// Not "yet" where the rule cannot place any of them: waiting does not rebuild them (CannotPlace says so).
		if len(need.down) > 0 && maybe == 0 && len(unplaced) < missing {
			why = append(why, and(names(need.down))+" "+pick(len(need.down) == 1, "is", "are")+" down: Ceph has not rebuilt everything without "+pick(len(need.down) == 1, "it", "them")+" yet")
		}
	}
	if len(draining) > 0 {
		why = append(why, and(draining)+" "+pick(len(draining) == 1, "is", "are")+" out and still "+pick(len(draining) == 1, "holds", "hold")+" placement groups: Ceph has not moved them off, and may have nowhere to move them")
	}
	off := ""
	if len(movingOff) > 0 {
		off = and(movingOff) + pick(len(movingOff) == 1, " is out, and data is moving off it", " are out, and data is moving off them")
		why = append(why, off)
	}
	if len(paused) > 0 {
		off = and(paused) + pick(len(paused) == 1, " is out, and Ceph does not move its data off while ", " are out, and Ceph does not move their data off while ") +
			stop + " is set"
		why = append(why, off)
	}
	if len(unlisted) > 0 {
		slices.Sort(unlisted)
		unlisted = slices.Compact(unlisted)
		why = append(why, pgs(count[effUnlisted])+" with a copy on it "+pick(count[effUnlisted] == 1, "has a state", "have states")+" that this plugin does not know ("+
			strings.Join(unlisted[:min(len(unlisted), 3)], ", ")+pick(len(unlisted) > 3, ", …", "")+")")
	}
	// A PG with fewer than k acting members left stops I/O too.
	lost, stops, recovering := count[effLost], count[effStops]+count[effRecent], count[effRecovering]
	stopsWords := ""
	if stops > 0 {
		stopsWords = pgs(stops) + " " + pick(stops == 1, "falls", "fall") + " below min_size and " + pick(stops == 1, "stops", "stop") + " I/O"
	}
	reason := sentence(strings.Join(why, "; "))
	old := ""
	if j.stale != "" && j.readAgo == 0 {
		old = "The data is not current (" + j.stale + "); when it was read: "
	}
	clean := "every placement group is clean"
	switch m := count[effMoving]; {
	case m > 0:
		// Not clean: data is moving, and Ceph locates every object of those PGs on members that stay.
		clean = pgs(m) + " on it " + pick(m == 1, "is", "are") + " moving to other OSDs (data is moving), and Ceph locates every object of " +
			pick(m == 1, "it", "them") + " on members that stay"
		if unclean > 0 {
			clean += "; " + pgs(unclean) + " of the cluster " + pick(unclean == 1, "is", "are") + " not clean, without a copy here"
		}
	case unclean > 0:
		clean = "the placement groups on it are clean; " + pgs(unclean) + " of the cluster " + pick(unclean == 1, "is", "are") + " not, without a copy here"
	}
	// passes: with settled data, a check unverified only because the data are not current, after a verified full check.
	passes := j.readAgo > 0 && j.check != nil && j.check.notCurrent && j.lastVerified
	switch {
	case lost > 0:
		p.Verdict, p.PGs, p.StopsIO = PullLastCopy, lost, stops
		p.Reason = pgs(lost) + " " + pick(lost == 1, "keeps", "keep") + " too few copies to read the data without it"
		if lostObjects > 0 {
			p.Reason += " (" + strconv.FormatInt(lostObjects, 10) + pick(lostObjects == 1, " object", " objects") +
				pick(chunks, " by Ceph's count: too few copies or chunks are left without it)", " that Ceph locates only on it)")
		}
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
	case count[effChanged] > 0:
		n := count[effChanged]
		p.Verdict, p.PGs = PullUnknown, n
		p.Reason = "Whether data would be lost is not known: " + pgs(n) + " with a copy on it " + pick(n == 1, "changed its", "changed their") +
			" state between two reads of Ceph (the placement group list and the newer details); the next read tells."
		if reason != "" {
			p.Reason += " " + reason
		}
	case count[effUnread] > 0:
		n := count[effUnread]
		p.Verdict, p.PGs = PullUnknown, n
		p.Reason = "Whether data would be lost is not known: " + pgs(n) + " with a copy on it " + pick(n == 1, "is", "are") +
			" not clean, and Ceph's details of which members hold every object " + and(slices.Compact(slices.Sorted(slices.Values(unreadWhy)))) + "."
		if reason != "" {
			p.Reason += " " + reason
		}
	case missing > 0 || recovering > 0 || len(draining) > 0:
		p.Verdict, p.PGs, p.Reason = PullMissing, missing+recovering, reason
		p.CannotPlace = j.cannotPlaceOf(unplaced)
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
	case strays > 0:
		slices.Sort(straysWhy)
		p.Verdict, p.PGs = PullUnknown, strays
		p.Reason = "Whether data would be lost is not known: " + pgs(strays) + " of the cluster " + pick(strays == 1, "is", "are") +
			" not clean and not shown on this drive, and which OSDs hold " + pick(strays == 1, "its", "their") + " objects is not known (" +
			strings.Join(slices.Compact(straysWhy), "; ") + "): this drive may hold " + pick(strays == 1, "its", "their") + " only copy."
	case j.check == nil || j.check.Reliability != Verified && !passes:
		p.Verdict, p.Reason = PullUnknown, sentence(clean)+", but the placement is not verified against the cluster"+checkWhy(j.check)+"."
	case len(held) > count[effNone]:
		n := len(held) - count[effNone]
		p.Verdict, p.PGs = PullInUse, n
		p.Reason = sentence(clean) + " " + strconv.Itoa(n) + " " + pick(n == 1, "has a copy on this drive and keeps", "have a copy on this drive and keep") +
			" another and min_size without it, with one copy fewer until Ceph rebuilds them. " + Alone
	default:
		p.Verdict, p.Reason = PullElsewhere, "No placement group has a copy on this drive; "+clean+". "+Alone
	}
	if off != "" && (p.Verdict == PullInUse || p.Verdict == PullElsewhere) {
		p.Reason = sentence(off) + " " + p.Reason
	}
	if p.Verdict != PullMaybeLast {
		p.Repair = nil
	}
	p.ReadAgo = int(j.age() / time.Second)
	if j.readAgo > 0 && p.Verdict != PullUnknown {
		p.ChangedSinceRead = true
		p.Reason += " Ceph's data were read " + strconv.Itoa(p.ReadAgo) + " s ago, pool settings included: Ceph reports changes since, and none that " +
			"takes an OSD down or out or stops a placement group."
	}
	return p
}

// unplaceable says why waiting does not give a group of the drive its copies back, or false where it does or that is
// not known. Only a group whose up set is smaller than the size of its pool counts. Its CRUSH result before down OSDs
// are taken out tells:
//   - smaller than the size: the rule has no room now;
//   - with down OSDs that are in: Ceph rebuilds only once it marks them out. Where its mark-out model (markOut) says
//     that it does not, waiting does not help; where it does, the result with them out tells whether the rule has room.
//
// Known gap: the CRUSH results are of the OSD map that the engine read, and are not known (the group is not counted)
// where that epoch differs from the one of the PG list (rawSets).
func (j *PullJudge) unplaceable(ctx context.Context, pg pullPG) (unplacedPG, bool) {
	p, ok := j.pools[pg.pool]
	if !ok || j.snap == nil || live(pg.up) >= p.size {
		return unplacedPG{}, false
	}
	j.rawOnce.Do(func() { j.raws = newRawSets(ctx, j.snap) })
	raw, known := j.raws.raw(pg.id)
	if !known {
		return unplacedPG{}, false
	}
	if live(raw) < p.size {
		return unplacedPG{pg: pg, down: j.downOfRule(p.rule)}, true
	}
	var downIn []int32
	for _, o := range raw {
		if x := j.osds[o]; o != cephcmd.NoOSD && x != nil && !x.Up && x.In {
			downIn = append(downIn, o)
		}
	}
	if len(downIn) == 0 {
		return unplacedPG{}, false
	}
	gone := map[int32]bool{}
	for _, o := range downIn {
		gone[o] = true
	}
	room := j.roomWithout(ctx, pg, p.size)
	if mo := markOut(j.snap, gone); mo.Automatic < len(downIn) {
		why := "Ceph keeps it in"
		if len(mo.Reasons) > 0 {
			why = mo.Reasons[0]
		}
		return unplacedPG{pg: pg, down: downIn, staysIn: cut(why), room: room}, true
	}
	if !room {
		return unplacedPG{pg: pg, down: downIn}, true
	}
	return unplacedPG{}, false
}

// rawHolds says that the CRUSH result of a group, before down OSDs are taken out, names an OSD of the drive.
func (j *PullJudge) rawHolds(ctx context.Context, pg pullPG, gone map[int32]bool) bool {
	if j.snap == nil {
		return false
	}
	j.rawOnce.Do(func() { j.raws = newRawSets(ctx, j.snap) })
	raw, known := j.raws.raw(pg.id)
	return known && slices.ContainsFunc(raw, func(o int32) bool { return gone[o] })
}

// roomWithout says that the rule places every copy of a group once the down OSDs that are in are out.
func (j *PullJudge) roomWithout(ctx context.Context, pg pullPG, size int) bool {
	j.outOnce.Do(func() {
		base := j.snap.Placement()
		if base == nil {
			return
		}
		var changes []placement.Change
		for _, o := range j.snap.OSDs {
			if o.Exists && !o.Up && o.In {
				changes = append(changes, placement.MarkOut(o.ID))
			}
		}
		if out, err := base.Derive(ctx, changes...); err == nil {
			j.outs = out
		}
	})
	if j.outs == nil {
		return false
	}
	m, err := j.outs.MapPG(ctx, placement.PGID{Pool: pg.id.Pool, PS: pg.id.PS})
	return err == nil && live(m.Raw) >= size
}

// cannotPlaceOf is what the groups that waiting does not help say together: how many they are, the OSDs of their
// causes, why Ceph keeps one in, and whether a mark-out gives every one of them room. nil for none.
func (j *PullJudge) cannotPlaceOf(groups []unplacedPG) *CannotPlace {
	if len(groups) == 0 {
		return nil
	}
	down := map[int32]bool{}
	c := &CannotPlace{PGs: len(groups), Room: true}
	for _, g := range groups {
		for _, o := range g.down {
			down[o] = true
		}
		if c.StaysIn == "" {
			c.StaysIn = g.staysIn
		}
		c.Room = c.Room && g.staysIn != "" && g.room
	}
	c.Down = slices.Sorted(maps.Keys(down))
	return c
}

// downOfRule are the OSDs that are down and that a rule takes from: those that would give it room again.
func (j *PullJudge) downOfRule(rule int64) []int32 {
	var out []int32
	for _, o := range j.ruleOSDs(rule) {
		if x := j.osds[o]; x != nil && x.Exists && !x.Up && !x.Destroyed {
			out = append(out, o)
		}
	}
	return out
}

// ruleOSDs are the OSDs that a rule takes from: those below its root bucket, of its device class.
func (j *PullJudge) ruleOSDs(id int64) []int32 {
	i := slices.IndexFunc(j.snap.CrushRules, func(r cluster.CrushRule) bool { return r.ID == id })
	if i < 0 {
		return nil
	}
	rule := j.snap.CrushRules[i]
	buckets := map[int32]cluster.CrushBucket{}
	var stack []int32
	for _, b := range j.snap.CrushBuckets {
		buckets[b.ID] = b
		if b.Name == rule.Root {
			stack = append(stack, b.ID)
		}
	}
	var out []int32
	seen := map[int32]bool{}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[id] {
			continue
		}
		seen[id] = true
		if id >= 0 {
			if o := j.osds[id]; o != nil && (rule.Class == "" || o.Class == rule.Class) {
				out = append(out, id)
			}
			continue
		}
		stack = append(stack, buckets[id].Children...)
	}
	return out
}

// age is how long ago the oldest data the judge uses were read: at least the age of settled data.
func (j *PullJudge) age() time.Duration {
	age := j.readAgo
	if !j.dataAt.IsZero() && j.now != nil {
		age = max(age, j.now().Sub(j.dataAt))
	}
	return age
}

// current: the data the judge uses are current, or settled. Else a pull with them is not known, or only maybe the
// last copy; the simulator says the same (PullRunner P2-b).
func (j *PullJudge) current() bool { return j.stale == "" || j.readAgo > 0 }

// settleFacts are what decides whether data that status reports as changed since their read still give a verdict.
type settleFacts struct {
	at   time.Time // of the snapshot
	conn bool      // the connection is ok
	// status is the status part; parts are the OSD map and the PG list.
	status cluster.Status
	parts  []cluster.Status
	// now is the newest status; atMap, atPGs and atDetails what status said before the OSD map, the PG list and the
	// details were read (atDetails nil when the details were never read).
	now, atMap, atPGs, atDetails *cluster.StatusMark
	// extra are the marks of other parts that the data use (the usage of the OSDs).
	extra []*cluster.StatusMark
	// mapEpoch is the epoch of the OSD map read; osds, up and in count its OSDs.
	mapEpoch     uint32
	osds, up, in int
}

// settleOf gathers the facts of snap.
func settleOf(snap *cluster.Snapshot) settleFacts {
	f := settleFacts{at: snap.Time, conn: snap.Conn.State == cluster.ConnOK, status: snap.Part(cluster.PartStatus),
		parts: []cluster.Status{snap.Part(cluster.PartOSDMap), snap.Part(cluster.PartPGs)}, now: snap.StatusMark(cluster.PartStatus),
		atMap: snap.StatusMark(cluster.PartOSDMap), atPGs: snap.StatusMark(cluster.PartPGs), atDetails: snap.StatusMark(cluster.PartPGDetails),
		mapEpoch: snap.Epoch}
	for _, o := range snap.OSDs {
		if o.Exists {
			f.osds++
		}
		if o.Up {
			f.up++
		}
		if o.In {
			f.in++
		}
	}
	return f
}

// settleWithin bounds the age of settled data.
const settleWithin = time.Minute

// failureChecks are the health checks that a change since the PG list read may not have raised (CephReader round 19);
// any OSD_<CRUSH type>_DOWN is one too.
var failureChecks = []string{"OSD_DOWN", "OSD_ORPHAN", "OSD_FULL", "OSD_OUT_OF_ORDER_FULL", "OSD_BACKFILLFULL", "PG_AVAILABILITY", "PG_DAMAGED",
	"OSD_SCRUB_ERRORS", "OBJECT_UNFOUND", "PG_RECOVERY_FULL", "PG_BACKFILL_FULL", "POOL_FULL", "OSD_TOO_MANY_REPAIRS", "BLUESTORE_SPURIOUS_READ_ERRORS"}

// badStates are the PG states whose count may not have grown since the PG list read. Not peering or activating: after a
// finished backfill a PG peers for some seconds with complete members in its old acting and its new up set, and peering
// for another cause needs an OSD up, down, in or out, which the OSD counts and times catch (CephReader round 19).
var badStates = []string{"degraded", "undersized", "peered", "down", "incomplete", "stale", "unknown", "recovery_unfound", "backfill_unfound",
	"inconsistent", "repair"}

// settled says whether the data still give a verdict, and their age: the data are current, or (Main, CephReader round
// 19 and 20) every part is current or only behind a newer version in status, the newest status is current, at least at
// the epoch of the OSD map read, it shows the OSDs, up and in, of the OSD map read, and compared with the status before
// each read (OSD map, PG list, details) no OSD went up, down, in or out (osd_up_since, osd_in_since), there is no new
// failure check, no count of a bad PG state grew, and the data are at most settleWithin old. Not seen: a swap within a count that did not grow (a drive with read errors raises a check),
// and a pool setting changed since the read (the words say that pool settings are as read). Ceph marks a dead OSD down
// only after its heartbeat grace.
func (f settleFacts) settled() (time.Duration, bool) {
	current := true
	oldest := f.at
	for _, p := range f.parts {
		switch {
		case !p.HasData():
			return 0, false
		case p.State == cluster.StateOK:
			// Current, however long ago it was read: it does not age the data.
		case p.State == cluster.StateStale && p.Cause == cluster.CauseChanged:
			current = false
			oldest = minTime(oldest, p.DataAt)
		default:
			return 0, false
		}
	}
	if current {
		return 0, true
	}
	if !f.conn || f.status.State != cluster.StateOK || f.now == nil || f.atMap == nil || f.atPGs == nil || f.at.Sub(oldest) > settleWithin {
		return 0, false
	}
	n := f.now
	same := func(a *int, b int) bool { return a != nil && *a == b }
	if n.Epoch < f.mapEpoch || !same(n.OSDs, f.osds) || !same(n.Up, f.up) || !same(n.In, f.in) {
		return 0, false
	}
	// Each read is compared with now, not only the OSD map's: an OSD that goes down after the PG list read and before the
	// OSD map read changes the map and status alike (CephReader round 20). The change times count seconds: a down and
	// an up of two OSDs within the second of the last change before a read, with the same counts, are not seen.
	for _, m := range append([]*cluster.StatusMark{f.atMap, f.atPGs, f.atDetails}, f.extra...) {
		if m != nil && !unchanged(n, m) {
			return 0, false
		}
	}
	return f.at.Sub(oldest), true
}

// unchanged: status now shows the OSDs of status before a read, up and in, with the same last change times; no failure
// check it did not have, and no count of a bad PG state that grew.
func unchanged(n, m *cluster.StatusMark) bool {
	same := func(a, b *int) bool { return a != nil && b != nil && *a == *b }
	since := func(a, b *int64) bool { return a != nil && b != nil && *a == *b }
	if !same(n.OSDs, m.OSDs) || !same(n.Up, m.Up) || !same(n.In, m.In) || !since(n.UpSince, m.UpSince) || !since(n.InSince, m.InSince) {
		return false
	}
	for _, c := range n.Checks {
		failure := slices.Contains(failureChecks, c) || strings.HasPrefix(c, "OSD_") && strings.HasSuffix(c, "_DOWN")
		if failure && !slices.Contains(m.Checks, c) {
			return false
		}
	}
	for _, bad := range badStates {
		if badCount(n.PGStates, bad) > badCount(m.PGStates, bad) {
			return false
		}
	}
	return true
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// badCount counts the PGs in a state with the token bad.
func badCount(states []cluster.StateCount, bad string) uint64 {
	var n uint64
	for _, s := range states {
		if cephcmd.HasState(s.State, bad) {
			n += s.Count
		}
	}
	return n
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
	switch {
	case s == "":
		return s
	case strings.HasPrefix(s, "osd."):
		return s + "." // a name keeps its case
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
