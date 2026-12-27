package analysis

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Report is every analysis of one snapshot.
type Report struct {
	FSID     string          `json:"fsid"`
	Seq      uint64          `json:"seq"` // snapshot sequence
	Check    *PlacementCheck `json:"check"`
	Survival *SurvivalReport `json:"survival"`
	Capacity *CapacityReport `json:"capacity"`
	Balance  *BalanceReport  `json:"balance"`
	PGs      *PGReport       `json:"pgs"`
	Actions  []Action        `json:"actions"`
}

// Analyze runs every analysis on a snapshot. The placement check runs once
// and qualifies every prediction.
func Analyze(ctx context.Context, snap *cluster.Snapshot, opts Options) (*Report, error) {
	check, err := CheckPlacement(ctx, snap)
	if err != nil {
		return nil, err
	}
	rep := &Report{FSID: snap.FSID, Seq: snap.Seq, Check: check}
	if rep.Survival, err = survival(ctx, snap, opts, check); err != nil {
		return nil, err
	}
	if rep.Capacity, err = capacity(ctx, snap, check); err != nil {
		return nil, err
	}
	rep.Balance = Balance(snap)
	rep.PGs = PGCauses(ctx, snap)
	rep.Actions = NextActions(snap, rep)
	return rep, nil
}

// OSDPool is the share of one pool on an OSD.
type OSDPool struct {
	Pool    int64  `json:"pool"`
	Name    string `json:"name"`
	PGs     int    `json:"pgs"`     // PGs whose acting set holds the OSD
	Primary int    `json:"primary"` // of which the OSD is acting primary
}

// OSDExplanation explains one OSD.
type OSDExplanation struct {
	OSD cluster.OSD `json:"osd"`
	// Location is the CRUSH path from the host to the root.
	Location []string `json:"location"`
	// State is a sentence about up/in/destroyed and flags.
	State    string       `json:"state"`
	Findings []OSDFinding `json:"findings"` // full or unbalanced, with reasons
	Pools    []OSDPool    `json:"pools"`    // from pgs_brief; empty without it
	Problems []PGCause    `json:"problems"` // problem PGs that involve the OSD, by cause
	Actions  []Action     `json:"actions"`  // next actions naming the OSD
}

// ErrNoOSD is returned for an OSD id the snapshot does not know.
var ErrNoOSD = errors.New("analysis: no such OSD")

// ExplainOSD explains one OSD. rep may be nil; then the findings and
// actions are computed from the snapshot alone (without survival and
// capacity).
func ExplainOSD(ctx context.Context, snap *cluster.Snapshot, rep *Report, id int32) (*OSDExplanation, error) {
	osds := osdIndex(snap)
	o, ok := osds[id]
	if !ok {
		return nil, fmt.Errorf("%w: osd.%d", ErrNoOSD, id)
	}
	out := &OSDExplanation{OSD: *o, Location: []string{}, Findings: []OSDFinding{}, Pools: []OSDPool{},
		Problems: []PGCause{}, Actions: []Action{}}
	if o.Host != "" {
		out.Location = append(out.Location, o.Host)
		for _, h := range snap.Hosts {
			if h.Name == o.Host {
				out.Location = append(out.Location, h.Parents...)
			}
		}
	}
	var words []string
	switch {
	case o.Destroyed:
		words = append(words, "destroyed")
	case !o.Exists:
		words = append(words, "does not exist in the OSD map")
	default:
		words = append(words, map[bool]string{true: "up", false: "down"}[o.Up], map[bool]string{true: "in", false: "out"}[o.In])
	}
	for _, f := range snap.Flags {
		if f == "noout" || f == "noin" || f == "noup" || f == "nodown" {
			words = append(words, "cluster flag "+f)
		}
	}
	out.State = strings.Join(words, ", ")

	if rep == nil {
		rep = &Report{Balance: Balance(snap), PGs: PGCauses(ctx, snap)}
		rep.Actions = NextActions(snap, rep)
	}
	if rep.Balance != nil {
		for _, f := range rep.Balance.Findings {
			if f.OSD == id {
				out.Findings = append(out.Findings, f)
			}
		}
	}
	pgs, _ := snap.PGBriefs()
	if pgs != nil {
		byPool := map[int64]*OSDPool{}
		names := map[int64]string{}
		for _, p := range snap.Pools {
			names[p.ID] = p.Name
		}
		causes := map[string]*PGCause{}
		for _, pg := range pgs {
			if !slices.Contains(pg.Acting, id) && !slices.Contains(pg.Up, id) {
				continue
			}
			if slices.Contains(pg.Acting, id) {
				op := byPool[pg.PGID.Pool]
				if op == nil {
					op = &OSDPool{Pool: pg.PGID.Pool, Name: names[pg.PGID.Pool]}
					byPool[pg.PGID.Pool] = op
				}
				op.PGs++
				if pg.ActingPrimary == id {
					op.Primary++
				}
			}
			if pg.State == "active+clean" {
				continue
			}
			c := causes[pg.State]
			if c == nil {
				c = &PGCause{Cause: pg.State, Title: "PGs in state " + pg.State, Pools: []string{}, OSDs: []int32{}, Examples: []string{}, States: []string{pg.State}}
				causes[pg.State] = c
			}
			c.Count++
			if len(c.Examples) < MaxExamples {
				c.Examples = append(c.Examples, pg.PGID.String())
			}
		}
		for _, op := range byPool {
			out.Pools = append(out.Pools, *op)
		}
		slices.SortFunc(out.Pools, func(a, b OSDPool) int { return int(a.Pool - b.Pool) })
		for _, k := range slices.Sorted(maps.Keys(causes)) {
			out.Problems = append(out.Problems, *causes[k])
		}
		if len(out.Problems) > MaxExamples {
			out.Problems = out.Problems[:MaxExamples]
		}
	}
	for _, a := range rep.Actions {
		if slices.Contains(a.Subjects, osdName(id)) {
			out.Actions = append(out.Actions, a)
		}
	}
	return out, nil
}

