package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/omniviewdev/plugin-sdk/pkg/check"
	"github.com/omniviewdev/plugin-sdk/pkg/check/checktest"
	"github.com/omniviewdev/plugin-sdk/pkg/check/eval"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"go.yaml.in/yaml/v3"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// The fixtures of checks/fixtures are made here from the plugin's own records: a cluster of pkg/cephcmd/testdata (or
// the generator for 1,000 OSDs), read by the cluster package, whose facts pkg/analysis computes, as the host gets them.
// The edits of a scenario change what Ceph answers, never a fact. `go test ./pkg/plugin -run TestChecks -update` writes
// them; the test fails while a fixture differs from what the code makes now.

var update = flag.Bool("update", false, "write checks/fixtures from the fixtures of the clusters")

const (
	packFile     = "../../checks/ceph.yaml"
	checksDir    = "../../checks"
	fixturesFSID = "d6b2b6a4-5f3c-4c8e-9a51-2f0c1e7b9a10"
)

func loadPack(t *testing.T) check.Pack {
	t.Helper()
	data, err := os.ReadFile(packFile)
	if err != nil {
		t.Fatal(err)
	}
	pack, err := check.DecodePack(data)
	if err != nil {
		t.Fatal(err)
	}
	return pack
}

// doc is a JSON document of a fixture file that a scenario edits.
type doc = map[string]any

// edit changes one answer of the fixture runner.
func edit(t *testing.T, r *cephcmdtest.Runner, file string, change func(doc)) {
	t.Helper()
	var d doc
	if err := json.Unmarshal(r.File(file), &d); err != nil {
		t.Fatal(err)
	}
	change(d)
	out, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	r.Set(file, out)
}

// setOSDs sets OSDs up or down, in or out, in the OSD map and the tree alike.
func setOSDs(t *testing.T, r *cephcmdtest.Runner, up, in func(id float64) (bool, bool)) {
	t.Helper()
	num := func(b bool) float64 {
		if b {
			return 1
		}
		return 0
	}
	edit(t, r, "osd_dump.json", func(d doc) {
		for _, o := range list(d, "osds") {
			id := o.(doc)["osd"].(float64)
			if v, ok := up(id); ok {
				o.(doc)["up"] = num(v)
			}
			if v, ok := in(id); ok {
				o.(doc)["in"] = num(v)
				o.(doc)["weight"] = num(v)
			}
		}
	})
	edit(t, r, "osd_tree.json", func(d doc) {
		for _, n := range list(d, "nodes") {
			id := n.(doc)["id"].(float64)
			if id < 0 {
				continue
			}
			if v, ok := up(id); ok {
				n.(doc)["status"] = map[bool]string{true: "up", false: "down"}[v]
			}
			if v, ok := in(id); ok {
				n.(doc)["reweight"] = num(v)
			}
		}
	})
}

func keep(float64) (bool, bool) { return false, false }

func list(d doc, key string) []any { l, _ := d[key].([]any); return l }

func snapshotOf(t *testing.T, r *cephcmdtest.Runner, fsid string) *cluster.Snapshot {
	t.Helper()
	c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: fsid})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func fixtureDir(rel string) string {
	return filepath.Join("..", "cephcmd", "testdata", "fixtures", rel)
}

func healthCheck(severity, message string) doc {
	return doc{"severity": severity, "summary": doc{"message": message, "count": 1}, "muted": false}
}

