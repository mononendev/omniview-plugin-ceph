package analysis

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// LossMode says what happens to the OSDs of a simulated loss.
type LossMode string

const (
	// LossOutage: the OSDs are away for a short time and return with their data, before Ceph marks them out and
	// rebuilds the data elsewhere. Nothing is lost.
	LossOutage LossMode = "outage"
	// LossPermanent: the disks are lost. The OSDs are marked out and Ceph rebuilds what the other OSDs still hold.
	LossPermanent LossMode = "permanent"
)

// Limits of a LossRequest.
const (
	MaxLossOSDs    = 20000 // OSD ids in OSDs, and in each group
	MaxLossBuckets = 1000
	MaxLossGroups  = 256
)

// LossGroup is a physical group that CRUSH does not describe, for example a shelf, with the OSDs in it. The caller
// knows it; the plugin does not.
type LossGroup struct {
	Name string  `json:"name"`
	OSDs []int32 `json:"osds"`
}

// LossRequest names what is lost at the same time: the union of all members.
type LossRequest struct {
	Mode    LossMode
	OSDs    []int32
	Buckets []string // names of CRUSH buckets of any type, hosts included
	Groups  []LossGroup
	// OtherOSDsMayBeOnTheDisks: the caller does not know every OSD on the lost disks (a shelf with OSDs not placed),
	// so other OSDs may be lost too.
	OtherOSDsMayBeOnTheDisks bool
}

// LossTarget is one thing that is lost.
type LossTarget struct {
	Kind string `json:"kind"`           // "osd", "bucket" or "group"
	Name string `json:"name"`           // "osd.3", the bucket name, the group name
	Type string `json:"type,omitempty"` // bucket type
	OSDs int    `json:"osds"`
}

