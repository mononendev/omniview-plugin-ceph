package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// readAll gives every part data: one cycle, then the slow interval and one more.
func readAll(t *testing.T, c *Cluster, clk *clock) *Snapshot {
	t.Helper()
	s := mustSnapshot(t, c, context.Background())
	for _, p := range Parts() {
		if st := s.Parts[p]; st.State != StateOK {
			t.Fatalf("part %s not read: %+v", p, st)
		}
	}
	clk.add(time.Second)
	return s
}

// TestStoppedCycleMarksOldDataStale: when status fails because the connection
// is lost, the monitors have no quorum, or another cluster answers, every part
// keeps its data and old read time but is stale with the cause; nothing reads
// as fresh.
func TestStoppedCycleMarksOldDataStale(t *testing.T) {
	for name, tc := range map[string]struct {
		answer cephcmd.Output
		err    error
		edit   bool // status answers with another fsid
		conn   ConnState
		cause  string
	}{
		"lost":      {err: fmt.Errorf("ssh: %w", cephcmd.ErrTransport), conn: ConnLost, cause: CauseConnectionLost},
		"no quorum": {answer: cephcmd.Output{ExitCode: 1, Stderr: []byte("[errno 110] RADOS timed out (error connecting to the cluster)")}, conn: ConnNoQuorum, cause: CauseNoQuorum},
		"no answer": {err: fmt.Errorf("runner: %w", context.DeadlineExceeded), conn: ConnNoAnswer, cause: CauseNoAnswer},
		"another":   {edit: true, conn: ConnMismatch, cause: CauseWrongCluster},
	} {
		t.Run(name, func(t *testing.T) {
			r := fixtureRunner(t, "squid")
			c, clk := open(t, r, Options{})
			first := readAll(t, c, clk)
			r.Calls()
			if tc.edit {
				editJSON(t, r, "status.json", func(m map[string]any) { m["fsid"] = "11111111-2222-3333-4444-555555555555" })
			} else {
				r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
					return tc.answer, tc.err, true
				}
			}
			clk.add(3 * time.Hour)
			s, err := c.Snapshot(context.Background())
			if tc.edit != (err != nil) {
				t.Fatalf("error %v", err)
			}
			if s.Conn.State != tc.conn || s.Conn.Since.IsZero() {
				t.Fatalf("connection %+v", s.Conn)
			}
			for _, p := range Parts() {
				st := s.Parts[p]
				if st.State != StateStale || st.Cause != tc.cause || !st.DataAt.Equal(first.Parts[p].DataAt) {
					t.Errorf("%s: %+v", p, st)
				}
			}
			if got := r.Calls(); len(got) > 1 {
				t.Errorf("the cycle went on after status failed: %v", got)
			}
			f := s.Freshness(PartOSDMap, PartPGs)
			if !f.Stale || f.OldestAt == nil || !f.OldestAt.Equal(first.Parts[PartOSDMap].DataAt) || f.Connection.State != tc.conn || !f.At.Equal(s.Time) {
				t.Errorf("freshness %+v", f)
			}
			if tc.edit {
				// The session of another cluster is over: no command runs again.
				if _, err := c.Snapshot(context.Background()); !errors.As(err, new(*FSIDMismatchError)) {
					t.Fatalf("second snapshot: %v", err)
				}
				if got := r.Calls(); len(got) != 0 {
					t.Fatalf("commands after a wrong fsid: %v", got)
				}
			}
		})
	}
}

// TestPendingPartsAndFreshness: parts never attempted are pending, and a
// snapshot of fresh parts is not stale.
func TestPendingPartsAndFreshness(t *testing.T) {
	r := fixtureRunner(t, "reef")
	c, _ := open(t, r, Options{})
	if err := c.readStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := c.Latest()
	if s.Parts[PartStatus].State != StateOK || s.Parts[PartOSDMap].State != StatePending || s.Parts[PartOSDMap].Cause != "" {
		t.Fatalf("parts %+v %+v", s.Parts[PartStatus], s.Parts[PartOSDMap])
	}
	if f := s.Freshness(PartStatus); f.Stale || f.OldestAt == nil {
		t.Fatalf("freshness of status %+v", f)
	}
	if f := s.Freshness(PartOSDMap); !f.Stale || f.OldestAt != nil {
		t.Fatalf("freshness of a pending part %+v", f)
	}
}

