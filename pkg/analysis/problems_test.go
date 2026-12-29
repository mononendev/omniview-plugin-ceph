package analysis

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// raiseIn sets the health checks that status raises, and the cluster flags.
func raiseIn(t *testing.T, r *cephcmdtest.Runner, flags []string, codes ...string) {
	t.Helper()
	var st map[string]any
	if err := json.Unmarshal(r.File("status.json"), &st); err != nil {
		t.Fatal(err)
	}
	checks := map[string]any{}
	for _, code := range codes {
		checks[code] = map[string]any{"severity": "HEALTH_WARN", "summary": map[string]any{"message": code + " says so", "count": 1}, "muted": false}
	}
	st["health"] = map[string]any{"status": "HEALTH_WARN", "checks": checks, "mutes": []any{}}
	r.Set("status.json", mustJSON(st))
	if flags != nil {
		var dump map[string]any
		if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
			t.Fatal(err)
		}
		dump["flags_set"] = flags
		r.Set("osd_dump.json", mustJSON(dump))
	}
}

// problemsOf are the facts of the checks of a fresh snapshot of r.
func problemsOf(t *testing.T, r *cephcmdtest.Runner) *Problems {
	t.Helper()
	snap := snapshotOf(t, r, designFSID)
	return ProblemsOf(context.Background(), snap, DesignOf(context.Background(), snap))
}

// Every health check that Ceph raises is reported by a check (CephReader, checks round 1): a covered code by the check
// that judges it, or, when that check finds nothing that explains it, by cluster.health-error or health-warning. Each
// covered code is raised alone on a healthy cluster, where no check of the plugin finds its cause.
func TestNoRaisedCodeIsSilent(t *testing.T) {
	t.Parallel()
	// The checks that judge a code by Ceph's word alone: raised is enough.
	byWord := map[string]string{"PG_AVAILABILITY": "pgsInactive", "OBJECT_UNFOUND": "objectsUnfound", "OSD_SCRUB_ERRORS": "dataDamaged",
		"PG_DAMAGED": "dataDamaged", "PG_DEGRADED": "redundancyReduced"}
	codes := append(slices.Clone(Covered), "OSD_HOST_DOWN", "OSD_RACK_DOWN")
	for _, code := range codes {
		if code == "OBJECT_MISPLACED" {
			continue // a normal rebalance: left out on purpose
		}
		r := buildCluster(t, designCase(), designPools(), designRules())
		raiseIn(t, r, nil, code)
		p := problemsOf(t, r)
		listed := slices.Contains(p.Cluster["healthOther"].List, code)
		fact := byWord[code]
		switch {
		case fact != "" && (listed || p.Cluster[fact].Map["state"] == StateOK):
			t.Errorf("%s: listed %v, %s %v", code, listed, fact, p.Cluster[fact].Map)
		case fact == "" && !listed:
			t.Errorf("%s: raised with no cause the plugin sees, and not listed: %v", code, p.Cluster["healthOther"].List)
		}
	}
	// A flag that no check judges keeps OSDMAP_FLAGS listed; noout alone is flag-left-set's.
	for _, c := range []struct {
		flags  []string
		listed bool
	}{{[]string{"noout"}, false}, {[]string{"noout", "notieragent"}, true}, {[]string{"full"}, true}, {[]string{"pausewr"}, false}} {
		r := buildCluster(t, designCase(), designPools(), designRules())
		raiseIn(t, r, c.flags, "OSDMAP_FLAGS")
		if p := problemsOf(t, r); slices.Contains(p.Cluster["healthOther"].List, "OSDMAP_FLAGS") != c.listed {
			t.Errorf("flags %v: %v", c.flags, p.Cluster["healthOther"].List)
		}
	}
	// A cause the plugin sees: the code is its check's, not listed.
	r := buildCluster(t, designCase(), designPools(), designRules())
	raiseIn(t, r, nil, "OSD_DOWN", "POOL_NO_REDUNDANCY")
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	dump["osds"].([]any)[0].(map[string]any)["up"] = 0
	dump["pools"].([]any)[0].(map[string]any)["size"] = 1
	r.Set("osd_dump.json", mustJSON(dump))
	if p := problemsOf(t, r); len(p.Cluster["healthOther"].List) != 0 {
		t.Errorf("explained codes listed: %v", p.Cluster["healthOther"].List)
	}
}

