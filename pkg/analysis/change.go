package analysis

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// OSDChange is what marking OSDs out or in would do, computed by the placement engine on the newest snapshot: the
// placement groups and the bytes that move, the fill of the OSDs afterwards, the groups that CRUSH cannot place, and,
// for an out of OSDs that are down, the verdict of a pull of their disks. Blockers say why the plugin refuses the
// change; Warnings are what a person should know before it.
type OSDChange struct {
	Data cluster.Freshness `json:"data"`
	FSID string            `json:"fsid"`
	Seq  uint64            `json:"seq"`
	Out  bool              `json:"out"`
	OSDs []int32           `json:"osds"`
	// Down are the OSDs of an out that are down now: their copies are rebuilt from the others.
	Down []int32 `json:"down"`
	// Reliability is that of the last placement check: only a verified prediction lets an out run.
	Reliability Reliability `json:"reliability"`
	PGsMove     int         `json:"pgs_move"`
	BytesMove   *uint64     `json:"bytes_move,omitempty"`
	// BytesMoveHigh is the careful upper estimate of BytesMove, from the real use of the OSDs that go out (or, for an
	// in, of those that hold the groups that move). It decides the fill of the OSDs afterwards, and so the refusal at
	// backfillfull and full. Where it can still be too low is said at upperCopy.
	BytesMoveHigh *uint64 `json:"bytes_move_high,omitempty"`
	// SizesApproximate: the bytes and the fill are estimated from the mean placement group of each pool.
	SizesApproximate bool `json:"sizes_approximate"`
	// PGsShort are the placement groups that CRUSH cannot give all their copies afterwards.
	PGsShort      int      `json:"pgs_short"`
	ShortExamples []string `json:"short_examples"`
	// PGsBelowMinSize are those whose up set afterwards has fewer OSDs than min_size: their I/O stops.
	PGsBelowMinSize  int       `json:"pgs_below_min_size"`
	BelowMinExamples []string  `json:"below_min_examples"`
	Fills            []OSDFill `json:"fills"`
	// Pull is the verdict of losing the disks of the OSDs that are down, as the disk verdict says it.
	Pull *Pull `json:"pull,omitempty"`
	// FillBlockers and FillWarnings are the blockers and warnings of the fill afterwards (also in Blockers and
	// Warnings): an OSD that would pass backfillfull or full, or nearfull.
	FillBlockers []string `json:"fill_blockers"`
	FillWarnings []string `json:"fill_warnings"`
	Notes        []string `json:"notes"`
	Blockers     []string `json:"blockers"`
	Warnings     []string `json:"warnings"`
}

// ErrNoOSDs: the change names no OSD.
var ErrNoOSDs = errors.New("analysis: no OSD named")

