package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// TestReturnIsNotCurrent: after the connection or the manager returns, a part
// read before the interruption is stale until it is read again.
func TestReturnIsNotCurrent(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	readAll(t, c, clk)
	r.SetHook(func(context.Context, cephcmd.Spec, []string, int) (cephcmd.Output, error, bool) {
		return cephcmd.Output{}, fmt.Errorf("ssh: %w", cephcmd.ErrTransport), true
	})
	clk.add(3 * time.Hour)
	mustSnapshot(t, c, ctx)
	r.SetHook(nil)
	clk.add(time.Minute)
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	s := c.Latest()
	if s.Conn.State != ConnOK {
		t.Fatalf("connection %+v", s.Conn)
	}
	for _, p := range Parts() {
		st := s.Parts[p]
		if p != PartStatus && (st.State != StateStale || st.Cause != CauseInterrupted) {
			t.Errorf("%s after the connection returned: %+v", p, st)
		}
	}
	if !s.Freshness(PartOSDMap).Stale {
		t.Error("freshness says current")
	}
	if err := c.readParts(ctx); err != nil {
		t.Fatal(err)
	}
	if st := c.Latest().Parts[PartOSDMap]; st.State != StateOK {
		t.Errorf("OSD map after it was read again: %+v", st)
	}

	// The manager: gone, then back.
	clk.add(time.Hour)
	editJSON(t, r, "status.json", func(m map[string]any) { m["mgrmap"].(map[string]any)["available"] = false })
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	editJSON(t, r, "status.json", func(m map[string]any) { m["mgrmap"].(map[string]any)["available"] = true })
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if st := c.Latest().Parts[PartUsage]; st.State != StateStale || st.Cause != CauseInterrupted {
		t.Errorf("usage after the manager returned: %+v", st)
	}
}

// TestNewVersionIsNotCurrent: when status reports a newer OSD map epoch, the
// OSD map part is stale at once, and it is read again within seconds even
// though its gap has not passed.
func TestNewVersionIsNotCurrent(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	first := readAll(t, c, clk)
	bump := func(file string, path ...string) {
		editJSON(t, r, file, func(m map[string]any) {
			for _, k := range path[:len(path)-1] {
				m = m[k].(map[string]any)
			}
			k := path[len(path)-1]
			n, _ := m[k].(json.Number).Int64()
			m[k] = n + 1
		})
	}
	bump("status.json", "osdmap", "epoch")
	bump("osd_dump.json", "epoch")
	clk.add(2 * time.Second)
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	s := c.Latest()
	if st := s.Parts[PartOSDMap]; st.State != StateStale || st.Cause != CauseChanged {
		t.Errorf("OSD map at an older epoch: %+v", st)
	}
	if st := s.Parts[PartPGs]; st.State != StateStale || st.Cause != CauseChanged {
		t.Errorf("PGs at an older epoch: %+v", st)
	}
	clk.add(changeFloor + 3*time.Second) // well inside the 30 s gap, past the floor and its jitter
	if err := c.readParts(ctx); err != nil {
		t.Fatal(err)
	}
	s = c.Latest()
	if s.Epoch != first.Epoch+1 || s.Parts[PartOSDMap].State != StateOK || s.Parts[PartPGs].State != StateOK {
		t.Errorf("after the floor: epoch %d, %+v %+v", s.Epoch, s.Parts[PartOSDMap], s.Parts[PartPGs])
	}
}

// TestHungManagerDoesNotHoldMonitors: every monitor part is read before the
// first manager command, and after a manager timeout the pass skips the
// other manager parts.
func TestHungManagerDoesNotHoldMonitors(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, _ := open(t, r, Options{})
	var mu sync.Mutex
	var order []cephcmd.Service
	r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		mu.Lock()
		defer mu.Unlock()
		if spec.Name == cephcmd.CmdStatus {
			return cephcmd.Output{}, nil, false
		}
		order = append(order, spec.Service)
		if spec.Service == cephcmd.ServiceMgr {
			return cephcmd.Output{}, fmt.Errorf("runner: %w", context.DeadlineExceeded), true
		}
		return cephcmd.Output{}, nil, false
	})
	s := mustSnapshot(t, c, ctx)
	mu.Lock()
	defer mu.Unlock()
	first := slices.Index(order, cephcmd.ServiceMgr)
	if first < 0 || slices.Contains(order[first:], cephcmd.ServiceMon) {
		t.Errorf("order %v", order)
	}
	if n := len(order) - first; n != 1 {
		t.Errorf("%d manager commands after a timeout", n)
	}
	for _, p := range Parts() {
		if !managerPart(p) && s.Parts[p].State != StateOK {
			t.Errorf("monitor part %s: %+v", p, s.Parts[p])
		}
	}
}

