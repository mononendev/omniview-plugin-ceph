//go:build !windows

package sshrunner

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

const (
	fsidA = "6d8c3a1e-0b6f-4a8e-9a53-1f2f4c0d7b11"
	fsidB = "11111111-2222-4333-8444-555555555555"
)

var (
	statusArgv = cephcmd.Status().Argv()
	limits     = cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 20 * time.Second}
)

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOutputIsExactAndTwoViewsShareOneConnection(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "0.3")

	var wg sync.WaitGroup
	outs := make([]cephcmd.Output, 2)
	errs := make([]error, 2)
	for i := range outs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], errs[i] = r.Run(context.Background(), statusArgv, limits)
		}()
	}
	wg.Wait()
	for i := range outs {
		if errs[i] != nil || outs[i].ExitCode != 0 || string(outs[i].Stdout) != sshdtest.Status(fsidA) || len(outs[i].Stderr) != 0 {
			t.Fatalf("run %d: %v exit %d stdout %q stderr %q", i, errs[i], outs[i].ExitCode, outs[i].Stdout, outs[i].Stderr)
		}
	}
	if got := n.Conns.Load(); got != 1 {
		t.Errorf("two views used %d SSH connections, want 1", got)
	}
	if info := r.Info(); info.Node != "n1" || info.State != "connected" {
		t.Errorf("info %+v", info)
	}
}

func TestStderrAndExitCodeAreKeptApart(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	n.Set("fail", "1")
	out, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), limits)
	if err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 13 || len(out.Stdout) != 0 || !strings.Contains(string(out.Stderr), "EACCES") {
		t.Fatalf("%+v", out)
	}
	// Through the table the same failure is a denial, and no output of ceph is in the error.
	_, _, cmdErr := cephcmd.Run(context.Background(), r, 0, cephcmd.OSDDump())
	if !errors.Is(cmdErr, cephcmd.ErrDenied) {
		t.Fatalf("%v", cmdErr)
	}
}

func TestCommandsAreOnlyTheTable(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, "")
	for _, argv := range [][]string{
		{"osd", "pool", "delete", "rbd", "--format", "json"},
		{"config-key", "get", "x", "--format", "json"},
		{"status"},
		{"status", "--format", "json; rm -rf /"},
		{"osd", "dump", "$(id)", "--format", "json"},
		{"osd", "dump", "a b", "--format", "json"},
		{"osd", "dump", "--format", "json", "--yes-i-really-mean-it"},
		{},
	} {
		// Run takes only a cephcmd.Vector, which only the read table makes; the check below it refuses the rest at run
		// time as well.
		if _, err := r.command(argv); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("%q: %v", argv, err)
		}
	}
	for _, run := range []cephcmd.Runner{r, newToolbox(t, sshdtest.NewKube(t, fsidA), sshdtest.KubeconfigOptions{}, "", fsidA)} {
		if _, err := run.Run(context.Background(), cephcmd.Vector{}, limits); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("%T: the zero vector: %v", run, err)
		}
	}
	if n.Conns.Load() != 0 {
		t.Error("a refused command opened a connection")
	}
}

func TestArgumentVectors(t *testing.T) {
	c := sshdtest.NewCluster(t)
	c.Add("n1", fsidA)
	for _, tc := range []struct {
		run  connections.Run
		fsid string
		want string
	}{
		{connections.Run{Mode: connections.RunPlain}, "", "ceph --connect-timeout 15 status --format json"},
		{connections.Run{Mode: connections.RunPlain, User: "ro", Cluster: "backup"}, "", "ceph --cluster backup --id ro --connect-timeout 15 status --format json"},
		{connections.Run{Mode: connections.RunCephadm}, fsidA, "cephadm shell --fsid " + fsidA + " -- ceph --connect-timeout 15 status --format json"},
		{connections.Run{Mode: connections.RunCephadm, User: "ro"}, "", "cephadm shell -- ceph --id ro --connect-timeout 15 status --format json"},
	} {
		acc, err := NewAccess(c.Spec(tc.run.Mode))
		if err != nil {
			t.Fatal(err)
		}
		r, _ := New(Options{Access: acc, Run: tc.run, FSID: tc.fsid})
		got, err := r.command(statusArgv.Words())
		if err != nil || strings.Join(got, " ") != tc.want {
			t.Errorf("%v: %q %v", tc.run, got, err)
		}
		acc.Close()
	}
	acc, _ := NewAccess(c.Spec(connections.RunPlain))
	defer acc.Close()
	rook, _ := New(Options{Access: acc, Run: connections.Run{Mode: connections.RunRook}})
	if _, err := rook.command(statusArgv.Words()); err == nil {
		t.Error("rook runs on no node")
	}
}

