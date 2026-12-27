package cluster

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// TestRuleTable: a part is ok only when the connection is ok, the newest
// status is good and within its limit, no reason of the manager holds, and
// the part itself is current; every other combination is not ok, with the
// cause of the first reason.
func TestRuleTable(t *testing.T) {
	t0 := time.Date(2026, 12, 27, 8, 0, 0, 0, time.UTC)
	limit := StatusLimit(10 * time.Second)
	type statusCase struct {
		name  string
		v     Status
		age   time.Duration
		cause string // what a current part with data says ("" for ok)
	}
	statuses := []statusCase{
		{"fresh", Status{State: StateOK, DataAt: t0}, time.Second, ""},
		{"late", Status{State: StateOK, DataAt: t0}, limit + time.Second, CauseStatusLate},
		{"never read", Status{State: StatePending}, 0, CauseStatusLate},
	}
	for _, kind := range []string{CauseMalformed, CauseTooLarge, CauseFailed, CauseDenied, CauseUnsupported, CauseNotFound, CauseTimeout} {
		statuses = append(statuses, statusCase{"failed " + kind, Status{State: StateStale, DataAt: t0, Cause: kind}, time.Second, kind})
	}
	type connCase struct {
		name      string
		conn      ConnState
		noManager bool
		cause     string
	}
	conns := []connCase{
		{"ok", ConnOK, false, ""},
		{"lost", ConnLost, false, CauseConnectionLost},
		{"no quorum", ConnNoQuorum, false, CauseNoQuorum},
		{"no answer", ConnNoAnswer, false, CauseNoAnswer},
		{"other cluster", ConnMismatch, false, CauseWrongCluster},
		{"no manager", ConnOK, true, CauseNoManager},
	}
	type partCase struct {
		name    string
		v       Status
		changed bool
	}
	parts := []partCase{
		{"current", Status{State: StateOK, DataAt: t0}, false},
		{"older version", Status{State: StateOK, DataAt: t0}, true},
		{"never read", Status{State: StatePending}, false},
		{"failed with data", Status{State: StateStale, DataAt: t0, Cause: CauseTimeout}, false},
		{"failed without data", Status{State: StateFailed, Cause: CauseTimeout}, false},
		{"denied", Status{State: StateDenied, Cause: CauseDenied}, false},
	}
	for _, sc := range statuses {
		for _, cc := range conns {
			for _, pc := range parts {
				e := evidence{conn: Connection{State: cc.conn}, status: sc.v, age: sc.age, limit: limit, noManager: cc.noManager, changed: pc.changed}
				got := judge(PartPGs, pc.v, e)
				name := fmt.Sprintf("status %s, connection %s, part %s", sc.name, cc.name, pc.name)
				// The first reason: connection, then status, then manager, then the part.
				want := cc.cause
				if cc.conn == ConnOK {
					want = sc.cause
					if want == "" && cc.noManager {
						want = CauseNoManager
					}
				}
				switch {
				case pc.v.State == StateDenied:
					if got.State != StateDenied {
						t.Errorf("%s: %+v", name, got)
					}
				case pc.v.HasData():
					if want == "" && pc.changed {
						want = CauseChanged
					}
					if want == "" && pc.v.State != StateOK {
						want = pc.v.Cause
					}
					if (want == "") != (got.State == StateOK) || (want != "" && (got.State != StateStale || got.Cause != want)) || !got.DataAt.Equal(pc.v.DataAt) {
						t.Errorf("%s: %+v, want cause %q", name, got, want)
					}
				default:
					if got.State == StateOK || got.HasData() || (want != "" && got.Cause != want) {
						t.Errorf("%s: %+v, want cause %q", name, got, want)
					}
				}
			}
		}
	}
}