// Past 64 codes, the last entry says how many more are raised, with the worst severity of them.
func TestManyCodesSayHowManyMore(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	var codes []string
	for i := range 70 {
		codes = append(codes, "CODE_"+string(rune('A'+i/26))+string(rune('A'+i%26)))
	}
	raiseIn(t, r, nil, codes...)
	p := problemsOf(t, r)
	list := p.Cluster["healthOther"].List
	if len(list) != 64 || list[63] != "MORE" || p.Cluster["healthText"].Map["MORE"][:2] != "7 " ||
		p.Cluster["healthSeen"].Map["MORE"] == "" && p.Cluster["healthSince"].Map["MORE"] == "" {
		t.Fatalf("%d codes: %v, %q", len(list), list[60:], p.Cluster["healthText"].Map["MORE"])
	}
}

// PG_DEGRADED with every OSD up and nothing that explains it is redundancy reduced: its own fault, dated, with the
// last progress this connection saw. A down OSD, a full OSD in the way or a rule that cannot place explains it.
func TestRedundancyReducedIsExplainedOrAFault(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	raiseIn(t, r, nil, "PG_DEGRADED")
	snap := snapshotOf(t, r, designFSID)
	fell := snap.Time.Add(-20 * time.Minute).UTC().Truncate(time.Second)
	snap.Times.DegradedFell = &fell
	red := ProblemsOf(context.Background(), snap, nil).Cluster["redundancyReduced"].Map
	if _, ok := red["downOut"]; ok {
		t.Fatalf("all up: %v", red)
	}
	if red["state"] != stateFault || red["message"] != "PG_DEGRADED says so" || red["seen"] == "" || red["progress"] != stamp(fell) {
		t.Fatalf("all up: %v", red)
	}
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	dump["osds"].([]any)[3].(map[string]any)["up"] = 0
	r.Set("osd_dump.json", mustJSON(dump))
	if red := problemsOf(t, r).Cluster["redundancyReduced"].Map; red["state"] != "explained" || red["by"] != "osd.down" {
		t.Fatalf("an OSD down and in: %v", red)
	}
	// Down and out: Ceph rebuilds its data elsewhere. It explains the degraded data only for a while after Ceph marked it
	// out (about mon_osd_down_out_interval after it went down), then the check judges by itself (CephReader, checks
	// round 1: an OSD that waits weeks for a disk must not hide a recovery that is stuck).
	dump["osds"].([]any)[3].(map[string]any)["in"] = 0
	r.Set("osd_dump.json", mustJSON(dump))
	snap = snapshotOf(t, r, designFSID)
	downAt := snap.Time.Add(-3 * time.Hour).UTC().Truncate(time.Second)
	for i := range snap.OSDs {
		if !snap.OSDs[i].Up {
			snap.OSDs[i].DownSince = &downAt
		}
	}
	red = ProblemsOf(context.Background(), snap, nil).Cluster["redundancyReduced"].Map
	if red["state"] != stateFault || red["downOut"] != stamp(downAt.Add(10*time.Minute)) {
		t.Fatalf("an OSD down and out: %v", red)
	}
}