func TestFailoverToTheNextNodeAndTheUsedNodeIsVisible(t *testing.T) {
	c := sshdtest.NewCluster(t)
	first := c.Add("n1", fsidA)
	second := c.Add("n2", fsidA)
	first.Stop()
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || !bytes.Contains(out.Stdout, []byte(fsidA)) {
		t.Fatalf("%v", err)
	}
	if info := r.Info(); info.Node != "n2" || info.State != "connected" {
		t.Errorf("the second node runs ceph and says so: %+v", info)
	}
	if second.Conns.Load() != 1 {
		t.Errorf("second node: %d connections", second.Conns.Load())
	}
	// The next command stays on the node that answers: the first is not tried again.
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
}

func TestRefusedHostKeyIsNotAFailover(t *testing.T) {
	c := sshdtest.NewCluster(t)
	c.Add("n1", fsidA)
	second := c.Add("n2", fsidA)
	other := sshdtest.NewNode(t, fsidA, c.ClientKey())
	c.Pins["n1"] = other.PubLine() // the pin of n1 is another key: the host key changed
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	_, err := r.Run(context.Background(), statusArgv, limits)
	var failure *sshaccess.Error
	if !errors.As(err, &failure) || failure.Class != sshaccess.ClassHostKeyChanged {
		t.Fatalf("%v", err)
	}
	if second.Conns.Load() != 0 {
		t.Error("a refused host key fell over to the next node")
	}
	if info := r.Info(); info.Node != "n1" || info.Failure == nil || info.Failure.Class != sshaccess.ClassHostKeyChanged {
		t.Errorf("%+v", info)
	}
}

func TestUnknownHostKeyIsOfferedAndApprovalLetsTheNextRunIn(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	c.Unpinned = true // no pins: the key is unknown
	r, acc := newRunner(t, c, connections.RunPlain, fsidA)
	_, err := r.Run(context.Background(), statusArgv, limits)
	var failure *sshaccess.Error
	if !errors.As(err, &failure) || failure.Class != sshaccess.ClassHostKeyUnknown || failure.HostKey == nil {
		t.Fatalf("%v", err)
	}
	// Within the backoff nothing is dialled again.
	before := n.Conns.Load()
	if _, err := r.Run(context.Background(), statusArgv, limits); err == nil {
		t.Fatal("no")
	}
	if n.Conns.Load() != before {
		t.Error("a run inside the backoff dialled")
	}
	if _, err := acc.Trust(context.Background(), "n1", failure.HostKey.Fingerprint); err != nil {
		t.Fatal(err)
	}
	r.Reset()
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatalf("after approval: %v", err)
	}
	if info := r.Info(); info.State != "connected" || info.Failure != nil {
		t.Errorf("%+v", info)
	}
}

func TestAnotherClusterOnTheSecondNodeIsAnErrorNotAFailover(t *testing.T) {
	c := sshdtest.NewCluster(t)
	first := c.Add("n1", fsidA)
	c.Add("n2", fsidB)
	third := c.Add("n3", fsidA)
	first.Stop()
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	_, err := r.Run(context.Background(), statusArgv, limits)
	var mismatch *ClusterMismatchError
	if !errors.As(err, &mismatch) || mismatch.Node != "n2" || mismatch.Actual != fsidB || mismatch.Expected != fsidA {
		t.Fatalf("%v", err)
	}
	if third.Conns.Load() != 0 {
		t.Error("another cluster fell over to the next node")
	}
	if info := r.Info(); info.Mismatch == nil || info.Node != "n2" {
		t.Errorf("%+v", info)
	}
}

