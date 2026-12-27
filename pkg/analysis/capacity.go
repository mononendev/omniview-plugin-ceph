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
	// RecoveryBlocked lists survivors projected above the backfillfull
	// ratio: recovery would stop there.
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
	Check *PlacementCheck `json:"check"`
	Pools []PoolCapacity  `json:"pools"`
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

// poolShares maps every pool. With keep, it also returns the up set of
// every PG.
func poolShares(ctx context.Context, ps *placement.Snapshot, keep bool) (shares, []int64, map[int64][]placement.Mapping, error) {
	out := shares{}
	var refused []int64
	lists := map[int64][]placement.Mapping{}
	for _, p := range ps.Pools() {
		pm, err := ps.MapPool(ctx, p.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, nil, ctx.Err()
			}
			refused = append(refused, p.ID)
			continue
		}
		count := map[int32]int{}
		total := 0
		var list []placement.Mapping
		if keep {
			list = make([]placement.Mapping, 0, pm.PGCount())
		}
		for i := range pm.PGCount() {
			m, err := pm.PG(i)
			if err != nil {
				return nil, nil, nil, err
			}
			for _, o := range m.Up {
				if o != placement.NoOSD {
					count[o]++
					total++
				}
			}
			if keep {
				list = append(list, placement.Mapping{PG: m.PG, Up: m.Up})
			}
		}
		sh := make(map[int32]float64, len(count))
		for o, n := range count {
			sh[o] = float64(n) / float64(total)
		}
		out[p.ID] = sh
		if keep {
			lists[p.ID] = list
		}
	}
	return out, refused, lists, nil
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
	out := &CapacityReport{Check: check, Pools: []PoolCapacity{}}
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
	total := map[int32]float64{} // bytes
	used := map[int32]float64{}
	for _, o := range snap.OSDs {
		if o.KB != nil && o.KBUsed != nil {
			total[o.ID] = float64(*o.KB) * 1024
			used[o.ID] = float64(*o.KBUsed) * 1024
		}
	}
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
	sh, refused, _, err := poolShares(ctx, ps, false)
	if err != nil {
		return nil, err
	}
	poolUsed := map[int64]float64{}
	usageKnown := true
	for _, p := range snap.Pools {
		if p.Used == nil {
			usageKnown = false
			continue
		}
		poolUsed[p.ID] = float64(*p.Used)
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
	type after struct {
		shares shares
		used   map[int32]float64
		lists  map[int64][]placement.Mapping
		gone   map[int32]bool
		approx bool
		err    string
	}
	cache := map[string]*after{}
	scenario := func(host string) (*after, error) {
		if a, ok := cache[host]; ok {
			return a, nil
		}
		a := &after{gone: map[int32]bool{}}
		cache[host] = a
		var changes []placement.Change
		for _, o := range hostOSDs[host] {
			a.gone[o] = true
			if info, err := ps.OSD(o); err == nil && info.Exists {
				changes = append(changes, placement.MarkDown(o), placement.MarkOut(o))
			}
		}
		d, err := ps.Derive(changes...)
		if err != nil {
			a.err = errReason(err)
			return a, nil
		}
		a.approx = len(d.Approximations()) > 0
		var dRefused []int64
		a.shares, dRefused, a.lists, err = poolShares(ctx, d, true)
		if err != nil {
			return nil, err
		}
		a.approx = a.approx || len(dRefused) > 0 || len(refused) > 0 || !usageKnown
		a.used = make(map[int32]float64, len(used))
		for o, u := range used {
			if a.gone[o] {
				continue
			}
			a.used[o] = u
		}
		for pid, newSh := range a.shares {
			pu := poolUsed[pid]
			oldSh := sh[pid]
			for o := range a.used {
				a.used[o] += (newSh[o] - oldSh[o]) * pu
			}
		}
		return a, nil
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
		row.Approximate = a.approx
		newSh := a.shares[p.ID]
		r := make(map[int32]float64, len(a.used))
		for o, u := range a.used {
			r[o] = full*total[o] - u
		}
		if v, bound, ok := usable(newSh, r, rate); ok {
			row.UsableAfterLoss = &v
			row.BoundingOSD = &bound
		}
		for o := range newSh {
			if a.used[o] > snap.Ratios.BackfillFull*total[o] {
				row.RecoveryBlocked = append(row.RecoveryBlocked, o)
			}
		}
		slices.Sort(row.RecoveryBlocked)
		if len(row.RecoveryBlocked) > MaxExamples {
			row.RecoveryBlocked = row.RecoveryBlocked[:MaxExamples]
		}
		for _, m := range a.lists[p.ID] {
			n := 0
			for _, o := range m.Up {
				if o != placement.NoOSD {
					n++
				}
			}
			if n < p.Size {
				row.CannotRecover++
			}
		}
		out.Pools = append(out.Pools, row)
	}
	slices.SortFunc(out.Pools, func(a, b PoolCapacity) int { return cmp.Compare(a.Pool, b.Pool) })
	return out, nil
}
