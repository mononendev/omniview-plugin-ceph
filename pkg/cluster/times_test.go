package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
)

// The cluster's time of a fault is never later than when this connection first saw it, nor later than now: the
// monitors' clock can differ from this computer's (CephReader, checks round 1).
func TestSinceIsNeverAfterFirstSeenNorNow(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	seen := now.Add(-10 * time.Minute)
	times := Times{Seen: map[string]time.Time{"check:X": seen}}
	for name, c := range map[string]struct{ cluster, want time.Time }{
		"before first seen": {now.Add(-time.Hour), now.Add(-time.Hour)},
		"after first seen":  {now.Add(-time.Minute), seen},
		"in the future":     {now.Add(time.Hour), seen},
	} {
		if at, fromSeen, ok := times.Since("check:X", &c.cluster, now); !ok || fromSeen || !at.Equal(c.want) {
			t.Errorf("%s: %v %v %v", name, at, fromSeen, ok)
		}
	}
	future := now.Add(time.Hour)
	if at, _, _ := (Times{}).Since("check:Y", &future, now); !at.Equal(now) {
		t.Errorf("never seen, in the future: %v", at)
	}
}

// A check that the long read of the log does not date is not looked up there again until it clears (CephReader,
// checks round 1): a rebalance raises and clears other checks all the time.
func TestAnUndatedCheckIsNotLookedUpAgain(t *testing.T) {
	r := fixtureRunner(t, "squid")
	var long atomic.Int32
	r.Hook = func(_ context.Context, spec cephcmd.Spec, params []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdLogLast && slices.Contains(params, "10000") {
			long.Add(1)
		}
		return cephcmd.Output{}, nil, false
	}
	c, clk := open(t, r, Options{})
	s := mustSnapshot(t, c, context.Background())
	if long.Load() != 1 {
		t.Fatalf("the first read: %d long reads, times %+v", long.Load(), s.Times.Checks)
	}
	// Another check comes and goes, twice: the log is read again, never the long way for what it did not date.
	for _, code := range []string{"MON_DOWN", ""} {
		editJSON(t, r, "status.json", func(m map[string]any) {
			checks := m["health"].(map[string]any)["checks"].(map[string]any)
			delete(checks, "MON_DOWN")
			if code != "" {
				checks[code] = map[string]any{"severity": "HEALTH_WARN", "summary": map[string]any{"message": "1/3 mons down", "count": 1}, "muted": false}
			}
		})
		clk.add(time.Minute)
		mustSnapshot(t, c, context.Background())
	}
	if long.Load() != 2 { // MON_DOWN itself, once
		t.Fatalf("%d long reads", long.Load())
	}
}

// While PG_DEGRADED is raised, the snapshot says when the count of degraded objects last fell: whether a recovery
// makes progress. It starts again when the check clears.
func TestTheProgressOfARecovery(t *testing.T) {
	r := fixtureRunner(t, "squid")
	c, clk := open(t, r, Options{})
	degraded := func(n float64) {
		editJSON(t, r, "status.json", func(m map[string]any) { m["pgmap"].(map[string]any)["degraded_objects"] = n })
	}
	if s := mustSnapshot(t, c, context.Background()); s.Times.DegradedFell != nil {
		t.Fatalf("the first status: %v", s.Times.DegradedFell)
	}
	clk.add(11 * time.Second)
	degraded(6000)
	if s := mustSnapshot(t, c, context.Background()); s.Times.DegradedFell != nil {
		t.Fatalf("a rising count: %v", s.Times.DegradedFell)
	}
	clk.add(11 * time.Second)
	degraded(4000)
	fell := clk.now().UTC().Truncate(time.Second)
	if s := mustSnapshot(t, c, context.Background()); s.Times.DegradedFell == nil || !s.Times.DegradedFell.Equal(fell) {
		t.Fatalf("a falling count: %v, want %v", s.Times.DegradedFell, fell)
	}
	clk.add(11 * time.Second)
	editJSON(t, r, "status.json", func(m map[string]any) {
		delete(m["health"].(map[string]any)["checks"].(map[string]any), "PG_DEGRADED")
	})
	if s := mustSnapshot(t, c, context.Background()); s.Times.DegradedFell != nil {
		t.Fatalf("cleared: %v", s.Times.DegradedFell)
	}
}

// A command that the runner's allowlist refuses is a fault of the plugin: its part fails, the connection stays
// (CephChecksProof: a refused `log last` dropped the connection every 30 to 60 s).
func TestARefusedCommandKeepsTheConnection(t *testing.T) {
	r := fixtureRunner(t, "squid")
	r.Hook = func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
		if spec.Name == cephcmd.CmdLogLast {
			return cephcmd.Output{}, fmt.Errorf("runner: not a command of the table: %w", cephcmd.ErrNotAllowed), true
		}
		return cephcmd.Output{}, nil, false
	}
	c, clk := open(t, r, Options{})
	for range 3 {
		s := mustSnapshot(t, c, context.Background())
		if s.Conn.State != ConnOK {
			t.Fatalf("the connection: %+v", s.Conn)
		}
		clk.add(time.Minute)
	}
}

