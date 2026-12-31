//go:build !windows

package cluster

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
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
	// firstSnapshot is when each source of the host that waits for a part could first give its snapshot: the part has data
	// in a published snapshot (the host ends a source that has none within 30 s).
	firstSnapshot map[string]time.Duration
}

// sources are the sources that the host opens on connect, with the part each one waits for, as the first snapshot of a
// source is built from it. The five named in the first group are the ones that did not get one in time on a slow link.
var sources = map[string]Part{"Monitor": PartMons, "Manager": PartMgrs, "MetadataServer": PartFS, "Filesystem": PartFS, "PlacementGroup": PartPGs,
	"Host": PartOSDMap, "OSD": PartOSDMap, "Pool": PartOSDMap}

// overSSH runs the cluster against a fake node over real SSH sessions with the link model (rtt for each reply that a
// client waits for) and measures the first complete read, from the connection on, and one usage refresh.
func overSSH(t *testing.T, batch bool, link sshdtest.Link, refreshToo bool) (first, refresh measure) {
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
	n.SetLink(link)
	var r cephcmd.Runner = run
	if !batch {
		r = plainOnly{run}
	}
	take := func(start time.Time, bytes0 int64, calls0 int) measure {
		return measure{sessions: n.Started.Load(), roundTrips: n.RoundTrips(), wall: time.Since(start), bytes: n.BytesOut.Load() - bytes0,
			commands: len(n.Calls()) - calls0, procs: n.MaxConcurrent()}
	}
	start := time.Now()
	// the connection: the check of the node (`status`) and Open (`status`); then the lanes of Watch read every part, and
	// each snapshot that they publish is looked at as a source of the host would look at it
	c, err := Open(context.Background(), r, Options{ExpectedFSID: fixtureFSID, Interval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	wctx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	firstSnap := map[string]time.Duration{}
	var s *Snapshot
	for snap := range c.Watch(wctx) {
		for name, p := range sources {
			if _, done := firstSnap[name]; !done && snap.Part(p).HasData() {
				firstSnap[name] = time.Since(start)
			}
		}
		complete := true
		for _, p := range Parts() {
			complete = complete && snap.Parts[p].State == StateOK
		}
		if complete {
			s = snap
			break
		}
		if time.Since(start) > 200*time.Second {
			t.Fatalf("batch=%v: the first read is not complete after 200 s: %+v", batch, snap.Parts)
		}
	}
	_ = s
	first = take(start, 0, 0)
	first.firstSnapshot = firstSnap
	if !refreshToo {
		return first, refresh
	}
	stopWatch()
	_ = c.Close()
	c, err = Open(context.Background(), r, Options{ExpectedFSID: fixtureFSID, Interval: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	mustSnapshot(t, c, context.Background())
	s0, rt0, calls0, b0 := n.Started.Load(), n.RoundTrips(), len(n.Calls()), n.BytesOut.Load()
	// a refresh after 70 s: the usage reads are due (the interval of the test is a minute)
	c.now = func() time.Time { return time.Now().Add(70 * time.Second) }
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
		rows[i][0], rows[i][1] = overSSH(t, batch, sshdtest.Link{RTT: rtt}, true)
	}
	for i, name := range []string{"today", "batched"} {
		var fs []string
		for _, name := range []string{"Monitor", "Manager", "MetadataServer", "Filesystem", "PlacementGroup", "OSD"} {
			fs = append(fs, fmt.Sprintf("%s %v", name, rows[i][0].firstSnapshot[name].Round(time.Millisecond)))
		}
		t.Logf("%-8s first snapshot of each source: %s", name, strings.Join(fs, ", "))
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
	// The five sources that the host ended at 800 ms get their first snapshot before the large parts are read, and no
	// later than the plain runner gave it.
	for _, name := range []string{"Monitor", "Manager", "MetadataServer", "Filesystem", "PlacementGroup"} {
		at := batched[0].firstSnapshot[name]
		if at == 0 || at > batched[0].wall*7/10 || at > today[0].firstSnapshot[name]+50*time.Millisecond {
			t.Errorf("%s: first snapshot at %v of a first read of %v (plain runner: %v)", name, at, batched[0].wall, today[0].firstSnapshot[name])
		}
	}
}

// The link of the target: 800 ms and 0.9 Mbit/s. The first read of a cluster of the size of the fixtures, with batches:
// every source of the host has its first snapshot well before the 30 s after which the host ends it.
func TestFirstSnapshotOfEverySourceOnTheSlowLink(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about 30 s")
	}
	first, refresh := overSSH(t, true, sshdtest.Link{RTT: 800 * time.Millisecond, BytesPerSecond: 112500}, true)
	var fs []string
	for _, name := range []string{"Monitor", "Manager", "MetadataServer", "Filesystem", "PlacementGroup", "Host", "OSD", "Pool"} {
		fs = append(fs, fmt.Sprintf("%s %v", name, first.firstSnapshot[name].Round(100*time.Millisecond)))
	}
	t.Logf("800 ms, 0.9 Mbit/s: first read %d sessions %d round trips %v, %d bytes; first snapshot of %s; refresh %d sessions %v",
		first.sessions, first.roundTrips, first.wall.Round(100*time.Millisecond), first.bytes, strings.Join(fs, ", "), refresh.sessions, refresh.wall.Round(100*time.Millisecond))
	for name := range sources {
		if at := first.firstSnapshot[name]; at == 0 || at > 20*time.Second {
			t.Errorf("%s: first snapshot at %v, the host ends a source at 30 s", name, at)
		}
	}
}
