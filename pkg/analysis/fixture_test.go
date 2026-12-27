package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

const fixtureFSID = "d6b2b6a4-5f3c-4c8e-9a51-2f0c1e7b9a10"

func fixtureSnapshot(t testing.TB, rel string) *cluster.Snapshot {
	t.Helper()
	r, err := cephcmdtest.NewRunner(filepath.Join("..", "cephcmd", "testdata", "fixtures", rel))
	if err != nil {
		t.Fatal(err)
	}
	return snapshotOf(t, r, fixtureFSID)
}

func TestFixtureAnalysis(t *testing.T) {
	for _, rel := range []string{"reef", "squid", "tentacle"} {
		t.Run(rel, func(t *testing.T) {
			snap := fixtureSnapshot(t, rel)
			rep, err := Analyze(context.Background(), snap, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if rep.Check.Reliability != Verified || rep.Check.Differ != 0 || rep.Check.Compared != 900 {
				t.Fatalf("check %+v", rep.Check)
			}
			// EC pools of the fixture use the default 2+2 profile with size 6:
			// the engine refuses to guess k, and says so per grouping.
			for _, p := range rep.Survival.Pools {
				if p.Type != "erasure" {
					continue
				}
				for _, pr := range p.Protections {
					if pr.Err == "" {
						t.Errorf("%s: EC pool with inconsistent profile not refused", p.Name)
					}
				}
			}
			causes := map[string]PGCause{}
			for _, c := range rep.PGs.Causes {
				causes[c.Cause] = c
			}
			if causes[CauseBelowMinSize].Count != 8 || causes[CauseOSDDown].Count == 0 || causes[CauseMaintenance].Count != 1 {
				t.Errorf("causes %+v", rep.PGs.Causes)
			}
			if !slices.Contains(causes[CauseOSDDown].OSDs, 3) || !slices.Contains(causes[CauseOSDDown].OSDs, 14) {
				t.Errorf("down OSDs not named: %+v", causes[CauseOSDDown])
			}
			var near *OSDFinding
			for i, f := range rep.Balance.Findings {
				if f.OSD == 13 {
					near = &rep.Balance.Findings[i]
				}
			}
			if near == nil || near.Kind != FindingBackfillFull && near.Kind != FindingNearFull {
				t.Fatalf("osd.13 not found as near full: %+v", rep.Balance.Findings)
			}
			if rep.Actions[0].Muted || rep.Actions[len(rep.Actions)-1].ID != "RECENT_CRASH" || !rep.Actions[len(rep.Actions)-1].Muted {
				t.Errorf("muted check not last: %v", rep.Actions)
			}
			ids := map[string]Action{}
			for _, a := range rep.Actions {
				ids[a.ID] = a
			}
			if a := ids["OSD_DOWN"]; !slices.Contains(a.Subjects, "osd.3") || !slices.Contains(a.Subjects, "host:host00") {
				t.Errorf("OSD_DOWN subjects %v", a.Subjects)
			}
			if a := ids["OSDMAP_FLAGS"]; !slices.Contains(a.Commands, "ceph osd unset noout") {
				t.Errorf("flags commands %v", a.Commands)
			}
			ex, err := ExplainOSD(context.Background(), snap, rep, 3)
			if err != nil {
				t.Fatal(err)
			}
			if ex.State != "down, in, cluster flag noout" || !slices.Equal(ex.Location, []string{"shelf001", "host00", "rack0", "room0", "default"}) || len(ex.Actions) == 0 {
				t.Errorf("explain osd.3: %+v", ex)
			}
			if _, err := ExplainOSD(context.Background(), snap, nil, 999); err == nil {
				t.Error("unknown OSD explained")
			}
			b, err := json.Marshal(rep)
			if err != nil {
				t.Fatal(err)
			}
			if len(b) > 1<<20 {
				t.Errorf("report of %d bytes is not bounded", len(b))
			}
		})
	}
}

func TestAnalysisWithoutPGs(t *testing.T) {
	r, err := cephcmdtest.NewRunner(filepath.Join("..", "cephcmd", "testdata", "fixtures", "squid"))
	if err != nil {
		t.Fatal(err)
	}
	r.Set("pg_dump_pgs_brief.json", []byte("{"))
	snap := snapshotOf(t, r, fixtureFSID)
	rep, err := Analyze(context.Background(), snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Check.Reliability != Unverified || rep.PGs.Source != "status" || rep.PGs.Total != 165 {
		t.Fatalf("check %+v pgs %+v", rep.Check, rep.PGs)
	}
	if rep.Survival.Pools[0].Reliability != Unverified {
		t.Fatal("prediction not marked unverified")
	}
}

// TestScale1000 runs the whole data path on 1,000 OSDs and 32,768 PGs and
// reports time and memory.
func TestScale1000(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	r, err := cephcmdtest.NewLargeRunner(filepath.Join("..", "placement", "testdata", "vectors", "osdmaps"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: cephcmdtest.LargeFSID})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	read := time.Since(start)
	start = time.Now()
	rep, err := Analyze(context.Background(), snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	analyze := time.Since(start)
	start = time.Now()
	if _, err := c.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	again := time.Since(start)
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(c)
	runtime.KeepAlive(snap)
	runtime.KeepAlive(rep)
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("1000 OSDs, %d PGs: first snapshot %v, analysis %v, unchanged refresh %v, retained heap %.1f MiB, total allocated %.1f MiB",
		rep.Check.Compared, read, analyze, again, float64(retained)/(1<<20), float64(after.TotalAlloc-before.TotalAlloc)/(1<<20))
	if rep.Check.Reliability != Verified || rep.Check.Compared != 32768 {
		t.Fatalf("check %+v", rep.Check)
	}
	if len(snap.OSDs) != 1000 || snap.Parts[cluster.PartPGs].State != cluster.StateOK {
		t.Fatalf("osds %d pgs %+v", len(snap.OSDs), snap.Parts[cluster.PartPGs])
	}
	if p := rep.Capacity.Pools[0]; p.UsableAfterLoss == nil || p.LostHost == "" {
		t.Fatalf("capacity %+v", p)
	}
	// Bounds with a wide margin for slow machines and the race detector.
	if read > 20*time.Second || analyze > 60*time.Second {
		t.Fatalf("too slow: read %v, analysis %v", read, analyze)
	}
	if retained > 512<<20 {
		t.Fatalf("retained %d MiB", retained>>20)
	}
}

// TestStaleDataIsNeverVerified: after the connection is lost, every answer
// says how old its data is, and no prediction is verified.
func TestStaleDataIsNeverVerified(t *testing.T) {
	r, err := cephcmdtest.NewRunner(filepath.Join("..", "cephcmd", "testdata", "fixtures", "squid"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: fixtureFSID})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Analyze(context.Background(), fresh, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Check.Reliability != Verified || rep.Data.Stale || rep.Survival.Data.Stale {
		t.Fatalf("fresh: %+v %+v", rep.Check, rep.Data)
	}
	r.Hook = func(context.Context, cephcmd.Spec, []string, int) (cephcmd.Output, error, bool) {
		return cephcmd.Output{}, fmt.Errorf("ssh: %w", cephcmd.ErrTransport), true
	}
	lost, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rep, err = Analyze(context.Background(), lost, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Check.Reliability != Unverified || rep.Check.Reason != "the OSD map is not current: the connection to the hosts of the cluster is lost" {
		t.Errorf("check %+v", rep.Check)
	}
	for _, p := range rep.Survival.Pools {
		if p.Reliability == Verified {
			t.Errorf("pool %s verified from stale data", p.Name)
		}
	}
	for what, d := range map[string]cluster.Freshness{"report": rep.Data, "survival": rep.Survival.Data, "capacity": rep.Capacity.Data} {
		if !d.Stale || d.Connection.State != cluster.ConnLost || d.OldestAt == nil || d.OldestAt.After(fresh.Parts[cluster.PartOSDMap].DataAt) {
			t.Errorf("%s data %+v", what, d)
		}
	}
	loc, err := LocatePG(context.Background(), lost, rep.Check, "1.0")
	if err != nil {
		t.Fatal(err)
	}
	if !loc.Data.Stale || loc.Reliability == Verified {
		t.Errorf("location %+v", loc)
	}
}

// TestWordsWithoutData: while the OSD map is not read and no manager is
// active, the texts say so in words and count nothing that was not read.
func TestWordsWithoutData(t *testing.T) {
	snap := *fixtureSnapshot(t, "squid")
	snap.Parts = maps.Clone(snap.Parts)
	snap.Parts[cluster.PartOSDMap] = cluster.Status{State: cluster.StatePending}
	snap.Parts[cluster.PartPGs] = cluster.Status{State: cluster.StatePending, Cause: cluster.CauseNoManager}
	snap.OSDs, snap.Pools, snap.Hosts = nil, nil, nil
	check, err := CheckPlacement(context.Background(), &snap)
	if err != nil {
		t.Fatal(err)
	}
	if check.Reason != "the OSD map was not read yet" {
		t.Errorf("reason %q", check.Reason)
	}
	snap.Parts[cluster.PartOSDMap] = fixtureSnapshot(t, "squid").Parts[cluster.PartOSDMap]
	if check, _ = CheckPlacement(context.Background(), &snap); check.Reason != "the placement groups cannot be read now: no manager is active" {
		t.Errorf("reason %q", check.Reason)
	}
	snap.Parts[cluster.PartOSDMap] = cluster.Status{State: cluster.StatePending}
	rep, err := Analyze(context.Background(), &snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range rep.Actions {
		if a.ID == "OSD_DOWN" {
			found = true
			if strings.HasPrefix(a.Reason, "0 ") {
				t.Errorf("OSD_DOWN without an OSD map: %q", a.Reason)
			}
		}
	}
	if !found {
		t.Error("no OSD_DOWN action")
	}
}

// TestNoSuchNeedsTheOSDMap: "no such OSD or pool" is said only when the OSD
// map was read; else the answer is the state of that part.
func TestNoSuchNeedsTheOSDMap(t *testing.T) {
	snap := *fixtureSnapshot(t, "squid")
	snap.Parts = maps.Clone(snap.Parts)
	for _, st := range []cluster.Status{{State: cluster.StatePending}, {State: cluster.StateDenied, Cause: cluster.CauseDenied}} {
		snap.Parts[cluster.PartOSDMap] = st
		snap.OSDs, snap.Pools = nil, nil
		var unread *UnreadError
		if _, err := ExplainOSD(context.Background(), &snap, nil, 3); !errors.As(err, &unread) || unread.Part != cluster.PartOSDMap || unread.Status.State != st.State {
			t.Errorf("%s: explain: %v", st.State, err)
		}
		if _, err := PlacePool(context.Background(), &snap, nil, "rbd", -1); !errors.As(err, &unread) {
			t.Errorf("%s: pool placement: %v", st.State, err)
		}
		if err := NeedOSDMap(&snap); !errors.As(err, &unread) {
			t.Errorf("%s: need: %v", st.State, err)
		}
	}
}

// TestLiveTentacleAnalysis: on the answers of a real Tentacle cluster the
// engine agrees with every PG, and every pool is computed.
func TestLiveTentacleAnalysis(t *testing.T) {
	snap := fixtureSnapshot(t, "tentacle-live")
	rep, err := Analyze(context.Background(), snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Check.Reliability != Verified || rep.Check.Differ != 0 || rep.Check.Compared == 0 {
		t.Fatalf("check %+v", rep.Check)
	}
	for _, p := range rep.Survival.Pools {
		for _, pr := range p.Protections {
			if pr.Err != "" {
				t.Errorf("pool %s, level %s: %s", p.Name, pr.Name, pr.Err)
			}
		}
	}
	host := snap.Hosts[0].Name
	loss := simulate(t, snap, LossRequest{Mode: LossPermanent, Buckets: []string{host}})
	for _, p := range loss.Pools {
		if p.Err != "" {
			t.Errorf("loss of %s, pool %s: %s", host, p.Name, p.Err)
		}
	}
	t.Logf("verdict of losing %s: %s; mark out %+v", host, loss.Verdict, loss.Recovery.MarkOut)
}
