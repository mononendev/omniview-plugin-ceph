//go:build !windows

package cluster

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// plainOnly hides RunBatch: the runner as it was, one SSH session for each command.
type plainOnly struct{ cephcmd.Runner }

type measure struct {
	sessions, roundTrips int64
	wall                 time.Duration
	bytes                int64
	commands, procs      int
}

// overSSH runs the cluster against a fake node over real SSH sessions with the link model (rtt for each reply that a
// client waits for) and measures the first complete read, from the connection on, and one usage refresh.
func overSSH(t *testing.T, batch bool, rtt time.Duration) (first, refresh measure) {
	t.Helper()
	cl := sshdtest.NewCluster(t)
	n := cl.Add("n1", fixtureFSID)
	n.ServeFixtures(filepath.Join("..", "cephcmd", "testdata", "fixtures", "squid"))
	acc, err := sshrunner.NewAccess(cl.Spec(connections.RunPlain))
	if err != nil {
		t.Fatal(err)
	}
	run, err := sshrunner.New(sshrunner.Options{Access: acc, Run: connections.Run{Mode: connections.RunPlain}, FSID: fixtureFSID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = run.Close(); acc.Close() })
	n.SetLink(sshdtest.Link{RTT: rtt})
	var r cephcmd.Runner = run
	if !batch {
		r = plainOnly{run}
	}
	take := func(start time.Time, bytes0 int64, calls0 int) measure {
		return measure{sessions: n.Started.Load(), roundTrips: n.RoundTrips(), wall: time.Since(start), bytes: n.BytesOut.Load() - bytes0,
			commands: len(n.Calls()) - calls0, procs: n.MaxConcurrent()}
	}
	start := time.Now()
	// the connection: the check of the node (`status`) and Open (`status`); then every part
	c, err := Open(context.Background(), r, Options{ExpectedFSID: fixtureFSID})
	if err != nil {
		t.Fatal(err)
	}
	s := mustSnapshot(t, c, context.Background())
	for _, p := range Parts() {
		if st := s.Parts[p]; st.State != StateOK {
			t.Fatalf("batch=%v part %s: %+v", batch, p, st)
		}
	}
	first = take(start, 0, 0)
	s0, rt0, calls0, b0 := n.Started.Load(), n.RoundTrips(), len(n.Calls()), n.BytesOut.Load()
	// a refresh after 40 s: the usage reads are due
	c.now = func() time.Time { return time.Now().Add(40 * time.Second) }
	start = time.Now()
	mustSnapshot(t, c, context.Background())
	refresh = take(start, b0, calls0)
	refresh.sessions -= s0
	refresh.roundTrips -= rt0
	return first, refresh
}

// The proof over real SSH sessions: sessions and round trips of the first complete read and of a refresh, with the
// runner as it was and with batches.
func TestRoundTripsOverSSH(t *testing.T) {
	rtt := 20 * time.Millisecond
	var rows [2][2]measure
	for i, batch := range []bool{false, true} {
		rows[i][0], rows[i][1] = overSSH(t, batch, rtt)
	}
	for i, name := range []string{"today", "batched"} {
		t.Logf("%-8s first read: %3d sessions %4d round trips %5d commands, %6v, %6d bytes, %d at once | refresh: %2d sessions %3d round trips %2d commands, %6v",
			name, rows[i][0].sessions, rows[i][0].roundTrips, rows[i][0].commands, rows[i][0].wall.Round(time.Millisecond), rows[i][0].bytes, rows[i][0].procs,
			rows[i][1].sessions, rows[i][1].roundTrips, rows[i][1].commands, rows[i][1].wall.Round(time.Millisecond))
	}
	today, batched := rows[0], rows[1]
	if today[0].sessions < 25 {
		t.Fatalf("the runner of today costs a session for each command: %d sessions", today[0].sessions)
	}
	if batched[0].sessions > 6 || batched[0].roundTrips > 3*6 {
		t.Errorf("first read: %d sessions, %d round trips", batched[0].sessions, batched[0].roundTrips)
	}
	if batched[1].sessions > 2 {
		t.Errorf("refresh: %d sessions", batched[1].sessions)
	}
	if batched[0].procs > sshrunner.MaxProcesses {
		t.Errorf("%d processes at once on the node", batched[0].procs)
	}
	if batched[0].wall*2 > today[0].wall {
		t.Errorf("first read took %v, against %v before", batched[0].wall, today[0].wall)
	}
}