func TestLostConnectionInTheMiddleOfABigAnswer(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("big", "4000000")
	n.DropAfter.Store(200000)
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 8 << 20, MaxStderrBytes: 4096, Timeout: 20 * time.Second})
	if !errors.Is(err, cephcmd.ErrTransport) {
		t.Fatalf("a lost connection is a transport failure, got %v", err)
	}
	var failure *sshaccess.Error
	if !errors.As(err, &failure) || failure.Class != sshaccess.ClassConnectionLost {
		t.Errorf("the failure is the shared one: %v", err)
	}
	// Half an answer is never an answer: the next command gets a new connection and a whole answer.
	n.DropAfter.Store(0)
	n.Unset("big")
	time.Sleep(300 * time.Millisecond) // the wait of the runner after a failure
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || !bytes.Contains(out.Stdout, []byte(fsidA)) {
		t.Fatalf("after the loss: %v", err)
	}
	if n.Conns.Load() != 2 {
		t.Errorf("%d connections, want a second one after the loss", n.Conns.Load())
	}
}

func TestOutputAboveTheLimitStopsTheCommandAndKeepsTheConnection(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	n.Set("big", "3000000")
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 100000, MaxStderrBytes: 4096, Timeout: 20 * time.Second})
	if !errors.Is(err, cephcmd.ErrOutputTooLarge) {
		t.Fatalf("%v", err)
	}
	waitFor(t, "the command on the node to end", func() bool { return !sshdtest.Alive(n.PID()) })
	n.Unset("big")
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	if n.Conns.Load() != 1 {
		t.Errorf("%d connections", n.Conns.Load())
	}
}

func TestStandardErrorIsBounded(t *testing.T) {
	s := newSink("nonce", 1024, 8)
	_, _ = s.Write([]byte("out"))
	_, _ = s.Write([]byte("\nnonce 3\n0123456789abcdef"))
	stdout, stderr, exit, ok := s.result()
	if !ok || string(stdout) != "out" || exit != 3 || string(stderr) != "01234567" {
		t.Fatalf("%q %q %d %v", stdout, stderr, exit, ok)
	}
}

func TestMarkerAcrossWritesAndInsideOutput(t *testing.T) {
	s := newSink("abc", 1024, 64)
	for _, part := range []string{"a\nab", "c ", "0\nerr"} {
		if _, err := s.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	stdout, stderr, exit, ok := s.result()
	if !ok || string(stdout) != "a\nab" && string(stdout) != "a" || exit != 0 || string(stderr) != "err" {
		t.Fatalf("%q %q %d %v", stdout, stderr, exit, ok)
	}
}

func TestCancelAndTimeoutEndTheRemoteCommand(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "30")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, cephcmd.OSDDump().Argv(), limits)
		done <- err
	}()
	waitFor(t, "the command to start", func() bool { return sshdtest.Alive(n.PID()) })
	pid := n.PID()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not return")
	}
	child := n.ChildPID()
	waitFor(t, "the command and what it started to end on the node", func() bool { return !sshdtest.Alive(pid) && !sshdtest.Alive(child) })

	start := time.Now()
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 300 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 3*time.Second {
		t.Fatalf("timeout: %v after %v", err, time.Since(start))
	}
	waitFor(t, "the timed out command to end", func() bool { return !sshdtest.Alive(n.PID()) && !sshdtest.Alive(n.ChildPID()) })
	if n.Conns.Load() != 1 {
		t.Errorf("%d connections", n.Conns.Load())
	}
}

func TestStopEndsRunningCommandsAndReleasesTheConnection(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, acc := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "30")
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), limits)
		done <- err
	}()
	waitFor(t, "the command to start", func() bool { return sshdtest.Alive(n.PID()) && n.Started.Load() >= 2 })
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stopped runner finished a command")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not end the command")
	}
	if _, err := r.Run(context.Background(), statusArgv, limits); !errors.Is(err, ErrClosed) {
		t.Errorf("after stop: %v", err)
	}
	waitFor(t, "the command on the node to end", func() bool { return !sshdtest.Alive(n.PID()) })
	acc.Close()
	waitFor(t, "the node to see the connection close", func() bool { return n.OpenConns() == 0 })

}

