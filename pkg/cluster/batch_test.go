package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
)

// sessionRunner counts what a runner over SSH would cost: one session for each command it runs by itself and one for each
// batch, and the commands that ran. It serves the recorded answers of a fixture. With batch false it is a plain Runner,
// as the runners were before batches.
type sessionRunner struct {
	*cephcmdtest.Runner
	batch bool

	mu       sync.Mutex
	sessions int
	batches  int
	order    []string // commands in the order they ran, a batch in [ ]
	live     atomic.Int32
	liveMax  atomic.Int32
	// cost is what a session costs before its first command (the round trips of its start).
	cost time.Duration
	// gate, when set, is called before each command runs (by name and parameters).
	gate func(ctx context.Context, name cephcmd.Name, params []string) error
}

type plainRunner struct{ s *sessionRunner }

func newSessionRunner(t testing.TB, rel string, batch bool) cephcmd.Runner {
	t.Helper()
	s := &sessionRunner{Runner: fixtureRunner(t, rel), batch: batch}
	return s.runner()
}

func (s *sessionRunner) runner() cephcmd.Runner {
	if s.batch {
		return s
	}
	return plainRunner{s}
}

func (s *sessionRunner) one(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	spec, params, err := cephcmdtest.Resolve(v.Words())
	if err != nil {
		return cephcmd.Output{}, err
	}
	n := s.live.Add(1)
	defer s.live.Add(-1)
	for {
		m := s.liveMax.Load()
		if n <= m || s.liveMax.CompareAndSwap(m, n) {
			break
		}
	}
	s.mu.Lock()
	s.order = append(s.order, string(spec.Name))
	s.mu.Unlock()
	if s.gate != nil {
		if err := s.gate(ctx, spec.Name, params); err != nil {
			return cephcmd.Output{}, err
		}
	}
	return s.Runner.Run(ctx, v, limits)
}

func (s *sessionRunner) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	s.mu.Lock()
	s.sessions++
	s.mu.Unlock()
	time.Sleep(s.cost)
	return s.one(ctx, v, limits)
}

func (p plainRunner) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	return p.s.Run(ctx, v, limits)
}

func (p plainRunner) Close() error { return nil }

// RunBatch runs the items one after the other in one session, as the runner of the SSH does: an item that hits its limit
// ends the batch, and a cancelled context stops it between two items.
func (s *sessionRunner) RunBatch(ctx context.Context, items []cephcmd.BatchItem, deliver func(i int, out cephcmd.Output, err error)) error {
	s.mu.Lock()
	s.sessions++
	s.batches++
	s.order = append(s.order, "[")
	s.mu.Unlock()
	time.Sleep(s.cost)
	defer func() {
		s.mu.Lock()
		s.order = append(s.order, "]")
		s.mu.Unlock()
	}()
	ended := false
	for i, it := range items {
		if ended {
			deliver(i, cephcmd.Output{}, cephcmd.ErrNotRun)
			continue
		}
		if ctx.Err() != nil {
			deliver(i, cephcmd.Output{}, ctx.Err())
			ended = true
			continue
		}
		out, err := s.one(ctx, it.Vector, it.Limits)
		if errors.Is(err, context.DeadlineExceeded) {
			ended = true
		}
		deliver(i, out, err)
	}
	return nil
}

func (s *sessionRunner) commands2() int {
	n := 0
	for _, c := range s.order {
		if c != "[" && c != "]" {
			n++
		}
	}
	return n
}

func (s *sessionRunner) commands() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.order {
		if c != "[" && c != "]" {
			n++
		}
	}
	return n
}

func count(order []string, name string) int {
	n := 0
	for _, c := range order {
		if c == name {
			n++
		}
	}
	return n
}

func sessionsOf(r cephcmd.Runner) *sessionRunner {
	switch v := r.(type) {
	case *sessionRunner:
		return v
	case plainRunner:
		return v.s
	}
	panic("not a session runner")
}

