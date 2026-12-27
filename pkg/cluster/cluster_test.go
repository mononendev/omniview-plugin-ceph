package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
)

const fixtureFSID = "d6b2b6a4-5f3c-4c8e-9a51-2f0c1e7b9a10"

var releases = []string{"reef", "squid", "tentacle"}

func fixtureRunner(t testing.TB, rel string) *cephcmdtest.Runner {
	t.Helper()
	r, err := cephcmdtest.NewRunner(filepath.Join("..", "cephcmd", "testdata", "fixtures", rel))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// clock is a manual clock for refresh decisions.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func open(t testing.TB, r cephcmd.Runner, opts Options) (*Cluster, *clock) {
	t.Helper()
	if opts.ExpectedFSID == "" {
		opts.ExpectedFSID = fixtureFSID
	}
	c, err := Open(context.Background(), r, opts)
	if err != nil {
		t.Fatal(err)
	}
	clk := &clock{t: time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)}
	c.now = clk.now
	return c, clk
}

func mustSnapshot(t testing.TB, c *Cluster, ctx context.Context) *Snapshot {
	t.Helper()
	s, err := c.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func names(calls []cephcmd.Name) string {
	s := make([]string, len(calls))
	for i, c := range calls {
		s[i] = string(c)
	}
	return strings.Join(s, ",")
}

// editJSON changes a fixture file.
func editJSON(t testing.TB, r *cephcmdtest.Runner, file string, edit func(m map[string]any)) {
	t.Helper()
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(r.File(file)))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	r.Set(file, b)
}

func TestOpenVerifiesFSIDAndRelease(t *testing.T) {
	r := fixtureRunner(t, "squid")
	_, err := Open(context.Background(), r, Options{ExpectedFSID: "11111111-2222-3333-4444-555555555555"})
	var mm *FSIDMismatchError
	if !errors.As(err, &mm) || mm.Actual != fixtureFSID {
		t.Fatalf("mismatch not reported: %v", err)
	}
	if _, err := Open(context.Background(), r, Options{}); err == nil {
		t.Fatal("empty fsid accepted")
	}
	editJSON(t, r, "status.json", func(m map[string]any) { m["monmap"].(map[string]any)["min_mon_release_name"] = "quincy" })
	var re *ReleaseError
	if _, err := Open(context.Background(), r, Options{ExpectedFSID: strings.ToUpper(fixtureFSID)}); !errors.As(err, &re) {
		t.Fatalf("old release not refused: %v", err)
	}
	p, err := Probe(context.Background(), fixtureRunner(t, "tentacle"))
	if err != nil || p.FSID != fixtureFSID || p.Release != cephcmd.Tentacle {
		t.Fatalf("probe %+v %v", p, err)
	}
}

func TestSnapshotFromFixtures(t *testing.T) {
	for _, rel := range releases {
		t.Run(rel, func(t *testing.T) {
			r := fixtureRunner(t, rel)
			c, _ := open(t, r, Options{})
			s, err := c.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range Parts() {
				if st := s.Parts[p]; st.State != StateOK {
					t.Errorf("part %s: %+v", p, st)
				}
			}
			if s.Release.Name != rel || !s.Release.Tested || s.Release.Mixed {
				t.Errorf("release %+v", s.Release)
			}
			if s.Placement() == nil {
				t.Fatalf("no placement: %s", s.PlacementError)
			}
			if s.Epoch != 41 || len(s.Hosts) != 6 || len(s.Pools) != 11 {
				t.Errorf("epoch %d hosts %d pools %d", s.Epoch, len(s.Hosts), len(s.Pools))
			}
			// The hosts of the fixture hold their OSDs in shelf buckets.
			if h := s.Hosts[0]; h.Name != "host00" || !slices.Equal(h.OSDs, []int32{0, 1, 2, 3, 4, 5}) {
				t.Errorf("host with shelves %+v", h)
			}
			byID := map[int32]OSD{}
			for _, o := range s.OSDs {
				byID[o.ID] = o
			}
			if o := byID[3]; o.Up || !o.In || o.Host != "host00" || o.Class != "nvme" || o.KB == nil || o.Version == "" {
				t.Errorf("osd.3 %+v", o)
			}
			if o := byID[20]; o.Exists {
				t.Errorf("osd.20 must not exist: %+v", o)
			}
			if !slices.Contains(s.Flags, "noout") {
				t.Errorf("flags %v", s.Flags)
			}
			if s.Health == nil || len(s.Health.Checks) == 0 || s.Health.Checks[0].Details == nil && s.Health.Checks[1].Details == nil {
				t.Errorf("health %+v", s.Health)
			}
			if s.ProblemPGsTotal != 165 || len(s.ProblemPGs) != 165 {
				t.Errorf("problem PGs %d/%d", len(s.ProblemPGs), s.ProblemPGsTotal)
			}
			for _, cfg := range s.Config {
				if cfg.Value != "" || !cfg.ValueHidden {
					t.Errorf("config value shown without opt-in: %+v", cfg)
				}
			}
			if len(s.Mons) != 3 || s.Mons[0].InQuorum == nil || !*s.Mons[0].InQuorum {
				t.Errorf("mons %+v", s.Mons)
			}
			if r.Overlapped() {
				t.Error("commands overlapped")
			}
		})
	}
}