// downTo takes osd.0 of the Squid fixture down in the map of epoch: marked down at downAt, with the down_stamp that the
// monitors left (an older one: a clean stop copies the old osd_xinfo over the new stamp, in Reef, Squid and Tentacle).
func downTo(t *testing.T, r *cephcmdtest.Runner, epoch, downAt float64, modified, stamp string) {
	t.Helper()
	editJSON(t, r, "status.json", func(m map[string]any) {
		o := m["osdmap"].(map[string]any)
		o["epoch"], o["num_up_osds"] = epoch, 32.0
	})
	editJSON(t, r, "osd_dump.json", func(m map[string]any) {
		m["epoch"], m["modified"] = epoch, modified
		for _, o := range m["osds"].([]any) {
			if o := o.(map[string]any); o["osd"] == json.Number("0") {
				o["up"], o["down_at"] = 0.0, downAt
			}
		}
		for _, x := range m["osd_xinfo"].([]any) {
			if x := x.(map[string]any); x["osd"] == json.Number("0") {
				x["down_stamp"] = stamp
			}
		}
	})
}

func downSince(t *testing.T, s *Snapshot) *time.Time {
	t.Helper()
	for _, o := range s.OSDs {
		if o.ID == 0 {
			if o.Up {
				t.Fatal("osd.0 is up")
			}
			return o.DownSince
		}
	}
	t.Fatal("no osd.0")
	return nil
}

// When an OSD went down is never earlier than what is proven: the down_stamp of the OSD map can hold the time of an
// older down (CephChecksProof, Tentacle: a clean stop kept the stamp of the day before). The time is the map's own
// when this connection read the map of the epoch the OSD went down in, else the line of the log that marked it down,
// else the stamp when it is later than a map in which this connection saw the OSD up, else nothing (first seen).
func TestWhenAnOSDWentDown(t *testing.T) {
	const stale = "2026-12-26T16:43:59.149615+0000"
	ctx := context.Background()
	at := func(s string) time.Time {
		v, err := time.Parse("2006-01-02T15:04:05.999999-0700", s)
		if err != nil {
			t.Fatal(err)
		}
		return v.UTC()
	}
	t.Run("the map of its epoch", func(t *testing.T) {
		r := fixtureRunner(t, "squid")
		c, clk := open(t, r, Options{})
		mustSnapshot(t, c, ctx)
		downTo(t, r, 42, 42, "2026-12-27T09:00:00.250000+0000", stale)
		clk.add(changeFloor + 3*time.Second)
		if got := downSince(t, mustSnapshot(t, c, ctx)); got == nil || !got.Equal(at("2026-12-27T09:00:00.250000+0000")) {
			t.Fatalf("down since %v", got)
		}
	})
	t.Run("a later map, a stale stamp", func(t *testing.T) {
		r := fixtureRunner(t, "squid")
		c, clk := open(t, r, Options{})
		mustSnapshot(t, c, ctx)
		downTo(t, r, 43, 42, "2026-12-27T09:00:05.000000+0000", stale)
		clk.add(changeFloor + 3*time.Second)
		if got := downSince(t, mustSnapshot(t, c, ctx)); got != nil {
			t.Fatalf("down since %v: earlier than the map in which it was up", got)
		}
	})
	t.Run("a later map, a stamp after it was seen up", func(t *testing.T) {
		r := fixtureRunner(t, "squid")
		c, clk := open(t, r, Options{})
		mustSnapshot(t, c, ctx)
		downTo(t, r, 43, 42, "2026-12-27T09:00:05.000000+0000", "2026-12-27T09:00:00.250000+0000")
		clk.add(changeFloor + 3*time.Second)
		if got := downSince(t, mustSnapshot(t, c, ctx)); got == nil || !got.Equal(at("2026-12-27T09:00:00.250000+0000")) {
			t.Fatalf("down since %v", got)
		}
	})
	t.Run("the log", func(t *testing.T) {
		r := fixtureRunner(t, "squid")
		c, clk := open(t, r, Options{})
		mustSnapshot(t, c, ctx)
		downTo(t, r, 43, 42, "2026-12-27T09:00:05.000000+0000", stale)
		var log []any
		if err := json.Unmarshal(r.File("log_last.json"), &log); err != nil {
			t.Fatal(err)
		}
		log = append(log, map[string]any{"name": "mon.a", "stamp": "2026-12-27T08:59:59.968000+0000", "seq": 0, "channel": "cluster", "priority": "[INF]", "message": "osd.0 marked itself down and dead"})
		raw, err := json.Marshal(log)
		if err != nil {
			t.Fatal(err)
		}
		r.Set("log_last.json", raw)
		clk.add(changeFloor + 3*time.Second)
		mustSnapshot(t, c, ctx) // the map; the log is read again when the down OSDs change, past its gap
		clk.add(time.Minute)
		if got := downSince(t, mustSnapshot(t, c, ctx)); got == nil || !got.Equal(at("2026-12-27T08:59:59.968000+0000")) {
			t.Fatalf("down since %v", got)
		}
	})
	t.Run("a new connection, a stamp it cannot prove", func(t *testing.T) {
		r := fixtureRunner(t, "squid")
		downTo(t, r, 43, 42, "2026-12-27T09:00:05.000000+0000", stale)
		c, _ := open(t, r, Options{})
		if got := downSince(t, mustSnapshot(t, c, ctx)); got != nil {
			t.Fatalf("down since %v", got)
		}
	})
}
