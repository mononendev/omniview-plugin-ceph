package analysis

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Grouping is a physical grouping of OSDs that CRUSH does not describe, for
// example a shelf whose disks belong to several hosts.
type Grouping struct {
	// Name labels the grouping ("shelf").
	Name string `json:"name"`
	// Groups maps an OSD id to the name of its group ("shelf-1"). Every
	// OSD that holds data of a pool must be assigned, otherwise the
	// grouping is reported as an error for that pool.
	Groups map[int32]string `json:"groups"`
}

// Options configure the analysis.
type Options struct {
	Physical []Grouping
}

// Verdict is the effect of losing the worst single group.
type Verdict string

const (
	// Survives: no PG loses availability, and every PG is known to be clean.
	Survives Verdict = "survives"
	// Uncertain: no PG that is known to be clean is hurt, but there are PGs
	// that are not, or it cannot be told whether I/O goes on.
	Uncertain Verdict = "uncertain"
	// IOStops: some PGs drop below min_size (I/O blocks), no data is lost.
	IOStops Verdict = "io_stops"
	// MayLoseData (a loss of disks only): no PG is shown to lose its data, but some can: they keep fewer acting
	// members than they need, have unfound objects, may need a lost OSD, or the data are not current (what a pull calls
	// "may be the last copy"). Their I/O may stop too.
	MayLoseData Verdict = "may_lose_data"
	// DataLost: some PGs lose every copy, or more shards than m, if the
	// disks of the group are lost. While the disks are only away, for
	// example because their server is off, the I/O of those PGs stops.
	DataLost Verdict = "data_lost"
)

// SpreadCount is a number of PGs that lie on the same number of groups.
type SpreadCount struct {
	Groups int `json:"groups"`
	PGs    int `json:"pgs"`
}

// Protection is what one grouping protects for one pool.
type Protection struct {
	// Kind is "crush" (a CRUSH bucket type) or "physical".
	Kind string `json:"kind"`
	Name string `json:"name"` // bucket type or physical grouping name
	// Groups is the number of groups holding data of the pool.
	Groups int `json:"groups"`
	// MinDistinctGroups is the smallest number of distinct groups holding
	// one PG.
	MinDistinctGroups int `json:"min_distinct_groups"`
	// Spread counts the PGs by the number of distinct groups that hold
	// them, fewest groups first.
	Spread []SpreadCount `json:"spread"`
	// Verdict is the effect of losing the worst group.
	Verdict             Verdict  `json:"verdict"`
	WorstGroup          string   `json:"worst_group,omitempty"`
	PGs                 int      `json:"pgs"`
	PGsLoseAvailability int      `json:"pgs_lose_availability"`
	PGsLoseData         int      `json:"pgs_lose_data"`
	Examples            []string `json:"examples"` // PGs of the worst group, at most MaxExamples
	AlreadyUnavailable  int      `json:"already_unavailable"`
	AlreadyNoData       int      `json:"already_no_data"`
	Doubt
	Approximate bool `json:"approximate"`
	// ApproximateReason says why.
	ApproximateReason string `json:"approximate_reason,omitempty"`
	Err               string `json:"error,omitempty"`
}

// Doubt says for how many PGs the effect of a loss is not certain. The other
// numbers count only PGs that the cluster reports as clean.
type Doubt struct {
	Uncertain int `json:"uncertain"`
	// UncertainReason is the most frequent reason.
	UncertainReason string `json:"uncertain_reason,omitempty"`
	// AvailabilityErr says why the engine cannot tell whether I/O goes on,
	// for example in a stretch pool. Data loss is still computed.
	AvailabilityErr string `json:"availability_error,omitempty"`
}

func doubtOf(pr *placement.Protection) Doubt {
	d := Doubt{Uncertain: len(pr.Uncertain)}
	count := map[string]int{}
	for _, u := range pr.Uncertain {
		count[u.Reason]++
	}
	for _, why := range slices.Sorted(maps.Keys(count)) {
		if d.UncertainReason == "" || count[why] > count[d.UncertainReason] {
			d.UncertainReason = why
		}
	}
	if pr.AvailabilityErr != nil {
		d.AvailabilityErr = errReason(pr.AvailabilityErr)
	}
	return d
}