// TestAnotherClusterWithinAPass: data of commands that carry no fsid is kept
// only when status confirms the fsid after them.
func TestAnotherClusterWithinAPass(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, _ := open(t, r, Options{})
	r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdPGDumpBrief {
			editJSON(t, r, "status.json", func(m map[string]any) { m["fsid"] = "11111111-2222-3333-4444-555555555555" })
		}
		return cephcmd.Output{}, nil, false
	})
	s, err := c.Snapshot(ctx)
	if err == nil {
		t.Fatal("no error after another cluster answered")
	}
	if s == nil {
		s = c.Latest()
	}
	if s.Conn.State != ConnMismatch {
		t.Fatalf("connection %+v", s.Conn)
	}
	if s.Parts[PartPGs].HasData() || len(s.ProblemPGs) != 0 {
		t.Errorf("PGs of the other cluster kept: %+v", s.Parts[PartPGs])
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.pgs != nil || c.st.parts[PartPGs].HasData() {
		t.Error("PGs of the other cluster stored")
	}
}

// TestRecoveryKeepsPGsCurrent: while PG state counts change with every status,
// a PG part read after the status that first reported its counts, or less
// than one interval before a change, is current.
func TestRecoveryKeepsPGsCurrent(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	// A long interval keeps the gap after a read, which grows with its real duration (slow under the race detector),
	// shorter than one interval.
	c, clk := open(t, r, Options{Interval: time.Minute})
	readAll(t, c, clk)
	count := 100
	recover := func() {
		count++
		editJSON(t, r, "status.json", func(m map[string]any) {
			m["pgmap"].(map[string]any)["pgs_by_state"] = []any{
				map[string]any{"state_name": "active+clean", "count": count},
				map[string]any{"state_name": "active+recovering", "count": 1000 - count},
			}
		})
	}
	// The counts change again between the status before pg dump and the one after it.
	r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdPGDumpBrief {
			recover()
		}
		return cephcmd.Output{}, nil, false
	})
	stale := 0
	for range 30 {
		recover()
		clk.add(c.opts.Interval)
		s := mustSnapshot(t, c, ctx)
		if s.Parts[PartPGs].State != StateOK {
			stale++
		}
	}
	if stale > 0 {
		t.Errorf("the PG part was not current in %d of 30 snapshots during a recovery", stale)
	}
}

// TestEpochAfterPGReadIsNotCurrent: when the status after pg dump reports a
// newer OSD map epoch (an OSD just failed), neither the OSD map nor the PGs
// are current.
func TestEpochAfterPGReadIsNotCurrent(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	first := readAll(t, c, clk)
	r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdPGDumpBrief {
			editJSON(t, r, "status.json", func(m map[string]any) {
				m["osdmap"].(map[string]any)["epoch"] = first.Epoch + 1
			})
		}
		return cephcmd.Output{}, nil, false
	})
	// Make the PGs due: their counts change.
	editJSON(t, r, "status.json", func(m map[string]any) {
		m["pgmap"].(map[string]any)["pgs_by_state"] = []any{map[string]any{"state_name": "active+clean", "count": 1}}
	})
	clk.add(time.Minute)
	s := mustSnapshot(t, c, ctx)
	for _, p := range []Part{PartOSDMap, PartPGs} {
		if st := s.Parts[p]; st.State != StateStale || st.Cause != CauseChanged {
			t.Errorf("%s after the epoch changed: %+v", p, st)
		}
	}
}

// TestRecoveredConnectionReadsAtOnce: when the connection recovers, the
// backoff of parts that failed while it was bad and their slow-read gaps
// end: the parts are read in the first pass.
func TestRecoveredConnectionReadsAtOnce(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	readAll(t, c, clk)
	slow := func(names ...cephcmd.Name) {
		r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
			if slices.Contains(names, spec.Name) {
				return cephcmd.Output{}, fmt.Errorf("runner: %w", context.DeadlineExceeded), true
			}
			return cephcmd.Output{}, nil, false
		})
	}
	// A slow link: the OSD map times out again and again, and its backoff grows.
	slow(cephcmd.CmdOSDDump)
	for range 5 {
		clk.add(6 * time.Minute)
		if err := c.readStatus(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.readParts(ctx); err != nil {
			t.Fatal(err)
		}
	}
	c.mu.Lock()
	failures := c.st.parts[PartOSDMap].failures
	c.mu.Unlock()
	if failures < 3 {
		t.Fatalf("the OSD map failed %d times", failures)
	}
	// Then status times out as well; then the link is good again.
	slow(cephcmd.CmdOSDDump, cephcmd.CmdStatus)
	clk.add(time.Second)
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	r.SetHook(nil)
	clk.add(10 * time.Second)
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.readParts(ctx); err != nil {
		t.Fatal(err)
	}
	if st := c.Latest().Parts[PartOSDMap]; st.State != StateOK {
		t.Errorf("OSD map after the connection recovered: %+v", st)
	}
}

