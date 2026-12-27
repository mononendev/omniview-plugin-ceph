package analysis

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// Action is a next step for an administrator. Commands are text to show;
// the plugin never runs them.
type Action struct {
	ID       string   `json:"id"`       // health check code or analysis id; unique
	Severity string   `json:"severity"` // "error", "warning", "info"
	Title    string   `json:"title"`
	Reason   string   `json:"reason"`
	Evidence []string `json:"evidence"` // at most MaxExamples
	Commands []string `json:"commands"`
	Subjects []string `json:"subjects"` // "osd.3", "host:ceph1", "pool:rbd", "pg:1.a", "mon:a"
	Muted    bool     `json:"muted"`
	// Truncated: evidence or subjects were cut to MaxExamples.
	Truncated bool `json:"truncated"`
}

func severityOf(s string) string {
	switch s {
	case "HEALTH_ERR":
		return "error"
	case "HEALTH_WARN":
		return "warning"
	}
	return "info"
}

var severityRank = map[string]int{"error": 0, "warning": 1, "info": 2}

// codeRank orders checks of equal severity by data at risk.
var codeRank = map[string]int{
	"PG_DAMAGED": 0, "OSD_SCRUB_ERRORS": 1, "OBJECT_UNFOUND": 2, "PG_AVAILABILITY": 3, "OSD_FULL": 4,
	"POOL_FULL": 5, "OSD_HOST_DOWN": 6, "OSD_DOWN": 7, "PG_DEGRADED": 8, "MON_DOWN": 9, "OSD_BACKFILLFULL": 10,
	"OSD_NEARFULL": 11, "POOL_NEARFULL": 12, "SLOW_OPS": 13,
}

type actionBuilder struct {
	a *Action
}

func (b actionBuilder) evidence(s ...string) {
	for _, e := range s {
		if len(b.a.Evidence) >= MaxExamples {
			b.a.Truncated = true
			return
		}
		b.a.Evidence = append(b.a.Evidence, e)
	}
}

func (b actionBuilder) subject(s ...string) {
	for _, e := range s {
		if slices.Contains(b.a.Subjects, e) {
			continue
		}
		if len(b.a.Subjects) >= MaxExamples {
			b.a.Truncated = true
			return
		}
		b.a.Subjects = append(b.a.Subjects, e)
	}
}

var reOSDName = regexp.MustCompile(`\bosd\.(\d+)\b`)

// osdsIn returns the OSD ids named in texts, sorted, without duplicates.
func osdsIn(texts ...string) []int32 {
	var out []int32
	for _, t := range texts {
		for _, m := range reOSDName.FindAllStringSubmatch(t, -1) {
			if v, err := strconv.ParseInt(m[1], 10, 32); err == nil && !slices.Contains(out, int32(v)) {
				out = append(out, int32(v))
			}
		}
	}
	slices.Sort(out)
	return out
}

// unsetFlags are cluster flags an administrator usually clears after
// maintenance.
var unsetFlags = []string{"noout", "noin", "nodown", "noup", "norebalance", "nobackfill", "norecover", "noscrub",
	"nodeep-scrub", "pause", "notieragent", "noautoscale"}