// TestNoActiveManager: without an active manager the manager commands are
// not run; their parts say so, and they are read again when it returns.
func TestNoActiveManager(t *testing.T) {
	r := fixtureRunner(t, "tentacle")
	editJSON(t, r, "status.json", func(m map[string]any) { m["mgrmap"].(map[string]any)["available"] = false })
	c, clk := open(t, r, Options{})
	s := mustSnapshot(t, c, context.Background())
	calls := r.Calls()
	for _, n := range calls {
		if spec, _ := cephcmd.Lookup(n); spec.Service == cephcmd.ServiceMgr {
			t.Errorf("manager command %s run without a manager", n)
		}
	}
	if s.Manager.State != ManagerNone || s.Manager.Since.IsZero() {
		t.Errorf("manager %+v", s.Manager)
	}
	for _, p := range []Part{PartUsage, PartPGs, PartPoolUsage, PartPoolIO, PartAutoscale, PartBalancer, PartProgress, PartDevices, PartCrashes} {
		if st := s.Parts[p]; st.State != StatePending || st.Cause != CauseNoManager {
			t.Errorf("%s: %+v", p, st)
		}
	}
	if s.Parts[PartOSDMap].State != StateOK || s.Parts[PartMons].State != StateOK {
		t.Error("monitor parts must still be read")
	}
	editJSON(t, r, "status.json", func(m map[string]any) { m["mgrmap"].(map[string]any)["available"] = true })
	clk.add(time.Minute)
	s = mustSnapshot(t, c, context.Background())
	if s.Manager.State != ManagerOK || s.Parts[PartPGs].State != StateOK || s.Parts[PartUsage].State != StateOK {
		t.Fatalf("manager back: %+v %+v", s.Manager, s.Parts[PartPGs])
	}
	// A manager that goes away again: its parts keep their data, stale.
	editJSON(t, r, "status.json", func(m map[string]any) { m["mgrmap"].(map[string]any)["available"] = false })
	clk.add(time.Minute)
	s = mustSnapshot(t, c, context.Background())
	if st := s.Parts[PartPGs]; st.State != StateStale || st.Cause != CauseNoManager || !st.HasData() {
		t.Fatalf("pgs %+v", st)
	}
}