// TestSlowPartsFollowTheirVersion: the parts read on the slow interval are
// tied to what makes them old: a new OSD map epoch (pools, OSDs, upmaps) for
// autoscale, balancer, metadata and versions, the health checks for devices
// and crashes. They are stale until read again, and read within the gap.
func TestSlowPartsFollowTheirVersion(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	first := readAll(t, c, clk)
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = first.Epoch + 1 })
	editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = first.Epoch + 1 })
	clk.add(c.opts.Interval + time.Second)
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Part{PartAutoscale, PartBalancer, PartMetadata, PartVersions} {
		if st := c.Latest().Parts[p]; st.State != StateStale || st.Cause != CauseChanged {
			t.Errorf("%s after the epoch changed: %+v", p, st)
		}
	}
	clk.add(time.Minute)
	if err := c.readParts(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Part{PartAutoscale, PartBalancer, PartMetadata, PartVersions} {
		if st := c.Latest().Parts[p]; st.State != StateOK {
			t.Errorf("%s after a pass: %+v", p, st)
		}
	}
	// A new health check (a crash, a device warning).
	editJSON(t, r, "status.json", func(m map[string]any) {
		h := m["health"].(map[string]any)
		checks, _ := h["checks"].(map[string]any)
		if checks == nil {
			checks = map[string]any{}
		}
		checks["DEVICE_HEALTH"] = map[string]any{"severity": "HEALTH_WARN", "summary": map[string]any{"message": "1 device(s) expected to fail soon", "count": 1}, "muted": false}
		h["checks"] = checks
	})
	clk.add(time.Second)
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	for _, p := range []Part{PartCrashes, PartDevices} {
		if st := c.Latest().Parts[p]; st.State != StateStale || st.Cause != CauseChanged {
			t.Errorf("%s after a new health check: %+v", p, st)
		}
	}
}

// TestPGsReadTwiceAfterEpochChange: pg dump carries no epoch, and a manager
// that lags gives an older map. After the OSD map epoch changes, the PGs are
// read a second time after changeFloor; until then they are unconfirmed.
func TestPGsReadTwiceAfterEpochChange(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	first := readAll(t, c, clk)
	if first.PGsUnconfirmed {
		t.Fatal("the first read is unconfirmed")
	}
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = first.Epoch + 1 })
	editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = first.Epoch + 1 })
	clk.add(changeFloor + 3*time.Second)
	r.Calls()
	s := mustSnapshot(t, c, ctx)
	if !s.PGsUnconfirmed || s.Parts[PartPGs].State != StateOK {
		t.Fatalf("after the first read at the new epoch: unconfirmed %v, %+v", s.PGsUnconfirmed, s.Parts[PartPGs])
	}
	clk.add(changeFloor + 3*time.Second)
	s = mustSnapshot(t, c, ctx)
	n := 0
	for _, name := range r.Calls() {
		if name == cephcmd.CmdPGDumpBrief {
			n++
		}
	}
	if s.PGsUnconfirmed || n != 2 {
		t.Errorf("after the second read: unconfirmed %v, %d reads", s.PGsUnconfirmed, n)
	}
}

// TestDroppedReadsKeepTheirGap: on a link that flaps, the status after a
// pass fails and the reads of the pass are dropped; they still wait their
// gap, so a part is not read on every pass.
func TestDroppedReadsKeepTheirGap(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	readAll(t, c, clk)
	var mu sync.Mutex
	read := false // a part was read since the last status
	r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		mu.Lock()
		defer mu.Unlock()
		if spec.Name != cephcmd.CmdStatus {
			read = true
			return cephcmd.Output{}, nil, false
		}
		if read { // the status that confirms a pass
			read = false
			return cephcmd.Output{Stdout: []byte("{")}, nil, true
		}
		return cephcmd.Output{}, nil, false
	})
	r.Calls()
	for range 6 { // one minute
		clk.add(c.opts.Interval)
		if _, err := c.Snapshot(ctx); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	calls := r.Calls()
	for _, name := range calls {
		if name == cephcmd.CmdOSDDFTree {
			n++
		}
	}
	if n > 2 {
		t.Errorf("osd df tree ran %d times in one minute; its result was dropped each time", n)
	}
}