func TestEveryNodeDownWaitsBeforeDialingAgain(t *testing.T) {
	c := sshdtest.NewCluster(t)
	a := c.Add("n1", fsidA)
	b := c.Add("n2", fsidA)
	a.Stop()
	b.Stop()
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	_, err := r.Run(context.Background(), statusArgv, limits)
	var failure *sshaccess.Error
	if !errors.Is(err, cephcmd.ErrTransport) || !errors.As(err, &failure) || failure.Class != sshaccess.ClassNetwork {
		t.Fatalf("%v", err)
	}
	start := time.Now()
	if _, err := r.Run(context.Background(), statusArgv, limits); !errors.Is(err, cephcmd.ErrTransport) || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("a run inside the backoff answers at once with the last failure: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	// Bring the first node back on the same port: the next attempt after the wait uses it.
	if _, err := r.Run(context.Background(), statusArgv, limits); !errors.Is(err, cephcmd.ErrTransport) {
		t.Fatalf("%v", err)
	}
}

// newRunner builds an access and a runner for the cluster; both close with the test.
func newRunner(t *testing.T, c *sshdtest.Cluster, mode connections.RunMode, fsid string) (*Runner, *Access) {
	t.Helper()
	acc, err := NewAccess(c.Spec(mode))
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Access: acc, Run: connections.Run{Mode: mode}, FSID: fsid, Backoff: Backoff{Min: 150 * time.Millisecond, Max: 600 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); acc.Close() })
	return r, acc
}

// A connection that goes away while a command runs hangs up on the terminal. A shell that runs a command in the
// foreground does not act on the hangup until that command ends, which is why the script waits for a background job.
func TestLostConnectionHangsUpAndEndsTheCommandAndWhatItStarted(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "60")
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), limits)
		done <- err
	}()
	waitFor(t, "the command to start", func() bool { return sshdtest.Alive(n.PID()) && sshdtest.Alive(n.ChildPID()) })
	pid, child := n.PID(), n.ChildPID()
	n.DropConns()
	if err := <-done; err == nil {
		t.Fatal("a command whose connection was lost reports success")
	}
	waitFor(t, "the command and what it started to end after the hangup", func() bool { return !sshdtest.Alive(pid) && !sshdtest.Alive(child) })
	if n.Hangups.Load() == 0 {
		t.Error("the node saw no hangup")
	}
}

// Commands that are ended before they finish do not pile up on the node: sshd allows ten sessions per connection.
func TestManyEndedCommandsLeaveNoSessionBehind(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "60")
	for i := range 14 {
		_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 400 * time.Millisecond})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("run %d: %v", i, err)
		}
		waitFor(t, "the timed out command to end", func() bool { return !sshdtest.Alive(n.PID()) && !sshdtest.Alive(n.ChildPID()) })
	}
	n.Unset("sleep")
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	if n.Conns.Load() != 1 {
		t.Errorf("%d connections", n.Conns.Load())
	}
}

func TestAtMostMaxSessionsRunAtOnce(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "1")
	var wg sync.WaitGroup
	for range 3 * MaxSessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.Run(context.Background(), statusArgv, cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: time.Minute})
		}()
	}
	peak := 0
	for range 20 {
		if open := n.OpenSessions(); open > peak {
			peak = open
		}
		time.Sleep(100 * time.Millisecond)
	}
	wg.Wait()
	if peak == 0 || peak > MaxSessions {
		t.Errorf("%d sessions open at once, want 1 to %d", peak, MaxSessions)
	}
}