// The first complete read and the usage refresh, with a runner that costs a session for each command (as every runner
// was) and with batches: the same parts, the same commands, far fewer sessions.
func TestFirstReadAndRefreshNeedFewSessions(t *testing.T) {
	type row struct{ first, firstCmds, refresh, refreshCmds int }
	rows := map[bool]row{}
	for _, batch := range []bool{false, true} {
		r := newSessionRunner(t, "squid", batch)
		sr := sessionsOf(r)
		c, clk := open(t, r, Options{})
		s := mustSnapshot(t, c, context.Background())
		for _, p := range Parts() {
			if st := s.Parts[p]; st.State != StateOK {
				t.Fatalf("batch=%v part %s: %+v", batch, p, st)
			}
		}
		// a status read and a pass: the first complete read, without the three reads of `status` of the connection
		first, firstCmds := sr.sessions, sr.commands()
		clk.add(40 * time.Second)
		sr.mu.Lock()
		sr.sessions, sr.order = 0, nil
		sr.mu.Unlock()
		mustSnapshot(t, c, context.Background())
		rows[batch] = row{first, firstCmds, sr.sessions, sr.commands()}
	}
	t.Logf("sessions: first read %d -> %d, usage refresh %d -> %d (commands %d -> %d, %d -> %d)",
		rows[false].first, rows[true].first, rows[false].refresh, rows[true].refresh,
		rows[false].firstCmds, rows[true].firstCmds, rows[false].refreshCmds, rows[true].refreshCmds)
	if rows[false].first != rows[false].firstCmds {
		t.Fatalf("the plain runner costs a session for each command: %+v", rows[false])
	}
	// the status of the open, the status of the snapshot, two batches and the long read of the log, which is read when the
	// short one does not date every check
	if rows[true].first > 6 {
		t.Errorf("first read: %d sessions, want at most 6", rows[true].first)
	}
	// the status of the snapshot and one batch
	if rows[true].refresh > 2 {
		t.Errorf("refresh: %d sessions, want at most 2", rows[true].refresh)
	}
	// What a batch reads is what the plain runner read: only the commit reads of `status` are inside it.
	if rows[true].firstCmds > rows[false].firstCmds+1 || rows[true].firstCmds < rows[false].firstCmds-2 {
		t.Errorf("commands: %d with batches, %d without", rows[true].firstCmds, rows[false].firstCmds)
	}
}

// The data is the same.
func TestBatchedPassGivesTheSnapshotOfAPlainPass(t *testing.T) {
	for _, rel := range releases {
		var snaps [2]*Snapshot
		for i, batch := range []bool{false, true} {
			c, _ := open(t, newSessionRunner(t, rel, batch), Options{})
			snaps[i] = mustSnapshot(t, c, context.Background())
		}
		a, b := snaps[0], snaps[1]
		if a.Epoch != b.Epoch || len(a.Hosts) != len(b.Hosts) || len(a.Pools) != len(b.Pools) || len(a.OSDs) != len(b.OSDs) {
			t.Errorf("%s: plain epoch %d, %d hosts, %d pools; batched epoch %d, %d hosts, %d pools", rel, a.Epoch, len(a.Hosts), len(a.Pools), b.Epoch, len(b.Hosts), len(b.Pools))
		}
		for _, p := range Parts() {
			if a.Parts[p].State != b.Parts[p].State {
				t.Errorf("%s part %s: %s / %s", rel, p, a.Parts[p].State, b.Parts[p].State)
			}
		}
		if (a.Placement() == nil) != (b.Placement() == nil) {
			t.Errorf("%s: placement", rel)
		}
	}
}

// Health is read first.
func TestPassReadsHealthFirst(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	c, _ := open(t, r, Options{})
	mustSnapshot(t, c, context.Background())
	order := sessionsOf(r).order
	i := slices.Index(order, string(cephcmd.CmdHealthDetail))
	j := slices.Index(order, string(cephcmd.CmdOSDDump))
	if i < 0 || j < 0 || i > j || order[0] != string(cephcmd.CmdStatus) {
		t.Errorf("order: %s", strings.Join(order, ","))
	}
}

