// Package analysis derives answers from a cluster.Snapshot: which failure
// groups protect each pool, usable capacity after the loss of a host, full
// and unbalanced OSDs with their reasons, PG problems grouped by cause, and
// next actions for health checks. It is pure: it reads only the snapshot
// and computes with pkg/placement.
//
// Every prediction carries the result of the placement check: the engine's
// placement of every PG is compared with `pg dump pgs_brief` of the same
// snapshot. When they differ, the difference is shown and every prediction
// is marked unreliable.
package analysis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Reliability qualifies a prediction.
type Reliability string

const (
	// Verified: the engine's placement equals the cluster's for every
	// compared PG of this snapshot.
	Verified Reliability = "verified"
	// Unverified: the comparison could not be made (no PG data, different
	// epochs, refused pools); predictions are computed but not confirmed.
	Unverified Reliability = "unverified"
	// Unreliable: the engine disagrees with the cluster on at least one PG.
	Unreliable Reliability = "unreliable"
)

// MaxExamples bounds every example list.
const MaxExamples = 20

// PGDiff is one PG whose engine placement differs from the cluster's.
type PGDiff struct {
	PG      string  `json:"pg"`
	Set     string  `json:"set"` // "up", "acting", or "missing" (PG absent on one side)
	Engine  []int32 `json:"engine"`
	Cluster []int32 `json:"cluster"`
	State   string  `json:"state,omitempty"`
}

// PlacementCheck is the comparison of the engine with pgs_brief.
type PlacementCheck struct {
	Reliability Reliability `json:"reliability"`
	// Reason explains Unverified, or summarises the difference.
	Reason   string   `json:"reason,omitempty"`
	Epoch    uint32   `json:"epoch"`
	Compared int      `json:"compared"` // PGs compared
	Differ   int      `json:"differ"`   // PGs that differ
	Skipped  int      `json:"skipped"`  // PGs not compared (state unknown or stale, refused pool)
	Diffs    []PGDiff `json:"diffs"`    // at most MaxExamples
	// RefusedPools are pools the engine refuses (not counted as
	// differences; their predictions are unavailable).
	RefusedPools []RefusedPool `json:"refused_pools"`
	Truncated    bool          `json:"truncated"`
	// notCurrent: Unverified only because the OSD map or the PG list is not current, or they are from different epochs:
	// nothing was compared.
	notCurrent bool
}

// PlacementMemory remembers, for one connection, whether the last full comparison of engine and cluster (a check that
// is not notCurrent) was verified. A pull of settled data passes a check that is unverified only because the data are
// not current when it was (CephReader round 19). It forgets at another fsid or CRUSH version (the rules are in the CRUSH
// map), and with a full comparison that is not verified. The zero value remembers nothing.
type PlacementMemory struct {
	mu       sync.Mutex
	seq      uint64
	fsid     string
	crush    uint64
	verified bool
}

// Note records the check of snap; a check of an older snapshot than the one recorded is ignored.
func (m *PlacementMemory) Note(snap *cluster.Snapshot, c *PlacementCheck) {
	if c == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if snap.Seq < m.seq {
		return
	}
	m.seq = snap.Seq
	if c.notCurrent {
		return
	}
	m.fsid, m.verified = snap.FSID, c.Reliability == Verified && snap.CrushVersion != nil
	if snap.CrushVersion != nil {
		m.crush = *snap.CrushVersion
	}
}

// Verified says whether the last full comparison, of the cluster and CRUSH version of snap, was verified.
func (m *PlacementMemory) Verified(snap *cluster.Snapshot) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.verified && snap.FSID == m.fsid && snap.CrushVersion != nil && *snap.CrushVersion == m.crush
}

