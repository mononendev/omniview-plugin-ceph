package analysis

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// slowChecks are the health checks that say an OSD or its device is slow.
var slowChecks = []string{"SLOW_OPS", "BLUESTORE_SLOW_OP_ALERT", "BLUEFS_SPILLOVER", "BLOCK_DEVICE_STALLED_READ_ALERT",
	"DB_DEVICE_STALLED_READ_ALERT", "WAL_DEVICE_STALLED_READ_ALERT"}

// whyOSD explains why an OSD is down, out or slow, from what was read. It says what is known and never guesses a cause
// that nothing shows.
func whyOSD(snap *cluster.Snapshot, o *cluster.OSD) []Reason {
	out := []Reason{}
	add := func(code, text string, evidence ...string) {
		out = append(out, Reason{Code: code, Text: text, Evidence: append([]string{}, evidence...)})
	}
	name := osdName(o.ID)
	flag := func(f string) bool { return slices.Contains(snap.Flags, f) }
	switch {
	case o.Destroyed:
		add("destroyed", name+" was destroyed: its id and CRUSH place are kept for a new disk, its data is gone from this OSD")
	case !o.Exists:
		add("missing", "the CRUSH map lists "+name+", but the OSD map does not: no daemon has this id")
	case !o.Up:
		up, down := 0, 0
		for _, x := range snap.OSDs {
			if o.Host != "" && x.Host == o.Host && x.ID != o.ID && x.Exists {
				if x.Up {
					up++
				} else {
					down++
				}
			}
		}
		var evidence []string
		text := name + " is down: the monitors do not hear from it"
		switch {
		case up > 0:
			text += ". Other OSDs of the same host are up, so look at the daemon and its disk first"
			evidence = append(evidence, fmt.Sprintf("OSDs of host %s that are up: %d of the other %d", o.Host, up, up+down))
		case down > 0:
			text += ". No OSD of the host is up, so look at the host, its network or the connection to its disks first"
			evidence = append(evidence, fmt.Sprintf("all %d OSDs of host %s are down", down+1, o.Host))
		}
		if flag("noup") {
			evidence = append(evidence, "noup is set: an OSD that starts is not marked up")
		}
		if o.In && flag("noout") {
			evidence = append(evidence, "noout is set: it is not marked out, so its data is not rebuilt on other OSDs")
		}
		add("down", text, evidence...)
	}
	if o.Exists && !o.Destroyed && !o.In {
		text := name + " is out: CRUSH gives it no data. "
		if o.Up {
			text += "It runs, so an administrator took it out, or it started while new OSDs are not taken in"
		} else {
			text += "Ceph takes an OSD out when it is down for long enough, and an administrator can do it too; the maps do not say which"
		}
		var evidence []string
		if o.Reweight != nil {
			evidence = append(evidence, "reweight "+strconv.FormatFloat(*o.Reweight, 'f', -1, 64))
		}
		if flag("noin") {
			evidence = append(evidence, "noin is set: an OSD that starts is not taken in")
		}
		add("out", text, evidence...)
	}
	if snap.Health != nil {
		for _, c := range snap.Health.Checks {
			if !slices.Contains(slowChecks, c.Code) {
				continue
			}
			var lines []string
			for _, d := range c.Details {
				if slices.Contains(osdsIn(d), o.ID) {
					lines = append(lines, d)
				}
			}
			if len(lines) == 0 && !slices.Contains(osdsIn(c.Message), o.ID) {
				continue
			}
			add("slow", "the health check "+c.Code+" names it: "+c.Message, lines...)
		}
	}
	var crashes []string
	for _, c := range snap.Crashes {
		if c.Entity == name && !c.Archived {
			crashes = append(crashes, "crash at "+c.Timestamp)
		}
	}
	if len(crashes) > 0 {
		add("crash", "its daemon crashed and the report is not archived", crashes[:min(len(crashes), MaxExamples)]...)
	}
	for _, d := range snap.Devices {
		if slices.Contains(d.Daemons, name) && (d.LifeExpectancyMin != "" || d.LifeExpectancyMax != "") {
			add("device", "the health module of Ceph predicts how long its device "+d.ID+" will last",
				"life expectancy "+cmp.Or(d.LifeExpectancyMin, "unknown")+" to "+cmp.Or(d.LifeExpectancyMax, "unknown"))
		}
	}
	return out
}