// approximateWhy says why a result may differ from Ceph, "" when it is exact.
func approximateWhy(ctx context.Context, ps *placement.Snapshot, pr *placement.Protection) (string, error) {
	if pr.AssumedReweightPGs > 0 {
		pm, err := ps.MapPool(ctx, pr.Pool)
		if err != nil {
			return "", err
		}
		return assumedWhy(pm), nil
	}
	if !pr.Approximate {
		return "", nil
	}
	if why := ps.Approximations(); len(why) > 0 {
		return why[0], nil
	}
	return "the CRUSH map has weight sets with weights that its dump rounds", nil
}

// assumedWhy says that placements of a pool depend on OSDs that do not exist.
func assumedWhy(pm *placement.PoolMapping) string {
	osds := pm.AssumedReweightOSDs()
	return fmt.Sprintf("%d placement groups depend on %s, which the OSD map names but the cluster does not have; the reweight is taken as 0",
		pm.AssumedReweightPGs(), joinIDs(osds))
}

// verdict is the effect of a loss that takes the data of lost PGs and the
// I/O of stopped PGs.
func (d Doubt) verdict(lost, stopped int) Verdict {
	switch {
	case lost > 0:
		return DataLost
	case stopped > 0:
		return IOStops
	case d.Uncertain > 0 || d.AvailabilityErr != "":
		return Uncertain
	}
	return Survives
}

// pgStates are the PG states for the engine, which counts only clean PGs.
// Nil without PG data: every PG is then uncertain.
func pgStates(snap *cluster.Snapshot) map[placement.PGID]placement.PGStatus {
	pgs, _ := snap.PGBriefs()
	if pgs == nil {
		return nil
	}
	out := make(map[placement.PGID]placement.PGStatus, len(pgs))
	for _, pg := range pgs {
		out[placement.PGID(pg.PGID)] = placement.PGStatus{State: pg.State, Acting: pg.Acting}
	}
	return out
}

// PoolSurvival is the protection of one pool.
type PoolSurvival struct {
	Pool        int64        `json:"pool"`
	Name        string       `json:"name"`
	Type        string       `json:"type"`
	Size        int          `json:"size"`
	MinSize     int          `json:"min_size"`
	Rule        string       `json:"rule,omitempty"`
	RuleDomain  string       `json:"rule_domain,omitempty"` // failure domain written in the rule
	Reliability Reliability  `json:"reliability"`
	Err         string       `json:"error,omitempty"` // the engine refuses the pool
	Protections []Protection `json:"protections"`
}

// SurvivalReport covers every pool.
type SurvivalReport struct {
	Data  cluster.Freshness `json:"data"`
	Check *PlacementCheck   `json:"check"`
	// IOStopped says that the pause flags stop client I/O now, whatever survives a loss.
	IOStopped string         `json:"io_stopped,omitempty"`
	Pools     []PoolSurvival `json:"pools"`
}

// crushGroupings returns "osd", "host" and every other bucket type with at
// least two non-shadow buckets, in type id order.
func crushGroupings(snap *cluster.Snapshot) []string {
	count := map[string]int{}
	for _, b := range snap.CrushBuckets {
		count[b.Type]++
	}
	var out []string
	for _, t := range snap.CrushTypes {
		switch {
		case t.ID == 0:
			out = append(out, t.Name)
		case t.Name == "host" && count[t.Name] > 0, count[t.Name] >= 2:
			out = append(out, t.Name)
		}
	}
	return out
}

// Survival computes, for every pool, which groupings protect it now.
func Survival(ctx context.Context, snap *cluster.Snapshot, opts Options) (*SurvivalReport, error) {
	check, err := CheckPlacement(ctx, snap)
	if err != nil {
		return nil, err
	}
	return survival(ctx, snap, opts, check)
}

