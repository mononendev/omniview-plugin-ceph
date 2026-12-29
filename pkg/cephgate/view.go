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

	// What an out needs besides.
	crush *cephcmd.CrushDump
	// minIn is mon_osd_min_in_ratio as stored, or its default.
	minIn float64
	// changed is the last time an OSD went in or out (or the OSD map changed, when status does not say), by the
	// monitors' clock.
	changed                      time.Time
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
	}
	return &unread{what: what, why: why}
}

// read reads what the gate needs to judge w, in an order that lets it see an old answer: the status first, then the OSD
// map, which must not be older than the status says.
func read(ctx context.Context, r cephcmd.Runner, release cephcmd.Release, w Write) (*view, error) {
	out := w.verb == VerbOut
	var status *cephcmd.StatusReport
	if out {
		st, _, err := cephcmd.Run(ctx, r, release, cephcmd.Status())
		if err != nil {
			return nil, failedRead("the status", err)
		}
		status = st
	}
	dump, raw, err := cephcmd.Run(ctx, r, release, cephcmd.OSDDump())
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
	crush, _, err := cephcmd.Run(ctx, r, release, cephcmd.OSDCrushDump())
	if err != nil {
		return nil, failedRead("the CRUSH map", err)
	}
	v.crush = crush
	config, _, err := cephcmd.Run(ctx, r, release, cephcmd.ConfigDump())
	if err != nil {
		return nil, failedRead("the stored configuration", err)
	}
	// Only mon_osd_min_in_ratio is kept; the rest of the configuration is dropped here.
	ratio, ok := minInRatio(config)
	if !ok {
		return nil, &unread{what: "mon_osd_min_in_ratio", why: "its stored value is not a number from 0 to 1"}
	}
	v.minIn = ratio
	return v, nil
}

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
		case "active", "clean", "scrubbing", "deep", "snaptrim", "snaptrim_wait", "inconsistent", "laggy", "wait",
			"scrub_wait", "repair":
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