func hookOf(r cephcmd.Runner, h func(ctx context.Context, name cephcmd.Name, params []string) error) {
	sessionsOf(r).gate = h
}

// One command fails, one hangs (hits its limit), one is too large: each part says its own cause, the others are read, and
// the commands after the hanging one are read in a new batch, not lost.
func TestOneCommandFailsHangsOrIsHugeTheOthersKeepTheirResults(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	sr := sessionsOf(r)
	sr.Runner.SetHook(func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		switch spec.Name {
		case cephcmd.CmdMonDump:
			return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil, true
		case cephcmd.CmdFSDump:
			return cephcmd.Output{}, fmt.Errorf("limit: %w", context.DeadlineExceeded), true
		case cephcmd.CmdOSDMetadata:
			return cephcmd.Output{}, cephcmd.ErrOutputTooLarge, true
		}
		return cephcmd.Output{}, nil, false
	})
	c, _ := open(t, r, Options{})
	s := mustSnapshot(t, c, context.Background())
	want := map[Part]struct {
		state State
		cause string
	}{PartMons: {StateDenied, CauseDenied}, PartFS: {StateFailed, CauseTimeout}, PartMetadata: {StateFailed, CauseTooLarge}}
	for _, p := range Parts() {
		st := s.Parts[p]
		if w, bad := want[p]; bad {
			if st.State != w.state || st.Cause != w.cause {
				t.Errorf("part %s: %+v, want %s %s", p, st, w.state, w.cause)
			}
		} else if st.State != StateOK {
			t.Errorf("part %s lost with the failed ones: %+v", p, st)
		}
	}
	if got := count(sr.order, string(cephcmd.CmdVersions)); got != 1 {
		t.Errorf("the command after the hanging one ran %d times", got)
	}
}

// The status of the cluster after the commands of a pass comes from the batch, and the commands of the pass keep the time
// at which each was read, not the time at which the pass took them.
func TestAnswersKeepTheTimeOfTheirOwnRead(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	sessionsOf(r).gate = func(ctx context.Context, name cephcmd.Name, params []string) error {
		time.Sleep(30 * time.Millisecond)
		return nil
	}
	c, _ := open(t, r, Options{})
	c.now = time.Now
	s := mustSnapshot(t, c, context.Background())
	health, mons := s.Parts[PartHealth].DataAt, s.Parts[PartMons].DataAt
	last := slices.MaxFunc(Parts(), func(a, b Part) int { return s.Parts[a].DataAt.Compare(s.Parts[b].DataAt) })
	spread := s.Parts[last].DataAt.Sub(health)
	if spread < 150*time.Millisecond {
		t.Fatalf("the reads of a pass are spread over %v: the test does not cover the case", spread)
	}
	if mons.Sub(health) < 20*time.Millisecond {
		t.Errorf("health %v, mons %v: every part has the time of its own read", health, mons)
	}
}

func epochDump(t *testing.T, r *sessionRunner, epoch int, crushVersion int) {
	t.Helper()
	editJSON(t, r.Runner, "osd_dump.json", func(m map[string]any) {
		m["epoch"] = epoch
		m["crush_version"] = crushVersion
	})
}