// squidRunner is the Squid cluster of the fixtures: osd.3 and osd.14 down, osd.8 out, noout, a near full OSD, eight
// inactive placement groups, a crash that somebody muted.
func squidRunner(t *testing.T) *cephcmdtest.Runner {
	r, err := cephcmdtest.NewRunner(fixtureDir("squid"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// squidFaults adds to it what the cluster can have besides: health checks of Ceph (one of a later release among them),
// the pause flags, a host whose OSDs are all down, a full OSD, pools of one copy, at their quota and near full,
// placement groups that wait for room, and an exception of the OSD map for an OSD that was removed.
func squidFaults(t *testing.T) *cluster.Snapshot {
	r := squidRunner(t)
	before := snapshotOf(t, r, fixturesFSID)
	var host00 []any
	for _, h := range before.Hosts {
		if h.Name == "host00" {
			for _, id := range h.OSDs {
				host00 = append(host00, float64(id))
			}
		}
	}
	edit(t, r, "status.json", func(d doc) {
		checks := d["health"].(doc)["checks"].(doc)
		checks["OBJECT_UNFOUND"] = healthCheck("HEALTH_WARN", "1/120 objects unfound (0.833%)")
		checks["OSD_SCRUB_ERRORS"] = healthCheck("HEALTH_ERR", "2 scrub errors")
		checks["MON_DOWN"] = healthCheck("HEALTH_WARN", "1/3 mons down, quorum a,b")
		checks["FUTURE_CHECK"] = healthCheck("HEALTH_ERR", "A check of a later release")
		checks["PG_BACKFILL_FULL"] = healthCheck("HEALTH_WARN", "Low space hindering backfill (add storage if this doesn't resolve itself): 1 pg backfill_toofull")
		d["health"].(doc)["status"] = "HEALTH_ERR"
	})
	edit(t, r, "osd_dump.json", func(d doc) {
		d["flags_set"] = []any{"noout", "pauserd", "pausewr"}
		d["flags"] = "noout,pauserd,pausewr"
		for _, p := range list(d, "pools") {
			switch p.(doc)["pool"] {
			case 1.0:
				p.(doc)["size"], p.(doc)["min_size"] = 1.0, 1.0
			case 3.0:
				p.(doc)["flags_names"] = "hashpspool,full_quota"
			case 4.0:
				p.(doc)["flags_names"] = "nearfull"
			}
		}
		d["pg_upmap_items"] = []any{doc{"pgid": "1.0", "mappings": []any{doc{"from": 0.0, "to": 20.0}}}}
	})
	setOSDs(t, r, func(id float64) (bool, bool) { return false, slices.Contains(host00, any(id)) }, keep)
	edit(t, r, "osd_df_tree.json", func(d doc) {
		for _, n := range list(d, "nodes") {
			if n.(doc)["id"] == 12.0 {
				n.(doc)["utilization"] = 96.0
			}
		}
	})
	edit(t, r, "pg_dump_pgs_brief.json", func(d doc) {
		pgs := list(d, "pg_stats")
		for _, pg := range pgs {
			if pg.(doc)["state"] == "active+clean" {
				pg.(doc)["state"] = "active+remapped+backfill_toofull"
				break
			}
		}
	})
	return snapshotOf(t, r, fixturesFSID)
}

// largeHealthy is the generated cluster of 1,000 OSDs, every OSD up: what the checks clear on.
func largeHealthy(t *testing.T) *cluster.Snapshot {
	vectors := filepath.Join("..", "placement", "testdata", "vectors", "osdmaps")
	r, err := cephcmdtest.NewLargeRunner(vectors)
	if err != nil {
		t.Fatal(err)
	}
	// The generator marks some OSDs down or out: up and in again, and every placement group clean.
	all := func(float64) (bool, bool) { return true, true }
	setOSDs(t, r, all, all)
	edit(t, r, "pg_dump_pgs_brief.json", func(d doc) {
		for _, pg := range list(d, "pg_stats") {
			pg.(doc)["state"] = "active+clean"
		}
	})
	return snapshotOf(t, r, cephcmdtest.LargeFSID)
}

// oneHost is the sandbox node of tentacle-live, all OSDs on one host, with a pool of size 4 that its rule of three
// OSDs cannot place.
func oneHost(t *testing.T) (*cluster.Snapshot, string) {
	dir := fixtureDir("tentacle-live")
	r, err := cephcmdtest.NewRunner(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "status.json"))
	var st doc
	_ = json.Unmarshal(b, &st)
	fsid := st["fsid"].(string)
	var pool float64
	edit(t, r, "status.json", func(d doc) {
		d["health"] = doc{"status": "HEALTH_WARN", "checks": doc{"PG_DEGRADED": healthCheck("HEALTH_WARN", "Degraded data redundancy: 32 pgs undersized")}, "mutes": []any{}}
	})
	edit(t, r, "osd_dump.json", func(d doc) {
		for _, p := range list(d, "pools") {
			if p.(doc)["pool_name"] != ".mgr" {
				p.(doc)["size"], pool = 4.0, p.(doc)["pool"].(float64)
			}
		}
	})
	edit(t, r, "pg_dump_pgs_brief.json", func(d doc) {
		for _, pg := range list(d, "pg_stats") {
			if strings.HasPrefix(pg.(doc)["pgid"].(string), strings.TrimSuffix(strings.TrimSuffix(jsonNumber(pool), ".0"), ".")+".") {
				pg.(doc)["state"] = "active+undersized+degraded"
			}
		}
	})
	return snapshotOf(t, r, fsid), fsid
}

func jsonNumber(f float64) string { b, _ := json.Marshal(f); return string(b) }

// squidSettled is the Squid cluster with every OSD up and in, no flag, every placement group clean where CRUSH puts it
// and no health check, and with pool rep_ssd (size 2) on the rule choose_osd, whose copies can share a host.
func squidSettled(t *testing.T) *cluster.Snapshot {
	r := squidRunner(t)
	edit(t, r, "status.json", func(d doc) {
		d["health"] = doc{"status": "HEALTH_OK", "checks": doc{}, "mutes": []any{}}
	})
	edit(t, r, "osd_dump.json", func(d doc) {
		d["flags_set"], d["flags"] = []any{}, ""
		for _, p := range list(d, "pools") {
			if p.(doc)["pool"] == 6.0 {
				p.(doc)["crush_rule"] = 8.0
			}
		}
	})
	all := func(float64) (bool, bool) { return true, true }
	setOSDs(t, r, all, all)
	ps := snapshotOf(t, r, fixturesFSID).Placement()
	edit(t, r, "pg_dump_pgs_brief.json", func(d doc) {
		for _, pg := range list(d, "pg_stats") {
			id, ok := cephcmd.ParsePGID(pg.(doc)["pgid"].(string))
			if !ok {
				t.Fatal(pg)
			}
			m, err := ps.MapPG(context.Background(), placement.PGID{Pool: id.Pool, PS: id.PS})
			if err != nil {
				t.Fatal(err)
			}
			pg.(doc)["state"] = "active+clean"
			pg.(doc)["up"], pg.(doc)["acting"] = m.Up, m.Acting
			pg.(doc)["up_primary"], pg.(doc)["acting_primary"] = m.UpPrimary, m.ActingPrimary
		}
	})
	return snapshotOf(t, r, fixturesFSID)
}

// squidStuck is the settled Squid cluster with a recovery that does not go on: PG_DEGRADED raised, every OSD up, a few
// placement groups that wait for recovery.
func squidStuck(t *testing.T) *cluster.Snapshot { return stuckWithOut(t, "") }

// squidOut is squidStuck with osd.3 down and out since down, stopped cleanly: the log says when, the map keeps the
// down_stamp of the day before.
func squidOut(down string) func(t *testing.T) *cluster.Snapshot {
	return func(t *testing.T) *cluster.Snapshot { return stuckWithOut(t, down) }
}

func stuckWithOut(t *testing.T, down string) *cluster.Snapshot {
	r := squidRunner(t)
	checks := doc{"PG_DEGRADED": healthCheck("HEALTH_WARN", "Degraded data redundancy: 12/169004 objects degraded (0.007%), 3 pgs degraded")}
	if down != "" {
		checks["OSD_DOWN"] = healthCheck("HEALTH_WARN", "1 osds down")
	}
	edit(t, r, "status.json", func(d doc) {
		d["health"] = doc{"status": "HEALTH_WARN", "checks": checks, "mutes": []any{}}
	})
	edit(t, r, "osd_dump.json", func(d doc) {
		d["flags_set"], d["flags"] = []any{}, ""
		for _, p := range list(d, "pools") {
			if p.(doc)["pool"] == 6.0 {
				p.(doc)["crush_rule"] = 8.0
			}
		}
	})
	all := func(id float64) (bool, bool) { return down == "" || id != 3, true }
	setOSDs(t, r, all, all)
	if down != "" {
		edit(t, r, "osd_dump.json", func(d doc) {
			for _, x := range list(d, "osd_xinfo") {
				if x.(doc)["osd"] == 3.0 {
					x.(doc)["down_stamp"] = "2026-12-26T16:43:59.149615+0000"
				}
			}
		})
		var log []any
		if err := json.Unmarshal(r.File("log_last.json"), &log); err != nil {
			t.Fatal(err)
		}
		log = append(log, doc{"name": "mon.a", "stamp": down, "seq": 0, "channel": "cluster", "priority": "[INF]", "message": "osd.3 marked itself down and dead"})
		raw, err := json.Marshal(log)
		if err != nil {
			t.Fatal(err)
		}
		r.Set("log_last.json", raw)
	}
	ps := snapshotOf(t, r, fixturesFSID).Placement()
	n := 0
	edit(t, r, "pg_dump_pgs_brief.json", func(d doc) {
		for _, pg := range list(d, "pg_stats") {
			id, _ := cephcmd.ParsePGID(pg.(doc)["pgid"].(string))
			m, err := ps.MapPG(context.Background(), placement.PGID{Pool: id.Pool, PS: id.PS})
			if err != nil {
				t.Fatal(err)
			}
			pg.(doc)["state"] = "active+clean"
			if n < 3 && id.Pool == 1 {
				pg.(doc)["state"], n = "active+recovery_wait+degraded", n+1
			}
			pg.(doc)["up"], pg.(doc)["acting"] = m.Up, m.Acting
			pg.(doc)["up_primary"], pg.(doc)["acting_primary"] = m.UpPrimary, m.ActingPrimary
		}
	})
	return snapshotOf(t, r, fixturesFSID)
}

// lost is the snapshot as it is when the connection to the cluster is lost: the parts keep their data, which is old.
func lost(s *cluster.Snapshot) *cluster.Snapshot {
	c := *s
	c.Conn = cluster.Connection{State: cluster.ConnLost, Since: s.Time}
	return &c
}

// subject picks a record of the snapshot for a fixture.
type subject struct{ id, typ, record string }

// scenario is one fixture file.
type scenario struct {
	file     string
	now      time.Time
	seen     time.Time // the time of every "seen": the clock of the test is not the fixture's
	snap     func(t *testing.T) *cluster.Snapshot
	subjects []subject
	// fire lists for each check the subjects (and "subject/part") where it fires; every other result of a check that
	// names the fixture is clear, or unknown where unknown is set.
	fire     map[string][]string
	messages map[string]string // "check subject[/part]" → message
	unknown  bool
	// acceptAll: every risk of the design is accepted, in every scope that it can be.
	acceptAll bool
}

var at = func(s string) time.Time { v, _ := time.Parse(time.RFC3339, s); return v }

func scenarios() []scenario {
	squidSubjects := []subject{
		{"cluster", typeCluster, fixturesFSID},
		{"host00", typeHost, "host00"}, {"host10", typeHost, "host10"},
		{"osd.0", typeOSD, "osd.0"}, {"osd.14", typeOSD, "osd.14"}, {"osd.12", typeOSD, "osd.12"}, {"osd.13", typeOSD, "osd.13"}, {"osd.8", typeOSD, "osd.8"},
		{"pool-1", typePool, "1"}, {"pool-3", typePool, "3"}, {"pool-4", typePool, "4"}, {"pool-6", typePool, "6"}, {"pool-7", typePool, "7"},
	}
	return []scenario{
		{
			file: "ceph.fires.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T08:30:00Z"), snap: squidFaults, subjects: squidSubjects,
			fire: map[string][]string{
				"ceph/cluster.data-unavailable": {"cluster"}, "ceph/cluster.objects-unfound": {"cluster"}, "ceph/cluster.data-damaged": {"cluster"},
				"ceph/cluster.client-io-paused": {"cluster"}, "ceph/cluster.flag-left-set": {"cluster/noout"}, "ceph/cluster.recovery-blocked": {"cluster"},
				"ceph/cluster.health-error": {"cluster/FUTURE_CHECK"}, "ceph/cluster.health-warning": {"cluster/MON_DOWN"}, "ceph/cluster.upmap-leftover": {"cluster"},
				"ceph/host.down": {"host00"}, "ceph/osd.down": {"osd.0", "osd.14"}, "ceph/osd.full": {"osd.12"}, "ceph/osd.nearfull": {"osd.13"},
				"ceph/pool.one-copy": {"pool-1"}, "ceph/pool.min-size-one": {"pool-6"}, "ceph/pool.full": {"pool-3"}, "ceph/pool.nearfull": {"pool-4"},
			},
			messages: map[string]string{
				"ceph/osd.down osd.0":                            "osd.0 on host host00 is down (first seen by this connection at 2026-12-27T08:30:00Z). noout is set: Ceph does not rebuild its data on other OSDs. Every OSD of host host00 is down.",
				"ceph/host.down host00":                          "All 6 OSDs of host host00 are down (first seen by this connection at 2026-12-27T08:30:00Z). noout is set: Ceph does not rebuild their data on other OSDs.",
				"ceph/cluster.flag-left-set cluster/noout":       "The noout flag is set (since 2026-12-27T08:39:00Z).",
				"ceph/cluster.health-error cluster/FUTURE_CHECK": "A check of a later release (FUTURE_CHECK).",
				"ceph/cluster.client-io-paused cluster":          "No client reads and writes are served: the pauserd and pausewr flags are set.",
				"ceph/pool.full pool-3":                          "Pool rep_rack_npow2 takes no writes: it has reached its quota.",
			},
		},
		{
			// The same cluster a few minutes after the faults began: what waits does not fire yet.
			file: "ceph.waits.yaml", now: at("2026-12-27T08:53:00Z"), seen: at("2026-12-27T08:52:40Z"), snap: squidFaults,
			subjects: []subject{{"cluster", typeCluster, fixturesFSID}, {"host00", typeHost, "host00"}, {"osd.0", typeOSD, "osd.0"}, {"osd.14", typeOSD, "osd.14"}},
			fire:     map[string][]string{},
		},
		{
			file: "ceph.clears.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T08:30:00Z"), snap: largeHealthy,
			subjects: []subject{
				{"cluster", typeCluster, cephcmdtest.LargeFSID}, {"host0_0", typeHost, "host0_0"}, {"host9_4", typeHost, "host9_4"},
				{"osd.3", typeOSD, "osd.3"}, {"osd.999", typeOSD, "osd.999"}, {"pool-1", typePool, "1"},
			},
			fire: map[string][]string{},
		},
		{
			file: "ceph.one-host.yaml", now: at("2026-12-28T20:00:00Z"), seen: at("2026-12-28T16:00:00Z"),
			snap:     func(t *testing.T) *cluster.Snapshot { s, _ := oneHost(t); return s },
			subjects: []subject{{"cluster", typeCluster, ""}, {"host-1", typeHost, "host-1"}},
			fire:     map[string][]string{"ceph/cluster.one-host": {"cluster"}, "ceph/cluster.cannot-place": {"cluster"}},
		},
		{
			file: "ceph.single-point.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T08:30:00Z"), snap: squidSettled,
			subjects: []subject{{"host00", typeHost, "host00"}, {"host21", typeHost, "host21"}},
			fire:     map[string][]string{"ceph/host.single-point": {"host21"}},
			messages: map[string]string{"ceph/host.single-point host21": "Pools rep_ssd lose data if the disks of host host21 are lost."},
		},
		{
			// A recovery that is stuck: degraded data for three hours by the log, every OSD up, nothing in the way.
			file: "ceph.redundancy.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T10:00:00Z"), snap: squidStuck,
			subjects: []subject{{"cluster", typeCluster, fixturesFSID}},
			fire:     map[string][]string{"ceph/cluster.redundancy-reduced": {"cluster"}},
			messages: map[string]string{"ceph/cluster.redundancy-reduced cluster": "Degraded data redundancy: 12/169004 objects degraded (0.007%), 3 pgs degraded, with every OSD up (since 2026-12-27T08:41:07Z). This connection has not seen the count of degraded objects fall."},
		},
		{
			// An OSD that waits for a new disk, down and out since the morning: it no longer explains degraded data.
			file: "ceph.redundancy-out.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T10:00:00Z"), snap: squidOut("2026-12-27T09:00:00.000000+0000"),
			subjects: []subject{{"cluster", typeCluster, fixturesFSID}},
			fire:     map[string][]string{"ceph/cluster.redundancy-reduced": {"cluster"}},
			messages: map[string]string{"ceph/cluster.redundancy-reduced cluster": "Degraded data redundancy: 12/169004 objects degraded (0.007%), 3 pgs degraded, with every OSD up or out since 2026-12-27T09:10:00Z (since 2026-12-27T08:41:07Z). This connection has not seen the count of degraded objects fall."},
		},
		{
			// Marked out twenty minutes ago (down for thirty): Ceph is rebuilding its data, the check waits.
			file: "ceph.redundancy-rebuilds.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T10:00:00Z"), snap: squidOut("2026-12-27T11:30:00.000000+0000"),
			subjects: []subject{{"cluster", typeCluster, fixturesFSID}},
		},
		{
			// The settled cluster with every risk of the design accepted: the checks of the design clear.
			file: "ceph.accepted.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T08:30:00Z"), snap: squidSettled, acceptAll: true,
			subjects: []subject{{"cluster", typeCluster, fixturesFSID}, {"host00", typeHost, "host00"}, {"host21", typeHost, "host21"}, {"pool-6", typePool, "6"}},
		},
		{
			// Every fault of ceph.fires.yaml with every risk of the design accepted: each fault fires as it does there, and
			// only the risks of the design (a pool of one copy, min_size 1, leftover exceptions) clear.
			file: "ceph.accepted-faults.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T08:30:00Z"), snap: squidFaults, subjects: squidSubjects, acceptAll: true,
			fire: map[string][]string{
				"ceph/cluster.data-unavailable": {"cluster"}, "ceph/cluster.objects-unfound": {"cluster"}, "ceph/cluster.data-damaged": {"cluster"},
				"ceph/cluster.client-io-paused": {"cluster"}, "ceph/cluster.flag-left-set": {"cluster/noout"}, "ceph/cluster.recovery-blocked": {"cluster"},
				"ceph/cluster.health-error": {"cluster/FUTURE_CHECK"}, "ceph/cluster.health-warning": {"cluster/MON_DOWN"},
				"ceph/host.down": {"host00"}, "ceph/osd.down": {"osd.0", "osd.14"}, "ceph/osd.full": {"osd.12"}, "ceph/osd.nearfull": {"osd.13"},
				"ceph/pool.full": {"pool-3"}, "ceph/pool.nearfull": {"pool-4"},
			},
			messages: map[string]string{
				"ceph/osd.down osd.0":                   "osd.0 on host host00 is down (first seen by this connection at 2026-12-27T08:30:00Z). noout is set: Ceph does not rebuild its data on other OSDs. Every OSD of host host00 is down.",
				"ceph/host.down host00":                 "All 6 OSDs of host host00 are down (first seen by this connection at 2026-12-27T08:30:00Z). noout is set: Ceph does not rebuild their data on other OSDs.",
				"ceph/cluster.client-io-paused cluster": "No client reads and writes are served: the pauserd and pausewr flags are set.",
				"ceph/pool.full pool-3":                 "Pool rep_rack_npow2 takes no writes: it has reached its quota.",
			},
		},
		{
			file: "ceph.unknown.yaml", now: at("2026-12-27T12:00:00Z"), seen: at("2026-12-27T08:30:00Z"),
			snap: func(t *testing.T) *cluster.Snapshot { return lost(squidFaults(t)) }, subjects: squidSubjects, unknown: true,
		},
	}
}

