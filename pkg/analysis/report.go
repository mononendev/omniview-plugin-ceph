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

// The parts each answer reads; its Data says how current they are.
var (
	reportParts    = []cluster.Part{cluster.PartStatus, cluster.PartHealth, cluster.PartOSDMap, cluster.PartPGs, cluster.PartUsage, cluster.PartPoolUsage, cluster.PartBalancer, cluster.PartCrashes, cluster.PartMons, cluster.PartDevices}
	placementParts = []cluster.Part{cluster.PartOSDMap, cluster.PartPGs}
	capacityParts  = []cluster.Part{cluster.PartOSDMap, cluster.PartPGs, cluster.PartUsage, cluster.PartPoolUsage}
	// outageParts: a simulated loss also reads where Ceph locates the objects of PGs that are not clean.
	outageParts = append(slices.Clone(capacityParts), cluster.PartPGDetails)
	// lossParts: the permanent mode also reads the stored configuration (whether Ceph marks OSDs out).
	lossParts        = append(slices.Clone(outageParts), cluster.PartConfig)
	explanationParts = []cluster.Part{cluster.PartStatus, cluster.PartHealth, cluster.PartOSDMap, cluster.PartPGs, cluster.PartUsage, cluster.PartMetadata, cluster.PartConfig, cluster.PartDevices, cluster.PartCrashes}
)

// Report is every analysis of one snapshot.
type Report struct {
	// Data says how current the snapshot parts behind the report are.
	Data     cluster.Freshness `json:"data"`
	FSID     string            `json:"fsid"`
	Seq      uint64            `json:"seq"` // snapshot sequence
	Check    *PlacementCheck   `json:"check"`
	Survival *SurvivalReport   `json:"survival"`
	Capacity *CapacityReport   `json:"capacity"`
	Balance  *BalanceReport    `json:"balance"`
	PGs      *PGReport         `json:"pgs"`
	Actions  []Action          `json:"actions"`
	// Risks are the risks of the design among the actions, that a person can accept (accept.go).
	Risks []Risk `json:"-"`

	leftovers []placement.LeftoverUpmap // exceptions of the OSD map for OSDs that do not exist
}

