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
	if st := s.Parts[PartPGDetails]; st.State != StateOK || len(s.PGDetails()) != 2 || !slices.Contains(r.Calls(), cephcmd.CmdPGLsNotClean) {
		t.Fatalf("with listed PGs: %+v, %d details", st, len(s.PGDetails()))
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
	if st := s.Parts[PartPGDetails]; st.State != StateOK || s.PGDetails() == nil || len(s.PGDetails()) != 0 {
		t.Fatalf("clean: %+v %v; pgs %+v", st, s.PGDetails(), s.Parts[PartPGs])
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