// PreviewOSDs says what `ceph osd out` (out) or `ceph osd in` of ids would do. The ids must be distinct.
func PreviewOSDs(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck, ids []int32, out bool) (*OSDChange, error) {
	if len(ids) == 0 {
		return nil, ErrNoOSDs
	}
	ps := snap.Placement()
	if ps == nil {
		return nil, ErrNoMaps
	}
	c := &OSDChange{Data: snap.Freshness(capacityParts...), FSID: snap.FSID, Seq: snap.Seq, Out: out, OSDs: slices.Sorted(slices.Values(ids)),
		Down: []int32{}, Reliability: Unverified, ShortExamples: []string{}, BelowMinExamples: []string{}, Fills: []OSDFill{},
		Notes: []string{}, Blockers: []string{}, Warnings: []string{}, FillBlockers: []string{}, FillWarnings: []string{}}
	if check != nil {
		c.Reliability = check.Reliability
	}
	byID := make(map[int32]cluster.OSD, len(snap.OSDs))
	for _, o := range snap.OSDs {
		byID[o.ID] = o
	}
	verb := "in"
	if out {
		verb = "out"
	}
	if r := snap.Ratios; r != nil && (r.BackfillFull >= r.Full || r.NearFull > r.BackfillFull) {
		c.Blockers = append(c.Blockers, fmt.Sprintf("The full ratios are out of order (nearfull %.2f, backfillfull %.2f, full %.2f): backfill can then fill an OSD. Set nearfull <= backfillfull < full first.",
			r.NearFull, r.BackfillFull, r.Full))
	}
	gone := map[int32]bool{}
	var changes []placement.Change
	for _, id := range c.OSDs {
		o, ok := byID[id]
		switch {
		case !ok || !o.Exists:
			c.Blockers = append(c.Blockers, fmt.Sprintf("osd.%d does not exist.", id))
			continue
		case o.Destroyed:
			c.Blockers = append(c.Blockers, fmt.Sprintf("osd.%d is destroyed: it holds no data and takes none.", id))
			continue
		case out && !o.In:
			c.Blockers = append(c.Blockers, fmt.Sprintf("osd.%d is out already.", id))
			continue
		case !out && o.In:
			c.Blockers = append(c.Blockers, fmt.Sprintf("osd.%d is in already.", id))
			continue
		}
		if out {
			changes = append(changes, placement.MarkOut(id))
			if !o.Up {
				gone[id] = true
				c.Down = append(c.Down, id)
			}
		} else {
			changes = append(changes, placement.MarkIn(id))
		}
	}
	if len(c.Blockers) > 0 {
		return c, nil
	}
	if c.Data.Stale {
		c.Blockers = append(c.Blockers, "The data of the cluster are not current ("+staleParts(snap)+"): the effect of the "+verb+" cannot be computed. Wait for a fresh read.")
	}
	if out && ps.Stretch() {
		c.Blockers = append(c.Blockers, "The cluster is in stretch mode or has a stretch pool: whether I/O goes on follows the sites, which the plugin does not judge, so it does not mark OSDs out here.")
	}
	if out && c.Reliability != Verified {
		c.Blockers = append(c.Blockers, "The prediction of the placement engine is not verified against the cluster ("+string(c.Reliability)+"): an out is refused without it.")
	}
	from := []int32{}
	if out {
		from = c.OSDs
	}
	a, err := recoverWith(ctx, snap, ps, gone, changes, from)
	if err != nil {
		return nil, err
	}
	rec := a.report(snap)
	c.PGsMove, c.BytesMove, c.BytesMoveHigh, c.SizesApproximate = rec.PGsMove, rec.BytesMove, rec.BytesMoveHigh, rec.SizesApproximate
	c.Notes = append(c.Notes, rec.Notes...)
	switch {
	case a.err != "":
		c.Blockers = append(c.Blockers, "The "+verb+" cannot be simulated: "+a.err+".")
		return c, nil
	case rec.Missing != "":
		c.Blockers = append(c.Blockers, "The fill of the OSDs afterwards is not known ("+rec.Missing+"): the plugin does not "+verb+" OSDs blind.")
	}
	receives := map[int32]bool{}
	pools := slices.SortedFunc(func(yield func(int64) bool) {
		for id := range a.pools {
			if !yield(id) {
				return
			}
		}
	}, cmp.Compare)
	for _, id := range pools {
		rp := a.pools[id]
		for o := range rp.receives {
			receives[o] = true
		}
		c.PGsShort += rp.short
		c.PGsBelowMinSize += rp.belowMin
		for _, pg := range rp.shortExamples {
			if len(c.ShortExamples) < MaxExamples {
				c.ShortExamples = append(c.ShortExamples, pg)
			}
		}
		for _, pg := range rp.belowMinExamples {
			if len(c.BelowMinExamples) < MaxExamples {
				c.BelowMinExamples = append(c.BelowMinExamples, pg)
			}
		}
	}
	// The short and the stopped groups that are so already are not of this change.
	shortBefore, belowBefore := shortNow(ctx, snap, ps)
	named := ids2(c.OSDs)
	if n := c.PGsBelowMinSize - belowBefore; n > 0 {
		examples := strings.Join(c.BelowMinExamples[:min(3, len(c.BelowMinExamples))], ", ")
		if out {
			c.Blockers = append(c.Blockers, fmt.Sprintf("%d more placement groups than now would keep fewer OSDs than their min_size (of all that would: %s): their I/O would stop.", n, examples))
		} else {
			// The new up set has a member that is down, or too few: Ceph keeps the acting set it has (pg_temp) until
			// the new members are backfilled, so I/O goes on.
			c.Warnings = append(c.Warnings, fmt.Sprintf("%d placement groups map to fewer up OSDs than their min_size (of all that do: %s): Ceph keeps them on the OSDs that hold them now until the OSDs named start and are filled.", n, examples))
		}
	}
	if n := c.PGsShort - shortBefore; n > 0 {
		if out {
			c.Blockers = append(c.Blockers, fmt.Sprintf("CRUSH finds no other place for %d placement groups (e.g. %s): their copy stays on %s, which never empties, and they lose it with its disk.",
				n, strings.Join(c.ShortExamples[:min(3, len(c.ShortExamples))], ", "), named))
		} else {
			c.Warnings = append(c.Warnings, fmt.Sprintf("%d placement groups still cannot get all their copies afterwards.", n))
		}
	}
	for _, f := range rec.OSDs {
		c.Fills = append(c.Fills, f)
		if !receives[f.OSD] || rank(f.Level) <= rank(f.BeforeLevel) && f.After <= f.Before {
			continue
		}
		switch f.Level {
		case FindingFull, FindingBackfillFull:
			c.FillBlockers = append(c.FillBlockers, fmt.Sprintf("osd.%d would reach %.0f %% (%s): backfill stops there, and the cluster stays degraded or misplaced half way.", f.OSD, f.After, f.Level))
		case FindingNearFull:
			c.FillWarnings = append(c.FillWarnings, fmt.Sprintf("osd.%d would reach %.0f %% (nearfull).", f.OSD, f.After))
		}
	}
	if len(c.FillWarnings) > 0 && c.BytesMoveHigh != nil {
		// The upper estimate is not a bound for one OSD (upperCopy): above nearfull, the room left is small.
		c.FillWarnings = append(c.FillWarnings, "Groups larger than average can stop backfill at backfillfull: the data then stays degraded or misplaced until there is room.")
	}
	c.Blockers = append(c.Blockers, c.FillBlockers...)
	c.Warnings = append(c.Warnings, c.FillWarnings...)
	if out && len(c.Down) > 0 {
		// An out of a down OSD starts the rebuild of its copies from the others: it runs only where the disk verdict
		// says that every group keeps min_size good copies without it, so that the two never disagree.
		p := NewPullJudge(snap, check).Judge(ctx, c.Down, true)
		c.Pull = &p
		switch p.Verdict {
		case PullElsewhere, PullInUse, PullMissing:
		default:
			reason := p.Reason
			if reason == "" {
				reason = string(p.Verdict)
			}
			c.Blockers = append(c.Blockers, cutText("Without "+ids2(c.Down)+" some placement groups do not keep min_size good copies elsewhere: "+reason, 250))
		}
	}
	return c, nil
}