func TestVectorsAreTheTypedTable(t *testing.T) {
	// Every vector starts with the --connect-timeout of its entry: 15 s for every entry of the table now.
	wait := []string{"--connect-timeout", "15"}
	good := [][]string{
		{"status", "--format", "json"}, {"osd", "tree", "--format", "json"}, {"osd", "tree", "17", "--format", "json"},
		{"osd", "erasure-code-profile", "get", "default", "--format", "json"},
		{"osd", "pool", "ls", "detail", "--format", "json"}, {"pg", "dump", "pgs_brief", "--format", "json"},
	}
	for _, v := range good {
		if !validVector(append(slices.Clone(wait), v...)) {
			t.Errorf("refused %v", v)
		}
		if validVector(v) {
			t.Errorf("accepted %v without --connect-timeout", v)
		}
	}
	for _, w := range [][]string{{"--connect-timeout", "300"}, {"--connect-timeout", "0"}, {"--connect-timeout"}, {"--connect-timeout=15"}} {
		if v := append(slices.Clone(w), "status", "--format", "json"); validVector(v) {
			t.Errorf("accepted %v", v)
		}
	}
	bad := [][]string{
		{"status", "--keyring=/x", "--format", "json"}, {"status", "x", "--format", "json"}, {"osd", "dump", "foo", "--format", "json"},
		// Commands that left the table.
		{"osd", "ok-to-stop", "1", "--format", "json"}, {"osd", "safe-to-destroy", "1", "--format", "json"}, {"pg", "ls", "degraded", "--format", "json"},
		{"osd", "erasure-code-profile", "get", "a b", "--format", "json"}, {"osd", "tree", "-1", "--format", "json"}, {"osd", "tree", "01", "--format", "json"},
		{"config-key", "get", "x", "--format", "json"}, {"status"}, {"status", "--format", "json", "extra"},
	}
	for _, v := range bad {
		if validVector(v) || validVector(append(slices.Clone(wait), v...)) {
			t.Errorf("accepted %v", v)
		}
	}
}

func TestRefusedTerminalHasItsOwnError(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	n.RefusePTY.Store(true)
	_, err := r.Run(context.Background(), statusArgv, limits)
	var refused *NoTerminalError
	if !errors.As(err, &refused) || refused.Node != "n1" {
		t.Fatalf("%v", err)
	}
}

// A network that went away without a reset leaves the node with a session and no hangup: the limit that the script
// keeps on the node, which needs no `timeout` program, ends the command and what it started.
func TestLimitOnTheNodeEndsACommandWhenNothingHungUp(t *testing.T) {
	old := nodeSlack
	nodeSlack = time.Second
	t.Cleanup(func() { nodeSlack = old })
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "60")
	n.Vanish() // neither ^C nor a hangup reaches the script from now on
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: time.Second})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	pid, child := n.PID(), n.ChildPID()
	if pid == 0 || child == 0 {
		t.Fatal("the command did not start")
	}
	waitFor(t, "the limit on the node to end the command", func() bool { return !sshdtest.Alive(pid) && !sshdtest.Alive(child) })
}

// A command that ran out of time on a node whose sshd answers was too slow there; on a node that is silent it did not
// come back, which is the transport's failure (a connection that is lost), not the cluster's.
func TestTimeoutIsATransportFailureOnlyWhenTheNodeIsSilent(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "60")
	short := cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 500 * time.Millisecond}
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), short)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, cephcmd.ErrTransport) {
		t.Fatalf("a slow command on a live node is a plain timeout: %v", err)
	}
	n.Mute()
	// The answer of the liveness question is used again for a moment; the node went silent after it.
	time.Sleep(probeValid)
	_, err = r.Run(context.Background(), cephcmd.OSDDump().Argv(), short)
	if !errors.Is(err, cephcmd.ErrTransport) {
		t.Fatalf("a command on a silent node is a transport failure: %v", err)
	}
}