// TestFailedStatusIsNotCurrent: when status fails without losing the
// connection, every part with data is stale with the cause of that failure.
func TestFailedStatusIsNotCurrent(t *testing.T) {
	for name, tc := range map[string]struct {
		out   cephcmd.Output
		cause string
	}{
		"malformed": {cephcmd.Output{Stdout: []byte("{")}, CauseMalformed},
		"exit 1":    {cephcmd.Output{ExitCode: 1, Stderr: []byte("Traceback (most recent call last):")}, CauseFailed},
		"denied":    {cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, CauseDenied},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			r := fixtureRunner(t, "squid")
			c, clk := open(t, r, Options{})
			readAll(t, c, clk)
			r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
				if spec.Name == cephcmd.CmdStatus {
					return tc.out, nil, true
				}
				return cephcmd.Output{}, nil, false
			})
			clk.add(time.Minute)
			s := mustSnapshot(t, c, ctx)
			if s.Conn.State != ConnOK {
				t.Fatalf("connection %+v", s.Conn)
			}
			for _, p := range Parts() {
				st := s.Parts[p]
				if st.State == StateOK || (p != PartStatus && st.Cause != tc.cause) {
					t.Errorf("%s: %+v", p, st)
				}
			}
			if !s.Freshness(PartOSDMap, PartPGs).Stale {
				t.Error("freshness says current")
			}
		})
	}
}

// TestNothingFalseStaysOK: random answers and failures while the true OSD map
// epoch changes. No snapshot shows the OSD map or the PGs as ok at an epoch
// that has been false for longer than StatusLimit.
func TestNothingFalseStaysOK(t *testing.T) {
	answers := []func() (cephcmd.Output, error){
		func() (cephcmd.Output, error) { return cephcmd.Output{Stdout: []byte("{")}, nil },
		func() (cephcmd.Output, error) { return cephcmd.Output{ExitCode: 1, Stderr: []byte("weird")}, nil },
		func() (cephcmd.Output, error) {
			return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil
		},
		func() (cephcmd.Output, error) { return cephcmd.Output{}, fmt.Errorf("ssh: %w", cephcmd.ErrTransport) },
		func() (cephcmd.Output, error) {
			return cephcmd.Output{}, fmt.Errorf("runner: %w", context.DeadlineExceeded)
		},
	}
	for seed := range uint64(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			ctx := context.Background()
			rng := rand.New(rand.NewPCG(seed, 42))
			r := fixtureRunner(t, "squid")
			c, clk := open(t, r, Options{})
			readAll(t, c, clk)
			limit := StatusLimit(c.opts.Interval)
			epoch := c.Latest().Epoch
			changedAt := clk.now()
			failStatus, failParts := -1, -1
			r.SetHook(func(_ context.Context, spec cephcmd.Spec, _ []string, _ int) (cephcmd.Output, error, bool) {
				i := failParts
				if spec.Name == cephcmd.CmdStatus {
					i = failStatus
				}
				if i < 0 {
					return cephcmd.Output{}, nil, false
				}
				out, err := answers[i]()
				return out, err, true
			})
			for range 200 {
				clk.add(time.Duration(1+rng.IntN(20)) * time.Second)
				if rng.IntN(3) == 0 { // the cluster changes: an OSD fails or returns
					epoch++
					changedAt = clk.now()
					editJSON(t, r, "status.json", func(m map[string]any) { m["osdmap"].(map[string]any)["epoch"] = epoch })
					editJSON(t, r, "osd_dump.json", func(m map[string]any) { m["epoch"] = epoch })
				}
				failStatus, failParts = -1, -1
				if rng.IntN(3) == 0 {
					failStatus = rng.IntN(len(answers))
				}
				if rng.IntN(4) == 0 {
					failParts = rng.IntN(len(answers))
				}
				var err error
				if rng.IntN(2) == 0 {
					err = c.readStatus(ctx)
				} else {
					err = c.readParts(ctx)
				}
				if err != nil {
					t.Fatal(err)
				}
				s := c.Latest()
				late := s.Time.Sub(changedAt) > limit
				if st := s.Parts[PartOSDMap]; st.State == StateOK && s.Epoch != epoch && late {
					t.Fatalf("at %s the OSD map is ok at epoch %d; the cluster has been at %d since %s", s.Time, s.Epoch, epoch, changedAt)
				}
				if _, pgEpoch := s.PGBriefs(); s.Parts[PartPGs].State == StateOK && pgEpoch != epoch && late {
					t.Fatalf("at %s the PGs are ok from epoch %d; the cluster has been at %d since %s", s.Time, pgEpoch, epoch, changedAt)
				}
			}
		})
	}
}

// TestNoQuorumWordsNameBothCauses: ceph prints the same "timed out" when the
// monitors have no quorum and when ceph hangs on the node.
func TestNoQuorumWordsNameBothCauses(t *testing.T) {
	w := CauseWords(CauseNoQuorum)
	if !strings.Contains(w, "quorum") || !strings.Contains(w, "hang") {
		t.Errorf("no quorum: %q", w)
	}
}