// OSDOption is a stored option that applies to an OSD.
type OSDOption struct {
	cluster.ConfigOption
	// Overridden: another stored option of the same name is more specific,
	// so the OSD does not use this one.
	Overridden bool `json:"overridden"`
	// Unclear: several masks of one section match; Ceph uses the most
	// specific, which this list does not decide.
	Unclear bool `json:"unclear"`
}

// OSDConfig is the configuration stored in the monitors that applies to an
// OSD. A local file or a value set at run time can differ from it; neither
// is read.
type OSDConfig struct {
	State     cluster.State `json:"state"` // of the configuration part
	Cause     string        `json:"cause,omitempty"`
	Options   []OSDOption   `json:"options"` // by name, the one in force first; at most MaxOSDOptions
	Truncated bool          `json:"truncated"`
}

// MaxOSDOptions bounds OSDConfig.Options.
const MaxOSDOptions = 200

// osdConfig selects the stored options of the sections global, osd and
// osd.<id> whose mask matches the OSD.
func osdConfig(snap *cluster.Snapshot, o *cluster.OSD) OSDConfig {
	part := snap.Part(cluster.PartConfig)
	out := OSDConfig{State: part.State, Cause: part.Cause, Options: []OSDOption{}}
	if out.State == "" {
		out.State = cluster.StateFailed
	}
	sections := map[string]int{"global": 0, "osd": 1, osdName(o.ID): 2}
	place := crushPlace(snap, o.ID)
	rank := func(c cluster.ConfigOption) int {
		r := 2 * sections[c.Section]
		if c.Mask != "" {
			r++
		}
		return r
	}
	best := map[string]int{}
	count := map[string]int{}
	for _, c := range snap.Config {
		if _, ok := sections[c.Section]; !ok || !maskMatches(c.Mask, o, place) {
			continue
		}
		out.Options = append(out.Options, OSDOption{ConfigOption: c})
		switch r, seen := best[c.Name]; {
		case !seen || rank(c) > r:
			best[c.Name], count[c.Name] = rank(c), 1
		case rank(c) == r:
			count[c.Name]++
		}
	}
	for i := range out.Options {
		x := &out.Options[i]
		x.Overridden = rank(x.ConfigOption) < best[x.Name]
		x.Unclear = !x.Overridden && count[x.Name] > 1
	}
	slices.SortStableFunc(out.Options, func(a, b OSDOption) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return rank(b.ConfigOption) - rank(a.ConfigOption)
	})
	if len(out.Options) > MaxOSDOptions {
		out.Options, out.Truncated = out.Options[:MaxOSDOptions], true
	}
	return out
}

// crushPath lists the buckets above an OSD, from the one that holds it to the
// root.
func crushPath(snap *cluster.Snapshot, id int32) []cluster.CrushBucket {
	var path []cluster.CrushBucket
	child := id
	for range snap.CrushBuckets {
		i := slices.IndexFunc(snap.CrushBuckets, func(b cluster.CrushBucket) bool { return slices.Contains(b.Children, child) })
		if i < 0 {
			break
		}
		path = append(path, snap.CrushBuckets[i])
		child = snap.CrushBuckets[i].ID
	}
	return path
}

// crushPlace is the CRUSH location of an OSD: the name of its ancestor of
// each bucket type.
func crushPlace(snap *cluster.Snapshot, id int32) map[string]string {
	place := map[string]string{}
	for _, b := range crushPath(snap, id) {
		place[b.Type] = b.Name
	}
	return place
}

// maskMatches reports whether a mask such as "host:ceph1", "class:ssd" or
// "host:ceph1/class:ssd" matches an OSD.
func maskMatches(mask string, o *cluster.OSD, place map[string]string) bool {
	if mask == "" {
		return true
	}
	for part := range strings.SplitSeq(mask, "/") {
		kind, value, ok := strings.Cut(part, ":")
		switch {
		case !ok:
			return false
		case kind == "class":
			if o.Class != value {
				return false
			}
		case place[kind] != value:
			return false
		}
	}
	return true
}

