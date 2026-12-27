package analysis

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// TestLeftoverUpmapOfARemovedOSD: the balancer moved a copy of 1.0 to osd.10, which was removed later. The entry has no
// effect. The PG sets that the cluster reports settle that; without them, everything that depends on it says so.
func TestLeftoverUpmapOfARemovedOSD(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		pgs       string // "" keeps what the cluster reports
		confirmed bool
	}{
		"confirmed": {"", true},
		"no PGs":    {"{", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := buildCluster(t, designCase(), designPools(), designRules())
			plain, err := snapshotOf(t, r, designFSID).Placement().MapPG(ctx, placement.PGID{Pool: 1})
			if err != nil {
				t.Fatal(err)
			}
			var dump map[string]any
			if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
				t.Fatal(err)
			}
			dump["max_osd"] = 12
			dump["pg_upmap_items"] = []any{map[string]any{"pgid": "1.0", "mappings": []any{map[string]any{"from": plain.Up[0], "to": 10}}}}
			r.Set("osd_dump.json", mustJSON(dump))
			if tc.pgs != "" {
				r.Set("pg_dump_pgs_brief.json", []byte(tc.pgs))
			}
			snap := snapshotOf(t, r, designFSID)
			if snap.Placement() == nil {
				t.Fatal(snap.PlacementError)
			}
			rep, err := Analyze(ctx, snap, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.confirmed != (rep.Check.Reliability == Verified) {
				t.Fatalf("check %+v", rep.Check)
			}

			osd := protectionOf(t, rep.Survival.Pools[0], "crush", "osd")
			loss := poolLoss(t, simulate(t, snap, LossRequest{Mode: LossPermanent, OSDs: []int32{5}}), "vm-hdd")
			loc, err := LocatePG(ctx, snap, rep.Check, "1.0")
			if err != nil {
				t.Fatal(err)
			}
			for what, why := range map[string]string{"survival": osd.ApproximateReason, "loss": loss.ApproximateReason} {
				if tc.confirmed != (why == "") || (!tc.confirmed && !strings.Contains(why, "osd.10")) {
					t.Errorf("%s: approximate because %q", what, why)
				}
			}
			if osd.Approximate == tc.confirmed || loss.Approximate == tc.confirmed || slices.Contains(loc.Assumed, 10) == tc.confirmed {
				t.Errorf("survival %v, loss %v, location %v", osd.Approximate, loss.Approximate, loc.Assumed)
			}
			if tc.confirmed && osd.Verdict != Survives {
				t.Errorf("survival %+v", osd)
			}

			i := slices.IndexFunc(rep.Actions, func(a Action) bool { return a.ID == "UPMAP_LEFTOVER" })
			if i < 0 {
				t.Fatalf("no action for the entry: %+v", rep.Actions)
			}
			a := rep.Actions[i]
			harmless := slices.ContainsFunc(a.Commands, func(c string) bool { return strings.HasPrefix(c, "ceph osd rm-pg-upmap-items 1.0 ") })
			if len(a.Evidence) != 1 || !strings.HasPrefix(a.Evidence[0], "pg_upmap_items of 1.0 names osd.10: has no effect") || !slices.Equal(a.Subjects, []string{"pg:1.0"}) || harmless != tc.confirmed {
				t.Errorf("action %+v", a)
			}
		})
	}
}

// TestLeftoverUpmapOfARefusedPool: when the engine cannot compute the pool of
// an entry, its effect is not known: no command removes it.
func TestLeftoverUpmapOfARefusedPool(t *testing.T) {
	ctx := context.Background()
	r := buildCluster(t, designCase(), designPools(), designRules())
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	dump["max_osd"] = 12
	// Moves a copy of 1.0 from osd.0, wherever it is, and names osd.10.
	dump["pg_upmap_items"] = []any{map[string]any{"pgid": "1.0", "mappings": []any{
		map[string]any{"from": 0, "to": 1}, map[string]any{"from": 3, "to": 10}}}}
	r.Set("osd_dump.json", mustJSON(dump))
	c, err := cluster.Open(ctx, r, cluster.Options{ExpectedFSID: designFSID, Placement: placement.Options{MaxPGsPerPool: 32}})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Analyze(ctx, snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(rep.Actions, func(a Action) bool { return a.ID == "UPMAP_LEFTOVER" })
	if i < 0 {
		t.Fatalf("no action for the entry: %+v", rep.Actions)
	}
	a := rep.Actions[i]
	if slices.ContainsFunc(a.Commands, func(c string) bool { return strings.Contains(c, "rm-pg-upmap") }) ||
		len(a.Evidence) != 1 || !strings.Contains(a.Evidence[0], "not computed") {
		t.Errorf("action %+v", a)
	}
}
