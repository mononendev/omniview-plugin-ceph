package analysis

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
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
	// Accept offers to accept a risk of the design, with a sentence for each scope; absent for every other action
	// (accept.go).
	Accept *Offer `json:"accept,omitempty"`
	// Back says that a person accepted this risk, and why it is shown again.
	Back *Returned `json:"back,omitempty"`

	effect int // PGs affected, orders actions of equal rank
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
	"CLIENT_IO_PAUSED": -1, "PG_DAMAGED": 0, "OSD_SCRUB_ERRORS": 1, "OBJECT_UNFOUND": 2, "PG_AVAILABILITY": 3, "OSD_FULL": 4,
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

// shellSafe are the characters a word of a command to copy may hold
// unquoted.
var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_.:/=@%+,-]+$`)

// shellWord quotes a name from the cluster for a POSIX shell: as it is when
// it holds only safe characters, otherwise in single quotes (a quote inside
// becomes '\”). A name with a control or format character gets no command
// (ok false): a terminal may show it as something else than it is.
func shellWord(s string) (string, bool) {
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return "", false
		}
	}
	if shellSafe.MatchString(s) && !strings.HasPrefix(s, "-") {
		return s, true
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'", true
}

// unsetFlags are cluster flags, as `osd dump` names them, that an
// administrator usually clears after maintenance. `ceph osd set pause` sets
// pauserd and pausewr; `ceph osd unset pause` clears both.
var unsetFlags = []string{"noout", "noin", "nodown", "noup", "norebalance", "nobackfill", "norecover", "noscrub",
	"nodeep-scrub", "pauserd", "pausewr", "nosnaptrim", "notieragent", "noautoscale"}

// unsetCommand is the command that clears a flag of unsetFlags.
func unsetCommand(flag string) string {
	if flag == "pauserd" || flag == "pausewr" {
		return "ceph osd unset pause"
	}
	return "ceph osd unset " + flag
}

// ClientIOStopped says what the pause flags stop, "" when neither is set.
func ClientIOStopped(flags []string) string {
	rd, wr := slices.Contains(flags, "pauserd"), slices.Contains(flags, "pausewr")
	switch {
	case rd && wr:
		return "no pool serves I/O now: the pauserd and pausewr flags stop every client read and write"
	case rd:
		return "no pool serves reads now: the pauserd flag stops every client read"
	case wr:
		return "no pool serves writes now: the pausewr flag stops every client write"
	}
	return ""
}

// flagActions are the actions that the flags and pools of the snapshot need whatever the health checks say: Ceph
// does not raise its own check for them, or the check can be off or muted.
func flagActions(snap *cluster.Snapshot) []Action {
	var out []Action
	if stopped := ClientIOStopped(snap.Flags); stopped != "" {
		title := "Client I/O is stopped"
		switch {
		case !slices.Contains(snap.Flags, "pausewr"):
			title = "Client reads are stopped"
		case !slices.Contains(snap.Flags, "pauserd"):
			title = "Client writes are stopped"
		}
		out = append(out, Action{ID: "CLIENT_IO_PAUSED", Severity: "error", Title: title, Reason: stopped,
			Evidence: []string{}, Commands: []string{"ceph osd unset pause"}, Subjects: []string{}})
	}
	// Ceph's own warning says it, unless it is off; a mute of it mutes this action, as it clears the check.
	warned, muted := false, false
	if snap.Health != nil {
		for _, c := range snap.Health.Checks {
			if c.Code == "POOL_NO_REDUNDANCY" {
				warned, muted = !c.Muted, c.Muted
			}
		}
	}
	if !warned {
		a := Action{ID: "POOL_SIZE_ONE", Severity: "warning", Title: "Pools keep one copy of their data", Muted: muted,
			Reason:   "a pool with one copy (size 1, or erasure coding with m = 0) loses data when any one of its OSDs fails",
			Evidence: []string{}, Commands: []string{}, Subjects: []string{}}
		b := actionBuilder{&a}
		for _, p := range snap.Pools {
			if (p.Type != "erasure" && p.Size == 1) || (p.Type == "erasure" && p.M != nil && *p.M == 0) {
				name, ok := shellWord(p.Name)
				b.evidence(fmt.Sprintf("pool %s: %s, size %d", p.Name, p.Type, p.Size))
				b.subject("pool:" + p.Name)
				if ok && p.Type != "erasure" && len(a.Commands) == 0 {
					a.Commands = append(a.Commands, "ceph osd pool set "+name+" size 3   # needs room for 3 copies")
				}
			}
		}
		if len(a.Subjects) > 0 {
			if len(a.Subjects) == 1 {
				a.Title = "A pool keeps one copy of its data"
			}
			out = append(out, a)
		}
	}
	return append(out, settingActions(snap)...)
}

// settingActions are the choices of the design that the checks judge and Ceph raises nothing for: replicated pools that
// take writes with one copy left, and a cluster of one host.
func settingActions(snap *cluster.Snapshot) []Action {
	var out []Action
	a := Action{ID: "POOL_MIN_SIZE_ONE", Severity: "warning", Title: "Pools take writes with one copy left",
		Reason:   "a replicated pool with min_size 1 still takes writes when all but one copy are down: those writes exist once, and a further failure loses them",
		Evidence: []string{}, Commands: []string{}, Subjects: []string{}}
	b := actionBuilder{&a}
	for _, p := range snap.Pools {
		if minSizeOne(p) {
			b.evidence(fmt.Sprintf("pool %s: size %d, min_size 1", p.Name, p.Size))
			b.subject("pool:" + p.Name)
			if name, ok := shellWord(p.Name); ok && len(a.Commands) == 0 {
				a.Commands = append(a.Commands, fmt.Sprintf("ceph osd pool set %s min_size %d   # I/O stops while fewer copies are up", name, p.Size/2+1))
			}
		}
	}
	if len(a.Subjects) == 1 {
		a.Title = "A pool takes writes with one copy left"
	}
	if len(a.Subjects) > 0 {
		out = append(out, a)
	}
	if host, ok := onlyHost(snap); ok {
		out = append(out, Action{ID: "ONE_HOST", Severity: "info", Title: "Every OSD is on host " + host,
			Reason:   "when the disks of this host are lost, every pool is lost, and while it is off no I/O is served. This is a limit of the design, not a fault",
			Evidence: []string{}, Commands: []string{"ceph osd tree"}, Subjects: []string{"host:" + host}})
	}
	return out
}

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
	out = append(out, flagActions(snap)...)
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
		if c := cmp.Compare(y.effect, x.effect); c != 0 {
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
		if !snap.Part(cluster.PartOSDMap).HasData() { // the health check names them; the OSD map that would was not read
			a.Reason = "OSDs are down; their placement groups run with fewer copies until the OSDs return or are marked out and data is rebuilt elsewhere"
		}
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
		a.Commands = append(a.Commands, "ceph df detail", "ceph osd pool get-quota POOL")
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
			a.Commands = append(a.Commands, "ceph health detail", "ceph pg PGID list_unfound")
		}
	case "OSDMAP_FLAGS", "OSD_FLAGS":
		a.Reason = "cluster flags change how Ceph reacts to failures; clear them when maintenance is over"
		for _, f := range snap.Flags {
			if slices.Contains(unsetFlags, f) {
				b.evidence(f + " is set")
				if cmd := unsetCommand(f); !slices.Contains(a.Commands, cmd) {
					a.Commands = append(a.Commands, cmd)
				}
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
		a.Commands = append(a.Commands, "ceph crash ls-new", "ceph crash info CRASH_ID", "ceph crash archive CRASH_ID")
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
		a.Commands = append(a.Commands, "ceph pg dump pgs | sort -k 22 | head", "ceph pg deep-scrub PGID")
	case "POOL_APP_NOT_ENABLED":
		a.Reason = "a pool has no application tag; clients may be refused by some tools. APPLICATION is rbd, cephfs or rgw"
		for _, p := range snap.Pools {
			if len(p.Applications) == 0 {
				b.subject("pool:" + p.Name)
				if name, ok := shellWord(p.Name); ok {
					a.Commands = append(a.Commands, "ceph osd pool application enable "+name+" APPLICATION")
				}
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
			Evidence: []string{}, Commands: []string{"ceph pg map PGID"}, Subjects: []string{}}
		b := actionBuilder{&a}
		for _, d := range rep.Check.Diffs {
			b.evidence(fmt.Sprintf("%s %s: engine %v, cluster %v", d.PG, d.Set, d.Engine, d.Cluster))
			b.subject("pg:" + d.PG)
		}
		out = append(out, a)
	}
	if len(rep.leftovers) > 0 {
		out = append(out, leftoverAction(rep.leftovers))
	}
	return append(out, hostLossActions(snap, rep)...)
}

// leftoverAction names the exceptions (upmap) of the OSD map for OSDs that do
// not exist, those that change a placement first.
func leftoverAction(all []placement.LeftoverUpmap) Action {
	a := Action{ID: "UPMAP_LEFTOVER", Severity: "info", Title: fmt.Sprintf("%d exceptions of the OSD map name OSDs that do not exist", len(all)),
		Reason: "the OSD map keeps exceptions (upmap) for OSDs that were removed. One without effect changes nothing now, " +
			"but it can take effect when an OSD with the same id is created",
		Evidence: []string{}, Subjects: []string{}, Commands: []string{"ceph osd dump | grep upmap"}}
	if len(all) == 1 {
		a.Title = "1 exception of the OSD map names an OSD that does not exist"
	}
	remove := map[string]string{"pg_upmap": "rm-pg-upmap", "pg_upmap_items": "rm-pg-upmap-items", "pg_upmap_primaries": "rm-pg-upmap-primary"}
	// What matters first; only an entry proven to have no effect gets a command.
	rank := func(l placement.LeftoverUpmap) int {
		switch {
		case l.Effect == placement.EffectPresent:
			return 0
		case l.Effect == placement.EffectUnknown:
			return 1
		case l.AssumedReweight:
			return 2
		}
		return 3
	}
	sorted := slices.Clone(all)
	slices.SortStableFunc(sorted, func(x, y placement.LeftoverUpmap) int { return cmp.Compare(rank(x), rank(y)) })
	b := actionBuilder{&a}
	for _, l := range sorted {
		effect := "has no effect, left over"
		switch rank(l) {
		case 0:
			effect = "changes where the placement group is"
		case 1:
			effect = "effect not computed"
			if l.EffectErr != nil {
				effect += " (" + errReason(l.EffectErr) + ")"
			}
		case 2:
			effect = "has no effect as far as computed; the cluster does not confirm it"
		default:
			if len(a.Commands) == 1 {
				a.Commands = append(a.Commands, "ceph osd "+remove[l.Table]+" "+l.PG.String()+"   # removes an entry that has no effect now")
			}
		}
		b.evidence(fmt.Sprintf("%s of %s names %s: %s", l.Table, l.PG, joinIDs(l.OSDs), effect))
		b.subject("pg:" + l.PG.String())
	}
	return a
}

// lossPool is one pool of a host-loss action.
type lossPool struct {
	name        string
	erasure     bool
	k, m        *int
	pgs         int
	lose        int // PGs that lose data when the disks of the host are lost
	whole       bool
	recovery    *PoolCapacity
	reliability Reliability
}

// stuck counts what keeps the pool from recovering without the host.
func (p lossPool) stuck() int {
	if p.recovery == nil {
		return 0
	}
	return p.recovery.CannotRecover + len(p.recovery.RecoveryBlocked)
}

func (p lossPool) line(host string) string {
	var b strings.Builder
	b.WriteString("pool " + p.name)
	switch {
	case p.lose == 0:
	case p.erasure && p.m != nil && p.k != nil:
		fmt.Fprintf(&b, " (erasure coded, k=%d, m=%d): %d of %d placement groups keep more than %d chunks on the disks of host %s", *p.k, *p.m, p.lose, p.pgs, *p.m, host)
	case p.erasure:
		fmt.Fprintf(&b, " (erasure coded): %d of %d placement groups keep more chunks on the disks of host %s than the pool can lose", p.lose, p.pgs, host)
	default:
		fmt.Fprintf(&b, ": %d of %d placement groups keep every copy on the disks of host %s", p.lose, p.pgs, host)
	}
	sep := "; "
	if p.lose == 0 {
		sep = ": "
	}
	if r := p.recovery; r != nil {
		if r.CannotRecover > 0 {
			fmt.Fprintf(&b, "%swithout the OSDs of host %s, the rule finds too few places for all copies of %d placement groups", sep, host, r.CannotRecover)
			sep = "; "
		}
		if len(r.RecoveryBlocked) > 0 {
			b.WriteString(sep + "rebuilding its data would stop at " + joinIDs(r.RecoveryBlocked) + " (backfillfull)")
		}
	}
	if p.reliability != Verified {
		b.WriteString(" (prediction " + string(p.reliability) + ")")
	}
	return b.String()
}

func domainWords(d string) string {
	switch d {
	case "osd":
		return "OSDs"
	case "":
		return "its choose steps"
	}
	return d + " buckets"
}

// hostLossActions groups pools that lose data with the disks of one host by
// cause: the rule, its failure domain and the host. A server that fails is
// not the same as lost disks: they can be in a shelf that several hosts
// share, which the plugin does not know, so the texts name the disks.
// Recovery limits without the OSDs of that host are merged into the same
// action; pools that only have recovery limits get one action for each host.
func hostLossActions(snap *cluster.Snapshot, rep *Report) []Action {
	pools := map[string]cluster.Pool{}
	usersOfRule := map[int64]int{}
	for _, p := range snap.Pools {
		pools[p.Name] = p
		usersOfRule[p.CrushRule]++
	}
	recovery := map[string]*PoolCapacity{}
	if _, one := onlyHost(snap); rep.Capacity != nil && !one {
		for i := range rep.Capacity.Pools {
			c := &rep.Capacity.Pools[i]
			if c.LostHost != "" && (c.CannotRecover > 0 || len(c.RecoveryBlocked) > 0) {
				recovery[c.Name] = c
			}
		}
	}
	type group struct {
		rule, domain, host string
		ruleID             int64
		pools              []lossPool
	}
	groups := map[string]*group{}
	var order []string
	merged := map[string]bool{}
	// On a cluster of one host, ONE_HOST says it once: every pool depends on that host.
	if _, one := onlyHost(snap); rep.Survival != nil && !one {
		for _, ps := range rep.Survival.Pools {
			for _, pr := range ps.Protections {
				if pr.Kind != "crush" || pr.Name != "host" || pr.Verdict != DataLost || ps.Size < 2 {
					continue
				}
				pool := pools[ps.Name]
				key := ps.Rule + "\x00" + ps.RuleDomain + "\x00" + pr.WorstGroup
				g := groups[key]
				if g == nil {
					g = &group{rule: ps.Rule, domain: ps.RuleDomain, host: pr.WorstGroup, ruleID: pool.CrushRule}
					groups[key] = g
					order = append(order, key)
				}
				lp := lossPool{name: ps.Name, erasure: ps.Type == "erasure", k: pool.K, m: pool.M, pgs: pr.PGs, lose: pr.PGsLoseData,
					whole: pr.Groups == 1, reliability: ps.Reliability}
				if r := recovery[ps.Name]; r != nil && r.LostHost == pr.WorstGroup {
					lp.recovery = r
					merged[ps.Name] = true
				}
				g.pools = append(g.pools, lp)
			}
		}
	}
	effect := func(ps []lossPool) int {
		n := 0
		for _, p := range ps {
			n += p.lose
		}
		return n
	}
	byEffect := func(ps []lossPool) {
		slices.SortFunc(ps, func(a, b lossPool) int {
			return cmp.Or(cmp.Compare(b.lose, a.lose), cmp.Compare(b.stuck(), a.stuck()), strings.Compare(a.name, b.name))
		})
	}
	var out []Action
	for _, key := range order {
		g := groups[key]
		byEffect(g.pools)
		all := true
		var names []string
		for _, p := range g.pools {
			all = all && p.whole
			names = append(names, p.name)
		}
		var reason strings.Builder
		rule := g.rule
		if rule == "" {
			rule = strconv.FormatInt(g.ruleID, 10)
		}
		if g.domain == "host" {
			fmt.Fprintf(&reason, "Rule %s spreads copies over hosts, but some placement groups depend on one host now: OSDs of the other copies are down, "+
				"there are too few hosts, or the rule chooses in separate parts. ", rule)
		} else {
			fmt.Fprintf(&reason, "Rule %s spreads copies over %s, not over hosts. ", rule, domainWords(g.domain))
		}
		n, users := len(g.pools), usersOfRule[g.ruleID]
		switch {
		case all && n == 1 && users == 1:
			fmt.Fprintf(&reason, "The only pool that uses it, %s, exists only on the disks of host %s. ", names[0], g.host)
		case all && n == users:
			fmt.Fprintf(&reason, "All %d pools that use it exist only on the disks of host %s. ", n, g.host)
		case all:
			fmt.Fprintf(&reason, "%d of the %d pools that use it exist only on the disks of host %s. ", n, users, g.host)
		case n == 1:
			fmt.Fprintf(&reason, "Pool %s keeps too much of some placement groups on the disks of host %s. ", names[0], g.host)
		default:
			fmt.Fprintf(&reason, "%d pools keep too much of some placement groups on the disks of host %s. ", n, g.host)
		}
		fmt.Fprintf(&reason, "If the disks of host %s are lost, those placement groups lose data. "+
			"If only the server fails or restarts, nothing is lost: I/O to them stops until its OSDs run again. "+
			"The plugin does not know if the disks are in the server or in a shelf that several hosts share.", g.host)
		title := fmt.Sprintf("%d pools lose data if the disks of host %s are lost", n, g.host)
		if n == 1 {
			title = fmt.Sprintf("Pool %s loses data if the disks of host %s are lost", names[0], g.host)
		}
		a := Action{ID: "HOST_SINGLE_POINT:" + rule + ":" + g.host, Severity: "warning", Title: title, Reason: reason.String(),
			Evidence: []string{}, Subjects: []string{}, Commands: []string{"ceph osd tree"},
			effect: effect(g.pools)}
		if word, ok := shellWord(rule); ok {
			a.Commands = []string{"ceph osd crush rule dump " + word, "ceph osd tree"}
		}
		b := actionBuilder{&a}
		b.subject("host:" + g.host)
		for _, p := range g.pools {
			b.evidence(p.line(g.host))
			b.subject("pool:" + p.name)
		}
		out = append(out, a)
	}

	// Recovery limits that no single-point action carries, one action per host.
	byHost := map[string][]lossPool{}
	var hosts []string
	for name, r := range recovery {
		if merged[name] {
			continue
		}
		if _, ok := byHost[r.LostHost]; !ok {
			hosts = append(hosts, r.LostHost)
		}
		byHost[r.LostHost] = append(byHost[r.LostHost], lossPool{name: name, recovery: r, reliability: r.Reliability})
	}
	slices.Sort(hosts)
	for _, h := range hosts {
		ps := byHost[h]
		byEffect(ps)
		title := fmt.Sprintf("%d pools cannot fully recover without the OSDs of host %s", len(ps), h)
		if len(ps) == 1 {
			title = fmt.Sprintf("Pool %s cannot fully recover without the OSDs of host %s", ps[0].name, h)
		}
		a := Action{ID: "HOST_LOSS_RECOVERY:" + h, Severity: "info", Title: title,
			Reason: fmt.Sprintf("When the OSDs of host %s stay down, Ceph marks them out and rebuilds their data on the other OSDs. "+
				"Some placement groups would stay short of copies, or recovery would stop at OSDs above the backfillfull ratio.", h),
			Evidence: []string{}, Subjects: []string{"host:" + h}, Commands: []string{"ceph osd df tree"}, effect: effect(ps)}
		b := actionBuilder{&a}
		for _, p := range ps {
			b.evidence(p.line(h))
			b.subject("pool:" + p.name)
		}
		out = append(out, a)
	}
	return out
}