// OSDShare is what an OSD holds of a pool.
type OSDShare struct {
	OSD     int32 `json:"osd"`
	PGs     int   `json:"pgs"`     // PGs with a copy or chunk on the OSD
	Primary int   `json:"primary"` // of which the OSD is the acting primary
}

// PoolPlacement is where the copies or chunks of a pool are now.
type PoolPlacement struct {
	Data cluster.Freshness `json:"data"`
	Pool int64             `json:"pool"`
	Name string            `json:"name"`
	PGs  int               `json:"pgs"`
	// Source is "cluster" (the managers report every PG) or "computed" (the
	// engine; Reliability qualifies it).
	Source      string      `json:"source"`
	Reliability Reliability `json:"reliability"`
	OSDs        []OSDShare  `json:"osds"` // by id, at most maxPoolPlacementOSDs after NextAfter of the request
	// Epoch is the OSD map epoch of the answer; the pages of one epoch fit together.
	Epoch uint32 `json:"epoch"`
	// EpochChanged: the request named the epoch of a previous page, and this answer is from another.
	EpochChanged bool `json:"epoch_changed"`
	// TotalOSDs is the number of OSDs that hold the pool.
	TotalOSDs int `json:"total_osds"`
	// Truncated: more OSDs follow; ask again with after = NextAfter.
	Truncated bool   `json:"truncated"`
	NextAfter *int32 `json:"next_after,omitempty"`
}

// maxPoolPlacementOSDs bounds the OSDs of one PoolPlacement answer (about
// 35 bytes each in JSON); a variable for tests.
var maxPoolPlacementOSDs = 2000

// PlacePool counts the PGs of a pool on each OSD. It gives the OSDs with an
// id above after (all for a negative after), at most maxPoolPlacementOSDs.
func PlacePool(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck, pool string, after int32) (*PoolPlacement, error) {
	if err := NeedOSDMap(snap); err != nil {
		return nil, err
	}
	i := slices.IndexFunc(snap.Pools, func(p cluster.Pool) bool { return p.Name == pool })
	if i < 0 {
		return nil, ErrNoPool
	}
	p := snap.Pools[i]
	out := &PoolPlacement{Data: snap.Freshness(placementParts...), Epoch: snap.Epoch, Pool: p.ID, Name: p.Name, Source: "cluster", Reliability: Unverified, OSDs: []OSDShare{}}
	if check != nil {
		out.Reliability = check.Reliability
	}
	byOSD := map[int32]*OSDShare{}
	count := func(acting []int32, primary int32) {
		out.PGs++
		for _, o := range acting {
			if o == cephcmd.NoOSD {
				continue
			}
			s := byOSD[o]
			if s == nil {
				s = &OSDShare{OSD: o}
				byOSD[o] = s
			}
			s.PGs++
			if o == primary {
				s.Primary++
			}
		}
	}
	if pgs, _ := snap.PGBriefs(); pgs != nil {
		for _, pg := range pgs {
			if pg.PGID.Pool == p.ID {
				count(pg.Acting, pg.ActingPrimary)
			}
		}
	} else {
		out.Source = "computed"
		ps := snap.Placement()
		if ps == nil {
			return nil, ErrNoMaps
		}
		pm, err := ps.MapPool(ctx, p.ID)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, &RefusedError{Pool: p.Name, Reason: errReason(err)}
		}
		for n := range pm.PGCount() {
			m, err := pm.PG(n)
			if err != nil {
				return nil, err
			}
			count(m.Acting, m.ActingPrimary)
		}
	}
	out.TotalOSDs = len(byOSD)
	for _, s := range byOSD {
		if s.OSD > after {
			out.OSDs = append(out.OSDs, *s)
		}
	}
	slices.SortFunc(out.OSDs, func(a, b OSDShare) int { return cmp.Compare(a.OSD, b.OSD) })
	if len(out.OSDs) > maxPoolPlacementOSDs {
		out.OSDs = out.OSDs[:maxPoolPlacementOSDs]
		out.Truncated = true
		last := out.OSDs[len(out.OSDs)-1].OSD
		out.NextAfter = &last
	}
	return out, nil
}