// NextActions builds the next actions from the health checks of the
// snapshot and the analysis results (rep may be partial; nil fields are
// skipped).
func NextActions(snap *cluster.Snapshot, rep *Report) []Action {
	var out []Action
	osds := osdIndex(snap)
	if snap.Health != nil {
		for _, c := range snap.Health.Checks {
			a := Action{ID: c.Code, Severity: severityOf(c.Severity), Title: c.Message, Muted: c.Muted,
				Evidence: []string{}, Commands: []string{}, Subjects: []string{}}
			b := actionBuilder{&a}
			b.evidence(c.Details...)
			explainCheck(snap, rep, osds, c, b)
			if len(a.Commands) == 0 {
				a.Commands = append(a.Commands, "ceph health detail")
			}
			out = append(out, a)
		}
	}
	if rep != nil {
		out = append(out, analysisActions(snap, rep)...)
	}
	slices.SortStableFunc(out, func(x, y Action) int {
		if x.Muted != y.Muted {
			if x.Muted {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(severityRank[x.Severity], severityRank[y.Severity]); c != 0 {
			return c
		}
		rx, okx := codeRank[x.ID]
		ry, oky := codeRank[y.ID]
		if !okx {
			rx = 100
		}
		if !oky {
			ry = 100
		}
		if c := cmp.Compare(rx, ry); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	if out == nil {
		out = []Action{}
	}
	return out
}

func explainCheck(snap *cluster.Snapshot, rep *Report, osds map[int32]*cluster.OSD, c cluster.HealthCheck, b actionBuilder) {
	a := b.a
	switch c.Code {
	case "OSD_DOWN", "OSD_HOST_DOWN", "OSD_ROOT_DOWN", "OSD_RACK_DOWN", "OSD_CHASSIS_DOWN":
		var down []int32
		hosts := map[string]bool{}
		for _, o := range snap.OSDs {
			if o.Exists && !o.Up && !o.Destroyed {
				down = append(down, o.ID)
				if o.Host != "" {
					hosts[o.Host] = true
				}
			}
		}
		a.Reason = fmt.Sprintf("%d OSDs are down; their placement groups run with fewer copies until the OSDs return or are marked out and data is rebuilt elsewhere", len(down))
		for _, o := range down {
			x := osds[o]
			e := osdName(o)
			if x.Host != "" {
				e += " on host " + x.Host
			}
			if !x.In {
				e += " (out)"
			}
			b.evidence(e)
			b.subject(osdName(o))
		}
		for _, h := range slices.Sorted(maps.Keys(hosts)) {
			b.subject("host:" + h)
		}
		if rep != nil && rep.PGs != nil {
			for _, g := range rep.PGs.Causes {
				if g.Cause == CauseBelowMinSize {
					b.evidence(fmt.Sprintf("%d PGs have fewer copies than min_size: I/O to them is blocked", g.Count))
				}
			}
		}
		a.Commands = append(a.Commands, "ceph osd tree down")
		if len(down) > 0 {
			a.Commands = append(a.Commands, "ceph osd find "+strconv.Itoa(int(down[0])))
		}
		if slices.Contains(snap.Flags, "noout") {
			b.evidence("noout is set: down OSDs are not marked out and data is not rebuilt")
		}
	case "OSD_NEARFULL", "OSD_BACKFILLFULL", "OSD_FULL":
		a.Reason = "OSDs are near or above a full ratio; writes stop at the full ratio and recovery stops at backfillfull"
		ids := osdsIn(c.Details...)
		if rep != nil && rep.Balance != nil {
			for _, f := range rep.Balance.Findings {
				if f.Kind != FindingFull && f.Kind != FindingBackfillFull && f.Kind != FindingNearFull {
					continue
				}
				if !slices.Contains(ids, f.OSD) {
					ids = append(ids, f.OSD)
				}
				for _, r := range f.Reasons {
					if r.Code != "ratio" && r.Code != "deviation" {
						b.evidence(osdName(f.OSD) + ": " + r.Text)
					}
				}
			}
			for _, r := range rep.Balance.Cluster {
				b.evidence(r.Text)
			}
		}
		for _, o := range ids {
			b.subject(osdName(o))
		}
		a.Commands = append(a.Commands, "ceph osd df tree", "ceph balancer status", "ceph osd pool autoscale-status")
	case "POOL_NEARFULL", "POOL_FULL":
		a.Reason = "a pool is near its quota or the OSDs it uses are near full"
		for _, p := range snap.Pools {
			if strings.Contains(c.Message, p.Name) || slices.ContainsFunc(c.Details, func(d string) bool { return strings.Contains(d, "'"+p.Name+"'") }) {
				b.subject("pool:" + p.Name)
			}
		}
		a.Commands = append(a.Commands, "ceph df detail", "ceph osd pool get-quota <pool>")
	case "PG_AVAILABILITY", "PG_DEGRADED", "PG_RECOVERY_FULL", "PG_BACKFILL_FULL", "OBJECT_MISPLACED", "OBJECT_UNFOUND":
		switch c.Code {
		case "PG_AVAILABILITY":
			a.Reason = "placement groups are inactive: clients block on their I/O"
		case "OBJECT_MISPLACED":
			a.Reason = "objects are stored on OSDs other than CRUSH chooses; data is moving"
		case "OBJECT_UNFOUND":
			a.Reason = "objects have no known copy; I/O on them blocks"
		default:
			a.Reason = "placement groups have fewer copies than the pool size"
		}
		if rep != nil && rep.PGs != nil {
			for _, g := range rep.PGs.Causes {
				if g.Cause == CauseMaintenance {
					continue
				}
				e := fmt.Sprintf("%d PGs: %s", g.Count, g.Title)
				if len(g.OSDs) > 0 {
					e += " (" + joinIDs(g.OSDs) + ")"
				}
				if len(g.Pools) > 0 {
					e += "; pools " + strings.Join(g.Pools, ", ")
				}
				b.evidence(e)
				for _, o := range g.OSDs {
					b.subject(osdName(o))
				}
				for _, p := range g.Pools {
					b.subject("pool:" + p)
				}
				if g.Cause == CauseRuleCannot {
					a.Commands = append(a.Commands, "ceph osd crush rule dump", "ceph osd tree")
				}
				if g.Cause == CauseFlags {
					a.Commands = append(a.Commands, "ceph osd dump | grep flags")
				}
			}
		}
		a.Commands = append(a.Commands, "ceph pg dump_stuck", "ceph pg ls undersized degraded")
		if c.Code == "OBJECT_UNFOUND" {
			a.Commands = append(a.Commands, "ceph health detail", "ceph pg <pgid> list_unfound")
		}
	case "OSDMAP_FLAGS", "OSD_FLAGS":
		a.Reason = "cluster flags change how Ceph reacts to failures; clear them when maintenance is over"
		for _, f := range snap.Flags {
			if slices.Contains(unsetFlags, f) {
				b.evidence(f + " is set")
				a.Commands = append(a.Commands, "ceph osd unset "+f)
			}
		}
	case "SLOW_OPS", "BLUESTORE_SLOW_OP_ALERT":
		ids := osdsIn(append([]string{c.Message}, c.Details...)...)
		a.Reason = "operations take longer than the complaint time; a slow disk, network or overloaded OSD is the usual cause"
		for _, o := range ids {
			b.subject(osdName(o))
			if x := osds[o]; x != nil && x.Host != "" {
				b.evidence(osdName(o) + " on host " + x.Host)
			}
		}
		if len(ids) > 0 {
			a.Commands = append(a.Commands, "ceph daemon "+osdName(ids[0])+" dump_historic_slow_ops   # on its host")
		}
		a.Commands = append(a.Commands, "ceph osd perf")
	case "MON_DOWN":
		a.Reason = "a monitor is out of quorum; one more failure may lose quorum"
		for _, m := range snap.Mons {
			if m.InQuorum != nil && !*m.InQuorum {
				b.subject("mon:" + m.Name)
				b.evidence("mon." + m.Name + " is not in quorum")
			}
		}
		a.Commands = append(a.Commands, "ceph mon stat", "ceph quorum_status")
	case "MON_CLOCK_SKEW":
		a.Reason = "monitor clocks differ; check time synchronisation on the monitor hosts"
		a.Commands = append(a.Commands, "ceph time-sync-status", "chronyc tracking   # on each monitor host")
	case "MGR_DOWN":
		a.Reason = "no manager is active: PG statistics, usage and module data are not updated"
		a.Commands = append(a.Commands, "ceph mgr stat")
	case "RECENT_CRASH":
		a.Reason = "daemons crashed recently; review and archive the reports"
		for _, cr := range snap.Crashes {
			if !cr.Archived {
				b.evidence(cr.Entity + " at " + cr.Timestamp)
				b.subject(cr.Entity)
			}
		}
		a.Commands = append(a.Commands, "ceph crash ls-new", "ceph crash info <id>", "ceph crash archive <id>")
	case "OSD_SCRUB_ERRORS", "PG_DAMAGED":
		a.Reason = "scrub found inconsistent objects; inspect before repairing, a repair copies from the primary"
		if rep != nil && rep.PGs != nil {
			for _, g := range rep.PGs.Causes {
				if g.Cause == CauseInconsistent {
					for _, pg := range g.Examples {
						b.subject("pg:" + pg)
					}
					if len(g.Examples) > 0 {
						a.Commands = append(a.Commands, "rados list-inconsistent-obj "+g.Examples[0]+" --format=json-pretty",
							"ceph pg repair "+g.Examples[0]+"   # after inspection")
					}
				}
			}
		}
		a.Commands = append(a.Commands, "ceph health detail")
	case "PG_NOT_SCRUBBED", "PG_NOT_DEEP_SCRUBBED":
		a.Reason = "scrubs are late; scrub flags, recovery load or osd_scrub settings delay them"
		for _, f := range []string{"noscrub", "nodeep-scrub"} {
			if slices.Contains(snap.Flags, f) {
				b.evidence(f + " is set")
			}
		}
		a.Commands = append(a.Commands, "ceph pg dump pgs | sort -k 22 | head", "ceph pg deep-scrub <pgid>")
	case "POOL_APP_NOT_ENABLED":
		a.Reason = "a pool has no application tag; clients may be refused by some tools"
		for _, p := range snap.Pools {
			if len(p.Applications) == 0 {
				b.subject("pool:" + p.Name)
				a.Commands = append(a.Commands, "ceph osd pool application enable "+p.Name+" <rbd|cephfs|rgw>")
			}
		}
	case "POOL_TOO_FEW_PGS", "POOL_TOO_MANY_PGS", "MANY_OBJECTS_PER_PG":
		a.Reason = "the PG count of a pool does not fit its data"
		a.Commands = append(a.Commands, "ceph osd pool autoscale-status")
	case "DEVICE_HEALTH", "DEVICE_HEALTH_IN_USE", "DEVICE_HEALTH_TOOMANY":
		a.Reason = "devices are predicted to fail"
		for _, d := range snap.Devices {
			if d.LifeExpectancyMax != "" || d.LifeExpectancyMin != "" {
				b.evidence(d.ID + " life expectancy " + d.LifeExpectancyMin + " to " + d.LifeExpectancyMax)
				for _, dm := range d.Daemons {
					b.subject(dm)
				}
			}
		}
		a.Commands = append(a.Commands, "ceph device ls")
	case "BLUEFS_SPILLOVER":
		a.Reason = "BlueFS metadata spilled from the DB device to the slow device"
		for _, o := range osdsIn(c.Details...) {
			b.subject(osdName(o))
		}
		a.Commands = append(a.Commands, "ceph health detail")
	case "LARGE_OMAP_OBJECTS":
		a.Reason = "objects with very large omap slow recovery and scrubs; usually an RGW bucket index that needs resharding"
		a.Commands = append(a.Commands, "ceph health detail", "radosgw-admin bucket limit check")
	}
	if a.Reason == "" {
		a.Reason = "see the health check detail"
	}
}

// analysisActions are actions that no health check raises.
func analysisActions(snap *cluster.Snapshot, rep *Report) []Action {
	var out []Action
	if rep.Check != nil && rep.Check.Reliability == Unreliable {
		a := Action{ID: "PLACEMENT_MISMATCH", Severity: "info", Title: "Placement predictions are unreliable",
			Reason:   rep.Check.Reason + "; survival and capacity predictions are marked unreliable",
			Evidence: []string{}, Commands: []string{"ceph pg map <pgid>"}, Subjects: []string{}}
		b := actionBuilder{&a}
		for _, d := range rep.Check.Diffs {
			b.evidence(fmt.Sprintf("%s %s: engine %v, cluster %v", d.PG, d.Set, d.Engine, d.Cluster))
			b.subject("pg:" + d.PG)
		}
		out = append(out, a)
	}
	if rep.Survival != nil {
		for _, p := range rep.Survival.Pools {
			for _, pr := range p.Protections {
				if pr.Kind != "crush" || pr.Name != "host" || pr.Verdict != DataLost || p.Size < 2 {
					continue
				}
				a := Action{ID: "POOL_HOST_SINGLE_POINT:" + p.Name, Severity: "warning",
					Title:    fmt.Sprintf("Pool %s loses data if host %s fails", p.Name, pr.WorstGroup),
					Reason:   fmt.Sprintf("%d of %d placement groups keep all copies on one host", pr.PGsLoseData, pr.PGs),
					Evidence: []string{}, Subjects: []string{"pool:" + p.Name, "host:" + pr.WorstGroup}, Commands: []string{}}
				b := actionBuilder{&a}
				if p.RuleDomain != "" && p.RuleDomain != "host" {
					b.evidence(fmt.Sprintf("rule %s spreads copies over failure domain %q, not over hosts", p.Rule, p.RuleDomain))
				}
				if pr.Groups < p.Size {
					b.evidence(fmt.Sprintf("the pool's data is on %d hosts, fewer than its size %d", pr.Groups, p.Size))
				}
				for _, ex := range pr.Examples {
					b.evidence("pg " + ex)
				}
				a.Commands = append(a.Commands, "ceph osd pool get "+p.Name+" crush_rule", "ceph osd crush rule dump "+p.Rule)
				if p.Reliability != Verified {
					a.Reason += " (prediction " + string(p.Reliability) + ")"
				}
				out = append(out, a)
			}
		}
	}
	if rep.Capacity != nil {
		for _, p := range rep.Capacity.Pools {
			if len(p.RecoveryBlocked) == 0 && p.CannotRecover == 0 {
				continue
			}
			a := Action{ID: "POOL_HOST_LOSS_RECOVERY:" + p.Name, Severity: "info",
				Title:    fmt.Sprintf("Pool %s cannot fully recover if host %s fails", p.Name, p.LostHost),
				Reason:   "recovery after the loss would stop or leave placement groups short of copies",
				Evidence: []string{}, Subjects: []string{"pool:" + p.Name, "host:" + p.LostHost},
				Commands: []string{"ceph osd df tree"}}
			b := actionBuilder{&a}
			if len(p.RecoveryBlocked) > 0 {
				b.evidence("survivors above backfillfull after recovery: " + joinIDs(p.RecoveryBlocked))
			}
			if p.CannotRecover > 0 {
				b.evidence(fmt.Sprintf("%d PGs would find fewer OSDs than the pool size", p.CannotRecover))
			}
			out = append(out, a)
		}
	}
	return out
}