// TestStatusLaneIsNotDelayed: Watch publishes a snapshot as soon as status
// is read, and status keeps its cadence while a big read hangs.
func TestStatusLaneIsNotDelayed(t *testing.T) {
	saved := minInterval
	minInterval = 20 * time.Millisecond
	defer func() { minInterval = saved }()
	r := fixtureRunner(t, "squid")
	release := make(chan struct{})
	var statusCalls atomic.Int32
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		switch spec.Name {
		case cephcmd.CmdStatus:
			statusCalls.Add(1)
		case cephcmd.CmdOSDDump:
			select {
			case <-release:
			case <-ctx.Done():
				return cephcmd.Output{}, ctx.Err(), true
			}
		}
		return cephcmd.Output{}, nil, false
	}
	c, err := Open(context.Background(), r, Options{ExpectedFSID: fixtureFSID, Interval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := c.Watch(ctx)
	select {
	case s := <-ch:
		if s.Parts[PartStatus].State != StateOK || s.Health == nil {
			t.Fatalf("first snapshot %+v", s.Parts[PartStatus])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no snapshot while a big read hangs")
	}
	before := statusCalls.Load()
	time.Sleep(300 * time.Millisecond)
	if after := statusCalls.Load(); after-before < 3 {
		t.Fatalf("status read %d times in 300 ms while osd dump hangs", after-before)
	}
	close(release)
	deadline := time.After(10 * time.Second)
	for {
		select {
		case s := <-ch:
			if s.Parts[PartOSDMap].State == StateOK {
				return
			}
		case <-deadline:
			t.Fatal("the OSD map never arrived")
		}
	}
}

// TestAtMostOneBigRead: the status lane and the parts lane each run one
// command at a time; no more than two commands ever overlap, and only one of
// them is not status.
func TestAtMostOneBigRead(t *testing.T) {
	saved := minInterval
	minInterval = 5 * time.Millisecond
	defer func() { minInterval = saved }()
	r := fixtureRunner(t, "reef")
	var others, statuses, worstOthers, worstStatus atomic.Int32
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		n := &others
		w := &worstOthers
		if spec.Name == cephcmd.CmdStatus {
			n, w = &statuses, &worstStatus
		}
		v := n.Add(1)
		for m := w.Load(); v > m && !w.CompareAndSwap(m, v); m = w.Load() {
		}
		time.Sleep(time.Millisecond)
		n.Add(-1)
		return cephcmd.Output{}, nil, false
	}
	c, err := Open(context.Background(), r, Options{ExpectedFSID: fixtureFSID, Interval: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := c.Watch(ctx)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() { _, _ = c.Snapshot(ctx) })
		wg.Go(func() { _, _ = c.Snapshot(ctx) })
	}
	wg.Wait()
	time.Sleep(100 * time.Millisecond)
	cancel()
	_ = c.Close()
	for range ch {
	}
	if worstOthers.Load() > 1 || worstStatus.Load() > 1 {
		t.Fatalf("overlap: %d other commands, %d status at once", worstOthers.Load(), worstStatus.Load())
	}
}

// TestLoadWhileEverythingChanges: a cluster whose maps, PG states, health and
// progress change in every cycle, and one part that always fails. Commands
// per minute stay within WorstCaseCommandsPerMinute, each big read at most
// twice a minute, and the failing part backs off.
func TestLoadWhileEverythingChanges(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	c.jitter = func(d time.Duration) time.Duration { return d }
	var mu sync.Mutex
	var log []struct {
		at   time.Time
		name cephcmd.Name
	}
	epoch := 41
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		mu.Lock()
		log = append(log, struct {
			at   time.Time
			name cephcmd.Name
		}{clk.now(), spec.Name})
		mu.Unlock()
		if spec.Name == cephcmd.CmdBalancerStatus {
			return cephcmd.Output{Stdout: []byte("{")}, nil, true // always malformed
		}
		return cephcmd.Output{}, nil, false
	}
	for range 60 { // 10 minutes of 10 s cycles
		epoch++
		editJSON(t, r, "status.json", func(m map[string]any) {
			m["osdmap"].(map[string]any)["epoch"] = epoch
			m["monmap"].(map[string]any)["epoch"] = epoch
			m["fsmap"].(map[string]any)["epoch"] = epoch
			pg := m["pgmap"].(map[string]any)
			pg["pgs_by_state"] = []any{map[string]any{"state_name": "active+clean", "count": epoch}}
			h := m["health"].(map[string]any)
			h["status"] = []string{"HEALTH_WARN", "HEALTH_ERR"}[epoch%2]
			m["progress_events"] = map[string]any{"e": map[string]any{"message": "recovery", "progress": float64(epoch%100) / 100}}
			m["mgrmap"].(map[string]any)["num_standbys"] = epoch % 3
		})
		editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = epoch; m["crush_version"] = epoch })
		if _, err := c.Snapshot(context.Background()); err != nil {
			t.Fatal(err)
		}
		clk.add(10 * time.Second)
	}
	worst := 0
	perName := map[cephcmd.Name]int{}
	for i, e := range log {
		n := 0
		names := map[cephcmd.Name]int{}
		for _, f := range log[i:] {
			if f.at.Sub(e.at) >= time.Minute {
				break
			}
			n++
			names[f.name]++
		}
		worst = max(worst, n)
		for k, v := range names {
			perName[k] = max(perName[k], v)
		}
	}
	t.Logf("worst commands in one minute: %d; per command: %v", worst, perName)
	if worst > WorstCaseCommandsPerMinute {
		t.Errorf("%d commands in one minute, documented worst case %d", worst, WorstCaseCommandsPerMinute)
	}
	for _, big := range []cephcmd.Name{cephcmd.CmdOSDDFTree, cephcmd.CmdDFDetail} {
		if perName[big] > 2 {
			t.Errorf("%s read %d times in one minute", big, perName[big])
		}
	}
	// What shows a failed OSD follows a change after changeFloor.
	for _, fast := range []cephcmd.Name{cephcmd.CmdPGDumpBrief, cephcmd.CmdOSDTree, cephcmd.CmdHealthDetail} {
		if perName[fast] > int(time.Minute/changeFloor) {
			t.Errorf("%s read %d times in one minute", fast, perName[fast])
		}
	}
	// status: the status lane, and at most two confirmations per pass; the pass of the first full read confirms two more
	// times, so that the sources that wait for the first parts have them early (earlyCommit).
	if perName[cephcmd.CmdStatus] > 18+2 {
		t.Errorf("status %d times a minute", perName[cephcmd.CmdStatus])
	}
	tries := 0
	for _, e := range log {
		if e.name == cephcmd.CmdBalancerStatus {
			tries++
		}
	}
	if tries > 8 {
		t.Errorf("a part that always fails was tried %d times in 10 minutes", tries)
	}
	if !slices.ContainsFunc(log, func(e struct {
		at   time.Time
		name cephcmd.Name
	}) bool {
		return e.name == cephcmd.CmdOSDDump
	}) {
		t.Error("the OSD map was never read")
	}
}