func TestSensitiveConfigHidesSecrets(t *testing.T) {
	r := fixtureRunner(t, "reef")
	c, _ := open(t, r, Options{Sensitive: true})
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(s)
	if bytes.Contains(b, []byte("FIXTURESECRETVALUE")) {
		t.Fatal("secret configuration value in the snapshot")
	}
	shown := false
	for _, cfg := range s.Config {
		if cfg.Name == "osd_pool_default_size" && cfg.Value == "3" {
			shown = true
		}
		if cfg.Secret && (cfg.Value != "" || !cfg.ValueHidden) {
			t.Errorf("secret shown: %+v", cfg)
		}
	}
	if !shown {
		t.Fatal("opted-in value missing")
	}
}

func TestRefreshByChange(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	ctx := context.Background()
	if _, err := c.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	first := r.Calls()
	if len(first) < len(Parts()) {
		t.Fatalf("first refresh read %s", names(first))
	}
	// Nothing changed, interval not elapsed: status only.
	clk.add(10 * time.Second)
	if _, err := c.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	if got := names(r.Calls()); got != "status" {
		t.Fatalf("unchanged cluster read %s", got)
	}
	// Usage interval: OSD and pool usage (later than the usage interval and the gap after the first read, which grows
	// with the time a read takes, also under the race detector).
	clk.add(2 * time.Minute)
	mustSnapshot(t, c, ctx)
	// The last status confirms the fsid before the answers, which carry none, are kept.
	if got := names(r.Calls()); got != "status,osd df tree,df detail,osd pool stats,status" {
		t.Fatalf("usage cycle read %s", got)
	}
	// Epoch change with the same crush_version: no CRUSH dump.
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = 42 })
	editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = 42 })
	clk.add(time.Second)
	s, _ := c.Snapshot(ctx)
	got := r.Calls()
	if slices.Contains(got, cephcmd.CmdOSDCrushDump) || !slices.Contains(got, cephcmd.CmdOSDDump) || !slices.Contains(got, cephcmd.CmdPGDumpBrief) {
		t.Fatalf("epoch change read %s", names(got))
	}
	if s.Epoch != 42 || s.Placement() == nil || s.Placement().Key().Epoch != 42 {
		t.Fatalf("epoch %d, placement %v", s.Epoch, s.PlacementError)
	}
	// Health change: health detail.
	editJSON(t, r, "status.json", func(m map[string]any) { m["health"].(map[string]any)["status"] = "HEALTH_ERR" })
	clk.add(time.Second)
	mustSnapshot(t, c, ctx)
	if got := names(r.Calls()); got != "status,health detail,status" {
		t.Fatalf("health change read %s", got)
	}
	// Slow interval: everything slow.
	clk.add(6 * time.Minute)
	mustSnapshot(t, c, ctx)
	got = r.Calls()
	for _, n := range []cephcmd.Name{cephcmd.CmdOSDMetadata, cephcmd.CmdConfigDump, cephcmd.CmdVersions, cephcmd.CmdCrashLs, cephcmd.CmdDeviceLs} {
		if !slices.Contains(got, n) {
			t.Errorf("slow cycle did not read %s: %s", n, names(got))
		}
	}
}