// The facts of OSDs, hosts and pools stay while the OSD map is behind only because Ceph reports a newer epoch and
// nothing changed that matters (CephReader, checks round 1); an OSD that goes down makes them unknown until the map is
// read again.
func TestFactsOfASettledOSDMap(t *testing.T) {
	t.Parallel()
	for _, down := range []bool{false, true} {
		r, err := cephcmdtest.NewRunner(filepath.Join("..", "cephcmd", "testdata", "fixtures", "squid"))
		if err != nil {
			t.Fatal(err)
		}
		c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: fixtureFSID})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Snapshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		// A new epoch in status; the OSD map is read again only after the change floor.
		var st map[string]any
		if err := json.Unmarshal(r.File("status.json"), &st); err != nil {
			t.Fatal(err)
		}
		m := st["osdmap"].(map[string]any)
		m["epoch"] = m["epoch"].(float64) + 1
		if down {
			m["num_up_osds"], m["osd_up_since"] = m["num_up_osds"].(float64)-1, m["osd_up_since"].(float64)+60
		}
		r.Set("status.json", mustJSON(st))
		snap, err := c.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
		if st := snap.Part(cluster.PartOSDMap); st.State != cluster.StateStale || st.Cause != cluster.CauseChanged {
			t.Fatalf("the OSD map is %+v", st)
		}
		p := ProblemsOf(context.Background(), snap, nil)
		if got := len(p.OSDs) > 0 && len(p.Hosts) > 0 && len(p.Pools) > 0; got == down {
			t.Errorf("an OSD down since %v: %d OSDs, %d hosts, %d pools have facts", down, len(p.OSDs), len(p.Hosts), len(p.Pools))
		}
	}
}

// A mute of OSDMAP_FLAGS hides the flags that a maintenance leaves, never that client I/O stops.
func TestAMuteOfTheFlagsDoesNotHidePausedIO(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	raiseIn(t, r, []string{"noout", "pausewr"}, "OSDMAP_FLAGS")
	var st map[string]any
	if err := json.Unmarshal(r.File("status.json"), &st); err != nil {
		t.Fatal(err)
	}
	st["health"].(map[string]any)["checks"].(map[string]any)["OSDMAP_FLAGS"].(map[string]any)["muted"] = true
	r.Set("status.json", mustJSON(st))
	p := problemsOf(t, r)
	if p.Cluster["ioPaused"].Map["state"] != stateFault || len(p.Cluster["flagsSet"].List) != 0 {
		t.Fatalf("paused %v, left set %v", p.Cluster["ioPaused"].Map, p.Cluster["flagsSet"].List)
	}
}

// Ceph's OSDMAP_FLAGS can name flags that the OSD map that this connection read no longer or not yet has: the health
// check follows the map. A message that names only flags that a check judges is that check's (CephChecksProof: "nobackfill
// flag(s) set" was a health warning for a minute during a repair).
func TestFlagsOfTheMessageOfOSDMAPFLAGS(t *testing.T) {
	t.Parallel()
	for message, listed := range map[string]bool{"nobackfill flag(s) set": false, "noout,nobackfill flag(s) set": false, "notieragent flag(s) set": true, "noout,full flag(s) set": true} {
		r := buildCluster(t, designCase(), designPools(), designRules())
		raiseIn(t, r, []string{}, "OSDMAP_FLAGS")
		var st map[string]any
		if err := json.Unmarshal(r.File("status.json"), &st); err != nil {
			t.Fatal(err)
		}
		st["health"].(map[string]any)["checks"].(map[string]any)["OSDMAP_FLAGS"].(map[string]any)["summary"] = map[string]any{"message": message, "count": 1}
		r.Set("status.json", mustJSON(st))
		if got := slices.Contains(problemsOf(t, r).Cluster["healthOther"].List, "OSDMAP_FLAGS"); got != listed {
			t.Errorf("%q with no flag in the map: listed %v", message, got)
		}
	}
}

