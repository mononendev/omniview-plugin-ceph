package cluster

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// The PG details are read only while the PG list shows a PG in a listed state; a list without one gives an empty,
// current part by proof, without a command. A key without `pg ls` denies the part and nothing else.
func TestPGDetailsFollowThePGList(t *testing.T) {
	r := fixtureRunner(t, "squid")
	// The fixture has undersized and degraded PGs: pg ls runs, and its answer is kept.
	r.Set("pg_ls.json", fixtureRunner(t, "tentacle").File("pg_ls.json"))
	c, clk := open(t, r, Options{})
	s := mustSnapshot(t, c, context.Background())
	details, epoch := s.PGDetails()
	if st := s.Parts[PartPGDetails]; st.State != StateOK || len(details) != 2 || !slices.Contains(r.Calls(), cephcmd.CmdPGLsNotClean) {
		t.Fatalf("with listed PGs: %+v, %d details", st, len(details))
	}
	// The details carry the OSD map epoch of their read, as the PG list: a reader compares the two.
	if _, listed := s.PGBriefs(); epoch == 0 || epoch != listed || epoch != s.Epoch {
		t.Fatalf("details at epoch %d, list at %d, OSD map %d", epoch, listed, s.Epoch)
	}
	// A new OSD map epoch: both are read again, at the new epoch.
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = epoch + 7 })
	editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = epoch + 7 })
	clk.add(6 * time.Minute)
	r.Calls()
	s = mustSnapshot(t, c, context.Background())
	if _, got := s.PGDetails(); got != epoch+7 || !slices.Contains(r.Calls(), cephcmd.CmdPGLsNotClean) {
		t.Fatalf("after an epoch change: details at epoch %d, want %d", got, epoch+7)
	}
	// Every PG becomes active+clean: the next PG list leaves the details empty, and pg ls does not run.
	editJSON(t, r, "pg_dump_pgs_brief.json", func(m map[string]any) {
		for _, pg := range m["pg_stats"].([]any) {
			pg.(map[string]any)["state"] = "active+clean"
		}
	})
	editJSON(t, r, "status.json", func(m map[string]any) {
		m["pgmap"].(map[string]any)["pgs_by_state"] = []any{map[string]any{"state_name": "active+clean", "count": 1}}
	})
	clk.add(6 * time.Minute)
	r.Calls()
	s = mustSnapshot(t, c, context.Background())
	if calls := r.Calls(); !slices.Contains(calls, cephcmd.CmdPGDumpBrief) || slices.Contains(calls, cephcmd.CmdPGLsNotClean) {
		t.Fatalf("calls %s", names(calls))
	}
	if details, at := s.PGDetails(); s.Parts[PartPGDetails].State != StateOK || details == nil || len(details) != 0 || at != epoch+7 {
		t.Fatalf("clean: %+v %v at epoch %d; pgs %+v", s.Parts[PartPGDetails], details, at, s.Parts[PartPGs])
	}
	r.Calls()
	clk.add(10 * time.Minute)
	mustSnapshot(t, c, context.Background())
	if slices.Contains(r.Calls(), cephcmd.CmdPGLsNotClean) {
		t.Fatal("pg ls ran without a listed PG")
	}
}

func TestPGDetailsDeniedOrWithoutAPGList(t *testing.T) {
	r := fixtureRunner(t, "squid")
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdPGLsNotClean {
			return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil, true
		}
		return cephcmd.Output{}, nil, false
	}
	c, _ := open(t, r, Options{})
	s := mustSnapshot(t, c, context.Background())
	if st := s.Parts[PartPGDetails]; st.State != StateDenied || s.Parts[PartPGs].State != StateOK || s.Conn.State != ConnOK {
		t.Fatalf("denied: %+v, pgs %+v", st, s.Parts[PartPGs])
	}
	// Without a good PG list the details are not ok either.
	r = fixtureRunner(t, "squid")
	r.Set("pg_dump_pgs_brief.json", []byte("{"))
	c, _ = open(t, r, Options{})
	s = mustSnapshot(t, c, context.Background())
	if st := s.Parts[PartPGDetails]; st.State != StateFailed || st.HasData() || st.Cause != s.Parts[PartPGs].Cause {
		t.Fatalf("without PGs: %+v", st)
	}
}

// A snapshot says what status said before each read, and now: a reader compares the cluster now with the cluster its
// data shows. The last details that located a PG's objects stay known while the list shows it not clean.
func TestStatusMarksAndKnownLocations(t *testing.T) {
	r := fixtureRunner(t, "squid")
	// 1.5 is undersized in the PG list: pg ls locates its objects on its two members.
	r.Set("pg_ls.json", []byte(`{"pg_ready": true, "pg_stats": [{"pgid": "1.5", "state": "active+undersized+degraded", "up": [29, 32], "acting": [29, 32],
		"up_primary": 29, "acting_primary": 29, "stats_invalid": false, "stat_sum": {"num_objects": 3, "num_objects_unfound": 0},
		"avail_no_missing": ["29", "32"], "object_location_counts": [{"shards": "29,32", "objects": 3}]}]}`))
	c, clk := open(t, r, Options{})
	s := mustSnapshot(t, c, context.Background())
	osdMap, pgs, now := s.StatusMark(PartOSDMap), s.StatusMark(PartPGs), s.StatusMark(PartStatus)
	if osdMap == nil || pgs == nil || now == nil || osdMap.Epoch != s.Epoch || osdMap.UpSince == nil || *osdMap.UpSince != 1766800000 ||
		osdMap.InSince == nil || *osdMap.InSince != 1766700000 || *osdMap.Up != 33 || len(now.PGStates) == 0 {
		t.Fatalf("marks: map %+v, pgs %+v, now %+v", osdMap, pgs, now)
	}
	if d, ok := s.KnownLocations()[cephcmd.PGID{Pool: 1, PS: 5}]; !ok || len(d.Locations) != 1 {
		t.Fatalf("known locations: %v", s.KnownLocations())
	}
	// An OSD goes down: status says so at once, at the same epoch; the marks of the reads keep what was said before them.
	editJSON(t, r, "status.json", func(m map[string]any) {
		o := m["osdmap"].(map[string]any)
		o["num_up_osds"], o["osd_up_since"] = 32, 1766800100
	})
	clk.add(time.Second)
	s = mustSnapshot(t, c, context.Background())
	if now := s.StatusMark(PartStatus); now == nil || *now.Up != 32 || *now.UpSince != 1766800100 || *s.StatusMark(PartOSDMap).UpSince != 1766800000 {
		t.Fatalf("after the change: now %+v, map %+v", now, s.StatusMark(PartOSDMap))
	}
	// pg ls stops locating it (a peering PG): the last location stays known.
	editJSON(t, r, "pg_ls.json", func(m map[string]any) {
		for _, pg := range m["pg_stats"].([]any) {
			delete(pg.(map[string]any), "avail_no_missing")
			delete(pg.(map[string]any), "object_location_counts")
		}
	})
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = s.Epoch + 1 })
	editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = s.Epoch + 1 })
	clk.add(6 * time.Minute)
	r.Calls()
	s = mustSnapshot(t, c, context.Background())
	if d, ok := s.KnownLocations()[cephcmd.PGID{Pool: 1, PS: 5}]; !slices.Contains(r.Calls(), cephcmd.CmdPGLsNotClean) || !ok || len(d.Locations) != 1 {
		t.Fatalf("after pg ls without locations: %v", s.KnownLocations())
	}
}