// TestEpochChangesDuringRefresh: the CRUSH map changes between the two
// osd dumps of one attempt; the part retries and gets one epoch.
func TestEpochChangesDuringRefresh(t *testing.T) {
	r := fixtureRunner(t, "tentacle")
	base := r.File("osd_dump.json")
	dumpWith := func(epoch, cv int) []byte {
		var m map[string]any
		d := json.NewDecoder(bytes.NewReader(base))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			t.Fatal(err)
		}
		m["epoch"], m["crush_version"] = epoch, cv
		b, _ := json.Marshal(m)
		return b
	}
	var mu sync.Mutex
	dumps := 0
	versions := []int{17, 18, 18} // first attempt sees a change, second is stable
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		if spec.Name != cephcmd.CmdOSDDump {
			return cephcmd.Output{}, nil, false
		}
		mu.Lock()
		defer mu.Unlock()
		cv := versions[min(dumps, len(versions)-1)]
		dumps++
		return cephcmd.Output{Stdout: dumpWith(40+dumps, cv)}, nil, true
	}
	// status reports the epoch of the last dump, which the part ends at.
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = 44 })
	c, clk := open(t, r, Options{})
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st := s.Parts[PartOSDMap]
	if st.State != StateOK || s.CrushVersion == nil || *s.CrushVersion != 18 {
		t.Fatalf("part %+v crush version %v", st, s.CrushVersion)
	}
	calls := r.Calls()
	n := 0
	for _, c := range calls {
		if c == cephcmd.CmdOSDCrushDump {
			n++
		}
	}
	if n != 2 || dumps != 4 {
		t.Fatalf("crush dumps %d, osd dumps %d: %s", n, dumps, names(calls))
	}
	if s.Placement() == nil || s.Placement().Key().Epoch != s.Epoch {
		t.Fatalf("placement epoch differs: %v", s.PlacementError)
	}

	// A map that never settles: bounded attempts, last good data kept.
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		if spec.Name != cephcmd.CmdOSDDump {
			return cephcmd.Output{}, nil, false
		}
		mu.Lock()
		defer mu.Unlock()
		dumps++
		return cephcmd.Output{Stdout: dumpWith(100+dumps, 100+dumps)}, nil, true
	}
	editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = 99 })
	dumps = 0
	clk.add(time.Minute) // after the gap of the last read
	s2, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st = s2.Parts[PartOSDMap]
	if st.State != StateStale || st.Cause != CauseInconsistent || dumps != 2*maxMapAttempts {
		t.Fatalf("unsettled map: %+v after %d dumps", st, dumps)
	}
	if s2.Epoch != s.Epoch || s2.Placement() != s.Placement() || st.DataAt != s.Parts[PartOSDMap].DataAt {
		t.Fatal("last good OSD map not kept")
	}
}

func TestDeniedAndUnsupportedParts(t *testing.T) {
	r := fixtureRunner(t, "reef")
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		switch spec.Name {
		case cephcmd.CmdConfigDump:
			return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil, true
		case cephcmd.CmdProgress:
			return cephcmd.Output{ExitCode: 95, Stderr: []byte("Error EOPNOTSUPP: Module 'progress' is not enabled (required by command 'progress json'): use `ceph mgr module enable progress` to enable it")}, nil, true
		}
		return cephcmd.Output{}, nil, false
	}
	c, clk := open(t, r, Options{})
	s, _ := c.Snapshot(context.Background())
	if st := s.Parts[PartConfig]; st.State != StateDenied || st.HasData() || st.Cause != "denied" || !slices.Contains(st.Commands, cephcmd.CmdConfigDump) {
		t.Fatalf("config %+v", st)
	}
	if st := s.Parts[PartProgress]; st.State != StateUnsupported {
		t.Fatalf("progress %+v", st)
	}
	if s.Config == nil || len(s.Config) != 0 {
		t.Fatal("denied part must give an empty list, marked by its status")
	}
	if s.Parts[PartOSDMap].State != StateOK {
		t.Fatal("other parts must still be read")
	}
	// Denied parts are not retried on every cycle.
	r.Calls()
	clk.add(time.Minute)
	mustSnapshot(t, c, context.Background())
	if got := r.Calls(); slices.Contains(got, cephcmd.CmdConfigDump) {
		t.Fatalf("denied part retried early: %s", names(got))
	}
	clk.add(5 * time.Minute)
	mustSnapshot(t, c, context.Background())
	if got := r.Calls(); !slices.Contains(got, cephcmd.CmdConfigDump) {
		t.Fatalf("denied part not retried after the slow interval: %s", names(got))
	}
}

