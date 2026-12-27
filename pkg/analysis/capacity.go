package analysis

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// PoolCapacity is the usable capacity of a pool now and after the loss of
// its largest host. Bytes are client bytes (before replication or
// erasure coding). Nil values are unknown; Missing says why.
type PoolCapacity struct {
	Pool int64  `json:"pool"`
	Name string `json:"name"`
	// MaxAvail is Ceph's own MAX AVAIL (df detail), for comparison.
	MaxAvail *uint64 `json:"max_avail,omitempty"`
	// Usable is this analysis' estimate with the same method as for the
	// loss: the fullest OSD (relative to its share of the pool) bounds it.
	Usable *uint64 `json:"usable,omitempty"`
	// LostHost is the host whose loss is computed: the one with the most
	// raw capacity among the hosts holding the pool.
	LostHost string `json:"lost_host,omitempty"`
	// UsableAfterLoss is the usable capacity after the host is lost and
	// recovery finished.
	UsableAfterLoss *uint64 `json:"usable_after_loss,omitempty"`
	// BoundingOSD is the survivor that limits UsableAfterLoss.
	BoundingOSD *int32 `json:"bounding_osd,omitempty"`
	// RecoveryBlocked lists survivors that receive data of the pool and are
	// projected above the backfillfull ratio: recovery would stop there.
	RecoveryBlocked []int32 `json:"recovery_blocked"`
	// CannotRecover counts PGs that cannot get size OSDs after the loss
	// (too few failure domains left).
	CannotRecover int         `json:"cannot_recover"`
	Reliability   Reliability `json:"reliability"`
	Approximate   bool        `json:"approximate"`
	Missing       string      `json:"missing,omitempty"`
}

// CapacityReport covers every pool.
type CapacityReport struct {
	Data  cluster.Freshness `json:"data"`
	Check *PlacementCheck   `json:"check"`
	Pools []PoolCapacity    `json:"pools"`
	// Missing says why nothing could be computed.
	Missing string `json:"missing,omitempty"`
}

// Capacity computes usable capacity now and after the loss of a host.
func Capacity(ctx context.Context, snap *cluster.Snapshot) (*CapacityReport, error) {
	check, err := CheckPlacement(ctx, snap)
	if err != nil {
		return nil, err
	}
	return capacity(ctx, snap, check)
}

// shares is, per pool, the fraction of the pool's shards on each OSD.
type shares map[int64]map[int32]float64