func survival(ctx context.Context, snap *cluster.Snapshot, opts Options, check *PlacementCheck) (*SurvivalReport, error) {
	out := &SurvivalReport{Data: snap.Freshness(placementParts...), Check: check, IOStopped: ClientIOStopped(snap.Flags), Pools: []PoolSurvival{}}
	ps := snap.Placement()
	if ps == nil {
		return out, nil
	}
	rules := map[int64]cluster.CrushRule{}
	for _, r := range snap.CrushRules {
		rules[r.ID] = r
	}
	types := crushGroupings(snap)
	protect := placement.ProtectOptions{Mode: placement.PermanentLoss, PGStates: pgStates(snap)}
	for _, p := range snap.Pools {
		row := PoolSurvival{Pool: p.ID, Name: p.Name, Type: p.Type, Size: p.Size, MinSize: p.MinSize,
			Rule: p.RuleName, RuleDomain: rules[p.CrushRule].FailureDomain, Reliability: check.Reliability,
			Protections: []Protection{}}
		if _, err := ps.MapPool(ctx, p.ID); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			row.Err = errReason(err)
			// Every level says so: unknown is never safe.
			for _, t := range types {
				row.Protections = append(row.Protections, refused("crush", t, row.Err))
			}
			for _, g := range opts.Physical {
				row.Protections = append(row.Protections, refused("physical", g.Name, row.Err))
			}
			out.Pools = append(out.Pools, row)
			continue
		}
		for _, t := range types {
			pr, err := protection(ctx, ps, p.ID, "crush", t, placement.GroupByBucketType(t), protect)
			if err != nil {
				return nil, err
			}
			row.Protections = append(row.Protections, pr)
		}
		for _, g := range opts.Physical {
			pr, err := protection(ctx, ps, p.ID, "physical", g.Name, placement.GroupByOSD(g.Groups), protect)
			if err != nil {
				return nil, err
			}
			row.Protections = append(row.Protections, pr)
		}
		out.Pools = append(out.Pools, row)
	}
	return out, nil
}

// refused is a level that the engine cannot compute: uncertain, never safe.
func refused(kind, name, why string) Protection {
	return Protection{Kind: kind, Name: name, Examples: []string{}, Spread: []SpreadCount{}, Verdict: Uncertain, Err: why}
}

// protection runs Protects; engine refusals become Err, context errors are
// returned.
func protection(ctx context.Context, ps *placement.Snapshot, pool int64, kind, name string, g placement.Grouping, opts placement.ProtectOptions) (Protection, error) {
	out := Protection{Kind: kind, Name: name, Examples: []string{}, Spread: []SpreadCount{}}
	pr, err := ps.Protects(ctx, pool, g, opts)
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return refused(kind, name, errReason(err)), nil
	}
	out.Groups = len(pr.Groups)
	out.MinDistinctGroups = pr.MinDistinctGroups
	out.PGs = pr.PGs
	for _, n := range slices.Sorted(maps.Keys(pr.DistinctGroups)) {
		out.Spread = append(out.Spread, SpreadCount{Groups: n, PGs: pr.DistinctGroups[n]})
	}
	out.AlreadyUnavailable, out.AlreadyNoData = len(pr.AlreadyUnavailable), len(pr.AlreadyNoCopyReachable)
	out.Doubt = doubtOf(pr)
	if out.ApproximateReason, err = approximateWhy(ctx, ps, pr); err != nil {
		return out, err
	}
	out.Approximate = out.ApproximateReason != ""
	var worst *placement.GroupImpact
	for i := range pr.Groups {
		g := &pr.Groups[i]
		if worst == nil || len(g.Lost) > len(worst.Lost) ||
			(len(g.Lost) == len(worst.Lost) && len(g.Unavailable) > len(worst.Unavailable)) {
			worst = g
		}
	}
	if worst != nil && (len(worst.Lost) > 0 || len(worst.Unavailable) > 0) {
		out.WorstGroup = worst.Group
		out.PGsLoseData, out.PGsLoseAvailability = len(worst.Lost), len(worst.Unavailable)
		ex := worst.Lost
		if len(ex) == 0 {
			ex = worst.Unavailable
		}
		for _, pg := range ex[:min(len(ex), MaxExamples)] {
			out.Examples = append(out.Examples, pg.String())
		}
	}
	out.Verdict = out.verdict(out.PGsLoseData, out.PGsLoseAvailability)
	return out, nil
}

func osdIndex(snap *cluster.Snapshot) map[int32]*cluster.OSD {
	m := make(map[int32]*cluster.OSD, len(snap.OSDs))
	for i := range snap.OSDs {
		m[snap.OSDs[i].ID] = &snap.OSDs[i]
	}
	return m
}

func joinIDs(ids []int32) string {
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(osdName(id))
	}
	return b.String()
}
