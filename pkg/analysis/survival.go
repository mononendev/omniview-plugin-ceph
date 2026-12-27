package analysis

import (
	"context"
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
	// Survives: no PG loses availability.
	Survives Verdict = "survives"
	// IOStops: some PGs drop below min_size (I/O blocks), no data is lost.
	IOStops Verdict = "io_stops"
	// DataLost: some PGs lose every copy, or more shards than m.
	DataLost Verdict = "data_lost"
)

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
	// Verdict is the effect of losing the worst group.
	Verdict             Verdict  `json:"verdict"`
	WorstGroup          string   `json:"worst_group,omitempty"`
	PGs                 int      `json:"pgs"`
	PGsLoseAvailability int      `json:"pgs_lose_availability"`
	PGsLoseData         int      `json:"pgs_lose_data"`
	Examples            []string `json:"examples"` // PGs of the worst group, at most MaxExamples
	AlreadyUnavailable  int      `json:"already_unavailable"`
	AlreadyNoData       int      `json:"already_no_data"`
	Uncertain           int      `json:"uncertain"`
	Approximate         bool     `json:"approximate"`
	Err                 string   `json:"error,omitempty"`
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
	Check *PlacementCheck `json:"check"`
	Pools []PoolSurvival  `json:"pools"`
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
	out := &SurvivalReport{Check: check, Pools: []PoolSurvival{}}
	ps := snap.Placement()
	if ps == nil {
		return out, nil
	}
	rules := map[int64]cluster.CrushRule{}
	for _, r := range snap.CrushRules {
		rules[r.ID] = r
	}
	types := crushGroupings(snap)
	for _, p := range snap.Pools {
		row := PoolSurvival{Pool: p.ID, Name: p.Name, Type: p.Type, Size: p.Size, MinSize: p.MinSize,
			Rule: p.RuleName, RuleDomain: rules[p.CrushRule].FailureDomain, Reliability: check.Reliability,
			Protections: []Protection{}}
		if _, err := ps.MapPool(ctx, p.ID); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			row.Err = errReason(err)
			out.Pools = append(out.Pools, row)
			continue
		}
		for _, t := range types {
			pr, err := protection(ctx, ps, p.ID, "crush", t, placement.GroupByBucketType(t))
			if err != nil {
				return nil, err
			}
			row.Protections = append(row.Protections, pr)
		}
		for _, g := range opts.Physical {
			pr, err := protection(ctx, ps, p.ID, "physical", g.Name, placement.GroupByOSD(g.Groups))
			if err != nil {
				return nil, err
			}
			row.Protections = append(row.Protections, pr)
		}
		out.Pools = append(out.Pools, row)
	}
	return out, nil
}

// protection runs Protects; engine refusals become Err, context errors are
// returned.
func protection(ctx context.Context, ps *placement.Snapshot, pool int64, kind, name string, g placement.Grouping) (Protection, error) {
	out := Protection{Kind: kind, Name: name, Examples: []string{}}
	pr, err := ps.Protects(ctx, pool, g, placement.ProtectOptions{})
	if err != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		out.Err = errReason(err)
		return out, nil
	}
	out.Groups = len(pr.Groups)
	out.MinDistinctGroups = pr.MinDistinctGroups
	out.PGs = pr.PGs
	out.AlreadyUnavailable, out.AlreadyNoData = len(pr.AlreadyUnavailable), len(pr.AlreadyNoData)
	out.Uncertain, out.Approximate = pr.Uncertain, pr.Approximate
	out.Verdict = Survives
	var worst *placement.GroupImpact
	for i := range pr.Groups {
		g := &pr.Groups[i]
		if worst == nil || len(g.LoseData) > len(worst.LoseData) ||
			(len(g.LoseData) == len(worst.LoseData) && len(g.LoseAvailability) > len(worst.LoseAvailability)) {
			worst = g
		}
	}
	if worst != nil && (len(worst.LoseData) > 0 || len(worst.LoseAvailability) > 0) {
		out.WorstGroup = worst.Group
		out.PGsLoseData, out.PGsLoseAvailability = len(worst.LoseData), len(worst.LoseAvailability)
		ex := worst.LoseData
		out.Verdict = DataLost
		if len(ex) == 0 {
			ex, out.Verdict = worst.LoseAvailability, IOStops
		}
		for _, pg := range ex[:min(len(ex), MaxExamples)] {
			out.Examples = append(out.Examples, pg.String())
		}
	}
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