// RefusedPool is a pool the engine cannot compute.
type RefusedPool struct {
	Pool   int64  `json:"pool"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// skipState reports PG states whose up/acting sets the manager does not
// know: they are not compared.
func skipState(state string) bool {
	return cephcmd.HasState(state, "unknown") || cephcmd.HasState(state, "stale")
}

// unreadWords says in words why the OSD map or the PGs part is not current.
func unreadWords(p cluster.Part, st cluster.Status) string {
	noun, was, is := "the OSD map", "was", "is"
	if p == cluster.PartPGs {
		noun, was, is = "the placement groups", "were", "are"
	}
	why := cluster.CauseWords(st.Cause)
	switch st.State {
	case cluster.StatePending:
		if why != "" {
			return noun + " cannot be read now: " + why
		}
		return noun + " " + was + " not read yet"
	case cluster.StateStale:
		if why != "" {
			return noun + " " + is + " not current: " + why
		}
		return noun + " " + is + " not current"
	case cluster.StateDenied:
		return noun + " may not be read by the cephx user of this connection"
	case cluster.StateUnsupported:
		return noun + " cannot be read from this release"
	}
	if why != "" {
		return noun + " could not be read: " + why
	}
	return noun + " could not be read"
}

// CheckPlacement compares the engine's up and acting set of every PG with
// the cluster's pgs_brief.
func CheckPlacement(ctx context.Context, snap *cluster.Snapshot) (*PlacementCheck, error) {
	out := &PlacementCheck{Reliability: Unverified, Diffs: []PGDiff{}, RefusedPools: []RefusedPool{}}
	// A prediction from data that is not current is never verified.
	for _, p := range []cluster.Part{cluster.PartOSDMap, cluster.PartPGs} {
		if st := snap.Part(p); st.State != cluster.StateOK {
			out.Reason, out.notCurrent = unreadWords(p, st), st.State == cluster.StateStale && st.Cause == cluster.CauseChanged
			if snap.Placement() != nil {
				out.Epoch = snap.Placement().Key().Epoch
			}
			return out, nil
		}
	}
	ps := snap.Placement()
	if ps == nil {
		out.Reason = "the placement engine has no maps"
		if snap.PlacementError != "" {
			out.Reason += ": " + snap.PlacementError
		}
		return out, nil
	}
	out.Epoch = ps.Key().Epoch
	pgs, pgEpoch := snap.PGBriefs()
	if pgs == nil {
		out.Reason = "no placement group data (" + string(snap.Part(cluster.PartPGs).State) + ")"
		return out, nil
	}
	if pgEpoch != out.Epoch {
		out.Reason, out.notCurrent = fmt.Sprintf("placement group data is from epoch %d, maps from epoch %d", pgEpoch, out.Epoch), true
		return out, nil
	}
	maps := map[int64]*placement.PoolMapping{}
	refused := map[int64]bool{}
	for _, p := range ps.Pools() {
		pm, err := ps.MapPool(ctx, p.ID)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			refused[p.ID] = true
			out.RefusedPools = append(out.RefusedPools, RefusedPool{Pool: p.ID, Name: p.Name, Reason: errReason(err)})
			continue
		}
		maps[p.ID] = pm
	}
	seen := map[int64][]bool{}
	for id, pm := range maps {
		seen[id] = make([]bool, pm.PGCount())
	}
	addDiff := func(d PGDiff) {
		out.Differ++
		if len(out.Diffs) < MaxExamples {
			out.Diffs = append(out.Diffs, d)
		} else {
			out.Truncated = true
		}
	}
	for i, pg := range pgs {
		if i%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if refused[pg.PGID.Pool] {
			out.Skipped++
			continue
		}
		pm, ok := maps[pg.PGID.Pool]
		if !ok || pg.PGID.PS >= pm.PGCount() {
			out.Compared++
			addDiff(PGDiff{PG: pg.PGID.String(), Set: "missing", Cluster: pg.Up, State: pg.State})
			continue
		}
		seen[pg.PGID.Pool][pg.PGID.PS] = true
		if skipState(pg.State) {
			out.Skipped++
			continue
		}
		m, err := pm.PG(pg.PGID.PS)
		if err != nil {
			return nil, err
		}
		out.Compared++
		switch {
		case !slices.Equal(m.Up, pg.Up):
			addDiff(PGDiff{PG: pg.PGID.String(), Set: "up", Engine: m.Up, Cluster: pg.Up, State: pg.State})
		case m.ActingErr == nil && !slices.Equal(m.Acting, pg.Acting):
			addDiff(PGDiff{PG: pg.PGID.String(), Set: "acting", Engine: m.Acting, Cluster: pg.Acting, State: pg.State})
		}
	}
	for _, p := range ps.Pools() {
		for ps, ok := range seen[p.ID] {
			if !ok {
				out.Compared++
				addDiff(PGDiff{PG: placement.PGID{Pool: p.ID, PS: uint32(ps)}.String(), Set: "missing"})
			}
		}
	}
	switch {
	case out.Differ > 0 && snap.PGsUnconfirmed:
		out.Reason = fmt.Sprintf("the engine places %d of %d placement groups differently from the cluster, but the placement groups were read once since the OSD map changed and the manager may have been behind: they are read again", out.Differ, out.Compared)
	case out.Differ > 0:
		out.Reliability = Unreliable
		out.Reason = fmt.Sprintf("the engine places %d of %d placement groups differently from the cluster", out.Differ, out.Compared)
	case out.Compared == 0:
		out.Reason = "no placement group could be compared"
	case ps.Unverified():
		out.Reason = "the CRUSH hierarchy was not compared with the OSD tree"
	default:
		out.Reliability = Verified
	}
	return out, nil
}

// errReason renders an engine error for a report.
func errReason(err error) string {
	var ue *placement.UnsupportedError
	if errors.As(err, &ue) {
		return string(ue.Reason) + ": " + ue.Detail
	}
	return err.Error()
}