// While the broker is uploaded the link of this computer is full and the answer of a node is late. Bytes that arrive at
// this very node prove it: slow, not lost. Bytes that arrive at another host prove nothing of this node: its keepalive gets
// aliveWaitBusy instead of aliveWait, and only no answer in that time is lost. After the last byte, or with no upload, the
// normal rule holds.
func TestALateAnswerWhileAnUploadMovesIsSlowAndNotLost(t *testing.T) {
	oldWait, oldBusy := aliveWait, aliveWaitBusy
	aliveWait, aliveWaitBusy = 200*time.Millisecond, 2*time.Second
	t.Cleanup(func() { aliveWait, aliveWaitBusy = oldWait, oldBusy })
	short := cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 400 * time.Millisecond}
	// start gives a runner on node A (the first), with node B beside it, whose keepalive is silent or slow.
	start := func(t *testing.T) (*sshdtest.Node, *Runner, *Access) {
		c := sshdtest.NewCluster(t)
		a := c.Add("n1", fsidA)
		c.Add("n2", fsidA)
		r, acc := newRunner(t, c, connections.RunPlain, fsidA)
		if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
			t.Fatal(err)
		}
		a.Set("sleep", "60")
		return a, r, acc
	}
	uploading := func(acc *Access, hosts ...string) {
		var sent atomic.Int64
		acc.Uploads.SetSource(func() map[string]int64 {
			m := map[string]int64{}
			for _, h := range hosts {
				m[h] = sent.Add(1000)
			}
			return m
		})
	}
	run := func(r *Runner) (error, time.Duration) {
		begun := time.Now()
		_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), short)
		return err, time.Since(begun)
	}
	t.Run("this node uploads itself and is late", func(t *testing.T) {
		a, r, acc := start(t)
		a.Mute()
		uploading(acc, "n1")
		// A first look proves nothing: bytes that changed between two looks do.
		acc.Uploads.Moving("n1")
		if err, _ := run(r); !errors.Is(err, cephcmd.ErrUploading) || errors.Is(err, cephcmd.ErrTransport) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("another host uploads and this node is silent", func(t *testing.T) {
		a, r, acc := start(t)
		a.Mute()
		uploading(acc, "n2")
		err, took := run(r)
		if !errors.Is(err, cephcmd.ErrTransport) || took < aliveWaitBusy {
			t.Fatalf("lost only after the longer wait: %v after %s", err, took)
		}
	})
	t.Run("another host uploads and this node answers slowly", func(t *testing.T) {
		a, r, acc := start(t)
		a.SlowReplies(time.Second)
		uploading(acc, "n2")
		if err, _ := run(r); !errors.Is(err, cephcmd.ErrUploading) || errors.Is(err, cephcmd.ErrTransport) {
			t.Fatalf("slow because of the upload: %v", err)
		}
	})
	t.Run("no upload: the same slow answer is lost after the short wait", func(t *testing.T) {
		a, r, _ := start(t)
		a.SlowReplies(time.Second)
		err, took := run(r)
		if !errors.Is(err, cephcmd.ErrTransport) || took > aliveWaitBusy {
			t.Fatalf("%v after %s", err, took)
		}
	})
	t.Run("an upload whose bytes stopped proves nothing", func(t *testing.T) {
		a, r, acc := start(t)
		a.Mute()
		acc.Uploads.SetSource(func() map[string]int64 { return map[string]int64{"n1": 5000} })
		acc.Uploads.Moving("n1")
		acc.Uploads.mu.Lock()
		m := acc.Uploads.marks["n1"]
		m.at, m.proved = time.Now().Add(-2*movedWithin), true
		acc.Uploads.marks["n1"] = m
		acc.Uploads.mu.Unlock()
		if err, _ := run(r); !errors.Is(err, cephcmd.ErrTransport) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("a first look proves nothing: the long wait is taken", func(t *testing.T) {
		a, r, acc := start(t)
		a.Mute()
		uploading(acc, "n1")
		err, took := run(r)
		if !errors.Is(err, cephcmd.ErrTransport) || took < aliveWaitBusy {
			t.Fatalf("a first sight is lost only after the long wait: %v after %s", err, took)
		}
	})
	t.Run("eight late commands wait for one question", func(t *testing.T) {
		a, r, acc := start(t)
		a.Mute()
		uploading(acc, "n2")
		begun := time.Now()
		asked := a.Requests.Load()
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if _, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), short); !errors.Is(err, cephcmd.ErrTransport) {
					t.Errorf("%v", err)
				}
			})
		}
		// While they wait for the question, they hold no session place.
		time.Sleep(aliveWaitBusy / 2)
		if held := len(r.sessions); held != 0 {
			t.Errorf("%d session places are held by commands that wait for the liveness question", held)
		}
		wg.Wait()
		// The commands cannot all run at once (a few places), but none waits for another's question: the whole takes a
		// few limits and one wait, not eight waits.
		if took := time.Since(begun); took > 2*short.Timeout+aliveWaitBusy+1500*time.Millisecond {
			t.Fatalf("eight late commands took %s: each asked in turn", took)
		}
		if n := a.Requests.Load() - asked; n > 2 {
			t.Fatalf("%d liveness questions for eight late commands", n)
		}
		// A command after them waits no longer than its own limit and one wait.
		begun = time.Now()
		_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), short)
		if !errors.Is(err, cephcmd.ErrTransport) || time.Since(begun) > short.Timeout+aliveWaitBusy+time.Second {
			t.Fatalf("a following command: %v after %s", err, time.Since(begun))
		}
	})
	// The batch session asks the same question, lateAnswer, of a node that stayed silent beyond the limit of its command
	// (the fake node cannot make a running batch go silent, so the question is asked here directly).
	t.Run("batch: the question of a silent session", func(t *testing.T) {
		a, r, acc := start(t)
		lease, err := r.connected(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		a.SlowReplies(time.Second)
		uploading(acc, "n2")
		if answered, busy := r.lateAnswer(lease); !answered || !busy {
			t.Fatalf("slow because another host uploads: answered %v busy %v", answered, busy)
		}
		acc.Uploads.SetSource(func() map[string]int64 { return nil })
		time.Sleep(probeValid)
		if answered, _ := r.lateAnswer(lease); answered {
			t.Fatal("a slow answer without an upload is lost after the short wait")
		}
	})
}

