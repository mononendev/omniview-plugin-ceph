package analysis

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// The checks of the plugin (checks/ceph.yaml) judge what this file computes, so that a rule lives in Go once and the
// checks only compare a state, a time and a param. Each check reads one fact of its object: a map of texts with a
// state, or a list. A fact is absent when the data it needs is not fresh, so that the check cannot tell and a finding
// it made stays open: it never resolves because the cluster could not be read.
//
// A time is "since" when the cluster says it (the down stamp of an OSD, the cluster log of a health check or a flag),
// and "seen" when only this connection does: when it first saw the problem.

// Fact is the value of one fact: a map of texts, or a list of texts.
type Fact struct {
	Map  map[string]string
	List []string
}

// Facts are the facts of one object by name.
type Facts map[string]Fact

// Problems are the facts of every object that a check judges.
type Problems struct {
	Cluster Facts
	Hosts   map[string]Facts
	OSDs    map[int32]Facts
	Pools   map[int64]Facts
}

// The states of a fact.
const (
	StateOK    = "ok"
	stateFault = "fault"
)

// MaxFactText bounds a text of a fact, as the host does.
const MaxFactText = 256

// maxFactEntries bounds the entries of a map or a list of a fact, as the host does.
const maxFactEntries = 64

// Covered are the health checks of Ceph that a check of the plugin judges by its own facts. Every other code that Ceph
// raises, those of later releases among them, is judged by cluster.health-error or cluster.health-warning.
var Covered = []string{
	"PG_AVAILABILITY", "OBJECT_UNFOUND", "OSD_SCRUB_ERRORS", "PG_DAMAGED", "OSDMAP_FLAGS", "PG_BACKFILL_FULL",
	"PG_RECOVERY_FULL", "PG_DEGRADED", "OSD_DOWN", "OSD_FULL", "OSD_NEARFULL", "OSD_BACKFILLFULL", "POOL_FULL",
	"POOL_NEARFULL", "POOL_BACKFILLFULL", "POOL_NO_REDUNDANCY",
	// Data that moves to where CRUSH wants it is a normal rebalance, not a problem.
	"OBJECT_MISPLACED",
}

// reBucketDown matches the checks of a CRUSH bucket whose OSDs are all down (OSD_HOST_DOWN, OSD_RACK_DOWN, ...): the
// OSDs and their hosts are judged themselves.
var reBucketDown = regexp.MustCompile(`^OSD_[A-Z]+_DOWN$`)

// IsCovered says that a check of the plugin judges the health check code by its own facts.
func IsCovered(code string) bool {
	return slices.Contains(Covered, code) || reBucketDown.MatchString(code)
}

// PausedFlags and LeftFlags are the cluster flags that cluster.client-io-paused and cluster.flag-left-set judge.
var (
	PausedFlags = []string{"pauserd", "pausewr"}
	LeftFlags   = []string{"noout", "noin", "nodown", "noup", "norebalance", "nobackfill", "norecover", "noscrub",
		"nodeep-scrub", "nosnaptrim", "noautoscale"}
)

// Design is what the checks of the design read that needs the placement engine: it changes with the OSD map and the
// placement groups alone, so a caller keeps it for as long as those are the same (see DesignKey).
type Design struct {
	Survival  *SurvivalReport
	Err       string
	Leftovers int
	// leftovers are the exceptions that Leftovers counts: what an acceptance of them recorded is compared with them.
	leftovers []placement.LeftoverUpmap
}

// Risks are the risks of the design that a person can accept (accept.go); nil for a nil Design.
func (d *Design) Risks(snap *cluster.Snapshot) []Risk {
	if d == nil {
		return DesignRisks(snap, nil, nil, nil)
	}
	return DesignRisks(snap, d.Survival, d.leftovers, nil)
}

// DesignKey names the inputs of a Design: the OSD map epoch and the PG list it was computed from, by the list's own
// memory (a snapshot shares the list of the one before until the PGs are read again). It is comparable.
type DesignKey struct {
	Epoch uint32
	PGs   *cephcmd.PGBrief
	N     int
}

// KeyOf returns the key of the inputs of a Design of snap.
func KeyOf(snap *cluster.Snapshot) DesignKey {
	pgs, _ := snap.PGBriefs()
	key := DesignKey{Epoch: snap.Epoch, N: len(pgs)}
	if len(pgs) > 0 {
		key.PGs = &pgs[0]
	}
	return key
}