// shortNow counts the placement groups that are short of copies or below min_size by the up sets of the map now.
func shortNow(ctx context.Context, snap *cluster.Snapshot, ps *placement.Snapshot) (short, below int) {
	for _, p := range snap.Pools {
		m, err := ps.MapPool(ctx, p.ID)
		if err != nil {
			continue
		}
		for i := range m.PGCount() {
			pg, err := m.PG(i)
			if err != nil {
				continue
			}
			if live(pg.Up) < p.Size {
				short++
			}
			if live(pg.Up) < p.MinSize {
				below++
			}
		}
	}
	return short, below
}

func rank(level string) int {
	switch level {
	case FindingNearFull:
		return 1
	case FindingBackfillFull:
		return 2
	case FindingFull:
		return 3
	}
	return 0
}

func ids2(ids []int32) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("osd.%d", id)
	}
	return strings.Join(parts, ", ")
}

func cutText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xc0 == 0x80 {
		n--
	}
	return s[:n] + "…"
}

func staleParts(snap *cluster.Snapshot) string {
	var bad []string
	if snap.Conn.State != cluster.ConnOK {
		bad = append(bad, "connection "+string(snap.Conn.State))
	}
	for _, p := range capacityParts {
		if st := snap.Part(p); st.State != cluster.StateOK {
			bad = append(bad, string(p)+" "+string(st.State))
		}
	}
	return strings.Join(bad, ", ")
}

// HumanBytes writes a size in binary units, as Ceph's own tools do.
func HumanBytes(b uint64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	v, i := float64(b), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", b)
	}
	return fmt.Sprintf("%.1f %s", math.Round(v*10)/10, units[i])
}

// NoOutRelease is what clearing the noout flag lets Ceph do: the OSDs that are down and in now, how many of them Ceph
// then marks out by itself after mon_osd_down_out_interval and why not the others, and what moves when they are out.
type NoOutRelease struct {
	DownIn    []int32  `json:"down_in"`
	Automatic int      `json:"automatic"`
	Reasons   []string `json:"reasons"`
	// After is how long after it went down Ceph marks an OSD out.
	After     string  `json:"after"`
	PGsMove   int     `json:"pgs_move"`
	BytesMove *uint64 `json:"bytes_move,omitempty"`
	// BytesMoveHigh, Fills, FillBlockers and FillWarnings are those of the out of DownIn (OSDChange): the fill is judged
	// by the upper estimate, as for an out.
	BytesMoveHigh *uint64   `json:"bytes_move_high,omitempty"`
	Fills         []OSDFill `json:"fills"`
	FillBlockers  []string  `json:"fill_blockers"`
	FillWarnings  []string  `json:"fill_warnings"`
	Missing       string    `json:"missing,omitempty"`
}

// ReleaseNoOut says what clearing noout does to the OSDs that are down now.
func ReleaseNoOut(ctx context.Context, snap *cluster.Snapshot, check *PlacementCheck) NoOutRelease {
	r := NoOutRelease{DownIn: []int32{}, Reasons: []string{}, After: downOutInterval(snap).String(), Fills: []OSDFill{}, FillBlockers: []string{}, FillWarnings: []string{}}
	gone := map[int32]bool{}
	for _, o := range snap.OSDs {
		if o.Exists && !o.Up && o.In && !o.Destroyed {
			r.DownIn = append(r.DownIn, o.ID)
			gone[o.ID] = true
		}
	}
	if len(r.DownIn) == 0 {
		return r
	}
	without := *snap
	without.Flags = slices.DeleteFunc(slices.Clone(snap.Flags), func(f string) bool { return f == "noout" })
	m := markOut(&without, gone)
	r.Automatic, r.Reasons = m.Automatic, append(r.Reasons, m.Reasons...)
	if c, err := PreviewOSDs(ctx, snap, check, r.DownIn, true); err == nil {
		r.PGsMove, r.BytesMove, r.BytesMoveHigh = c.PGsMove, c.BytesMove, c.BytesMoveHigh
		r.Fills, r.FillBlockers, r.FillWarnings = c.Fills, c.FillBlockers, c.FillWarnings
	} else {
		r.Missing = errReason(err)
	}
	return r
}