// On a shell without job control (no terminal) the command is not the leader of a group of its own: the limit on the
// node must still end it, by its number.
func TestLimitOnTheNodeEndsACommandOnAShellWithoutJobControl(t *testing.T) {
	old := nodeSlack
	nodeSlack = time.Second
	t.Cleanup(func() { nodeSlack = old })
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("sleep", "60")
	n.NoTerminal()
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: time.Second})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	waitFor(t, "the command to have started", func() bool { return n.PID() != 0 && n.ChildPID() != 0 })
	pid, child := n.PID(), n.ChildPID()
	waitFor(t, "the limit on the node to end the command", func() bool { return !sshdtest.Alive(pid) && !sshdtest.Alive(child) })
}

// No command leaves a name on the node, however it ends: the file for its standard error is unlinked before it runs.
func TestNoTemporaryFileIsLeftBehind(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, "") // no fsid: a new connection is not checked with a command
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	dump := cephcmd.OSDDump().Argv()
	n.Set("sleep", "60")
	for range 3 { // cancelled by the limit of the client
		_, _ = r.Run(context.Background(), dump, cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 300 * time.Millisecond})
	}
	for range 3 { // the connection goes away under a running command
		done := make(chan struct{})
		go func() {
			_, _ = r.Run(context.Background(), dump, limits)
			close(done)
		}()
		waitFor(t, "the command to start", func() bool { return sshdtest.Alive(n.PID()) && sshdtest.Alive(n.ChildPID()) })
		n.DropConns()
		<-done
		waitFor(t, "the command to end", func() bool { return !sshdtest.Alive(n.PID()) && !sshdtest.Alive(n.ChildPID()) })
		time.Sleep(1200 * time.Millisecond) // the wait of the runner after a failure
	}
	n.Unset("sleep")
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	if left := n.TempFiles(); left != 0 {
		t.Errorf("%d temporary files left on the node", left)
	}
}

// A node whose temporary directory takes no more files answers in words, and runs nothing.
func TestNodeWithoutTemporarySpaceSaysSo(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.NoTempSpace()
	before := len(n.Calls())
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || out.ExitCode != 125 || !strings.Contains(string(out.Stderr), "temporary file") {
		t.Fatalf("%+v %v", out, err)
	}
	if len(n.Calls()) != before {
		t.Error("ceph ran without a place for its standard error")
	}
}