// Copy is one OSD of an object's set.
type Copy struct {
	Position int    `json:"position"` // shard index for erasure-coded pools
	OSD      int32  `json:"osd"`      // cephcmd.NoOSD for a missing shard
	Host     string `json:"host,omitempty"`
	// Path is the CRUSH path from the host to the root.
	Path    []string `json:"path"`
	Primary bool     `json:"primary"`
}

// Location is where an object is stored. It does not repeat the object
// name.
type Location struct {
	Pool        int64       `json:"pool"`
	PoolName    string      `json:"pool_name"`
	PG          string      `json:"pg"`
	Up          []Copy      `json:"up"`
	Acting      []Copy      `json:"acting"`
	Epoch       uint32      `json:"epoch"`
	Reliability Reliability `json:"reliability"`
	// ClusterState is the PG's state in pgs_brief, "" when unknown.
	ClusterState string `json:"cluster_state,omitempty"`
}

// ErrNoPool is returned for a pool name the snapshot does not know.
var ErrNoPool = errors.New("analysis: no such pool")

// LocateObject computes the PG and the OSDs of an object. The object name
// and namespace come from the user; they are used only for the hash and are
// never returned or logged. check may be nil (then Reliability is
// Unverified).
func LocateObject(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck, pool, namespace, name string) (*Location, error) {
	ps := snap.Placement()
	if ps == nil {
		return nil, errors.New("analysis: the placement engine has no maps")
	}
	var p *cluster.Pool
	for i := range snap.Pools {
		if snap.Pools[i].Name == pool {
			p = &snap.Pools[i]
		}
	}
	if p == nil {
		return nil, ErrNoPool
	}
	m, err := ps.LocateObject(ctx, p.ID, placement.ObjectLocator{Name: name, Namespace: namespace})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("analysis: " + errReason(err))
	}
	out := &Location{Pool: p.ID, PoolName: p.Name, PG: m.PG.String(), Epoch: ps.Key().Epoch, Reliability: Unverified}
	if check != nil {
		out.Reliability = check.Reliability
	}
	osds := osdIndex(snap)
	parents := map[string][]string{}
	for _, h := range snap.Hosts {
		parents[h.Name] = h.Parents
	}
	copies := func(set []int32, primary int32) []Copy {
		res := make([]Copy, len(set))
		for i, o := range set {
			c := Copy{Position: i, OSD: o, Path: []string{}, Primary: o == primary && o != cephcmd.NoOSD}
			if x := osds[o]; x != nil && x.Host != "" {
				c.Host = x.Host
				c.Path = append(append(c.Path, x.Host), parents[x.Host]...)
			}
			res[i] = c
		}
		return res
	}
	out.Up = copies(m.Up, m.UpPrimary)
	out.Acting = []Copy{}
	if m.ActingErr == nil {
		out.Acting = copies(m.Acting, m.ActingPrimary)
	}
	if pgs, ep := snap.PGBriefs(); pgs != nil && ep == out.Epoch {
		if i, ok := slices.BinarySearchFunc(pgs, cephcmd.PGID{Pool: m.PG.Pool, PS: m.PG.PS}, func(a cephcmd.PGBrief, t cephcmd.PGID) int {
			return a.PGID.Compare(t)
		}); ok {
			out.ClusterState = pgs[i].State
		}
	}
	return out, nil
}
