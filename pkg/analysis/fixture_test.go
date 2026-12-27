package analysis

import (
	"context"
	"encoding/json"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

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