// The OSD map changes in the middle of a batch. The dump that is read after the CRUSH dump and the tree keep their
// meaning: what was read at the older epoch is not mixed with the newer one.
func TestEpochChangesInTheMiddleOfABatch(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	sr := sessionsOf(r)
	var crush int
	var dumps atomic.Int32
	var trees []string
	sr.Runner.SetHook(func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		switch spec.Name {
		case cephcmd.CmdOSDDump:
			if dumps.Add(1) == 2 {
				// the second dump of the pass is of a newer map, with the same CRUSH map
				editJSON(t, sr.Runner, "osd_dump.json", func(m map[string]any) { m["epoch"] = 42 })
				crush = 1
			}
		case cephcmd.CmdOSDTree:
			trees = append(trees, strings.Join(params, " "))
		}
		return cephcmd.Output{}, nil, false
	})
	c, _ := open(t, r, Options{})
	s := mustSnapshot(t, c, context.Background())
	if crush != 1 {
		t.Fatal("the dump was not read twice")
	}
	if s.Epoch != 42 {
		t.Errorf("snapshot epoch %d: the dump read after the CRUSH dump is the one that counts", s.Epoch)
	}
	if len(trees) == 0 || trees[len(trees)-1] != "42" {
		t.Errorf("the tree is read at the epoch of the dump, not at the one planned from status: %v", trees)
	}
	if st := s.Parts[PartOSDMap]; st.State != StateOK {
		t.Errorf("%+v", st)
	}
}

// A change of a person while a batch runs: what the batch read before the change is not shown after it.
func TestChangeDuringABatchMakesItsAnswersUnused(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	sr := sessionsOf(r)
	c, clk := open(t, r, Options{})
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	sr.gate = func(ctx context.Context, name cephcmd.Name, params []string) error {
		if name == cephcmd.CmdFSDump {
			once.Do(func() { close(started); <-release })
		}
		return nil
	}
	done := make(chan *Snapshot, 1)
	go func() { done <- mustSnapshot(t, c, context.Background()) }()
	<-started
	// the change: the map of the cluster is now newer than what the batch is about to hand over
	editJSON(t, sr.Runner, "osd_dump.json", func(m map[string]any) { m["epoch"] = 43 })
	editJSON(t, sr.Runner, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = 43 })
	c.Invalidate()
	close(release)
	s := <-done
	// the pass started again after the change: what it gives is the cluster after it
	if st := s.Parts[PartOSDMap]; s.Epoch != 43 || st.State != StateOK {
		t.Errorf("after the change: epoch %d, %+v (order %v)", s.Epoch, st, sr.order)
	}
	for _, p := range Parts() {
		if st := s.Parts[p]; st.State != StateOK {
			t.Errorf("part %s is not read again after the change: %+v", p, st)
		}
	}
	_ = clk
}

// A change during the first read costs one more clean read at most, ten in a row do not multiply it, and the status read
// is not cancelled by them.
func TestChangesDuringTheFirstReadCostOneMoreCleanReadAtMost(t *testing.T) {
	old := changeSettle
	changeSettle = 30 * time.Millisecond
	t.Cleanup(func() { changeSettle = old })
	measure := func(changes int, at cephcmd.Name) (sessions int, snap *Snapshot) {
		r := newSessionRunner(t, "squid", true)
		sr := sessionsOf(r)
		c, _ := open(t, r, Options{})
		var once sync.Once
		sr.gate = func(ctx context.Context, name cephcmd.Name, params []string) error {
			if name == at {
				once.Do(func() {
					for range changes {
						c.Invalidate()
					}
				})
			}
			return nil
		}
		snap = mustSnapshot(t, c, context.Background())
		sr.mu.Lock()
		defer sr.mu.Unlock()
		return sr.sessions, snap
	}
	clean, _ := measure(0, "")
	for _, c := range []struct {
		n  int
		at cephcmd.Name
	}{{1, cephcmd.CmdOSDDump}, {10, cephcmd.CmdOSDDump}, {1, cephcmd.CmdLogLast}, {10, cephcmd.CmdLogLast}, {1, cephcmd.CmdPoolStats}, {10, cephcmd.CmdPoolStats}} {
		n := c.n
		got, snap := measure(n, c.at)
		t.Logf("%d changes at %s: %d sessions, clean read %d", n, c.at, got, clean)
		if got > 2*clean {
			t.Errorf("%d changes cost %d sessions, a clean read %d", n, got, clean)
		}
		for _, p := range Parts() {
			if st := snap.Parts[p]; st.State != StateOK {
				t.Errorf("%d changes: part %s: %+v", n, p, st)
			}
		}
	}
}