// PoolLoss is the effect on one pool. The counts have the meaning of Protection, for the clean PGs: for the OSDs of one
// host they are those of the survival report. The PGs that are not clean are judged as a pull judges them: those whose
// data is lost or whose I/O stops are counted too, and those the judge decides (also unharmed) leave Uncertain.
type PoolLoss struct {
	Pool    int64  `json:"pool"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Size    int    `json:"size"`
	MinSize int    `json:"min_size"`
	// Verdict is never DataLost for an outage.
	Verdict Verdict `json:"verdict"`
	PGs     int     `json:"pgs"`
	// PGsAffected are in an acting set with a lost OSD, clean or not. The PGs counted below are clean.
	PGsAffected int `json:"pgs_affected"`
	// PGsContinue are certain to serve I/O without the lost OSDs.
	PGsContinue int `json:"pgs_continue"`
	// PGsLoseAvailability served I/O and have fewer than min_size copies or chunks left.
	PGsLoseAvailability int `json:"pgs_lose_availability"`
	// PGsLoseData have too few copies or chunks left to read the data. After an outage the data is back with the OSDs;
	// when the disks are lost it is gone.
	PGsLoseData        int `json:"pgs_lose_data"`
	AlreadyUnavailable int `json:"already_unavailable"`
	AlreadyNoData      int `json:"already_no_data"`
	// UncertainAllLost are PGs that are not known to be clean and can lose their data without the lost OSDs: what the
	// pull verdict of the same OSDs calls "may be the last copy" (too few copies or chunks by the sets shown, unfound
	// objects, copies that differ, not active, ...). They are not in the counts above, and they can lose their data, or
	// their I/O stops.
	UncertainAllLost int `json:"uncertain_all_lost"`
	// DownMayNeed: when the disks are lost, PGs of the pool that may need a lost OSD their shown sets do not name (the
	// same rule as a pull). They stay in Uncertain, and are not in UncertainAllLost. The pool's verdict is then
	// never Survives.
	DownMayNeed *DownMayNeed `json:"down_may_need,omitempty"`
	Examples    []string     `json:"examples"` // PGs with the worst effect, at most MaxExamples
	Reliability Reliability  `json:"reliability"`
	Doubt
	Approximate bool `json:"approximate"`
	// ApproximateReason says why.
	ApproximateReason string        `json:"approximate_reason,omitempty"`
	Err               string        `json:"error,omitempty"` // the engine refuses the pool
	Recovery          *PoolRecovery `json:"recovery,omitempty"`
}

// PoolRecovery is a pool after Ceph rebuilt what it can.
type PoolRecovery struct {
	// PGsShort get fewer OSDs than size: the rule finds no more places.
	PGsShort      int      `json:"pgs_short"`
	ShortExamples []string `json:"short_examples"`
	// PGsMove get at least one copy or chunk on an OSD that does not hold it now.
	PGsMove int `json:"pgs_move"`
	// BytesMove is estimated from the mean size of a PG. Absent when the usage of the pool is unknown.
	BytesMove *uint64 `json:"bytes_move,omitempty"`
	// BlockedOSDs receive data of the pool and pass the backfillfull ratio: recovery stops there.
	BlockedOSDs []int32 `json:"blocked_osds"`
	BlockedMore bool    `json:"blocked_more"`
}

// OSDFill is an OSD that is above a full ratio after recovery.
type OSDFill struct {
	OSD    int32   `json:"osd"`
	Host   string  `json:"host,omitempty"`
	Class  string  `json:"class,omitempty"`
	Before float64 `json:"before"` // percent
	After  float64 `json:"after"`  // percent; can be above 100, which cannot happen: recovery stops before
	// Level is the highest ratio passed after recovery, BeforeLevel the one passed now ("" for none).
	Level       string `json:"level"`
	BeforeLevel string `json:"before_level,omitempty"`
}

// LossRecovery is the cluster after Ceph rebuilt what it can.
type LossRecovery struct {
	PGsMove   int     `json:"pgs_move"`
	PGsShort  int     `json:"pgs_short"`
	BytesMove *uint64 `json:"bytes_move,omitempty"`
	// BytesMoveHigh is the upper estimate of the moved bytes (see upperCopy); only a change asks for it. The fill of
	// the OSDs is then computed with it.
	BytesMoveHigh *uint64 `json:"bytes_move_high,omitempty"`
	// OSDs above a ratio, fullest first, at most MaxFindings; the counts hold every one, each at its highest ratio.
	OSDs         []OSDFill `json:"osds"`
	Truncated    bool      `json:"truncated"`
	NearFull     int       `json:"nearfull"`
	BackfillFull int       `json:"backfillfull"`
	Full         int       `json:"full"`
	// Approximate: which placement groups get their copies back, or whether the OSDs have the room, is not exact.
	Approximate bool     `json:"approximate"`
	Notes       []string `json:"notes"` // why it is approximate, at most MaxExamples
	// SizesApproximate: the moved bytes and the fill of the OSDs are estimates. Which placement groups move and get
	// their copies back does not depend on them.
	SizesApproximate       bool   `json:"sizes_approximate"`
	SizesApproximateReason string `json:"sizes_approximate_reason,omitempty"`
	// Missing says why the state after recovery, or the fill of the OSDs, is unknown.
	Missing string `json:"missing,omitempty"`
	// MarkOut says whether Ceph marks the lost OSDs out by itself. The state above is the one after every lost OSD
	// is out; until then Ceph rebuilds nothing of the OSDs that stay in.
	MarkOut MarkOut `json:"mark_out"`
}

// MarkOut says how many of the lost OSDs Ceph marks out by itself, after mon_osd_down_out_interval, and why not the
// others. Someone then marks them out with `ceph osd out`.
type MarkOut struct {
	In        int `json:"in"`        // lost OSDs that are in now
	Automatic int `json:"automatic"` // of which Ceph marks out by itself
	// Reasons say why Ceph does not mark the others out.
	Reasons []string `json:"reasons"`
	// Assumed are monitor options taken at their default value, because the stored configuration is not shown.
	Assumed []string `json:"assumed"`
}

// LossReport is the result of SimulateLoss.
type LossReport struct {
	Data cluster.Freshness `json:"data"`
	// IOStopped says that the pause flags stop client I/O now, before any loss.
	IOStopped string          `json:"io_stopped,omitempty"`
	FSID      string          `json:"fsid"`
	Seq       uint64          `json:"seq"`
	Mode      LossMode        `json:"mode"`
	Check     *PlacementCheck `json:"check"`
	Targets   []LossTarget    `json:"targets"`
	// OtherOSDsMayBeOnTheDisks repeats the request: other OSDs than those counted may be on the lost disks, so the
	// result can be worse.
	OtherOSDsMayBeOnTheDisks bool       `json:"other_osds_may_be_on_the_disks,omitempty"`
	OSDs                     int        `json:"osds"`         // distinct OSDs lost
	Down                     int        `json:"already_down"` // of which are down now
	Verdict                  Verdict    `json:"verdict"`      // the worst of the pools
	Pools                    []PoolLoss `json:"pools"`
	// Recovery is present only when the disks are lost.
	Recovery *LossRecovery `json:"recovery,omitempty"`
}

// LossInputError says what is wrong with a LossRequest.
type LossInputError struct {
	Field   string // "mode", "osds", "buckets", "groups"
	Message string
	Missing bool // the cluster has no such thing
}

func (e *LossInputError) Error() string { return "analysis: " + e.Field + ": " + e.Message }

// ErrNoMaps is returned when the placement engine has no maps.
var ErrNoMaps = errors.New("analysis: the placement engine has no maps")

// resolve returns the distinct OSDs of the request.
func (r LossRequest) resolve(snap *cluster.Snapshot, ps *placement.Snapshot) (map[int32]bool, []LossTarget, error) {
	bad := func(field, format string, args ...any) error {
		return &LossInputError{Field: field, Message: fmt.Sprintf(format, args...)}
	}
	unknown := func(field, format string, args ...any) error {
		return &LossInputError{Field: field, Message: fmt.Sprintf(format, args...), Missing: true}
	}
	switch {
	case r.Mode != LossOutage && r.Mode != LossPermanent:
		return nil, nil, bad("mode", "must be %q or %q", LossOutage, LossPermanent)
	case len(r.OSDs) > MaxLossOSDs:
		return nil, nil, bad("osds", "at most %d OSDs", MaxLossOSDs)
	case len(r.Buckets) > MaxLossBuckets:
		return nil, nil, bad("buckets", "at most %d buckets", MaxLossBuckets)
	case len(r.Groups) > MaxLossGroups:
		return nil, nil, bad("groups", "at most %d groups", MaxLossGroups)
	}
	known := osdIndex(snap)
	gone := map[int32]bool{}
	targets := []LossTarget{}
	for _, id := range r.OSDs {
		if known[id] == nil {
			return nil, nil, unknown("osds", "this cluster has no osd.%d", id)
		}
		if !gone[id] {
			targets = append(targets, LossTarget{Kind: "osd", Name: osdName(id), OSDs: 1})
		}
		gone[id] = true
	}
	for _, name := range r.Buckets {
		i := slices.IndexFunc(snap.CrushBuckets, func(b cluster.CrushBucket) bool { return b.Name == name })
		if i < 0 {
			return nil, nil, unknown("buckets", "this cluster has no CRUSH bucket %q", name)
		}
		under, err := ps.OSDsUnder(snap.CrushBuckets[i].ID)
		if err != nil {
			return nil, nil, err
		}
		// CRUSH can hold a device of which the cluster has no OSD.
		under = slices.DeleteFunc(under, func(id int32) bool { return known[id] == nil })
		for _, id := range under {
			gone[id] = true
		}
		targets = append(targets, LossTarget{Kind: "bucket", Name: name, Type: snap.CrushBuckets[i].Type, OSDs: len(under)})
	}
	for _, g := range r.Groups {
		if len(g.OSDs) > MaxLossOSDs {
			return nil, nil, bad("groups", "at most %d OSDs in a group", MaxLossOSDs)
		}
		members := map[int32]bool{}
		for _, id := range g.OSDs {
			if known[id] == nil {
				return nil, nil, unknown("groups", "group %q names osd.%d, which this cluster does not have", g.Name, id)
			}
			gone[id], members[id] = true, true
		}
		targets = append(targets, LossTarget{Kind: "group", Name: g.Name, OSDs: len(members)})
	}
	if len(gone) == 0 {
		return nil, nil, bad("osds", "name at least one OSD, or a bucket or group that holds one")
	}
	return gone, targets, nil
}

// SimulateLoss computes what happens when the OSDs of a request are away at the same time. The immediate effect uses
// the same count as the survival report (placement.Protects) with one group for everything that is lost; the state
// after recovery uses the engine with the OSDs marked down and out.
func SimulateLoss(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck, req LossRequest) (*LossReport, error) {
	return simulateLoss(ctx, snap, check, req, nil)
}

// simulateLoss is SimulateLoss with the judge of the placement groups the engine leaves uncertain: nil is the judge of
// snap, as for a pull.
func simulateLoss(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck, req LossRequest, judge *PullJudge) (*LossReport, error) {
	ps := snap.Placement()
	if ps == nil {
		return nil, ErrNoMaps
	}
	gone, targets, err := req.resolve(snap, ps)
	if err != nil {
		return nil, err
	}
	parts := outageParts
	if req.Mode == LossPermanent {
		parts = lossParts
	}
	out := &LossReport{Data: snap.Freshness(parts...), IOStopped: ClientIOStopped(snap.Flags), FSID: snap.FSID, Seq: snap.Seq, Mode: req.Mode, Check: check, Targets: targets,
		OtherOSDsMayBeOnTheDisks: req.OtherOSDsMayBeOnTheDisks, OSDs: len(gone), Verdict: Survives, Pools: []PoolLoss{}}
	reliability := Unverified
	if check != nil {
		reliability = check.Reliability
	}
	const lost, kept = "lost", "kept"
	groups := make(map[int32]string, ps.MaxOSD())
	for id := range ps.MaxOSD() {
		groups[id] = kept
	}
	for id := range gone {
		groups[id] = lost
	}
	grouping := placement.GroupByOSD(groups)
	for _, o := range snap.OSDs {
		if gone[o.ID] && !o.Up {
			out.Down++
		}
	}
	protect := placement.ProtectOptions{Mode: placement.Outage, PGStates: pgStates(snap)}
	var after *recovered
	var need waiting
	// The same judge as a pull: Ceph's own account of where objects are proves a loss the engine leaves uncertain.
	if judge == nil {
		judge = NewPullJudge(snap, check)
	}
	if req.Mode == LossPermanent {
		protect.Mode = placement.PermanentLoss
		if after, err = recoverFrom(ctx, snap, ps, gone); err != nil {
			return nil, err
		}
		need = judge.mayNeed(gone, !req.OtherOSDsMayBeOnTheDisks)
	}
	uncertain := 0
	for _, p := range snap.Pools {
		row := PoolLoss{Pool: p.ID, Name: p.Name, Type: p.Type, Size: p.Size, MinSize: p.MinSize, Verdict: Survives,
			Examples: []string{}, Reliability: reliability}
		pr, err := ps.Protects(ctx, p.ID, grouping, protect)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Unknown is never safe.
			row.Verdict, row.Err = Uncertain, errReason(err)
			if verdictRank[row.Verdict] > verdictRank[out.Verdict] {
				out.Verdict = row.Verdict
			}
			out.Pools = append(out.Pools, row)
			continue
		}
		// The engine counts the clean PGs it is sure of; the judge decides the others where it can, with the same effect
		// per PG as a pull. Those it decides are not uncertain.
		engine := make(map[cephcmd.PGID]bool, len(pr.Uncertain))
		for _, u := range pr.Uncertain {
			engine[cephcmd.PGID(u.PG)] = true
		}
		judged := judge.lossCounts(p.ID, gone, !req.OtherOSDsMayBeOnTheDisks, engine)
		decided := *pr
		decided.Uncertain = slices.DeleteFunc(slices.Clone(pr.Uncertain), func(u placement.PGUncertainty) bool { return judged.decided[cephcmd.PGID(u.PG)] })
		row.PGs, row.Doubt = pr.PGs, doubtOf(&decided)
		if n := need.byPool[p.ID]; n > 0 {
			row.DownMayNeed = &DownMayNeed{PGs: n, OSDs: slices.Clone(need.down)}
		}
		proven, stops := judged.lost, judged.stops
		if row.UncertainAllLost, err = uncertainAllLost(ctx, ps, p.ID, pr.DataShards, p.Type == "erasure", pr.Uncertain, gone, judged.known); err != nil {
			return nil, err
		}
		row.UncertainAllLost += judged.canLose
		if row.ApproximateReason, err = approximateWhy(ctx, ps, pr); err != nil {
			return nil, err
		}
		row.Approximate = row.ApproximateReason != ""
		row.AlreadyUnavailable, row.AlreadyNoData = len(pr.AlreadyUnavailable), len(pr.AlreadyNoCopyReachable)
		stopped := make([]bool, pr.PGs)
		mark := func(pgs []placement.PGID) {
			for _, pg := range pgs {
				stopped[pg.PS] = true
			}
		}
		mark(pr.AlreadyUnavailable)
		mark(pr.AlreadyNoCopyReachable)
		for _, u := range decided.Uncertain {
			stopped[u.PG.PS] = true
		}
		noData := 0
		for i := range pr.Groups {
			g := &pr.Groups[i]
			if g.Group != lost {
				continue
			}
			unread := g.Lost
			if req.Mode == LossOutage {
				unread = g.NoCopyReachable
			}
			row.PGsAffected = g.PGs + g.UncertainPGs
			row.PGsLoseAvailability, row.PGsLoseData = len(g.Unavailable), len(unread)
			if req.Mode == LossPermanent {
				noData = len(unread)
			}
			mark(g.Unavailable)
			mark(unread)
			examples := unread
			if len(examples) == 0 {
				examples = g.Unavailable
			}
			for _, pg := range examples[:min(len(examples), MaxExamples)] {
				row.Examples = append(row.Examples, pg.String())
			}
		}
		// PGs that are not clean and keep too few copies or chunks by Ceph's own account (or by an acting set that is
		// complete): their data cannot be read without the lost OSDs. The engine leaves them uncertain.
		if len(proven) > 0 {
			row.PGsLoseData += len(proven)
			row.PGsLoseAvailability += len(proven)
			if req.Mode == LossPermanent {
				noData += len(proven)
			}
			for _, pg := range proven {
				stopped[pg.PS] = true
				if len(row.Examples) < MaxExamples {
					row.Examples = append(row.Examples, pg.String())
				}
			}
		}
		// PGs that are not clean and whose acting members that stay are fewer than min_size: their I/O stops (a stray that
		// holds the data serves none), also when the judge cannot say whether their data are kept; not those that serve
		// no I/O already.
		already := map[uint32]bool{}
		for _, pg := range slices.Concat(pr.AlreadyUnavailable, pr.AlreadyNoCopyReachable) {
			already[pg.PS] = true
		}
		for _, pg := range stops {
			if !already[pg.PS] {
				stopped[pg.PS] = true
				row.PGsLoseAvailability++
			}
		}
		// A PG that is not clean can depend on a lost OSD that its acting set does not name, so every one of them counts.
		row.Verdict = row.verdict(noData, max(row.PGsLoseAvailability, row.PGsLoseData))
		if row.DownMayNeed != nil && row.Verdict == Survives {
			row.Verdict = Uncertain
		}
		// The verdict of a pull of the same OSDs (PullRunner P2-a, P2-b): PGs that can lose their data make it "may lose
		// data", above I/O that stops; data that are not current prove nothing good, and a loss only maybe.
		switch {
		case !judge.current() && row.Verdict == Survives:
			row.Verdict = Uncertain
			if row.UncertainReason == "" {
				row.UncertainReason = judge.stale
			}
		case req.Mode == LossPermanent && row.Verdict == DataLost && !judge.current(),
			req.Mode == LossPermanent && row.Verdict != DataLost && (row.UncertainAllLost > 0 || row.DownMayNeed != nil):
			row.Verdict = MayLoseData
		}
		if pr.AvailabilityErr == nil {
			for _, s := range stopped {
				if !s {
					row.PGsContinue++
				}
			}
		}
		if verdictRank[row.Verdict] > verdictRank[out.Verdict] {
			out.Verdict = row.Verdict
		}
		if after != nil {
			row.Recovery = after.pool(snap, p.ID)
			uncertain += len(pr.Uncertain)
		}
		out.Pools = append(out.Pools, row)
	}
	if after != nil {
		if uncertain > 0 {
			after.note(fmt.Sprintf("%d placement groups are not known to be clean: each OSD of their acting set is counted as if it held a complete copy", uncertain))
		}
		out.Recovery = after.report(snap)
		out.Recovery.MarkOut = markOut(snap, gone)
	}
	return out, nil
}

// uncertainAllLost counts the uncertain PGs whose acting set, as the engine computes it, has a lost member and keeps
// fewer than k members without the lost OSDs: distinct OSDs for replicas (k = 1), positions for erasure coding. A PG
// that loses no member is not made worse by the loss. A PG of the cluster's list (judged) is not counted here: the
// judge of a pull counts it, so that the simulator and the pull verdict agree.
func uncertainAllLost(ctx context.Context, ps *placement.Snapshot, pool int64, k int, erasure bool, uncertain []placement.PGUncertainty,
	gone map[int32]bool, judged map[cephcmd.PGID]bool) (int, error) {
	if len(uncertain) == 0 {
		return 0, nil
	}
	var pm *placement.PoolMapping
	n := 0
	for _, u := range uncertain {
		if judged[cephcmd.PGID(u.PG)] {
			continue
		}
		if pm == nil {
			var err error
			if pm, err = ps.MapPool(ctx, pool); err != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				return 0, nil // the pool was mapped for Protects; a refusal here leaves the count at what is known
			}
		}
		m, err := pm.PG(u.PG.PS)
		if err != nil {
			return 0, err
		}
		if members, kept := usableCopies(m.Acting, gone, erasure); kept < members && kept < max(k, 1) {
			n++
		}
	}
	return n, nil
}

var verdictRank = map[Verdict]int{Survives: 0, Uncertain: 1, IOStops: 2, MayLoseData: 3, DataLost: 4}

// recovered is the cluster after the OSDs of gone are marked down and out and Ceph rebuilt what the others hold.
type recovered struct {
	gone   map[int32]bool
	pools  map[int64]*recoveredPool
	before map[int32]float64 // bytes used now, for every OSD that reports usage
	total  map[int32]float64 // bytes
	used   map[int32]float64 // bytes used after recovery, without the OSDs of gone
	notes  []string          // why the result is approximate
	sizes  bool              // the moved bytes are estimated from the mean placement group
	// high is used with the upper estimate of a copy, copyHigh; nil when not asked for. high >= used for every OSD.
	high     map[int32]float64
	data     map[int32]float64 // bytes used now without BlueFS metadata, for the upper estimate
	copyHigh float64           // bytes; 0 when no upper estimate is known
	err      string            // the loss cannot be simulated
	usage    string            // why the fill is unknown
}

type recoveredPool struct {
	shares        map[int32]float64 // share of the pool's copies or chunks on each OSD
	receives      map[int32]bool    // OSDs that get a copy or chunk they do not hold
	short         int
	shortExamples []string
	// belowMin are the PGs whose new up set has fewer OSDs than min_size: their I/O stops.
	belowMin         int
	belowMinExamples []string
	movePGs          int
	moveBytes        float64
	moveBytesHigh    float64
	usageKnown       bool
}

// note records once why the result is approximate.
func (a *recovered) note(why string) {
	if !slices.Contains(a.notes, why) {
		a.notes = append(a.notes, why)
	}
}

// osdBytes returns the size and the use of every OSD that reports them, in bytes.
func osdBytes(snap *cluster.Snapshot) (total, used map[int32]float64) {
	total, used = map[int32]float64{}, map[int32]float64{}
	for _, o := range snap.OSDs {
		if o.KB != nil && o.KBUsed != nil {
			total[o.ID] = float64(*o.KB) * 1024
			used[o.ID] = float64(*o.KBUsed) * 1024
		}
	}
	return total, used
}

// unmeasured counts the OSDs that stay and can receive data, but of which the use is not reported.
func (a *recovered) unmeasured(snap *cluster.Snapshot) int {
	n := 0
	for _, o := range snap.OSDs {
		if o.Exists && o.Up && o.In && !a.gone[o.ID] && a.total[o.ID] <= 0 {
			n++
		}
	}
	return n
}

// recoverFrom computes the state after the loss of gone. Each PG of a pool counts with the same size, because the
// cluster is not asked for the size of each. A PG that keeps too few copies or chunks is not rebuilt: it moves
// nothing, and what is left of it stays where it is.
func recoverFrom(ctx context.Context, snap *cluster.Snapshot, ps *placement.Snapshot, gone map[int32]bool) (*recovered, error) {
	var changes []placement.Change
	for _, o := range snap.OSDs {
		if !gone[o.ID] {
			continue
		}
		if info, err := ps.OSD(o.ID); err == nil && info.Exists {
			changes = append(changes, placement.MarkDown(o.ID), placement.MarkOut(o.ID))
		}
	}
	return recoverWith(ctx, snap, ps, gone, changes, nil)
}

// poolMaps is a pool with its mapping now and after the changes.
type poolMaps struct {
	pool      cluster.Pool
	now, then *placement.PoolMapping
}

// recoverWith computes the state after the changes of the OSD map and the recovery that follows them. gone are the OSDs
// whose copies cannot be read any more: their use is not counted, and a PG keeps only what the others hold. upper,
// when not nil, asks for the upper estimate of the sizes, from the use of the OSDs it names (see upperCopy).
func recoverWith(ctx context.Context, snap *cluster.Snapshot, ps *placement.Snapshot, gone map[int32]bool, changes []placement.Change, upper []int32) (*recovered, error) {
	a := &recovered{gone: gone, pools: map[int64]*recoveredPool{}}
	a.total, a.before = osdBytes(snap)
	a.data = map[int32]float64{}
	for _, o := range snap.OSDs {
		if u, ok := a.before[o.ID]; ok {
			if o.KBUsedMeta != nil && float64(*o.KBUsedMeta)*1024 < u {
				u -= float64(*o.KBUsedMeta) * 1024
			}
			a.data[o.ID] = u
		}
	}
	if len(a.total) == 0 {
		a.usage = "no OSD usage (" + string(snap.Part(cluster.PartUsage).State) + ")"
	} else if n := a.unmeasured(snap); n > 0 {
		a.note(fmt.Sprintf("OSDs that can receive data but do not report their use: %d. They may be full", n))
	}
	d, err := ps.Derive(ctx, changes...)
	if err != nil {
		a.err = errReason(err)
		return a, nil
	}
	for _, why := range d.Approximations() {
		a.note(why)
	}
	a.used = make(map[int32]float64, len(a.before))
	for o, u := range a.before {
		if !gone[o] {
			a.used[o] = u
		}
	}
	var mapped []poolMaps
	for _, p := range snap.Pools {
		now, err := ps.MapPool(ctx, p.ID)
		var then *placement.PoolMapping
		if err == nil {
			then, err = d.MapPool(ctx, p.ID)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			a.note(fmt.Sprintf("pool %s is left out: %s", p.Name, errReason(err)))
			continue
		}
		if then.AssumedReweightPGs() > 0 {
			a.note(fmt.Sprintf("pool %s: %s", p.Name, assumedWhy(then)))
		}
		mapped = append(mapped, poolMaps{p, now, then})
	}
	if upper != nil {
		copyHigh, err := a.upperCopy(mapped, upper)
		if err != nil {
			return nil, err
		}
		a.copyHigh, a.high = copyHigh, maps.Clone(a.used)
	}
	for _, m := range mapped {
		rp, err := a.addPool(m.pool, m.now, m.then)
		if err != nil {
			return nil, err
		}
		a.pools[m.pool.ID] = rp
	}
	return a, nil
}

// oldSet is the set of a PG now: its acting set, or its up set where the engine refuses the acting set.
func oldSet(m placement.Mapping) []int32 {
	if m.ActingErr != nil {
		return m.Up
	}
	return m.Acting
}

// upperCopy is the careful upper estimate of the bytes of one copy or chunk: the real use of the source OSDs without
// their BlueFS metadata (kb_used less kb_used_meta, the RocksDB of block.db that does not move with the groups; data,
// omap and the allocation unit stay in it) divided over the copies and chunks they hold now. The
// sources are the OSDs of from that are up and report their use; when none is, the OSDs that hold a group that moves
// (the in of an OSD, or the out of OSDs that are down: their copies are read from the others). 0: nothing to measure.
//
// For an out of OSDs that are up, every copy they hold leaves them, so the moved bytes with this estimate are at least
// their whole use: the total is an upper bound of what leaves them. It can still be too low:
//   - for one receiving OSD, when the groups it takes are larger than the mean of the sources: groups are uneven (on a
//     real cluster the mean group was 31 % too high to 18 % too low), and a receiver of few groups can take the largest;
//   - for groups that CRUSH moves between OSDs that stay, larger than both the pool's mean and this estimate;
//   - for the fallback sources, which hold the groups that move and others.
//
// A bound on the safe side would need the largest group of each pool, times the groups a receiver takes. The plugin
// does not know it: pg dump pgs_brief has no sizes, pg ls reads only groups that are not clean, and the read table is
// pinned. No margin is added either: a fixed one would refuse outs that run, and still not bound one large group. The
// margin is the one Ceph keeps itself: the refusal is at backfillfull, and Ceph stops backfill into an OSD at
// backfillfull, below full. An estimate that is too low ends in backfill_toofull, with the cluster degraded or misplaced
// half way, never with a full OSD that stops writes.
func (a *recovered) upperCopy(maps []poolMaps, from []int32) (float64, error) {
	held := map[int32]int{}
	holders := map[int32]bool{}
	for _, m := range maps {
		erasure := m.pool.Type == "erasure"
		for i := range m.now.PGCount() {
			now, err := m.now.PG(i)
			if err != nil {
				return 0, err
			}
			then, err := m.then.PG(i)
			if err != nil {
				return 0, err
			}
			old := oldSet(now)
			moves := false
			for pos, o := range then.Up {
				moves = moves || o != placement.NoOSD && !holds(old, pos, o, erasure)
			}
			for _, o := range old {
				if o == placement.NoOSD {
					continue
				}
				held[o]++
				if moves {
					holders[o] = true
				}
			}
		}
	}
	measure := func(in func(o int32) bool) float64 {
		bytes, copies := 0.0, 0
		for o, n := range held {
			if u, ok := a.data[o]; ok && !a.gone[o] && in(o) {
				bytes, copies = bytes+u, copies+n
			}
		}
		if copies == 0 {
			return 0
		}
		return bytes / float64(copies)
	}
	if c := measure(func(o int32) bool { return slices.Contains(from, o) }); c > 0 {
		return c, nil
	}
	return measure(func(o int32) bool { return holders[o] }), nil
}

func (a *recovered) addPool(p cluster.Pool, now, then *placement.PoolMapping) (*recoveredPool, error) {
	rp := &recoveredPool{shares: map[int32]float64{}, receives: map[int32]bool{}, shortExamples: []string{}, usageKnown: p.Used != nil}
	erasure := p.Type == "erasure"
	need := 1
	if erasure {
		if p.K == nil {
			a.note(fmt.Sprintf("pool %s: k is unknown, so no placement group is counted as lost", p.Name))
		} else {
			need = *p.K
		}
	}
	held, placed := 0, 0
	gain := map[int32]int{}
	moves := 0
	for i := range now.PGCount() {
		m, err := now.PG(i)
		if err != nil {
			return nil, err
		}
		n, err := then.PG(i)
		if err != nil {
			return nil, err
		}
		old := oldSet(m)
		if m.ActingErr != nil {
			a.note(fmt.Sprintf("pool %s: the up set stands for an acting set that the engine refuses", p.Name))
		}
		left := 0
		for _, o := range old {
			if o != placement.NoOSD {
				held++
				if !a.gone[o] {
					left++
				}
			}
		}
		short := live(n.Up) < p.Size
		if short {
			rp.short++
			if len(rp.shortExamples) < MaxExamples {
				rp.shortExamples = append(rp.shortExamples, m.PG.String())
			}
		}
		if live(n.Up) < p.MinSize {
			rp.belowMin++
			if len(rp.belowMinExamples) < MaxExamples {
				rp.belowMinExamples = append(rp.belowMinExamples, m.PG.String())
			}
		}
		for _, o := range n.Up {
			if o != placement.NoOSD {
				rp.shares[o]++
				placed++
			}
		}
		if left < need {
			continue
		}
		moved := false
		for pos, o := range n.Up {
			if o == placement.NoOSD || holds(old, pos, o, erasure) {
				continue
			}
			moved = true
			moves++
			gain[o]++
			rp.receives[o] = true
		}
		// A copy or chunk that moved away is deleted only when the PG is clean again; a PG that stays short never
		// is, and its OSDs keep what they held as well.
		for pos, o := range old {
			if !short && o != placement.NoOSD && !a.gone[o] && !holds(n.Up, pos, o, erasure) {
				gain[o]--
			}
		}
		if moved {
			rp.movePGs++
		}
	}
	for o := range rp.shares {
		rp.shares[o] /= float64(placed)
	}
	if !rp.usageKnown {
		a.note(fmt.Sprintf("pool %s: its use is unknown, so its data is not counted", p.Name))
		return rp, nil
	}
	if held > 0 {
		each := float64(*p.Used) / float64(held)
		rp.moveBytes = each * float64(moves)
		if moves > 0 {
			a.sizes = true
		}
		for o, n := range gain {
			if _, ok := a.used[o]; ok {
				a.used[o] += each * float64(n)
			}
		}
		if a.high != nil {
			// What an OSD receives counts with the larger estimate, what it deletes with the smaller: high >= used.
			hi, lo := each, each
			if a.copyHigh > 0 {
				hi, lo = max(each, a.copyHigh), min(each, a.copyHigh)
			}
			rp.moveBytesHigh = hi * float64(moves)
			for o, n := range gain {
				if _, ok := a.high[o]; !ok {
					continue
				}
				if n > 0 {
					a.high[o] += hi * float64(n)
				} else {
					a.high[o] += lo * float64(n)
				}
			}
		}
	}
	return rp, nil
}

// holds reports whether set stores what position pos of a PG stores on OSD o: any copy is the same as another, a chunk
// of an erasure-coded pool only in its position.
func holds(set []int32, pos int, o int32, erasure bool) bool {
	if erasure {
		return pos < len(set) && set[pos] == o
	}
	return slices.Contains(set, o)
}

// blocked lists the OSDs that receive data of a pool and are above the backfillfull ratio after recovery.
func (a *recovered) blocked(snap *cluster.Snapshot, rp *recoveredPool) []int32 {
	out := []int32{}
	if snap.Ratios == nil {
		return out
	}
	for o := range rp.receives {
		if t, ok := a.total[o]; ok && a.used[o] >= snap.Ratios.BackfillFull*t {
			out = append(out, o)
		}
	}
	slices.Sort(out)
	return out
}

func (a *recovered) pool(snap *cluster.Snapshot, id int64) *PoolRecovery {
	rp := a.pools[id]
	if rp == nil {
		return nil
	}
	out := &PoolRecovery{PGsShort: rp.short, ShortExamples: rp.shortExamples, PGsMove: rp.movePGs, BlockedOSDs: a.blocked(snap, rp)}
	if rp.usageKnown {
		out.BytesMove = new(uint64(math.Round(rp.moveBytes)))
	}
	if len(out.BlockedOSDs) > MaxExamples {
		out.BlockedOSDs, out.BlockedMore = out.BlockedOSDs[:MaxExamples], true
	}
	return out
}

// sizesWhy says why sizes are estimates: pg dump pgs_brief has none. On a real cluster the mean was 31 % too high to
// 18 % too low.
const sizesWhy = "the bytes that move are estimated from the mean placement group of each pool: placement groups differ in size, so the moved bytes and the fill can be off by tens of percent"

func (a *recovered) report(snap *cluster.Snapshot) *LossRecovery {
	out := &LossRecovery{OSDs: []OSDFill{}, Approximate: len(a.notes) > 0, Notes: append([]string{}, a.notes[:min(len(a.notes), MaxExamples)]...), SizesApproximate: a.sizes}
	if a.sizes {
		out.SizesApproximateReason = sizesWhy
	}
	if a.err != "" {
		out.Missing = "the loss cannot be simulated: " + a.err
		return out
	}
	bytes, high, known := 0.0, 0.0, true
	for _, p := range snap.Pools {
		rp := a.pools[p.ID]
		if rp == nil {
			known = false
			continue
		}
		out.PGsMove += rp.movePGs
		out.PGsShort += rp.short
		bytes += rp.moveBytes
		high += rp.moveBytesHigh
		known = known && rp.usageKnown
	}
	if known {
		out.BytesMove = new(uint64(math.Round(bytes)))
		if a.high != nil {
			out.BytesMoveHigh = new(uint64(math.Round(high)))
		}
	}
	fill := a.used
	if a.high != nil {
		fill = a.high
	}
	switch {
	case a.usage != "":
		out.Missing = a.usage
		return out
	case snap.Ratios == nil:
		out.Missing = "no full ratios (OSD map part)"
		return out
	}
	level := func(used, total float64) string {
		switch u := used / total; {
		case u >= snap.Ratios.Full:
			return FindingFull
		case u >= snap.Ratios.BackfillFull:
			return FindingBackfillFull
		case u >= snap.Ratios.NearFull:
			return FindingNearFull
		}
		return ""
	}
	for _, o := range snap.OSDs {
		total := a.total[o.ID]
		used, ok := fill[o.ID]
		if !ok || total <= 0 {
			continue
		}
		f := OSDFill{OSD: o.ID, Host: o.Host, Class: o.Class, Before: 100 * a.before[o.ID] / total, After: 100 * used / total,
			Level: level(used, total), BeforeLevel: level(a.before[o.ID], total)}
		switch f.Level {
		case "":
			continue
		case FindingNearFull:
			out.NearFull++
		case FindingBackfillFull:
			out.BackfillFull++
		case FindingFull:
			out.Full++
		}
		out.OSDs = append(out.OSDs, f)
	}
	slices.SortFunc(out.OSDs, func(x, y OSDFill) int {
		if c := cmp.Compare(y.After, x.After); c != 0 {
			return c
		}
		return cmp.Compare(x.OSD, y.OSD)
	})
	if len(out.OSDs) > MaxFindings {
		out.OSDs, out.Truncated = out.OSDs[:MaxFindings], true
	}
	return out
}

// usableCopies counts the members of an acting set, and those left without the OSDs of gone: positions for erasure coding,
// distinct OSDs for replicas.
func usableCopies(acting []int32, gone map[int32]bool, erasure bool) (members, kept int) {
	seen := map[int32]bool{}
	for _, o := range acting {
		if o == cephcmd.NoOSD || !erasure && seen[o] {
			continue
		}
		seen[o] = true
		members++
		if !gone[o] {
			kept++
		}
	}
	return members, kept
}