// TestTimeLimitIsNotNoQuorum: a status that the time limit ended proves
// nothing about the monitors: the connection says that both a slow link and
// missing quorum are possible. Only Ceph's own answer gives no_quorum.
func TestTimeLimitIsNotNoQuorum(t *testing.T) {
	for name, tc := range map[string]struct {
		out  cephcmd.Output
		err  error
		conn ConnState
	}{
		"time limit":  {err: fmt.Errorf("runner: %w", context.DeadlineExceeded), conn: ConnNoAnswer},
		"ceph answer": {out: cephcmd.Output{ExitCode: 1, Stderr: []byte("[errno 110] RADOS timed out (error connecting to the cluster)")}, conn: ConnNoQuorum},
		// What ceph --connect-timeout 15 status printed on Tentacle 20.2.5 with its monitor stopped.
		"connect timeout": {out: cephcmd.Output{ExitCode: 1, Stderr: []byte("timed out\n")}, conn: ConnNoQuorum},
	} {
		t.Run(name, func(t *testing.T) {
			r := fixtureRunner(t, "squid")
			c, clk := open(t, r, Options{})
			readAll(t, c, clk)
			r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
				return tc.out, tc.err, true
			})
			s := mustSnapshot(t, c, context.Background())
			if s.Conn.State != tc.conn || s.Parts[PartOSDMap].Cause != causeOfConn(tc.conn) {
				t.Fatalf("connection %+v, OSD map %+v", s.Conn, s.Parts[PartOSDMap])
			}
			if tc.conn == ConnNoAnswer {
				words := CauseWords(CauseNoAnswer)
				if !strings.Contains(words, "quorum") || !strings.Contains(words, "slow") {
					t.Errorf("words %q", words)
				}
			}
		})
	}
}

// TestFlappingLinkKeepsTheGaps: a connection that is lost and back on every
// other status does not reset the gaps on each return: the usage parts are
// read at most twice a minute. A single short break still reads at once.
func TestFlappingLinkKeepsTheGaps(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	first := readAll(t, c, clk)
	var mu sync.Mutex
	lost := false
	r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		mu.Lock()
		defer mu.Unlock()
		if lost {
			return cephcmd.Output{}, fmt.Errorf("ssh: %w", cephcmd.ErrTransport), true
		}
		return cephcmd.Output{}, nil, false
	})
	set := func(v bool) {
		mu.Lock()
		lost = v
		mu.Unlock()
	}
	epoch := first.Epoch
	// A single short break first, a minute after the last read: the parts are read in the first pass after it.
	clk.add(time.Minute)
	set(true)
	mustSnapshot(t, c, ctx)
	set(false)
	clk.add(6 * time.Second)
	r.Calls()
	mustSnapshot(t, c, ctx)
	if !slices.Contains(r.Calls(), cephcmd.CmdOSDDFTree) {
		t.Fatal("after a single short break the usage was not read at once")
	}
	r.Calls()
	for i := range 12 { // two minutes of a link that flaps, while the OSD map changes
		epoch++
		editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = epoch })
		editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = epoch })
		set(i%2 == 0)
		clk.add(c.opts.Interval)
		mustSnapshot(t, c, ctx)
	}
	set(false)
	n := 0
	for _, name := range r.Calls() {
		if name == cephcmd.CmdOSDDFTree {
			n++
		}
	}
	if n > 4 {
		t.Errorf("osd df tree ran %d times in two minutes of a flapping link", n)
	}
}

