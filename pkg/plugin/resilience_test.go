package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"github.com/omniviewdev/plugin-sdk/pkg/types"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

func kindOf(t *testing.T, typ string) *kind {
	t.Helper()
	for _, k := range kinds {
		if k.typ == typ {
			return k
		}
	}
	t.Fatalf("no kind %s", typ)
	return nil
}

type captureEmitter struct {
	coverage *resource.SourceCoverage
	done     context.CancelFunc
}

func (e *captureEmitter) Snapshot(context.Context, []resource.SourceObservation) error { return nil }
func (e *captureEmitter) EndSnapshot(_ context.Context, c resource.SourceCoverage, _ string) error {
	e.coverage = &c
	e.done()
	return nil
}
func (e *captureEmitter) Changes(context.Context, []resource.SourceChange, *resource.SourceCoverage) error {
	return nil
}
func (e *captureEmitter) Reset(context.Context, string, string) error { return nil }

// TestCutPGListSaysSo: a problem-PG list cut at the snapshot limit reports
// the real total and partial coverage in a list and in a watch.
func TestCutPGListSaysSo(t *testing.T) {
	now := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	snap := &cluster.Snapshot{FSID: testFSID, Time: now, Seq: 1, Conn: cluster.Connection{State: cluster.ConnOK},
		Parts:           map[cluster.Part]cluster.Status{cluster.PartPGs: {State: cluster.StateOK, DataAt: now}},
		ProblemPGs:      []cluster.PG{{ID: "1.0", Pool: 1, State: "down"}, {ID: "1.1", Pool: 1, State: "down"}},
		ProblemPGsTotal: 5000, ProblemPGsTruncated: true}
	s := &session{changed: make(chan struct{})}
	s.publish(snap)
	k := kindOf(t, typePG)
	page, err := k.enumerate(context.Background(), s, resource.EnumerateRequest{Target: target("lab", typePG, nil)})
	if err != nil {
		t.Fatal(err)
	}
	if page.Count.Value == nil || *page.Count.Value != "5000" || page.Coverage.Kind != "partial" || !strings.Contains(page.Coverage.Reason, "5000") {
		t.Fatalf("count %+v coverage %+v", page.Count, page.Coverage)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e := &captureEmitter{done: cancel}
	_ = k.source(ctx, s, resource.SourceRequest{Target: target("lab", typePG, nil)}, e)
	if e.coverage == nil || e.coverage.Enumeration != resource.EnumerationPartial || !slices.ContainsFunc(e.coverage.Limitations, func(l string) bool { return strings.Contains(l, "5000") }) {
		t.Fatalf("watch coverage %+v", e.coverage)
	}
	// A list that is not cut is complete.
	snap2 := *snap
	snap2.Seq, snap2.ProblemPGsTotal, snap2.ProblemPGsTruncated = 2, 2, false
	s.publish(&snap2)
	page, err = k.enumerate(context.Background(), s, resource.EnumerateRequest{Target: target("lab", typePG, nil)})
	if err != nil || *page.Count.Value != "2" || page.Coverage.Kind != "complete" {
		t.Fatalf("uncut: %+v %+v %v", page.Count, page.Coverage, err)
	}
}

// TestLostConnectionThroughTheTransport: after the connection is lost, the
// records name every part as stale with its cause, the cluster record says
// so, and every action answer carries how old its data is and is not
// verified.
func TestLostConnectionThroughTheTransport(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	pinned, _ := h.pinned(ctx, t, "full")
	session, _ := h.sessionOf(t, "full")
	waitFor(t, session, allRead)
	h.fixtures.SetHook(func(context.Context, cephcmd.Spec, []string, int) (cephcmd.Output, error, bool) {
		return cephcmd.Output{}, fmt.Errorf("ssh: %w", cephcmd.ErrTransport), true
	})
	waitFor(t, session, func(s *cluster.Snapshot) bool { return s.Conn.State == cluster.ConnLost })

	osds, err := h.list(pinned, t, "full", typeOSD)
	if err != nil || len(osds) == 0 {
		t.Fatalf("osds: %v", err)
	}
	unread, _ := bodyMap(t, osds[0])["unread"].([]any)
	if len(unread) == 0 {
		t.Fatal("an OSD record of a lost cluster names no stale part")
	}
	for _, u := range unread {
		n := u.(map[string]any)
		if n["state"] != "stale" || n["cause"] != "connection_lost" || n["data_at"] == nil {
			t.Errorf("unread %v", n)
		}
	}
	clusters, err := h.list(pinned, t, "full", typeCluster)
	if err != nil {
		t.Fatal(err)
	}
	c := bodyMap(t, clusters[0])
	if conn, _ := c["connection"].(map[string]any); conn["state"] != "lost" || conn["since"] == nil {
		t.Errorf("connection %v", c["connection"])
	}
	if c["data_as_of"] == nil || c["manager"] == nil {
		t.Errorf("cluster record lacks data_as_of or manager: %v", c)
	}
	for _, a := range []resource.ActionRequest{
		{Action: actionSurvival, Input: mustValue(t, map[string]any{})},
		{Action: actionNextActions, Input: mustValue(t, map[string]any{})},
		{Action: actionExplainOSD, Input: mustValue(t, map[string]any{"osd": 3})},
		{Action: actionLocatePG, Input: mustValue(t, map[string]any{"pg": "1.0"})},
	} {
		a.Route = resource.AccessRoute{Connection: "full"}
		value, err := h.client.Action(pinned, a)
		if err != nil {
			t.Fatalf("%s: %v", a.Action, err)
		}
		native, err := resource.NativeFromValue(value)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(native)
		var out struct {
			Data struct {
				At         *time.Time `json:"at"`
				OldestAt   *time.Time `json:"oldest_at"`
				Stale      bool       `json:"stale"`
				Connection struct {
					State string `json:"state"`
				} `json:"connection"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if out.Data.At == nil || out.Data.OldestAt == nil || !out.Data.Stale || out.Data.Connection.State != "lost" {
			t.Errorf("%s data %+v", a.Action, out.Data)
		}
		if strings.Contains(string(raw), `"verified"`) {
			t.Errorf("%s says verified from stale data", a.Action)
		}
	}
	status, err := h.client.CheckConnection(ctx, "full")
	if err != nil || status.Status != types.ConnectionStatusUnavailable {
		t.Errorf("check: %+v %v", status, err)
	}
}

// TestWrongClusterStopsTheSession: another fsid ends the session: reads fail
// with CONFLICT and old data is not served as the new cluster's.
func TestWrongClusterStopsTheSession(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	pinned, _ := h.pinned(ctx, t, "full")
	session, _ := h.sessionOf(t, "full")
	waitFor(t, session, func(s *cluster.Snapshot) bool { return s.Parts[cluster.PartOSDMap].State == cluster.StateOK })
	var status map[string]any
	if err := json.Unmarshal(h.fixtures.File("status.json"), &status); err != nil {
		t.Fatal(err)
	}
	status["fsid"] = "11111111-2222-3333-4444-555555555555"
	raw, _ := json.Marshal(status)
	h.fixtures.Set("status.json", raw)
	waitFor(t, session, func(s *cluster.Snapshot) bool { return s.Conn.State == cluster.ConnMismatch })
	for _, typ := range []string{typeCluster, typeOSD, typePool} {
		_, err := h.list(pinned, t, "full", typ)
		if codeOf(err) != "CONFLICT" || !strings.Contains(err.Error(), "11111111-2222-3333-4444-555555555555") {
			t.Errorf("%s: %v", typ, err)
		}
	}
	_, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionNextActions, Input: mustValue(t, map[string]any{})})
	if codeOf(err) != "CONFLICT" {
		t.Errorf("action: %v", err)
	}
	check, err := h.client.CheckConnection(ctx, "full")
	if err != nil || check.Status != types.ConnectionStatusError {
		t.Errorf("check %+v %v", check, err)
	}
}

// TestStartWithoutAManager: a cluster whose manager does not answer starts
// in seconds, with the manager parts saying why they are not read.
func TestStartWithoutAManager(t *testing.T) {
	h := newHarness(t)
	var status map[string]any
	if err := json.Unmarshal(h.fixtures.File("status.json"), &status); err != nil {
		t.Fatal(err)
	}
	status["mgrmap"].(map[string]any)["available"] = false
	raw, _ := json.Marshal(status)
	h.fixtures.Set("status.json", raw)
	h.fixtures.SetHook(func(ctx context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Service == cephcmd.ServiceMgr { // a manager command would hang
			<-ctx.Done()
			return cephcmd.Output{}, ctx.Err(), true
		}
		return cephcmd.Output{}, nil, false
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("start took %v", d)
	}
	pinned, _ := h.pinned(ctx, t, "full")
	session, _ := h.sessionOf(t, "full")
	waitFor(t, session, func(s *cluster.Snapshot) bool { return s.Parts[cluster.PartOSDMap].State == cluster.StateOK })
	_, err := h.list(pinned, t, "full", typePG)
	if codeOf(err) != "UNAVAILABLE" || !strings.Contains(err.Error(), "manager") {
		t.Errorf("PGs without a manager: %v", err)
	}
	clusters, err := h.list(pinned, t, "full", typeCluster)
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := bodyMap(t, clusters[0])["manager"].(map[string]any); m["state"] != "none" {
		t.Errorf("manager %v", m)
	}
}

// TestNoQuorumAtStart: monitors that Ceph itself reports as not answering make the start fail with words that say so.
func TestNoQuorumAtStart(t *testing.T) {
	h := newHarness(t)
	h.fixtures.SetHook(func(ctx context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		return cephcmd.Output{ExitCode: 1, Stderr: []byte("[errno 110] RADOS timed out (error connecting to the cluster)")}, nil, true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := h.client.StartConnection(ctx, "full")
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "quorum") {
		t.Fatalf("start without quorum: %v", err)
	}
}

// TestNoAnswerAtStart: a `status` that does not finish in its time limit proves nothing about the quorum, and the
// words say both possible causes.
func TestNoAnswerAtStart(t *testing.T) {
	h := newHarness(t)
	h.fixtures.SetHook(func(ctx context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		return cephcmd.Output{}, fmt.Errorf("runner: %w", context.DeadlineExceeded), true
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := h.client.StartConnection(ctx, "full")
	text := ""
	if err != nil {
		text = strings.ToLower(err.Error())
	}
	if !strings.Contains(text, "quorum") || !strings.Contains(text, "too slow") {
		t.Fatalf("start with no answer: %v", err)
	}
}

// allRead: no part is pending any more.
func allRead(s *cluster.Snapshot) bool {
	for _, st := range s.Parts {
		if st.State == cluster.StatePending {
			return false
		}
	}
	return true
}

// waitFor waits for a snapshot of the session that satisfies ok.
func waitFor(t *testing.T, s *session, ok func(*cluster.Snapshot) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var version uint64
	for {
		snap, v, err := s.next(ctx, version)
		if err != nil {
			t.Fatalf("waiting: %v", err)
		}
		if ok(snap) {
			return
		}
		version = v
	}
}

// TestLateStopKeepsTheNewerSession: the stop of an abandoned older session
// does not remove the catalog entry of the session that replaced it.
func TestLateStopKeepsTheNewerSession(t *testing.T) {
	h := newHarness(t)
	older, newer := &session{}, &session{}
	p := h.provider
	p.mu.Lock()
	p.fsids["lab"], p.owners["lab"] = testFSID, newer
	p.sessions.set("lab", newer)
	p.mu.Unlock()
	p.forget("lab", older)
	p.mu.RLock()
	_, kept := p.fsids["lab"]
	p.mu.RUnlock()
	if s, ok := p.sessions.get("lab"); !kept || !ok || s != newer {
		t.Fatal("a late stop removed the newer session")
	}
	p.forget("lab", newer)
	p.mu.RLock()
	_, kept = p.fsids["lab"]
	p.mu.RUnlock()
	if kept {
		t.Fatal("the session's own stop kept its entry")
	}
}

// TestUnreadMapIsNotNotFound: while the OSD map cannot be read, an OSD or a
// pool is never said not to exist.
func TestUnreadMapIsNotNotFound(t *testing.T) {
	h := newHarness(t)
	h.fixtures.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdOSDDump {
			return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil, true
		}
		return cephcmd.Output{}, nil, false
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "full")
	pinned, _ := h.pinned(ctx, t, "full")
	for _, a := range []resource.ActionRequest{
		{Action: actionSurvival, Input: mustValue(t, map[string]any{"pool": "rep_host"})},
		{Action: actionExplainOSD, Input: mustValue(t, map[string]any{"osd": 3})},
		{Action: actionPoolPlacement, Input: mustValue(t, map[string]any{"pool": "rep_host"})},
	} {
		a.Route = resource.AccessRoute{Connection: "full"}
		_, err := h.client.Action(pinned, a)
		if codeOf(err) != "FORBIDDEN" || !strings.Contains(err.Error(), "OSD map") {
			t.Errorf("%s: %v", a.Action, err)
		}
	}
}

// TestPoolPlacementPagesSayTheirEpoch: a page names the OSD map epoch, and a
// page asked for with another epoch says that the epoch changed.
func TestPoolPlacementPagesSayTheirEpoch(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "full")
	pinned, _ := h.pinned(ctx, t, "full")
	page := func(in map[string]any) map[string]any {
		t.Helper()
		v, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionPoolPlacement, Input: mustValue(t, in)})
		if err != nil {
			t.Fatal(err)
		}
		native, err := resource.NativeFromValue(v)
		if err != nil {
			t.Fatal(err)
		}
		return native.(map[string]any)
	}
	first := page(map[string]any{"pool": "rep_host"})
	epoch, ok := first["epoch"].(int64)
	if !ok || epoch == 0 || first["epoch_changed"] == true {
		t.Fatalf("first page %v", first)
	}
	if again := page(map[string]any{"pool": "rep_host", "epoch": epoch}); again["epoch_changed"] == true {
		t.Errorf("same epoch: %v", again["epoch_changed"])
	}
	if other := page(map[string]any{"pool": "rep_host", "epoch": epoch - 1}); other["epoch_changed"] != true {
		t.Errorf("older epoch: %v", other["epoch_changed"])
	}
}

// TestQuietClusterRecordIsStable: a snapshot that differs only in its times
// gives the same cluster record.
func TestQuietClusterRecordIsStable(t *testing.T) {
	now := time.Date(2026, 12, 27, 8, 0, 30, 0, time.UTC)
	snap := &cluster.Snapshot{FSID: testFSID, Time: now, Seq: 1, Conn: cluster.Connection{State: cluster.ConnOK},
		Parts: map[cluster.Part]cluster.Status{
			cluster.PartStatus: {State: cluster.StateOK, DataAt: now, CheckedAt: now},
			cluster.PartOSDMap: {State: cluster.StateOK, DataAt: now.Add(-20 * time.Second), CheckedAt: now},
			cluster.PartPGs:    {State: cluster.StateFailed, CheckedAt: now, Cause: cluster.CauseTimeout},
		}}
	later := *snap
	later.Time, later.Seq = now.Add(10*time.Second), 2
	later.Parts = map[cluster.Part]cluster.Status{
		cluster.PartStatus: {State: cluster.StateOK, DataAt: later.Time, CheckedAt: later.Time},
		cluster.PartOSDMap: {State: cluster.StateOK, DataAt: later.Time, CheckedAt: later.Time},
		cluster.PartPGs:    {State: cluster.StateFailed, CheckedAt: later.Time, Cause: cluster.CauseTimeout},
	}
	a, err := buildCluster(snap, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := buildCluster(&later, nil)
	if err != nil {
		t.Fatal(err)
	}
	ja, jb := a[0].Raw, b[0].Raw
	if string(ja) != string(jb) {
		t.Errorf("record changed with the times only:\n%s\n%s", ja, jb)
	}
	if !strings.Contains(string(ja), `"data_as_of":"2026-12-27T08:00:00Z"`) {
		t.Errorf("no data as of: %s", ja)
	}
}

// TestOneClusterTwoConnections: the second connection to the same cluster
// does not start and names the first.
func TestOneClusterTwoConnections(t *testing.T) {
	h := newHarness(t)
	file, err := os.ReadFile(h.ceph)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.ceph, append(file, "  - {id: twin, hosts: [ceph3.lan], run: {mode: plain}}\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	_, err = h.client.StartConnection(ctx, "twin")
	if codeOf(err) != "CONFLICT" || !strings.Contains(err.Error(), "full") {
		t.Fatalf("second connection to one cluster: %v", err)
	}
}

// A watch opened while the first read of its part is still on its way waits for it: the host would otherwise stop
// following the type, and log a failure for each type at every connect.
func TestWatchWaitsForAPartThatIsBeingRead(t *testing.T) {
	now := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	early := &cluster.Snapshot{FSID: testFSID, Time: now, Seq: 1, Conn: cluster.Connection{State: cluster.ConnOK},
		Parts: map[cluster.Part]cluster.Status{cluster.PartPGs: {State: cluster.StatePending}}}
	s := &session{changed: make(chan struct{})}
	s.publish(early)
	k := kindOf(t, typePG)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	watch, stop := context.WithCancel(ctx)
	e := &captureEmitter{done: stop}
	ended := make(chan error, 1)
	go func() { ended <- k.source(watch, s, resource.SourceRequest{Target: target("lab", typePG, nil)}, e) }()
	select {
	case err := <-ended:
		t.Fatalf("the watch ended before the part was read: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	read := *early
	read.Seq, read.Parts = 2, map[cluster.Part]cluster.Status{cluster.PartPGs: {State: cluster.StateOK, DataAt: now}}
	s.publish(&read)
	if err := <-ended; err != nil && watch.Err() == nil {
		t.Fatalf("%v", err)
	}
	if e.coverage == nil {
		t.Fatal("the watch sent no snapshot once the part was read")
	}
	// A part that cannot be read is said at once.
	denied := *early
	denied.Seq, denied.Parts = 3, map[cluster.Part]cluster.Status{cluster.PartPGs: {State: cluster.StateDenied}}
	s.publish(&denied)
	if err := k.source(ctx, s, resource.SourceRequest{Target: target("lab", typePG, nil)}, &captureEmitter{done: func() {}}); codeOf(classifier{}.ClassifyError(err)) != "FORBIDDEN" {
		t.Fatalf("a denied part ends the watch: %v", err)
	}
}