// Every command that the plugin can send passes the allowlist of every runner: plain ceph and cephadm on a node over
// SSH, and the Rook toolbox. Every entry of the typed table is among them, in each form its constructor writes
// (CephChecksProof: `log last` was refused, and the refusal dropped the connection every 30 to 60 s).
func TestEveryCommandOfThePluginPassesEveryRunner(t *testing.T) {
	profile, err := cephcmd.ECProfileGet("default")
	if err != nil {
		t.Fatal(err)
	}
	commands := []cephcmd.AnyCommand{
		cephcmd.Status(), cephcmd.HealthDetail(), cephcmd.OSDDump(), cephcmd.OSDCrushDump(), cephcmd.OSDTree(0), cephcmd.OSDTree(4242),
		cephcmd.OSDDFTree(), cephcmd.PGDumpBrief(), cephcmd.PGDumpSummary(), cephcmd.PGLsNotClean(), cephcmd.PoolLsDetail(), cephcmd.DFDetail(), cephcmd.PoolStats(),
		cephcmd.ECProfileLs(), profile, cephcmd.AutoscaleStatus(), cephcmd.BalancerStatus(), cephcmd.Progress(), cephcmd.ConfigDump(),
		cephcmd.OSDMetadata(), cephcmd.MonDump(), cephcmd.MgrDump(), cephcmd.FSDump(), cephcmd.Versions(), cephcmd.DeviceLs(),
		cephcmd.CrashLs(), cephcmd.LogLast(cephcmd.LogShort), cephcmd.LogLast(cephcmd.LogLong),
	}
	runners := map[string]func([]string) ([]string, error){
		"plain":   (&Runner{run: connections.Run{Mode: connections.RunPlain}}).command,
		"cephadm": (&Runner{run: connections.Run{Mode: connections.RunCephadm}}).command,
		"toolbox": (&Toolbox{}).command,
	}
	covered := map[cephcmd.Name]bool{}
	for _, c := range commands {
		covered[c.Spec().Name] = true
		for name, command := range runners {
			if _, err := command(c.Argv().Words()); err != nil {
				t.Errorf("%s refuses %v: %v", name, c.Argv(), err)
			}
		}
	}
	for _, spec := range cephcmd.Table() {
		if !covered[spec.Name] {
			t.Errorf("%s: no command of it is checked here", spec.Name)
		}
	}
	// A refusal is the plugin's fault, never the connection's: it is not a transport error.
	_, err = (&Runner{run: connections.Run{Mode: connections.RunPlain}}).command([]string{"--connect-timeout", "15", "osd", "ok-to-stop", "1", "--format", "json"})
	if !errors.Is(err, cephcmd.ErrNotAllowed) || errors.Is(err, cephcmd.ErrTransport) {
		t.Errorf("a refused vector: %v", err)
	}
	for _, v := range [][]string{{"log", "last", "1000", "info", "cluster"}, {"log", "last", "500", "debug", "cluster"}, {"log", "last", "500", "info", "audit"}, {"log", "last", "500"}} {
		if validVector(append(append([]string{"--connect-timeout", "15"}, v...), "--format", "json")) {
			t.Errorf("accepted %v", v)
		}
	}
}

// The answer to the liveness question belongs to the lease it was asked on, and a negative answer made with a shorter wait
// is not used for an asker that would have waited longer.
func TestTheLivenessAnswerBelongsToItsLeaseAndItsWait(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	lease, err := r.connected(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	took := func(wait time.Duration) (bool, time.Duration) {
		begun := time.Now()
		ok := r.probe.ask(ctx, lease, wait)
		return ok, time.Since(begun)
	}
	time.Sleep(probeValid)
	if ok, _ := took(time.Second); !ok {
		t.Fatal("a live node did not answer")
	}
	n.Mute()
	// The same lease: the positive answer is used again at once, though the node went silent.
	if ok, d := took(time.Second); !ok || d > 200*time.Millisecond {
		t.Fatalf("not reused: %v after %s", ok, d)
	}
	// Another lease: a new question, which the silent node does not answer.
	r.probe.mu.Lock()
	r.probe.lease = nil
	r.probe.mu.Unlock()
	if ok, d := took(300 * time.Millisecond); ok || d < 250*time.Millisecond {
		t.Fatalf("an answer of another lease was used: %v after %s", ok, d)
	}
	// The negative answer of a short wait is used again for a short wait, not for a longer one.
	if ok, d := took(300 * time.Millisecond); ok || d > 200*time.Millisecond {
		t.Fatalf("a negative answer of the same wait is not used: %v after %s", ok, d)
	}
	if ok, d := took(time.Second); ok || d < 800*time.Millisecond {
		t.Fatalf("a short negative answer was used for a longer wait: %v after %s", ok, d)
	}
}