// DesignOf computes the Design of snap.
func DesignOf(ctx context.Context, snap *cluster.Snapshot) *Design {
	d := &Design{}
	if snap.Placement() == nil {
		d.Err = "no placement"
		return d
	}
	surv, err := Survival(ctx, snap, Options{})
	if err != nil {
		d.Err = errReason(err)
	}
	d.Survival = surv
	if l, err := snap.Placement().LeftoverUpmaps(ctx); err == nil {
		d.Leftovers, d.leftovers = len(l), l
	} else {
		d.Leftovers = -1
	}
	return d
}

// facts builds the facts of one snapshot.
type facts struct {
	snap    *cluster.Snapshot
	checks  map[string]cluster.HealthCheck
	pgs     *PGReport
	design  *Design
	osds    map[int32]*cluster.OSD
	healthy bool // the health checks are fresh
	osdmap  bool // the OSD map is fresh
}

func (f *facts) fresh(parts ...cluster.Part) bool {
	if f.snap.Conn.State != cluster.ConnOK {
		return false
	}
	for _, p := range parts {
		if f.snap.Parts[p].State != cluster.StateOK {
			return false
		}
	}
	return true
}

// ready says that the parts are fresh, or settled: behind only because Ceph reports a newer version, such as an OSD map
// epoch that every finished backfill makes, with nothing changed since that matters (the rule of a pull: the same OSDs,
// up and in, with the same last change times, no new failure check, no more PGs in a bad state, at most a minute old).
// In a rebalance the OSD map is behind most of the time (CephReader, checks round 1).
func (f *facts) ready(parts ...cluster.Part) bool {
	if f.fresh(parts...) {
		return true
	}
	if f.snap.Conn.State != cluster.ConnOK {
		return false
	}
	s := settleOf(f.snap)
	s.parts, s.extra = nil, nil
	pgs := false
	for _, p := range parts {
		st := f.snap.Part(p)
		s.parts = append(s.parts, st)
		switch p {
		case cluster.PartPGs:
			pgs = true
		case cluster.PartOSDMap:
		default:
			m := f.snap.StatusMark(p)
			if m == nil && st.State != cluster.StateOK {
				return false
			}
			s.extra = append(s.extra, m)
		}
	}
	if !slices.Contains(parts, cluster.PartOSDMap) {
		s.parts = append(s.parts, f.snap.Part(cluster.PartOSDMap)) // the counts of OSDs are those of the map read
	}
	if !pgs {
		s.atPGs, s.atDetails = s.atMap, nil
	}
	_, ok := s.settled()
	return ok
}

// raised says that Ceph raises the check and nobody muted it.
func (f *facts) raised(code string) bool {
	c, ok := f.checks[code]
	return ok && !c.Muted
}