// Placement groups whose primary stopped reporting because its host is down name the host (CephChecksProof: "33:
// primary OSD stopped reporting" while every OSD of the one host was down).
func TestStalePlacementGroupsNameTheDownHost(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	raiseIn(t, r, nil, "PG_AVAILABILITY")
	var dump, brief map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	for _, o := range dump["osds"].([]any) {
		if id := o.(map[string]any)["osd"].(float64); id >= 6 {
			o.(map[string]any)["up"] = 0
		}
	}
	r.Set("osd_dump.json", mustJSON(dump))
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, row := range brief["pg_stats"].([]any) {
		if pg := row.(map[string]any); pg["acting_primary"].(float64) >= 6 {
			pg["state"], n = "stale+active+clean", n+1
		}
	}
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	if n == 0 {
		t.Fatal("no placement group has its primary on hostB")
	}
	if got := problemsOf(t, r).Cluster["pgsInactive"].Map["cause"]; !strings.Contains(got, "(host hostB is down)") {
		t.Fatalf("cause %q", got)
	}
}

// A down OSD that Ceph does not mark out by itself says why, instead of saying that Ceph will (FinalProof's sandbox: osd.2
// alone on CRUSH bucket shelf2 stayed in for 15 minutes; here mon_osd_min_in_ratio).
func TestDownOSDThatCephKeepsInSaysWhy(t *testing.T) {
	t.Parallel()
	for _, outs := range [][]float64{{}, {0, 1, 2}} {
		r := buildCluster(t, designCase(), designPools(), designRules())
		var dump map[string]any
		if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
			t.Fatal(err)
		}
		for _, o := range dump["osds"].([]any) {
			m := o.(map[string]any)
			if m["osd"].(float64) == 9 {
				m["up"] = 0
			}
			if slices.Contains(outs, m["osd"].(float64)) {
				m["in"] = 0
			}
		}
		r.Set("osd_dump.json", mustJSON(dump))
		m := problemsOf(t, r).OSDs[9]["osdDown"].Map
		if m["state"] != stateFault || m["in"] != "true" {
			t.Fatalf("osd.9 %v", m)
		}
		if stays := m["staysIn"]; (len(outs) == 0) != (stays == "") || len(outs) > 0 && !strings.Contains(stays, "mon_osd_min_in_ratio") {
			t.Errorf("%d out: staysIn %q", len(outs), stays)
		}
	}
}

// Ceph's PG_AVAILABILITY is behind the placement groups for a few seconds at the end of a repair: the latest read finds
// none inactive. The fact says so, and names no cause (FinalProof: "Placement groups by cause: not known.").
func TestPGAvailabilityBehindTheReadSaysNoneInactive(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	raiseIn(t, r, nil, "PG_AVAILABILITY")
	m := problemsOf(t, r).Cluster["pgsInactive"].Map
	if m["state"] != stateFault || m["cause"] != "" || m["noneInactive"] != "current" {
		t.Fatalf("fact %v", m)
	}
}

// A PG list that is settled but older than the status that raised PG_AVAILABILITY does not prove that the health is
// behind: one of the two reads is (CephReader).
func TestPGAvailabilityWithABehindPGListSaysOneReadIsBehind(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	raiseIn(t, r, nil, "PG_AVAILABILITY")
	var st map[string]any
	if err := json.Unmarshal(r.File("status.json"), &st); err != nil {
		t.Fatal(err)
	}
	// The times of the last up and in change, which a PG list that is behind is compared by.
	st["osdmap"].(map[string]any)["osd_up_since"], st["osdmap"].(map[string]any)["osd_in_since"] = 1767000000, 1767000000
	r.Set("status.json", mustJSON(st))
	c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: designFSID})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err := c.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	m := st["osdmap"].(map[string]any)
	m["epoch"] = m["epoch"].(float64) + 1
	r.Set("status.json", mustJSON(st))
	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s := snap.Part(cluster.PartPGs); s.State == cluster.StateOK {
		t.Fatalf("the PG list is current: %+v", s)
	}
	fact := ProblemsOf(context.Background(), snap, nil).Cluster["pgsInactive"].Map
	if fact["state"] != stateFault || fact["noneInactive"] != "behind" {
		t.Fatalf("fact %v", fact)
	}
}