// Analyze runs every analysis on a snapshot. The placement check runs once
// and qualifies every prediction.
func Analyze(ctx context.Context, snap *cluster.Snapshot, opts Options) (*Report, error) {
	check, err := CheckPlacement(ctx, snap)
	if err != nil {
		return nil, err
	}
	rep := &Report{FSID: snap.FSID, Seq: snap.Seq, Check: check, Data: snap.Freshness(reportParts...)}
	if rep.Survival, err = survival(ctx, snap, opts, check); err != nil {
		return nil, err
	}
	if rep.Capacity, err = capacity(ctx, snap, check); err != nil {
		return nil, err
	}
	rep.Balance = Balance(snap)
	rep.PGs = PGCauses(ctx, snap)
	if ps := snap.Placement(); ps != nil {
		// A pool that the engine refuses can fail this list, which is only advice.
		if rep.leftovers, err = ps.LeftoverUpmaps(ctx); err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	rep.Actions = NextActions(snap, rep)
	rep.Risks = DesignRisks(snap, rep.Survival, rep.leftovers, rep.Capacity)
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
	Data cluster.Freshness `json:"data"`
	OSD  cluster.OSD       `json:"osd"`
	// Location is the CRUSH path from the bucket that holds the OSD (a host,
	// or a shelf in it) to the root.
	Location []string `json:"location"`
	// State is a sentence about up/in/destroyed and flags.
	State string `json:"state"`
	// Why says why the OSD is down, out or slow, most severe first; Findings
	// say why it is full. Empty: nothing that was read explains a problem.
	Why      []Reason     `json:"why"`
	Findings []OSDFinding `json:"findings"` // full or unbalanced, with reasons
	Pools    []OSDPool    `json:"pools"`    // from pgs_brief; empty without it
	Problems []PGCause    `json:"problems"` // problem PGs that involve the OSD, by cause
	Actions  []Action     `json:"actions"`  // next actions naming the OSD
	// Devices are the physical devices that the cluster knows for the OSD.
	Devices []cluster.Device `json:"devices"`
	Config  OSDConfig        `json:"config"`
}

// UnreadError: what a question needs was not read, so whether something
// exists cannot be told. Status is the state of the part.
type UnreadError struct {
	Part   cluster.Part
	Status cluster.Status
}

func (e *UnreadError) Error() string {
	return "analysis: the " + string(e.Part) + " part is " + string(e.Status.State)
}

// NeedOSDMap returns an *UnreadError unless the OSD map part has data, which
// a name or id is looked up in.
func NeedOSDMap(snap *cluster.Snapshot) error {
	if st := snap.Part(cluster.PartOSDMap); !st.HasData() {
		return &UnreadError{Part: cluster.PartOSDMap, Status: st}
	}
	return nil
}

// ErrNoOSD is returned for an OSD id the snapshot does not know.
var ErrNoOSD = errors.New("analysis: no such OSD")

// ExplainOSD explains one OSD. rep may be nil; then the findings and
// actions are computed from the snapshot alone (without survival and
// capacity).
func ExplainOSD(ctx context.Context, snap *cluster.Snapshot, rep *Report, id int32) (*OSDExplanation, error) {
	if err := NeedOSDMap(snap); err != nil {
		return nil, err
	}
	osds := osdIndex(snap)
	o, ok := osds[id]
	if !ok {
		return nil, fmt.Errorf("%w: osd.%d", ErrNoOSD, id)
	}
	out := &OSDExplanation{Data: snap.Freshness(explanationParts...), OSD: *o, Location: []string{}, Findings: []OSDFinding{}, Pools: []OSDPool{},
		Problems: []PGCause{}, Actions: []Action{}, Devices: []cluster.Device{}, Why: whyOSD(snap, o), Config: osdConfig(snap, o)}
	for _, d := range snap.Devices {
		if slices.Contains(d.Daemons, osdName(id)) {
			out.Devices = append(out.Devices, d)
		}
	}
	for _, b := range crushPath(snap, id) {
		out.Location = append(out.Location, b.Name)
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
	// Path is the CRUSH path from the bucket that holds the OSD to the root.
	Path    []string `json:"path"`
	Primary bool     `json:"primary"`
}

// Location is where an object is stored. It does not repeat the object
// name.
type Location struct {
	Data     cluster.Freshness `json:"data"`
	Pool     int64             `json:"pool"`
	PoolName string            `json:"pool_name"`
	PG       string            `json:"pg"`
	// Crush is what the CRUSH rule chooses, before exceptions of the OSD map
	// (upmap) and before OSDs that are down are left out.
	Crush       []Copy      `json:"crush"`
	Up          []Copy      `json:"up"`
	Acting      []Copy      `json:"acting"`
	Epoch       uint32      `json:"epoch"`
	Reliability Reliability `json:"reliability"`
	// ClusterState is the PG's state in pgs_brief, "" when unknown.
	ClusterState string `json:"cluster_state,omitempty"`
	// Assumed are OSDs that the cluster does not have, but on whose reweight
	// this placement depends. It is taken as 0.
	Assumed []int32 `json:"assumed"`
}

// RefusedError: the placement engine cannot compute a pool (an MSR rule, a
// legacy bucket algorithm, ...). The cluster was read; only this answer is
// not available.
type RefusedError struct {
	Pool   string
	Reason string
}

func (e *RefusedError) Error() string {
	return "analysis: the placement engine cannot compute pool " + e.Pool + ": " + e.Reason
}

// ErrNoPool is returned for a pool name the snapshot does not know, ErrNoPG
// for a placement group id.
var (
	ErrNoPool = errors.New("analysis: no such pool")
	ErrNoPG   = errors.New("analysis: no such placement group")
)

// LocateObject computes the PG and the OSDs of an object. The object name
// and namespace come from the user; they are used only for the hash and are
// never returned or logged. check may be nil (then Reliability is
// Unverified).
func LocateObject(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck, pool, namespace, name string) (*Location, error) {
	ps := snap.Placement()
	if ps == nil {
		return nil, ErrNoMaps
	}
	i := slices.IndexFunc(snap.Pools, func(p cluster.Pool) bool { return p.Name == pool })
	if i < 0 {
		return nil, ErrNoPool
	}
	m, err := ps.LocateObject(ctx, snap.Pools[i].ID, placement.ObjectLocator{Name: name, Namespace: namespace})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &RefusedError{Pool: snap.Pools[i].Name, Reason: errReason(err)}
	}
	return location(snap, check, snap.Pools[i], m), nil
}

// LocatePG computes the OSDs of a placement group, named by its id
// ("3.1f"). check may be nil (then Reliability is Unverified).
func LocatePG(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck, id string) (*Location, error) {
	ps := snap.Placement()
	if ps == nil {
		return nil, ErrNoMaps
	}
	pg, ok := cephcmd.ParsePGID(id)
	if !ok {
		return nil, ErrNoPG
	}
	i := slices.IndexFunc(snap.Pools, func(p cluster.Pool) bool { return p.ID == pg.Pool })
	if i < 0 {
		return nil, ErrNoPG
	}
	m, err := ps.MapPG(ctx, placement.PGID{Pool: pg.Pool, PS: pg.PS})
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, placement.ErrNotFound):
		return nil, ErrNoPG
	case err != nil:
		return nil, &RefusedError{Pool: snap.Pools[i].Name, Reason: errReason(err)}
	}
	return location(snap, check, snap.Pools[i], m), nil
}

func location(snap *cluster.Snapshot, check *PlacementCheck, p cluster.Pool, m placement.Mapping) *Location {
	out := &Location{Data: snap.Freshness(placementParts...), Pool: p.ID, PoolName: p.Name, PG: m.PG.String(), Epoch: snap.Placement().Key().Epoch, Reliability: Unverified, Assumed: []int32{}}
	for _, a := range m.Assumed {
		if !slices.Contains(out.Assumed, a.OSD) {
			out.Assumed = append(out.Assumed, a.OSD)
		}
	}
	if check != nil {
		out.Reliability = check.Reliability
	}
	osds := osdIndex(snap)
	copies := func(set []int32, primary int32) []Copy {
		res := make([]Copy, len(set))
		for i, o := range set {
			c := Copy{Position: i, OSD: o, Path: []string{}, Primary: o == primary && o != cephcmd.NoOSD}
			if x := osds[o]; x != nil {
				c.Host = x.Host
				for _, b := range crushPath(snap, o) {
					c.Path = append(c.Path, b.Name)
				}
			}
			res[i] = c
		}
		return res
	}
	out.Crush = copies(m.Raw, m.RawPrimary)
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
	return out
}
