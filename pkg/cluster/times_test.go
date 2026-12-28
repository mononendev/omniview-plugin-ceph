package cluster

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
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