// A second page asks while a batch runs: it waits for the pass and reads nothing twice.
func TestSecondAskDuringABatchReadsNothingTwice(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	sr := sessionsOf(r)
	c, _ := open(t, r, Options{})
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	sr.gate = func(ctx context.Context, name cephcmd.Name, params []string) error {
		if name == cephcmd.CmdOSDDump {
			once.Do(func() { close(started); <-release })
		}
		return nil
	}
	first := make(chan *Snapshot, 1)
	go func() { first <- mustSnapshot(t, c, context.Background()) }()
	<-started
	second := make(chan *Snapshot, 1)
	go func() { second <- mustSnapshot(t, c, context.Background()) }()
	time.Sleep(100 * time.Millisecond)
	select {
	case <-second:
		t.Fatal("the second ask did not wait for the pass")
	default:
	}
	close(release)
	<-first
	<-second
	sr.mu.Lock()
	defer sr.mu.Unlock()
	for _, name := range []string{"osd dump", "df detail", "mon dump", "pg dump pgs_brief"} {
		if n := count(sr.order, name); n > 2 {
			t.Errorf("%s ran %d times", name, n)
		}
	}
	if sr.batches > 2 {
		t.Errorf("%d batches for one pass", sr.batches)
	}
}

// Cancelling the pass stops the batch between two commands: no command starts after it, none runs after Close.
func TestCancelStopsTheBatchAndLeavesNothingRunning(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	sr := sessionsOf(r)
	c, _ := open(t, r, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	var n atomic.Int32
	sr.gate = func(ctx context.Context, name cephcmd.Name, params []string) error {
		if n.Add(1) == 4 {
			cancel()
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	if _, err := c.Snapshot(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	ran := sr.commands()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if sr.live.Load() != 0 {
		t.Errorf("%d commands still run", sr.live.Load())
	}
	if sr.commands() != ran || ran > 12 {
		t.Errorf("%d commands ran, %d after the cancel", ran, sr.commands()-ran)
	}
}

// The status that Probe read is the first status of the cluster: Open does not read it again, and the first snapshot
// does not wait for another read.
func TestOpenTakesTheStatusOfTheProbeAsTheFirst(t *testing.T) {
	r := fixtureRunner(t, "squid")
	p, err := Probe(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Open(context.Background(), r, Options{ExpectedFSID: p.FSID, Probed: &p, Interval: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if got := names(r.Calls()); got != "status" {
		t.Fatalf("commands after Probe and Open: %s, want the one status of Probe", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	snap := <-c.Watch(ctx)
	if snap == nil || snap.Parts[PartStatus].State != StateOK {
		t.Fatalf("the first snapshot has no status: %+v", snap)
	}
	// the parts pass that follows the first status needs no second status first: the first read of `status` of the lane
	// comes one interval later
	for range 100 {
		if len(r.Calls()) > 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = c.Close()
}

func statusWithEpoch(t *testing.T, r *cephcmdtest.Runner, epoch int) []byte {
	t.Helper()
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = epoch })
	return slices.Clone(r.File("status.json"))
}

// planWith is a plan of the pass with one answered slot.
func planWith(c *Cluster, r cephcmd.Runner, label string, answer []byte, started time.Time, gen uint64) *plan {
	pctx, cancel := context.WithCancel(context.Background())
	sl := &slot{cmd: cephcmd.Status(), label: label, key: keyOf(cephcmd.Status().ArgvFor(0), label), gen: gen, done: make(chan struct{}),
		out: cephcmd.Output{Stdout: answer}, at: c.now(), started: started}
	close(sl.done)
	p := &plan{c: c, ctx: pctx, cancel: cancel, slots: []*slot{sl}}
	return p
}

func statusEpoch(c *Cluster) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.st.status.OSDMap.Epoch
}

// An older status of a batch, taken after a newer one of the status lane, does not replace it.
func TestOlderStatusOfABatchDoesNotReplaceANewerOne(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, _ := open(t, r, Options{})
	old := statusWithEpoch(t, r, 41)
	started := time.Now().Add(-time.Minute)
	statusWithEpoch(t, r, 50)
	if err := c.readStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.WithValue(context.Background(), planKey{}, planWith(c, r, "mon1", old, started, c.gen.Load())), labelKey{}, "mon1")
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if got := statusEpoch(c); got != 50 {
		t.Errorf("the epoch is %d: the older status replaced the newer", got)
	}
	// a newer one does replace it
	ctx = context.WithValue(context.WithValue(context.Background(), planKey{}, planWith(c, r, "mon1", old, time.Now().Add(time.Minute), c.gen.Load())), labelKey{}, "mon1")
	if err := c.readStatus(ctx); err != nil {
		t.Fatal(err)
	}
	if got := statusEpoch(c); got != 41 {
		t.Errorf("the epoch is %d: a newer read was not taken", got)
	}
}

// An answer that a batch read before a change is not given to the pass after it: the command is read by itself.
func TestAnswerOfABatchBeforeAChangeIsNotTaken(t *testing.T) {
	r := newSessionRunner(t, "squid", true)
	sr := sessionsOf(r)
	c, _ := open(t, r, Options{})
	p := planWith(c, r, "", []byte(`{"fsid":"x"}`), time.Now(), c.gen.Load())
	p.slots[0].key = keyOf(cephcmd.MonDump().ArgvFor(0), "")
	p.slots[0].cmd = cephcmd.MonDump()
	ctx := context.WithValue(context.Background(), planKey{}, p)
	c.Invalidate()
	if _, _, sl, err := run(c, ctx, 0, cephcmd.MonDump()); err != nil || sl != nil {
		t.Fatalf("the slot of before the change was used: %v %v", sl, err)
	}
	if count(sr.order, "mon dump") != 1 {
		t.Errorf("the command was not read by itself: %v", sr.order)
	}
}

// One part whose command always runs into its time limit: what the other parts need, with the runner as it was and with
// batches. The numbers are in the log; the rest must not be worse.
func TestOnePartThatAlwaysTimesOutCostsTheOthersNothingMore(t *testing.T) {
	type result struct {
		sessions, commands int
		wall               time.Duration
		ok                 int
	}
	oldSettle := changeSettle
	t.Cleanup(func() { changeSettle = oldSettle })
	var res [2]result
	for i, batch := range []bool{false, true} {
		r := newSessionRunner(t, "squid", batch)
		sr := sessionsOf(r)
		sr.cost = 20 * time.Millisecond
		sr.Runner.SetHook(func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
			if spec.Name == cephcmd.CmdFSDump {
				time.Sleep(20 * time.Millisecond)
				return cephcmd.Output{}, fmt.Errorf("limit: %w", context.DeadlineExceeded), true
			}
			return cephcmd.Output{}, nil, false
		})
		c, clk := open(t, r, Options{})
		start := time.Now()
		var s *Snapshot
		for range 6 {
			s = mustSnapshot(t, c, context.Background())
			clk.add(6 * time.Minute)
		}
		sr.mu.Lock()
		res[i] = result{sr.sessions, sr.commands2(), time.Since(start), 0}
		sr.mu.Unlock()
		for _, p := range Parts() {
			if s.Parts[p].State == StateOK {
				res[i].ok++
			}
		}
	}
	t.Logf("one command that always times out, a first read and 5 more passes: plain runner %+v, batches %+v", res[0], res[1])
	if res[1].ok != res[0].ok || res[0].ok < len(Parts())-1 {
		t.Errorf("parts ok: %d with batches, %d without", res[1].ok, res[0].ok)
	}
	if res[1].sessions > res[0].sessions/2 || res[1].commands > res[0].commands+4 || res[1].wall > res[0].wall {
		t.Errorf("worse with batches: %+v against %+v", res[1], res[0])
	}
}