// TestRetriedMapReadFollowsChangesSoon: an OSD map read that needed a second
// attempt (the CRUSH map changed meanwhile) is read again on the next change
// after a short gap that grows with its commands, not after the full gap.
func TestRetriedMapReadFollowsChangesSoon(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	c.jitter = func(d time.Duration) time.Duration { return d }
	first := readAll(t, c, clk)
	cv := 1000
	var mu sync.Mutex
	dumps := 0
	r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name != cephcmd.CmdOSDDump {
			return cephcmd.Output{}, nil, false
		}
		mu.Lock()
		defer mu.Unlock()
		dumps++
		if dumps == 2 { // the second dump of the first attempt sees another CRUSH version
			editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["crush_version"] = cv + 1 })
		}
		return cephcmd.Output{}, nil, false
	})
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = first.Epoch + 1 })
	editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = first.Epoch + 1; m["crush_version"] = cv })
	clk.add(time.Minute)
	r.Calls()
	if s := mustSnapshot(t, c, ctx); s.Parts[PartOSDMap].State != StateOK || s.Epoch != first.Epoch+1 {
		t.Fatalf("retried read: %+v epoch %d", s.Parts[PartOSDMap], s.Epoch)
	}
	if calls := names(r.Calls()); strings.Count(calls, "osd crush dump") != 2 {
		t.Fatalf("no retry: %s", calls)
	}
	// A new pool: the epoch changes again 20 s later.
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = first.Epoch + 2 })
	editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = first.Epoch + 2 })
	clk.add(20 * time.Second)
	if s := mustSnapshot(t, c, ctx); s.Epoch != first.Epoch+2 {
		t.Errorf("20 s after a retried read the new epoch is not read: %+v", s.Parts[PartOSDMap])
	}
}

// TestKeyBackReadsDeniedPartsAtOnce: while the key is missing every command
// is refused; when status works again, the refused parts are read in the
// next pass, not after the slow interval. A "timed out" while the key is
// missing names the refusal as the more likely cause.
func TestKeyBackReadsDeniedPartsAtOnce(t *testing.T) {
	ctx := context.Background()
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	readAll(t, c, clk)
	var mu sync.Mutex
	answer := cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: no keyring found")}
	keyless := true
	r.SetHook(func(context.Context, cephcmd.Spec, []string, int) (cephcmd.Output, error, bool) {
		mu.Lock()
		defer mu.Unlock()
		if keyless {
			return answer, nil, true
		}
		return cephcmd.Output{}, nil, false
	})
	clk.add(time.Minute)
	mustSnapshot(t, c, ctx)
	if st := c.Latest().Parts[PartUsage]; st.State != StateDenied {
		t.Fatalf("usage without a key: %+v", st)
	}
	// ceph without a key sometimes prints only "timed out".
	mu.Lock()
	answer = cephcmd.Output{ExitCode: 1, Stderr: []byte("timed out\n")}
	mu.Unlock()
	clk.add(time.Minute)
	s := mustSnapshot(t, c, ctx)
	if s.Conn.State != ConnNoQuorum || !strings.Contains(s.Conn.Detail, "refused") {
		t.Errorf("timed out after a refusal: %+v", s.Conn)
	}
	mu.Lock()
	keyless = false
	mu.Unlock()
	clk.add(20 * time.Second)
	mustSnapshot(t, c, ctx)
	for _, p := range []Part{PartUsage, PartPoolIO} {
		if st := c.Latest().Parts[p]; st.State != StateOK {
			t.Errorf("%s 20 s after the key came back: %+v", p, st)
		}
	}
}

// A status that got through ends the silence: the next late one starts its time again, so the bound of a busy link counts
// from the last answer and not from the first late one of the day.
func TestASuccessfulStatusStartsTheSilenceAgain(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	readAll(t, c, clk)
	var mu sync.Mutex
	late := true
	r.SetHook(func(_ context.Context, _ cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		mu.Lock()
		defer mu.Unlock()
		if late {
			return cephcmd.Output{}, fmt.Errorf("%w: %w", cephcmd.ErrUploading, context.DeadlineExceeded), true
		}
		return cephcmd.Output{}, nil, false
	})
	set := func(v bool) {
		mu.Lock()
		late = v
		mu.Unlock()
	}
	first := mustSnapshot(t, c, context.Background())
	if first.Conn.State != ConnNoAnswer || !first.Conn.Busy {
		t.Fatalf("connection %+v", first.Conn)
	}
	clk.add(2 * time.Minute)
	if again := mustSnapshot(t, c, context.Background()); again.Conn.Since != first.Conn.Since {
		t.Fatalf("the silence started again without an answer: %v then %v", first.Conn.Since, again.Conn.Since)
	}
	set(false)
	clk.add(10 * time.Second)
	if ok := mustSnapshot(t, c, context.Background()); ok.Conn.State != ConnOK {
		t.Fatalf("connection %+v", ok.Conn)
	}
	set(true)
	clk.add(10 * time.Second)
	back := mustSnapshot(t, c, context.Background())
	if back.Conn.Busy != true || !back.Conn.Since.After(first.Conn.Since.Add(2*time.Minute)) {
		t.Fatalf("the silence did not start again: %+v after %v", back.Conn, first.Conn.Since)
	}
}
