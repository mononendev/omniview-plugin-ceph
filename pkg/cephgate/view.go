package cephgate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// view is the state of the cluster that the gate judges a write on: read directly before the write, never taken from a
// dry run, a page or memory.
type view struct {
	epoch  uint32
	flags  []string
	maxOSD int32
	osds   map[int32]osdState
	pools  []cephcmd.Pool
	// stretch: the cluster or a pool is in stretch mode.
	stretch bool
	upmaps  dumpUpmaps
	// facts is what the judgement used of the OSD map, to compare with the read right before the write; tables says
	// whether the upmap tables are among them.
	facts  string
	tables bool
	// dump is the OSD map as read; own are the OSDs that the same out or in already sent, one at a time, and
	// wasUnfinished whether data moved when its first OSD was judged.
	dump *cephcmd.OSDDumpReport
	own  []int32
	// moment is what the status said of the OSDs, for an out: the status is read again right before the write, and the
	// write is refused unless it says the same, so that the wait, the counts of moving data and the OSD map are of one
	// moment.
	moment        string
	wasUnfinished bool

	// What an out needs besides.
	crush *cephcmd.CrushDump
	// minIn is mon_osd_min_in_ratio as stored, or its default.
	minIn float64
	// changed is the last time an OSD went in or out (or the OSD map changed, when status does not say), by the
	// monitors' clock.
	changed time.Time
	// now is the time of the cluster when it was read: the stamp of the managers' placement-group statistics, by the
	// manager's clock. The wait after an in or out compares two times of the cluster, never this computer's clock.
	now                          time.Time
	degraded, misplaced, unfound uint64
	notClean                     uint64
	notCleanStates               []string
	pgs                          uint64
}

type osdState struct {
	up, in, destroyed bool
}

// dumpUpmaps are the upmap tables of a raw `osd dump`.
type dumpUpmaps struct {
	Upmap []struct {
		PGID string  `json:"pgid"`
		OSDs []int32 `json:"osds"`
	} `json:"pg_upmap"`
	Items []struct {
		PGID     string `json:"pgid"`
		Mappings []struct {
			From int32 `json:"from"`
			To   int32 `json:"to"`
		} `json:"mappings"`
	} `json:"pg_upmap_items"`
	Primaries []struct {
		PGID    string `json:"pgid"`
		Primary int32  `json:"primary_osd"`
	} `json:"pg_upmap_primaries"`
}

// unread is a read that failed: the write is not made.
type unread struct{ what, why string }

func (u *unread) Error() string {
	return u.what + " could not be read right before the change (" + u.why + ")"
}

func failedRead(what string, err error) *unread {
	why := "the command failed"
	var ce *cephcmd.Error
	if errors.As(err, &ce) {
		why = "the command failed: " + ce.Kind.String()
	} else if errors.Is(err, cephcmd.ErrNotRun) {
		why = "the command was not run: the session ended before it"
	}
	return &unread{what: what, why: why}
}

