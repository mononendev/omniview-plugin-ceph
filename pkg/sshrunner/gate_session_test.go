package sshrunner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// gateNode gives the node the answers of a model for the reads of the gate, and a runner that takes changes.
func gateNode(t *testing.T) (*sshdtest.Node, *Runner, []string) {
	t.Helper()
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	acc, err := NewAccess(c.Spec(connections.RunPlain))
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Access: acc, Run: connections.Run{Mode: connections.RunPlain, ChangeUser: "rw"}, FSID: fsidA, Changes: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); acc.Close() })
	warm(t, r)
	m := gatetest.Hosts(1, 4, 2)
	dir := t.TempDir()
	var lines []string
	for file, c := range map[string]cephcmd.AnyCommand{"status": cephcmd.Status(), "osd_dump": cephcmd.OSDDump(), "osd_crush_dump": cephcmd.OSDCrushDump(),
		"config": cephcmd.ConfigDump(), "pg": cephcmd.PGDumpSummary()} {
		out, err := m.Run(context.Background(), c.ArgvFor(cephcmd.Tentacle), cephcmd.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, file)
		if err := os.WriteFile(path, out.Stdout, 0o600); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, strings.Join(c.Spec().Prefix, " ")+"\tcat\t"+path)
	}
	rules(n, lines...)
	return n, r, lines
}

// Where a connection runs batches, the reads of the gate before the judgement of an out are one SSH session and the reads
// right before the write another (the stored configuration, which may hold secrets, is read by itself, at once), and the
// write is the last: an out is four sessions, where it was eight. A flag reads command by command, as it did: three.
func TestTheReadsOfTheGateAreOneSession(t *testing.T) {
	n, r, _ := gateNode(t)
	before := n.Started.Load()
	w, err := cephgate.SetFlag(cephcmd.FlagNoOut)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cephgate.Send(context.Background(), r, cephcmd.Tentacle, w); err != nil {
		t.Fatal(err)
	}
	if got := n.Started.Load() - before; got != 3 {
		t.Errorf("%d sessions for a flag: two reads and the write, want 3", got)
	}

	before = n.Started.Load()
	calls := len(n.Calls())
	w, err = cephgate.Out([]int32{0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cephgate.Send(context.Background(), r, cephcmd.Tentacle, w); err != nil {
		t.Fatal(err)
	}
	if got := n.Started.Load() - before; got != 4 {
		t.Errorf("%d sessions for an out: the reads, the stored configuration, the reads before the write and the write, want 4", got)
	}
	// the commands of the batch ran in the order they are read one by one, and the write came last
	var order []string
	for _, c := range n.Calls()[calls:] {
		if strings.Contains(c, "config dump") {
			continue
		}
		order = append(order, strings.Join(strings.Fields(c)[2:], " "))
	}
	want := []string{"status", "osd dump", "osd crush dump", "pg dump", "status", "osd dump", "osd out"}
	if len(order) != len(want) {
		t.Fatalf("commands %q, want those of %q", order, want)
	}
	for i := range want {
		if !strings.Contains(order[i], want[i]) {
			t.Fatalf("command %d is %q, want %q (all: %q)", i, order[i], want[i], order)
		}
	}
}

// A change does not wait for the refresh of a page: with every place of the batches taken by running refresh batches, the
// gate reads and writes at once.
func TestAChangeDoesNotWaitForRefreshBatches(t *testing.T) {
	n, r, lines := gateNode(t)
	rules(n, append([]string{"mon dump\tsleep\t3", "fs dump\tsleep\t3"}, lines...)...)
	var wg sync.WaitGroup
	for range MaxBulk {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
		}()
	}
	waitFor(t, "the refresh batches to run", func() bool { return n.Running() >= MaxBulk })
	w, err := cephgate.Out([]int32{0})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := cephgate.Send(context.Background(), r, cephcmd.Tentacle, w); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Errorf("the change took %v beside running refresh batches", d)
	}
	wg.Wait()
}

// A node on which the batch cannot keep its files (a temporary directory that is full) or that allows one or two sessions
// at a time: the change is made as it was when every read was a command of its own.
func TestTheGateReadsOnNodesThatCannotBatchOrTakeTwoSessions(t *testing.T) {
	for name, set := range map[string]func(n *sshdtest.Node){
		"tmp full":     func(n *sshdtest.Node) { n.FileLimit(1) },
		"one session":  func(n *sshdtest.Node) { n.SessionLimit.Store(1) },
		"two sessions": func(n *sshdtest.Node) { n.SessionLimit.Store(2) },
	} {
		t.Run(name, func(t *testing.T) {
			n, r, _ := gateNode(t)
			set(n)
			for _, w := range []cephgate.Write{must(t)(cephgate.Out([]int32{0})), must(t)(cephgate.SetFlag(cephcmd.FlagNoOut))} {
				if _, err := cephgate.Send(context.Background(), r, cephcmd.Tentacle, w); err != nil {
					t.Errorf("%s: %v", w.Words(), err)
				}
			}
		})
	}
}

func must(t *testing.T) func(cephgate.Write, error) cephgate.Write {
	return func(w cephgate.Write, err error) cephgate.Write {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
}