// muted says that Ceph raises the check and somebody muted it: what it says is no problem again.
func (f *facts) muted(code string) bool {
	c, ok := f.checks[code]
	return ok && c.Muted
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// cut bounds a text to MaxFactText bytes, at a rune.
func cut(s string) string {
	if len(s) <= MaxFactText {
		return s
	}
	end := MaxFactText - len("…")
	for end > 0 && !utf8Start(s[end]) {
		end--
	}
	return s[:end] + "…"
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// dated adds since, or seen, to m: when the cluster says the problem began, or when this connection first saw it.
func (f *facts) dated(m map[string]string, key string, cluster *time.Time) {
	at, seen, ok := f.snap.Times.Since(key, cluster, f.snap.Time)
	switch {
	case !ok:
	case seen:
		m["seen"] = stamp(at)
	default:
		m["since"] = stamp(at)
	}
}

// checkTime is the time of a raised health check in the cluster log.
func (f *facts) checkTime(code string) *time.Time {
	if at, ok := f.snap.Times.Checks[code]; ok {
		return &at
	}
	return nil
}

// ProblemsOf builds the facts of the checks from a snapshot and its design (nil when it is not computed).
func ProblemsOf(ctx context.Context, snap *cluster.Snapshot, design *Design) *Problems {
	f := &facts{snap: snap, checks: map[string]cluster.HealthCheck{}, design: design, osds: osdIndex(snap)}
	if snap.Health != nil {
		for _, c := range snap.Health.Checks {
			f.checks[c.Code] = c
		}
	}
	f.healthy = snap.Health != nil && f.fresh(cluster.PartStatus)
	f.osdmap = f.ready(cluster.PartOSDMap)
	if f.ready(cluster.PartOSDMap, cluster.PartPGs) {
		f.pgs = PGCauses(ctx, snap)
	}
	out := &Problems{Cluster: Facts{}, Hosts: map[string]Facts{}, OSDs: map[int32]Facts{}, Pools: map[int64]Facts{}}
	f.cluster(out.Cluster)
	f.hosts(out)
	f.osdFacts(out)
	f.pools(out)
	if f.healthy {
		f.other(out)
	}
	return out
}

func (f *facts) cluster(c Facts) {
	if f.healthy {
		f.healthCheck(c, "pgsInactive", "PG_AVAILABILITY", f.inactiveCause)
		// The PG list finds none inactive: with a list that is current, Ceph's health is behind it, as for a few seconds
		// at the end of a repair; with a settled list that is older than the status, either read can be behind.
		if m := c["pgsInactive"].Map; m["state"] == stateFault && m["cause"] == "" && f.pgs != nil {
			m["noneInactive"] = "behind"
			if f.fresh(cluster.PartPGs) {
				m["noneInactive"] = "current"
			}
		}
		f.healthCheck(c, "objectsUnfound", "OBJECT_UNFOUND", nil)
		damaged := Fact{Map: map[string]string{"state": StateOK}}
		for _, code := range []string{"OSD_SCRUB_ERRORS", "PG_DAMAGED"} {
			if f.raised(code) {
				damaged.Map["state"], damaged.Map["message"] = stateFault, cut(f.checks[code].Message)
				f.dated(damaged.Map, "check:"+code, f.checkTime(code))
				break
			}
		}
		c["dataDamaged"] = damaged
	}
	if f.healthy && f.osdmap {
		f.flags(c)
	}
	if f.healthy && f.pgs != nil {
		f.recovery(c)
	}
	if f.osdmap {
		f.oneHost(c)
	}
	if f.osdmap && f.pgs != nil && f.design != nil {
		if f.design.Leftovers >= 0 {
			m := map[string]string{"state": StateOK}
			if f.design.Leftovers > 0 {
				m["state"], m["count"] = stateFault, strconv.Itoa(f.design.Leftovers)
			}
			c["upmapLeftover"] = Fact{Map: m}
		}
	}
}

// healthCheck is the fact of a check that Ceph raises: its message, when it began and, for some, what causes it.
func (f *facts) healthCheck(c Facts, name, code string, cause func() string) {
	m := map[string]string{"state": StateOK}
	if f.raised(code) {
		m["state"], m["message"] = stateFault, cut(f.checks[code].Message)
		f.dated(m, "check:"+code, f.checkTime(code))
		if cause != nil {
			if why := cause(); why != "" {
				m["cause"] = cut(why)
			}
		}
	}
	c[name] = Fact{Map: m}
}

// inactiveCause says in words why placement groups are inactive, by the causes of the PG analysis.
func (f *facts) inactiveCause() string {
	if f.pgs == nil {
		return ""
	}
	var parts []string
	for _, g := range f.pgs.Causes {
		if g.Cause != CauseBelowMinSize && g.Cause != CauseInactive && g.Cause != CauseStale && g.Cause != CauseUnknown {
			continue
		}
		s := fmt.Sprintf("%d: %s", g.Count, strings.ToLower(g.Title[:1])+g.Title[1:])
		if hosts := f.downHosts(g.OSDs); len(hosts) > 0 {
			s += " (host " + strings.Join(hosts, ", ") + " is down)"
		} else if len(g.OSDs) > 0 {
			s += " (" + joinIDs(g.OSDs) + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

// downHosts are the hosts whose OSDs are all down, of those that hold the given OSDs, when every one of them is on such
// a host.
func (f *facts) downHosts(ids []int32) []string {
	var out []string
	for _, id := range ids {
		o := f.osds[id]
		if o == nil || o.Host == "" || !f.hostDown(o.Host) {
			return nil
		}
		if !slices.Contains(out, o.Host) {
			out = append(out, o.Host)
		}
	}
	slices.Sort(out)
	return out
}

func (f *facts) hostDown(name string) bool {
	i := slices.IndexFunc(f.snap.Hosts, func(h cluster.Host) bool { return h.Name == name })
	if i < 0 {
		return false
	}
	n := 0
	for _, id := range f.snap.Hosts[i].OSDs {
		o := f.osds[id]
		if o == nil || !o.Exists || o.Destroyed {
			continue
		}
		if o.Up {
			return false
		}
		n++
	}
	return n > 0
}

// other lists the raised health checks that no other check of the plugin judges, with their severity, text and time:
// those that are not covered, and those that are covered but whose check finds nothing that explains them, so that a
// raised code is never silent (CephReader, checks round 1). Past maxFactEntries codes, the last entry, MORE, says how
// many more there are.
func (f *facts) other(out *Problems) {
	var codes []string
	for _, code := range slices.Sorted(maps.Keys(f.checks)) {
		if f.raised(code) && !f.explained(out, code) {
			codes = append(codes, code)
		}
	}
	list := []string{}
	severity, text, since, seen := map[string]string{}, map[string]string{}, map[string]string{}, map[string]string{}
	add := func(code, sev, msg string, m map[string]string) {
		list = append(list, code)
		severity[code], text[code] = sev, cut(msg)
		if m["since"] != "" {
			since[code] = m["since"]
		}
		if m["seen"] != "" {
			seen[code] = m["seen"]
		}
	}
	dated := func(code string) map[string]string {
		m := map[string]string{}
		f.dated(m, "check:"+code, f.checkTime(code))
		return m
	}
	sev := func(code string) string {
		if s := severityOf(f.checks[code].Severity); s != "info" {
			return s
		}
		return "warning"
	}
	shown := codes
	if len(codes) > maxFactEntries {
		shown = codes[:maxFactEntries-1]
	}
	for _, code := range shown {
		add(code, sev(code), f.checks[code].Message, dated(code))
	}
	if rest := codes[len(shown):]; len(rest) > 0 {
		// The worst severity of the rest, from the earliest time of the rest.
		worst, first := "warning", map[string]string{}
		for _, code := range rest {
			if sev(code) == "error" {
				worst = "error"
			}
			for _, k := range []string{"since", "seen"} {
				if v := dated(code)[k]; v != "" && (first["since"]+first["seen"] == "" || v < first["since"]+first["seen"]) {
					first = map[string]string{k: v}
				}
			}
		}
		add("MORE", worst, strconv.Itoa(len(rest))+" more health checks of Ceph are raised that this list leaves out: see `ceph health detail`", first)
	}
	c := out.Cluster
	c["healthOther"] = Fact{List: list}
	c["healthSeverity"] = Fact{Map: severity}
	c["healthText"] = Fact{Map: text}
	c["healthSince"] = Fact{Map: since}
	c["healthSeen"] = Fact{Map: seen}
}

// explained says that a check of the plugin reports what a raised health check says, or cannot tell now (its fact is
// absent, so it is unknown): a covered code whose check finds nothing is listed in healthOther instead.
func (f *facts) explained(out *Problems, code string) bool {
	if !IsCovered(code) {
		return false
	}
	state := func(facts Facts, name string) (string, bool) {
		fact, ok := facts[name]
		return fact.Map["state"], ok
	}
	judged := func(name string) bool {
		s, ok := state(out.Cluster, name)
		return !ok || s != StateOK
	}
	// some says that some object's fact has one of the states, or that no object has the fact (not known).
	some := func(objects []Facts, name string, states ...string) bool {
		known := false
		for _, facts := range objects {
			s, ok := state(facts, name)
			known = known || ok
			if ok && slices.Contains(states, s) {
				return true
			}
		}
		return !known
	}
	osds, pools := slices.Collect(maps.Values(out.OSDs)), slices.Collect(maps.Values(out.Pools))
	switch {
	case code == "PG_AVAILABILITY":
		return judged("pgsInactive")
	case code == "OBJECT_UNFOUND":
		return judged("objectsUnfound")
	case code == "OSD_SCRUB_ERRORS", code == "PG_DAMAGED":
		return judged("dataDamaged")
	case code == "OSDMAP_FLAGS":
		// Every flag that it names is judged: the pause flags and those that a maintenance sets.
		if _, ok := out.Cluster["ioPaused"]; !ok {
			return true
		}
		flag := func(fl string) bool { return slices.Contains(PausedFlags, fl) || slices.Contains(LeftFlags, fl) }
		// The flags that the check names: its message follows the OSD map, and can be behind or ahead of the one read.
		flags := f.snap.Flags
		if list, ok := strings.CutSuffix(f.checks[code].Message, " flag(s) set"); ok && list != "" {
			flags = strings.Split(list, ",")
		}
		return slices.ContainsFunc(flags, flag) && !slices.ContainsFunc(flags, func(fl string) bool {
			return slices.Contains(cluster.LoggedFlags, fl) && !flag(fl)
		})
	case code == "PG_BACKFILL_FULL", code == "PG_RECOVERY_FULL":
		return judged("recoveryBlocked")
	case code == "PG_DEGRADED":
		return judged("redundancyReduced")
	case code == "OSD_DOWN", reBucketDown.MatchString(code):
		return some(osds, "osdDown", stateFault)
	case code == "OSD_FULL":
		return some(osds, "osdUsage", FindingFull)
	case code == "OSD_BACKFILLFULL":
		return some(osds, "osdUsage", FindingFull, FindingBackfillFull)
	case code == "OSD_NEARFULL":
		return some(osds, "osdUsage", FindingFull, FindingBackfillFull, FindingNearFull)
	case code == "POOL_FULL":
		return some(pools, "poolFull", "full")
	case code == "POOL_NEARFULL", code == "POOL_BACKFILLFULL":
		return some(pools, "poolFull", "full", "nearfull")
	case code == "POOL_NO_REDUNDANCY":
		return some(pools, "poolRedundancy", "one-copy")
	}
	return true // OBJECT_MISPLACED: a normal rebalance
}

func (f *facts) flags(c Facts) {
	muted := f.muted("OSDMAP_FLAGS")
	paused := map[string]string{"state": StateOK}
	var on []string
	// A mute of OSDMAP_FLAGS is for flags meant to stay (docs/checks/flag-left-set.md): it never hides that client I/O
	// stops (CephReader, checks round 1).
	for _, fl := range PausedFlags {
		if slices.Contains(f.snap.Flags, fl) {
			on = append(on, fl)
		}
	}
	if len(on) > 0 {
		paused["state"], paused["flags"] = stateFault, strings.Join(on, " and ")
		paused["said"] = "the " + paused["flags"] + " flag is set"
		if len(on) > 1 {
			paused["said"] = "the " + paused["flags"] + " flags are set"
		}
		paused["what"] = map[int]string{1: map[string]string{"pauserd": "reads", "pausewr": "writes"}[on[0]], 2: "reads and writes"}[len(on)]
		// The later of the two: from then on all that is stopped now has been stopped.
		var latest *time.Time
		known := true
		for _, fl := range on {
			at, ok := f.snap.Times.Flags[fl]
			if !ok {
				known = false
				break
			}
			if latest == nil || at.After(*latest) {
				latest = &at
			}
		}
		if !known {
			latest = nil
		}
		f.dated(paused, "flag:"+on[len(on)-1], latest)
	}
	c["ioPaused"] = Fact{Map: paused}
	list := []string{}
	since, seen := map[string]string{}, map[string]string{}
	for _, fl := range LeftFlags {
		if !slices.Contains(f.snap.Flags, fl) || muted {
			continue
		}
		list = append(list, fl)
		m := map[string]string{}
		var at *time.Time
		if t, ok := f.snap.Times.Flags[fl]; ok {
			at = &t
		}
		f.dated(m, "flag:"+fl, at)
		if m["since"] != "" {
			since[fl] = m["since"]
		}
		if m["seen"] != "" {
			seen[fl] = m["seen"]
		}
	}
	c["flagsSet"] = Fact{List: list}
	c["flagSince"] = Fact{Map: since}
	c["flagSeen"] = Fact{Map: seen}
}

// recovery: placement groups whose recovery stops at an OSD that is too full, and those that the rule cannot place.
func (f *facts) recovery(c Facts) {
	blocked := map[string]string{"state": StateOK}
	place := map[string]string{"state": StateOK}
	for _, g := range f.pgs.Causes {
		switch g.Cause {
		case CauseTooFull:
			if f.muted("PG_BACKFILL_FULL") || f.muted("PG_RECOVERY_FULL") {
				continue
			}
			blocked["state"], blocked["count"] = stateFault, strconv.Itoa(g.Count)
			blocked["osds"] = cut(joinIDs(g.OSDs))
			code := "PG_BACKFILL_FULL"
			if f.raised("PG_RECOVERY_FULL") {
				code = "PG_RECOVERY_FULL"
			}
			f.dated(blocked, "check:"+code, f.checkTime(code))
		case CauseRuleCannot:
			if f.muted("PG_DEGRADED") {
				continue
			}
			place["state"], place["count"], place["pools"] = stateFault, strconv.Itoa(g.Count), cut(strings.Join(g.Pools, ", "))
			f.dated(place, "check:PG_DEGRADED", f.checkTime("PG_DEGRADED"))
		}
	}
	c["recoveryBlocked"] = Fact{Map: blocked}
	c["cannotPlace"] = Fact{Map: place}
	// Redundancy reduced with nothing that explains it: every OSD up, no full OSD in the way, a rule that places every
	// copy. A recovery that is stuck, a peering that hangs, or one throttled to nothing (CephReader, checks round 1).
	red := map[string]string{"state": StateOK}
	if f.raised("PG_DEGRADED") {
		// A down OSD explains the degraded data while it is in, and for waitMinutes of the check after Ceph marked it out:
		// then Ceph has rebuilt its data, and one that waits weeks for a new disk must not hide a recovery that is stuck
		// (CephReader, checks round 1). Its out time is taken as mon_osd_down_out_interval after it went down: one marked
		// out by hand earlier explains for at most that interval longer.
		downIn := false
		var outAt *time.Time
		interval := downOutInterval(f.snap)
		for _, o := range f.snap.OSDs {
			if !o.Exists || o.Up || o.Destroyed {
				continue
			}
			at, _, ok := f.snap.Times.Since(cluster.DownKey(o.ID), o.DownSince, f.snap.Time)
			if o.In || !ok {
				downIn = true
				continue
			}
			if at = at.Add(interval); outAt == nil || at.After(*outAt) {
				outAt = &at
			}
		}
		switch {
		case downIn:
			red["state"], red["by"] = "explained", "osd.down"
		case blocked["state"] != StateOK:
			red["state"], red["by"] = "explained", "cluster.recovery-blocked"
		case place["state"] != StateOK:
			red["state"], red["by"] = "explained", "cluster.cannot-place"
		default:
			red["state"], red["message"] = stateFault, cut(f.checks["PG_DEGRADED"].Message)
			f.dated(red, "check:PG_DEGRADED", f.checkTime("PG_DEGRADED"))
			if at := f.snap.Times.DegradedFell; at != nil {
				red["progress"] = stamp(*at)
			}
			if outAt != nil {
				red["downOut"] = stamp(*outAt)
			}
		}
	}
	c["redundancyReduced"] = Fact{Map: red}
}

// hostLoss is, for each host, the pools that lose data if its disks are lost.
func (f *facts) hostLoss() map[string][]string {
	out := map[string][]string{}
	if f.design.Survival == nil {
		return out
	}
	for _, ps := range f.design.Survival.Pools {
		for _, pr := range ps.Protections {
			if pr.Kind == "crush" && pr.Name == "host" && pr.Verdict == DataLost && pr.WorstGroup != "" && ps.Size >= 2 {
				out[pr.WorstGroup] = append(out[pr.WorstGroup], ps.Name)
			}
		}
	}
	return out
}

// settled says that nothing is down or out of place: a prediction of the design is not one of a passing state.
func (f *facts) settled() bool {
	for _, o := range f.snap.OSDs {
		if o.Exists && !o.Destroyed && (!o.Up || !o.In) {
			return false
		}
	}
	return f.pgs != nil && f.pgs.Total == 0
}

// hosts are the hosts that hold OSDs.
func (f *facts) hosts(out *Problems) {
	if !f.osdmap {
		return
	}
	loss := map[string][]string{}
	design := f.design != nil && f.design.Survival != nil && f.pgs != nil && f.settled()
	if design {
		loss = f.hostLoss()
	}
	many := f.manyHosts()
	for _, h := range f.snap.Hosts {
		facts := Facts{}
		down := map[string]string{"state": StateOK}
		if f.hostDown(h.Name) && !f.muted("OSD_DOWN") {
			down["state"] = stateFault
			var latest *time.Time
			n, dated, noout := 0, true, true
			seenKey := ""
			for _, id := range h.OSDs {
				o := f.osds[id]
				if o == nil || !o.Exists || o.Destroyed {
					continue
				}
				n++
				noout = noout && (o.NoOut || slices.Contains(f.snap.Flags, "noout"))
				if o.DownSince == nil {
					dated = false
				} else if latest == nil || o.DownSince.After(*latest) {
					latest = o.DownSince
				}
				if at, ok := f.snap.Times.Seen[cluster.DownKey(id)]; ok && (seenKey == "" || at.After(f.snap.Times.Seen[seenKey])) {
					seenKey = cluster.DownKey(id)
				}
			}
			if !dated {
				latest = nil
			}
			down["osds"] = strconv.Itoa(n)
			down["noout"] = strconv.FormatBool(noout)
			f.dated(down, seenKey, latest)
		}
		facts["hostDown"] = Fact{Map: down}
		switch {
		case !many:
			// One host: cluster.one-host says what is lost with it.
			facts["singlePoint"] = Fact{Map: map[string]string{"state": "one-host"}}
		case design:
			single := map[string]string{"state": StateOK}
			if pools := loss[h.Name]; len(pools) > 0 {
				slices.Sort(pools)
				single["state"], single["pools"], single["count"] = stateFault, cut(strings.Join(pools, ", ")), strconv.Itoa(len(pools))
			}
			facts["singlePoint"] = Fact{Map: single}
		}
		out.Hosts[h.Name] = facts
	}
}

// manyHosts says that more than one host holds OSDs.
func (f *facts) manyHosts() bool {
	n := 0
	for _, h := range f.snap.Hosts {
		if len(h.OSDs) > 0 {
			n++
		}
	}
	return n > 1
}

// oneHost: every OSD is on one host, so every pool with data on it is lost with it. It is a design limit, a note, and
// it holds exactly when host.single-point cannot: the two are never both judged.
func (f *facts) oneHost(c Facts) {
	m := map[string]string{"state": StateOK}
	if !f.manyHosts() {
		for _, h := range f.snap.Hosts {
			if len(h.OSDs) > 0 {
				m["state"], m["host"] = stateFault, cut(h.Name)
			}
		}
	}
	c["oneHost"] = Fact{Map: m}
}

func (f *facts) osdFacts(out *Problems) {
	if !f.osdmap {
		return
	}
	usage := f.ready(cluster.PartOSDMap, cluster.PartUsage) && f.snap.Ratios != nil
	for i := range f.snap.OSDs {
		o := &f.snap.OSDs[i]
		if !o.Exists {
			continue
		}
		facts := Facts{}
		down := map[string]string{"state": StateOK}
		if !o.Up && !o.Destroyed && !f.muted("OSD_DOWN") {
			down["state"] = stateFault
			down["host"] = cut(o.Host)
			down["hostDown"] = strconv.FormatBool(o.Host != "" && f.hostDown(o.Host))
			down["noout"] = strconv.FormatBool(o.NoOut || slices.Contains(f.snap.Flags, "noout"))
			down["in"] = strconv.FormatBool(o.In)
			// Whether Ceph marks it out by itself, by the model of the failure simulator: a whole CRUSH bucket of the
			// subtree limit down, or too few OSDs in, keeps it in for as long as that lasts.
			if o.In && down["noout"] == "false" {
				if mo := markOut(f.snap, map[int32]bool{o.ID: true}); mo.Automatic == 0 && len(mo.Reasons) > 0 {
					down["staysIn"] = cut(mo.Reasons[0])
				}
			}
			f.dated(down, cluster.DownKey(o.ID), o.DownSince)
		}
		facts["osdDown"] = Fact{Map: down}
		if usage && o.Utilization != nil {
			m := map[string]string{"state": StateOK}
			kind := fullKind(f.snap.Ratios, *o.Utilization)
			code := map[string]string{FindingFull: "OSD_FULL", FindingBackfillFull: "OSD_BACKFILLFULL", FindingNearFull: "OSD_NEARFULL"}[kind]
			if kind != "" && !f.muted(code) {
				m["state"], m["used"] = kind, strconv.FormatFloat(*o.Utilization, 'f', 1, 64)+"%"
				m["limit"] = strconv.FormatFloat(100*map[string]float64{FindingFull: f.snap.Ratios.Full, FindingBackfillFull: f.snap.Ratios.BackfillFull, FindingNearFull: f.snap.Ratios.NearFull}[kind], 'f', 0, 64) + "%"
			}
			facts["osdUsage"] = Fact{Map: m}
		}
		out.OSDs[o.ID] = facts
	}
}

func (f *facts) pools(out *Problems) {
	if !f.osdmap {
		return
	}
	for _, p := range f.snap.Pools {
		facts := Facts{}
		red := map[string]string{"state": StateOK, "pool": cut(p.Name), "size": strconv.Itoa(p.Size), "min_size": strconv.Itoa(p.MinSize)}
		one := (p.Type != "erasure" && p.Size == 1) || (p.Type == "erasure" && p.M != nil && *p.M == 0)
		switch {
		case one && !f.muted("POOL_NO_REDUNDANCY"):
			red["state"] = "one-copy"
		case p.Type != "erasure" && p.Size >= 2 && p.MinSize == 1:
			red["state"] = "min-size-one"
		}
		facts["poolRedundancy"] = Fact{Map: red}
		full := map[string]string{"state": StateOK, "pool": cut(p.Name)}
		switch {
		case slices.Contains(p.Flags, "full_quota") && !f.muted("POOL_FULL"):
			full["state"], full["why"] = "full", "it has reached its quota"
		case slices.Contains(p.Flags, "full") && !f.muted("POOL_FULL"):
			full["state"], full["why"] = "full", "an OSD that it uses is full"
		case (slices.Contains(p.Flags, "nearfull") || slices.Contains(p.Flags, "backfillfull")) && !f.muted("POOL_NEARFULL") && !f.muted("POOL_BACKFILLFULL"):
			full["state"], full["why"] = "nearfull", "an OSD that it uses is near full"
		}
		facts["poolFull"] = Fact{Map: full}
		out.Pools[p.ID] = facts
	}
}

// ActionChecks names, for each next action whose id is an analysis of the plugin or a health check that a check of its
// own judges, that check, or "-" and why no check judges it. The id of an action that carries a name is the part before
// ":". A health check that is not here is judged by cluster.health-error or cluster.health-warning (see CheckOf).
var ActionChecks = map[string]string{
	"PG_AVAILABILITY":    "ceph/cluster.data-unavailable",
	"OBJECT_UNFOUND":     "ceph/cluster.objects-unfound",
	"OSD_SCRUB_ERRORS":   "ceph/cluster.data-damaged",
	"PG_DAMAGED":         "ceph/cluster.data-damaged",
	"CLIENT_IO_PAUSED":   "ceph/cluster.client-io-paused",
	"OSDMAP_FLAGS":       "ceph/cluster.flag-left-set",
	"PG_BACKFILL_FULL":   "ceph/cluster.recovery-blocked",
	"PG_RECOVERY_FULL":   "ceph/cluster.recovery-blocked",
	"PG_DEGRADED":        "ceph/cluster.redundancy-reduced",
	"OSD_DOWN":           "ceph/osd.down",
	"OSD_HOST_DOWN":      "ceph/host.down",
	"OSD_ROOT_DOWN":      "ceph/osd.down",
	"OSD_RACK_DOWN":      "ceph/osd.down",
	"OSD_CHASSIS_DOWN":   "ceph/osd.down",
	"OSD_FULL":           "ceph/osd.full",
	"OSD_BACKFILLFULL":   "ceph/osd.nearfull",
	"OSD_NEARFULL":       "ceph/osd.nearfull",
	"POOL_FULL":          "ceph/pool.full",
	"POOL_NEARFULL":      "ceph/pool.nearfull",
	"POOL_BACKFILLFULL":  "ceph/pool.nearfull",
	"POOL_NO_REDUNDANCY": "ceph/pool.one-copy",
	"POOL_SIZE_ONE":      "ceph/pool.one-copy",
	"POOL_MIN_SIZE_ONE":  "ceph/pool.min-size-one",
	"ONE_HOST":           "ceph/cluster.one-host",
	"UPMAP_LEFTOVER":     "ceph/cluster.upmap-leftover",
	"HOST_SINGLE_POINT":  "ceph/host.single-point",
	"OBJECT_MISPLACED":   "- data that moves to where CRUSH wants it is a normal rebalance",
	"PLACEMENT_MISMATCH": "- it says that the plugin's predictions are not reliable, not that the cluster has a problem",
	"HOST_LOSS_RECOVERY": "- a note on a loss that has not happened; host.single-point judges what would be lost",
}

// CheckOf is the check that judges what a next action says, or "-" and why none does. severity is the action's.
func CheckOf(id, severity string) string {
	code, _, _ := strings.Cut(id, ":")
	if c, ok := ActionChecks[code]; ok {
		return c
	}
	if reBucketDown.MatchString(code) {
		return "ceph/osd.down"
	}
	if severity == "error" {
		return "ceph/cluster.health-error"
	}
	return "ceph/cluster.health-warning"
}