// read reads what the gate needs to judge w, in an order that lets it see an old answer: the status first, then the OSD
// map, which must not be older than the status says.
func read(ctx context.Context, r *source, release cephcmd.Release, w Write) (*view, error) {
	out := w.verb == VerbOut
	var status *cephcmd.StatusReport
	if out {
		st, _, err := fetch(ctx, r, cephcmd.Status())
		if err != nil {
			return nil, failedRead("the status", err)
		}
		status = st
	}
	dump, raw, err := fetch(ctx, r, cephcmd.OSDDump())
	if err != nil {
		return nil, failedRead("the OSD map", err)
	}
	v := &view{epoch: dump.Epoch, flags: dump.Flags, maxOSD: dump.MaxOSD, osds: map[int32]osdState{}, pools: dump.Pools,
		stretch: dump.StretchMode != nil && *dump.StretchMode}
	for _, o := range dump.OSDs {
		if !slices.Contains(o.State, "exists") {
			continue
		}
		v.osds[o.ID] = osdState{up: o.Up, in: o.In, destroyed: slices.Contains(o.State, "destroyed")}
	}
	for _, p := range dump.Pools {
		v.stretch = v.stretch || p.StretchPool
	}
	if w.Table() != "" {
		if err := json.Unmarshal(raw, &v.upmaps); err != nil {
			return nil, &unread{what: "the upmap tables of the OSD map", why: "not understood"}
		}
	}
	v.tables = w.Table() != ""
	v.dump = dump
	v.facts = mapFacts(dump, v.upmaps, nil)
	if !out {
		return v, nil
	}
	switch {
	case status.FSID != "" && dump.FSID != "" && status.FSID != dump.FSID:
		return nil, &unread{what: "the OSD map", why: "it is of another cluster than the status"}
	case dump.Epoch < status.OSDMap.Epoch:
		return nil, &unread{what: "the OSD map", why: fmt.Sprintf("its epoch %d is older than the %d of the status", dump.Epoch, status.OSDMap.Epoch)}
	case status.MgrMap == nil || !status.MgrMap.Available:
		return nil, &unread{what: "the placement-group counts", why: "no manager is active, so they are old"}
	}
	v.moment = momentOf(status)
	pg := status.PGMap
	v.pgs = pg.NumPGs
	v.degraded, v.misplaced, v.unfound = deref(pg.DegradedObjects), deref(pg.MisplacedObjects), deref(pg.UnfoundObjects)
	var sum uint64
	for _, s := range pg.PGsByState {
		sum += s.Count
		if !clean(s.State) {
			v.notClean += s.Count
			v.notCleanStates = append(v.notCleanStates, s.State)
		}
	}
	if sum != pg.NumPGs || (len(dump.Pools) > 0 && pg.NumPGs == 0) {
		return nil, &unread{what: "the placement-group counts", why: "they do not add up to the placement groups of the pools"}
	}
	switch {
	case status.OSDMap.InSince != nil && *status.OSDMap.InSince > 0:
		v.changed = time.Unix(*status.OSDMap.InSince, 0)
	case !dump.Modified.IsZero():
		v.changed = dump.Modified
	default:
		return nil, &unread{what: "the OSD map", why: "it does not say when it changed"}
	}
	crush, _, err := fetch(ctx, r, cephcmd.OSDCrushDump())
	if err != nil {
		return nil, failedRead("the CRUSH map", err)
	}
	v.crush = crush
	config, _, err := fetch(ctx, r, cephcmd.ConfigDump())
	if err != nil {
		return nil, failedRead("the stored configuration", err)
	}
	// Only mon_osd_min_in_ratio is kept; the rest of the configuration is dropped here.
	ratio, ok := minInRatio(config)
	if !ok {
		return nil, &unread{what: "the setting mon_osd_min_in_ratio", why: "its stored value is not a number from 0 to 1"}
	}
	v.minIn = ratio
	// The time of the cluster, read last: its stamp is at least as new as the counts of the status.
	summary, _, err := fetch(ctx, r, cephcmd.PGDumpSummary())
	if err != nil {
		return nil, failedRead("the time of the placement-group statistics", err)
	}
	v.now = summary.Stamp
	return v, nil
}

// firstReads are the commands that read asks for to judge w, in its order.
func firstReads(w Write) []cephcmd.AnyCommand {
	if w.verb != VerbOut {
		return []cephcmd.AnyCommand{cephcmd.OSDDump()}
	}
	return []cephcmd.AnyCommand{cephcmd.Status(), cephcmd.OSDDump(), cephcmd.OSDCrushDump(), cephcmd.ConfigDump(), cephcmd.PGDumpSummary()}
}

// lastReads are the commands that unchanged asks for, after the reads of firstReads.
func lastReads(w Write) []cephcmd.AnyCommand {
	if w.verb != VerbOut {
		return []cephcmd.AnyCommand{cephcmd.OSDDump()}
	}
	return []cephcmd.AnyCommand{cephcmd.Status(), cephcmd.OSDDump()}
}

// mapFacts is what the judgement of a write uses of an OSD map: the CRUSH version, every OSD's state but those of skip,
// the flags, the pools' sizes and rules, and the upmap entries when the write names one. The epoch is not among them: it moves with
// every backfill.
func mapFacts(d *cephcmd.OSDDumpReport, upmaps dumpUpmaps, skip []int32) string {
	var b strings.Builder
	fmt.Fprintf(&b, "max %d;", d.MaxOSD)
	// A change of the CRUSH map (a weight, a bucket, a rule) changes what the judgement computed.
	if d.CrushVersion != nil {
		fmt.Fprintf(&b, "crush %d;", *d.CrushVersion)
	} else {
		b.WriteString("crush none;")
	}
	flags := slices.Clone(d.Flags)
	slices.Sort(flags)
	fmt.Fprintf(&b, "flags %s;", strings.Join(flags, ","))
	for _, o := range d.OSDs {
		if !slices.Contains(skip, o.ID) {
			fmt.Fprintf(&b, "osd %d %v %v %v;", o.ID, o.Up, o.In, o.State)
		}
	}
	for _, p := range d.Pools {
		fmt.Fprintf(&b, "pool %d %d %d %d;", p.ID, p.Size, p.MinSize, p.CrushRule)
	}
	// Each entry on its own, in the order of its text: the order of the tables in the answer does not count.
	var entries []string
	for _, u := range upmaps.Upmap {
		raw, _ := json.Marshal(u)
		entries = append(entries, string(raw))
	}
	for _, u := range upmaps.Items {
		raw, _ := json.Marshal(u)
		entries = append(entries, string(raw))
	}
	for _, u := range upmaps.Primaries {
		raw, _ := json.Marshal(u)
		entries = append(entries, string(raw))
	}
	slices.Sort(entries)
	b.WriteString(strings.Join(entries, ";"))
	return b.String()
}