// poolShares maps every pool the engine does not refuse.
func poolShares(ctx context.Context, ps *placement.Snapshot) (shares, error) {
	out := shares{}
	for _, p := range ps.Pools() {
		pm, err := ps.MapPool(ctx, p.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		count := map[int32]int{}
		total := 0
		for i := range pm.PGCount() {
			m, err := pm.PG(i)
			if err != nil {
				return nil, err
			}
			for _, o := range m.Up {
				if o != placement.NoOSD {
					count[o]++
					total++
				}
			}
		}
		sh := make(map[int32]float64, len(count))
		for o, n := range count {
			sh[o] = float64(n) / float64(total)
		}
		out[p.ID] = sh
	}
	return out, nil
}

// rawRate is raw bytes stored per client byte.
func rawRate(p cluster.Pool) (float64, bool) {
	if p.Type == "erasure" {
		if p.K == nil || *p.K <= 0 {
			return 0, false
		}
		return float64(p.Size) / float64(*p.K), true
	}
	return float64(p.Size), true
}

// usable returns the client bytes that fit before the first OSD holding the
// pool reaches the full ratio, and that OSD.
func usable(sh map[int32]float64, room map[int32]float64, rate float64) (uint64, int32, bool) {
	best, bound := math.Inf(1), int32(-1)
	for _, o := range slices.Sorted(maps.Keys(sh)) {
		share := sh[o]
		if share <= 0 {
			continue
		}
		r, ok := room[o]
		if !ok {
			return 0, 0, false
		}
		if v := max(r, 0) / share / rate; v < best {
			best, bound = v, o
		}
	}
	if math.IsInf(best, 1) {
		return 0, 0, false
	}
	return uint64(best), bound, true
}

func capacity(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck) (*CapacityReport, error) {
	out := &CapacityReport{Data: snap.Freshness(capacityParts...), Check: check, Pools: []PoolCapacity{}}
	ps := snap.Placement()
	switch {
	case ps == nil:
		out.Missing = "the placement engine has no maps"
		return out, nil
	case snap.Ratios == nil:
		out.Missing = "no full ratios (OSD map part)"
		return out, nil
	}
	osds := osdIndex(snap)
	total, used := osdBytes(snap)
	if len(total) == 0 {
		out.Missing = "no OSD usage (" + string(snap.Part(cluster.PartUsage).State) + ")"
		return out, nil
	}
	full := snap.Ratios.Full
	room := func(u map[int32]float64) map[int32]float64 {
		r := make(map[int32]float64, len(total))
		for o, t := range total {
			r[o] = full*t - u[o]
		}
		return r
	}
	sh, err := poolShares(ctx, ps)
	if err != nil {
		return nil, err
	}

	// The host to lose for each pool: the largest by raw capacity among
	// hosts holding the pool's shards.
	hostOSDs := map[string][]int32{}
	hostBytes := map[string]float64{}
	for _, h := range snap.Hosts {
		hostOSDs[h.Name] = h.OSDs
		for _, o := range h.OSDs {
			hostBytes[h.Name] += total[o]
		}
	}
	lost := map[int64]string{}
	for _, p := range snap.Pools {
		var best string
		for o := range sh[p.ID] {
			h := ""
			if x := osds[o]; x != nil {
				h = x.Host
			}
			if h == "" {
				continue
			}
			if best == "" || hostBytes[h] > hostBytes[best] || (hostBytes[h] == hostBytes[best] && h < best) {
				best = h
			}
		}
		if best != "" {
			lost[p.ID] = best
		}
	}
	cache := map[string]*recovered{}
	scenario := func(host string) (*recovered, error) {
		if a, ok := cache[host]; ok {
			return a, nil
		}
		gone := make(map[int32]bool, len(hostOSDs[host]))
		for _, o := range hostOSDs[host] {
			gone[o] = true
		}
		a, err := recoverFrom(ctx, snap, ps, gone)
		cache[host] = a
		return a, err
	}

	for _, p := range snap.Pools {
		row := PoolCapacity{Pool: p.ID, Name: p.Name, MaxAvail: p.MaxAvail, Reliability: check.Reliability, RecoveryBlocked: []int32{}}
		rate, ok := rawRate(p)
		switch {
		case !ok:
			row.Missing = "erasure-code profile unknown (k)"
		case sh[p.ID] == nil:
			row.Missing = "the engine refuses this pool"
		}
		if row.Missing != "" {
			out.Pools = append(out.Pools, row)
			continue
		}
		if v, _, ok := usable(sh[p.ID], room(used), rate); ok {
			row.Usable = &v
		}
		host := lost[p.ID]
		if host == "" {
			row.Missing = "the pool's OSDs are not under a host bucket"
			out.Pools = append(out.Pools, row)
			continue
		}
		row.LostHost = host
		a, err := scenario(host)
		if err != nil {
			return nil, err
		}
		if a.err != "" {
			row.Missing = "loss of " + host + " cannot be simulated: " + a.err
			out.Pools = append(out.Pools, row)
			continue
		}
		row.Approximate = len(a.notes) > 0
		rp := a.pools[p.ID]
		if rp == nil {
			row.Missing = "the engine refuses this pool after the loss of " + host
			out.Pools = append(out.Pools, row)
			continue
		}
		r := make(map[int32]float64, len(a.used))
		for o, u := range a.used {
			r[o] = full*total[o] - u
		}
		if v, bound, ok := usable(rp.shares, r, rate); ok {
			row.UsableAfterLoss = &v
			row.BoundingOSD = &bound
		}
		row.RecoveryBlocked = a.blocked(snap, rp)
		if len(row.RecoveryBlocked) > MaxExamples {
			row.RecoveryBlocked = row.RecoveryBlocked[:MaxExamples]
		}
		row.CannotRecover = rp.short
		out.Pools = append(out.Pools, row)
	}
	slices.SortFunc(out.Pools, func(a, b PoolCapacity) int { return cmp.Compare(a.Pool, b.Pool) })
	return out, nil
}