// TestSlowCommands: a command that times out marks its part stale (with the
// old data) and the cycle goes on; a caller deadline aborts the cycle
// without marking parts.
func TestSlowCommands(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	first, _ := c.Snapshot(context.Background())
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdOSDDFTree {
			return cephcmd.Output{}, fmt.Errorf("runner: %w", context.DeadlineExceeded), true
		}
		return cephcmd.Output{}, nil, false
	}
	clk.add(time.Minute)
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st := s.Parts[PartUsage]
	if st.State != StateStale || st.Cause != CauseTimeout || st.DataAt != first.Parts[PartUsage].DataAt {
		t.Fatalf("usage %+v", st)
	}
	// After a manager timeout the other manager parts wait for the next pass, which tries them first.
	if s.Parts[PartPoolUsage].DataAt != first.Parts[PartPoolUsage].DataAt {
		t.Fatal("a manager part was read after a manager timeout in the same pass")
	}
	clk.add(time.Minute)
	s = mustSnapshot(t, c, context.Background())
	if s.Parts[PartPoolUsage].State != StateOK || s.Parts[PartPoolUsage].DataAt != clk.now() {
		t.Fatal("cycle stopped after a slow command")
	}
	if s.OSDs[0].KB == nil {
		t.Fatal("stale usage dropped")
	}

	// The caller's deadline: the runner blocks until ctx ends.
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdStatus {
			<-ctx.Done()
			return cephcmd.Output{}, ctx.Err(), true
		}
		return cephcmd.Output{}, nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	clk.add(time.Second)
	s2, err := c.Snapshot(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline error, got %v", err)
	}
	if s2.Parts[PartStatus].State != StateOK {
		t.Fatalf("cancellation marked status %+v", s2.Parts[PartStatus])
	}
}

func TestConnectionLostAndBack(t *testing.T) {
	r := fixtureRunner(t, "tentacle")
	c, clk := open(t, r, Options{})
	mustSnapshot(t, c, context.Background())
	r.Calls()
	lost := true
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		if lost {
			return cephcmd.Output{}, fmt.Errorf("ssh: connection reset: %w", cephcmd.ErrTransport), true
		}
		return cephcmd.Output{}, nil, false
	}
	clk.add(time.Minute)
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.Conn.State != ConnLost || s.Conn.Since.IsZero() {
		t.Fatalf("conn %+v", s.Conn)
	}
	if s.Parts[PartStatus].State != StateStale || s.Health == nil || len(s.OSDs) == 0 {
		t.Fatal("last good data not kept while lost")
	}
	if got := names(r.Calls()); got != "status" {
		t.Fatalf("cycle continued after transport loss: %s", got)
	}
	lost = false
	clk.add(time.Minute)
	s, _ = c.Snapshot(context.Background())
	if s.Conn.State != ConnOK || s.Parts[PartStatus].State != StateOK {
		t.Fatalf("not recovered: %+v", s.Conn)
	}
}

func TestFSIDChangeFreezesData(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	first, _ := c.Snapshot(context.Background())
	editJSON(t, r, "status.json", func(m map[string]any) { m["fsid"] = "11111111-2222-3333-4444-555555555555" })
	clk.add(time.Minute)
	s, err := c.Snapshot(context.Background())
	var mm *FSIDMismatchError
	if !errors.As(err, &mm) || s.Conn.State != ConnMismatch {
		t.Fatalf("%v %+v", err, s.Conn)
	}
	if s.FSID != fixtureFSID || s.Parts[PartStatus].DataAt != first.Parts[PartStatus].DataAt {
		t.Fatal("data of the other cluster used")
	}
}