// unchanged reads the status (for an out) and the OSD map once more, right before the write, and refuses when what the judgement used of it
// changed meanwhile: somebody else made a change while this one was judged.
func (v *view) unchanged(ctx context.Context, r *source, release cephcmd.Release) error {
	var status *cephcmd.StatusReport
	if v.moment != "" {
		// The status once more, then the OSD map: an out and an in by somebody else between the first status and the
		// map keep the counts, not the time of the last in or out. A status between two reads of the map that show the
		// same OSDs is of the moment of that map; one that says the same as the status judged makes that one of it too.
		var err error
		if status, _, err = fetch(ctx, r, cephcmd.Status()); err != nil {
			return refuse(sentence(failedRead("the status", err).Error()) + ", so it was not made.")
		}
		if momentOf(status) != v.moment {
			return refuse("An OSD went in or out while the change was judged (the status read before and after the OSD map differs): somebody else changed the cluster at the same moment. Look at the dry run again.")
		}
	}
	dump, raw, err := fetch(ctx, r, cephcmd.OSDDump())
	if err != nil {
		return refuse(sentence(failedRead("the OSD map", err).Error()) + ", so it was not made.")
	}
	var upmaps dumpUpmaps
	if v.tables {
		if err := json.Unmarshal(raw, &upmaps); err != nil {
			return refuse("The upmap tables of the OSD map could not be read right before the change, so it was not made.")
		}
	}
	if mapFacts(dump, upmaps, nil) != v.facts {
		return refuse(fmt.Sprintf("The OSD map changed while the change was judged (epoch %d, now %d): somebody else changed the cluster at the same moment. Look at the dry run again.",
			v.epoch, dump.Epoch))
	}
	if status != nil && !countsAgree(status, dump) {
		// Both reads of the status said the same, but not what the map says: the status is behind the map.
		return refuse("The status counts other OSDs up or in than the OSD map, so one of them is old. Try again in a minute.")
	}
	return nil
}

// countsAgree says whether the status counts as many OSDs up and in as the OSD map.
func countsAgree(st *cephcmd.StatusReport, d *cephcmd.OSDDumpReport) bool {
	up, in := 0, 0
	for _, o := range d.OSDs {
		if !slices.Contains(o.State, "exists") {
			continue
		}
		if o.Up {
			up++
		}
		if o.In {
			in++
		}
	}
	m := st.OSDMap
	return m.NumUpOSDs != nil && m.NumInOSDs != nil && *m.NumUpOSDs == up && *m.NumInOSDs == in
}

// momentOf is what a status says of the last change of the OSDs: when one last went up or down and in or out, and how
// many are up and in.
func momentOf(st *cephcmd.StatusReport) string {
	m := st.OSDMap
	return fmt.Sprintf("in since %d, up since %d, %d up, %d in", deref64(m.InSince), deref64(m.UpSince), derefInt(m.NumUpOSDs), derefInt(m.NumInOSDs))
}

func deref64(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

func derefInt(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

// unfinished says whether data moves or misses on v: degraded or misplaced objects, or a placement group that is not
// active+clean.
func (v *view) unfinished() bool { return v.degraded > 0 || v.misplaced > 0 || v.notClean > 0 }

// minInRatio is mon_osd_min_in_ratio of the monitors: the stored value of mon, else of global, else Ceph's default.
func minInRatio(config []cephcmd.ConfigEntry) (float64, bool) {
	text, rank := "0.75", 0
	for _, c := range config {
		if c.Name != "mon_osd_min_in_ratio" || c.Mask != "" {
			continue
		}
		if r := map[string]int{"global": 1, "mon": 2}[c.Section]; r > rank {
			text, rank = c.Value, r
		}
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || f < 0 || f > 1 {
		return 0, false
	}
	return f, true
}

// clean says whether a state of a placement group is active+clean with nothing that moves or misses data.
func clean(state string) bool {
	parts := strings.Split(state, "+")
	if !slices.Contains(parts, "active") || !slices.Contains(parts, "clean") {
		return false
	}
	for _, p := range parts {
		switch p {
		// inconsistent and repair are not clean: a copy is damaged, and an out can take away a good one.
		case "active", "clean", "scrubbing", "deep", "snaptrim", "snaptrim_wait", "laggy", "wait", "scrub_wait":
		default:
			return false
		}
	}
	return true
}

func deref(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}