// fixtureOf builds the fixture of a scenario, and the subjects' facts by id.
func fixtureOf(t *testing.T, pack check.Pack, sc scenario) []byte {
	t.Helper()
	snap := sc.snap(t)
	design := analysis.DesignOf(context.Background(), snap)
	problems := analysis.ProblemsOf(context.Background(), snap, design)
	if sc.acceptAll {
		risks := design.Risks(snap)
		problems = analysis.AcceptedProblems(problems, risks, analysis.JudgeAccepted(snap, risks, acceptEverything(t, snap, design.Survival, risks)))
	}
	type subjectOut struct {
		ID       string         `yaml:"id"`
		Type     string         `yaml:"type"`
		Provider string         `yaml:"provider"`
		Address  map[string]any `yaml:"address"`
		Facts    map[string]any `yaml:"facts"`
	}
	type expectOut struct {
		Subject string `yaml:"subject"`
		Check   string `yaml:"check"`
		Part    string `yaml:"part,omitempty"`
		Outcome string `yaml:"outcome"`
		Message string `yaml:"message,omitempty"`
	}
	var subjects []subjectOut
	factsBy := map[string]map[string]any{}
	for _, s := range sc.subjects {
		k, _ := kindByType(s.typ)
		var entries []entry
		var err error
		if s.typ == typeCluster {
			entries, err = buildCluster(snap, nil)
		} else {
			entries, err = k.build(snap)
		}
		if err != nil {
			t.Fatal(err)
		}
		entries = withFacts(s.typ, entries, problems)
		id := s.record
		if s.typ == typeCluster {
			id = snap.FSID
		}
		i := slices.IndexFunc(entries, func(e entry) bool { return e.ID == id })
		if i < 0 {
			t.Fatalf("%s: no record %s of %s", sc.file, id, s.typ)
		}
		facts := map[string]any{}
		if entries[i].FactsRaw != nil {
			if err := json.Unmarshal(entries[i].FactsRaw, &facts); err != nil {
				t.Fatal(err)
			}
		}
		normalizeSeen(facts, sc.seen)
		factsBy[s.id] = facts
		subjects = append(subjects, subjectOut{ID: s.id, Type: s.typ, Provider: providerID, Address: map[string]any{"id": id, "scope": map[string]any{}}, Facts: facts})
	}
	var expect []expectOut
	for _, c := range pack.Checks {
		if !names(c, "fixtures/"+sc.file) {
			continue
		}
		for _, s := range sc.subjects {
			if c.Target.Type != s.typ {
				continue
			}
			parts := []string{""}
			if c.Each != nil && !sc.unknown {
				parts = partsOf(c, factsBy[s.id])
			}
			for _, part := range parts {
				key := s.id
				if part != "" {
					key += "/" + part
				}
				outcome := "clear"
				switch {
				case sc.unknown:
					outcome = "unknown"
				case slices.Contains(sc.fire[c.ID], key):
					outcome = "fire"
				}
				expect = append(expect, expectOut{Subject: s.id, Check: c.ID, Part: part, Outcome: outcome, Message: sc.messages[c.ID+" "+key]})
			}
		}
	}
	types := []map[string]any{}
	for _, typ := range []string{typeCluster, typeHost, typeOSD, typePool} {
		k, _ := kindByType(typ)
		types = append(types, map[string]any{
			"type": typ, "displayName": k.display, "identityDimensions": []any{}, "queryDimensions": []any{}, "representations": []any{},
			"capabilities": []any{}, "acquireOnConnect": false,
			"environment": []any{map[string]any{"scheme": "ceph.fsid.v1", "id": snap.FSID, "strength": "strong"}}, "facts": factFields[typ],
		})
	}
	var buf bytes.Buffer
	buf.WriteString("# Made by TestChecks of pkg/plugin from the records of a fixture cluster: do not edit, run it with -update.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(map[string]any{"types": types, "now": sc.now.Format(time.RFC3339), "subjects": subjects, "expect": expect}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// names says that the check names the fixture.
func names(c check.Check, file string) bool {
	if c.Tests == nil {
		return false
	}
	return slices.Contains(c.Tests.Fires, file) || slices.Contains(c.Tests.Clears, file) || slices.Contains(c.Tests.Unknown, file)
}

// partsOf are the elements of the list that a check with each judges, as the plugin's facts give them.
func partsOf(c check.Check, facts map[string]any) []string {
	var parts []string
	switch c.ID {
	case "ceph/cluster.flag-left-set":
		parts = asList(facts["flagsSet"])
	case "ceph/cluster.health-error", "ceph/cluster.health-warning":
		want := strings.TrimPrefix(c.ID, "ceph/cluster.health-")
		severity, _ := facts["healthSeverity"].(map[string]any)
		for _, code := range asList(facts["healthOther"]) {
			if severity[code] == want {
				parts = append(parts, code)
			}
		}
	}
	return parts
}

func asList(v any) []string {
	var out []string
	l, _ := v.([]any)
	for _, x := range l {
		out = append(out, x.(string))
	}
	return out
}

// normalizeSeen gives every time that this connection first saw something the time of the scenario.
func normalizeSeen(facts map[string]any, seen time.Time) {
	for name, v := range facts {
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		for k := range m {
			if k == "seen" || name == "flagSeen" || name == "healthSeen" {
				m[k] = seen.Format(time.RFC3339)
			}
		}
	}
}

// acceptEverything accepts every risk of the design in every scope that it can be.
func acceptEverything(t *testing.T, snap *cluster.Snapshot, surv *analysis.SurvivalReport, risks []analysis.Risk) []analysis.Acceptance {
	t.Helper()
	var out []analysis.Acceptance
	for _, r := range risks {
		for _, scope := range []string{analysis.ScopeRisk, analysis.ScopeRule, analysis.ScopeAll} {
			if a, err := analysis.NewAcceptance(snap, surv, risks, r.ID, scope, "", at("2026-12-27T09:00:00Z")); err == nil {
				out = append(out, a)
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no risk to accept")
	}
	return out
}

func TestChecks(t *testing.T) {
	pack := loadPack(t)
	for _, sc := range scenarios() {
		got := fixtureOf(t, pack, sc)
		path := filepath.Join(checksDir, "fixtures", sc.file)
		if *update {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Errorf("%s differs from what the plugin makes now: run go test ./pkg/plugin -run TestChecks -update", path)
		}
	}
	checktest.Run(t, []check.Pack{pack}, checksDir)
}

// Every next action of pkg/analysis is a check's, or named with why no check judges it; and every check that it names
// is in the pack.
func TestEveryActionIsACheckOrLeftOut(t *testing.T) {
	pack := loadPack(t)
	ids := map[string]bool{}
	for _, c := range pack.Checks {
		ids[c.ID] = true
	}
	src, err := os.ReadFile("../analysis/actions.go")
	if err != nil {
		t.Fatal(err)
	}
	codes := regexp.MustCompile(`"([A-Z][A-Z0-9_]{3,})[":]`).FindAllStringSubmatch(string(src), -1)
	if len(codes) < 30 {
		t.Fatalf("read %d ids of actions.go", len(codes))
	}
	for _, m := range codes {
		for _, severity := range []string{"error", "warning"} {
			got := analysis.CheckOf(m[1], severity)
			if !strings.HasPrefix(got, "- ") && !ids[got] {
				t.Errorf("%s: %q is neither a check of the pack nor left out with a reason", m[1], got)
			}
		}
	}
	for _, code := range analysis.Covered {
		if _, ok := analysis.ActionChecks[code]; !ok {
			t.Errorf("%s: a check judges it, but the list does not say which", code)
		}
	}
}

// flag-left-set offers Clear the flag as an action only for the six flags that the plugin changes; for the others the
// fix is not bound and only the manual steps remain.
func TestClearFlagIsBoundOnlyForTheSixFlags(t *testing.T) {
	lib, issues := eval.Compile(providerID, loadPack(t))
	if len(issues) != 0 {
		t.Fatalf("%v", issues)
	}
	var c *eval.Check
	for _, x := range lib.Checks() {
		if x.Data().ID == "ceph/cluster.flag-left-set" {
			c = x
		}
	}
	if c == nil {
		t.Fatal("no flag-left-set")
	}
	var typ resource.ResourceType
	for _, k := range kinds {
		if k.typ == typeCluster {
			typ = k.resourceType("6d8c3a1e-0000-4000-8000-000000000000")
		}
	}
	facts, err := eval.NewFacts(typ)
	if err != nil {
		t.Fatal(err)
	}
	program, issues := c.Program(eval.Env{Facts: facts})
	if program == nil || len(issues) != 0 {
		t.Fatalf("%v", issues)
	}
	params, err := c.BindParams(nil)
	if err != nil {
		t.Fatal(err)
	}
	flags := append(slices.Clone(flagNames), "noin", "nodown", "noup", "nosnaptrim", "noautoscale")
	since := map[string]string{}
	for _, f := range flags {
		since[f] = "2026-01-01T00:00:00Z"
	}
	read := factMap{"flagsSet": resource.StringsFact(flags), "flagSince": resource.StringMapFact(since), "flagSeen": resource.StringMapFact(map[string]string{})}
	e := eval.NewEvaluator(nil)
	for _, f := range flags {
		e.Reset(eval.Subject{Source: "cluster", Facts: read})
		offer, err := e.Offer(context.Background(), program, eval.Request{Params: params, Now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}, &resource.Part{Kind: c.Data().Each.PartKind(), Name: f})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(offer.Calls, func(call eval.FixCall) bool { return call.ID == "clear-flag" })
		if i < 0 {
			t.Fatalf("%s: no clear-flag in %+v", f, offer)
		}
		bound := offer.Calls[i].Reason == ""
		if bound != slices.Contains(flagNames, f) {
			t.Errorf("%s: bound %v (%s %s)", f, bound, offer.Calls[i].Params, offer.Calls[i].Reason)
		}
		if bound && string(offer.Calls[i].Params) != `{"flag":"`+f+`"}` {
			t.Errorf("%s: params %s", f, offer.Calls[i].Params)
		}
	}
}

// factMap is a subject's facts.
type factMap map[string]resource.FactValue

func (f factMap) Lookup(name string) (resource.FactValue, bool) {
	v, ok := f[name]
	return v, ok
}