func TestWatchAndClose(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, err := Open(context.Background(), r, Options{ExpectedFSID: fixtureFSID, Interval: minInterval})
	if err != nil {
		t.Fatal(err)
	}
	ch := c.Watch(context.Background())
	s := <-ch
	if s == nil || s.Seq != 1 {
		t.Fatalf("first watch value %+v", s)
	}
	if c.Latest() != s {
		t.Fatal("Latest differs from the watched snapshot")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-ch:
		for ok {
			_, ok = <-ch
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch not closed by Close")
	}
	if r.Closed() {
		t.Fatal("Close closed the runner")
	}
	if _, err := c.Snapshot(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("snapshot after close: %v", err)
	}
	if _, err := c.OKToStop(context.Background(), []int32{1}, 0); !errors.Is(err, ErrClosed) {
		t.Fatalf("command after close: %v", err)
	}
}

// TestDeterministic: equal inputs give equal records.
func TestDeterministic(t *testing.T) {
	enc := func() []byte {
		c, _ := open(t, fixtureRunner(t, "tentacle"), Options{})
		s, err := c.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(s)
		return b
	}
	a, b := enc(), enc()
	if !bytes.Equal(a, b) {
		t.Fatal("equal inputs gave different snapshots")
	}
}

// TestCloseCancelsCommandInFlight: Close returns promptly although a
// command blocks, and the runner stays open.
func TestCloseCancelsCommandInFlight(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, _ := open(t, r, Options{})
	started := make(chan struct{})
	r.Hook = func(ctx context.Context, spec cephcmd.Spec, params []string, call int) (cephcmd.Output, error, bool) {
		close(started)
		<-ctx.Done()
		return cephcmd.Output{}, ctx.Err(), true
	}
	errc := make(chan error, 1)
	go func() {
		_, err := c.Snapshot(context.Background())
		errc <- err
	}()
	<-started
	done := make(chan struct{})
	go func() {
		_ = c.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the blocked command")
	}
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Fatalf("snapshot during close: %v", err)
	}
	if r.Closed() {
		t.Fatal("runner closed")
	}
}

// TestNoOutOfGroups: noout on an OSD, on a device class or on a CRUSH bucket
// above an OSD marks the OSD as one that Ceph does not mark out.
func TestNoOutOfGroups(t *testing.T) {
	r := fixtureRunner(t, "squid")
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	dump["crush_node_flags"] = map[string]any{"host01": []string{"noout"}, "shelf000": []string{"noup"}}
	osds := dump["osds"].([]any)
	osds[1].(map[string]any)["state"] = []string{"exists", "up", "noout"}
	raw, _ := json.Marshal(dump)
	r.Set("osd_dump.json", raw)
	c, _ := open(t, r, Options{})
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []int32
	for _, o := range s.OSDs {
		if o.NoOut {
			got = append(got, o.ID)
		}
	}
	if want := []int32{1, 6, 7, 8, 9, 10, 11}; !slices.Equal(got, want) {
		t.Errorf("noout OSDs %v, want %v", got, want)
	}
}

// TestLiveTentacleSnapshot: a snapshot of the answers recorded on a real
// Tentacle cluster has every part and its placement.
func TestLiveTentacleSnapshot(t *testing.T) {
	c, _ := open(t, fixtureRunner(t, "tentacle-live"), Options{})
	s := mustSnapshot(t, c, context.Background())
	for _, p := range Parts() {
		if st := s.Parts[p]; st.State != StateOK {
			t.Errorf("part %s: %+v", p, st)
		}
	}
	if s.Release.Name != "tentacle" || !s.Release.Tested || len(s.OSDs) != 3 || s.Placement() == nil {
		t.Errorf("release %+v, %d OSDs, placement %q", s.Release, len(s.OSDs), s.PlacementError)
	}
	if !slices.ContainsFunc(s.Pools, func(p Pool) bool { return p.Name == "sbpool" }) {
		t.Errorf("pools %+v", s.Pools)
	}
}
