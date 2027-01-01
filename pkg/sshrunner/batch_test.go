//go:build !windows

package sshrunner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

type got struct {
	out cephcmd.Output
	err error
	at  time.Time
}

// batch runs the vectors as one batch and returns each result with the time it was delivered.
func batch(t *testing.T, r *Runner, ctx context.Context, lim cephcmd.Limits, vs ...cephcmd.Vector) []got {
	t.Helper()
	items := make([]cephcmd.BatchItem, len(vs))
	for i, v := range vs {
		items[i] = cephcmd.BatchItem{Vector: v, Limits: lim}
	}
	res := make([]got, len(vs))
	var mu sync.Mutex
	if err := r.RunBatch(ctx, items, func(i int, out cephcmd.Output, err error) {
		mu.Lock()
		res[i] = got{out, err, time.Now()}
		mu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	return res
}

func rules(n *sshdtest.Node, lines ...string) { n.Set("rules", strings.Join(lines, "\n")+"\n") }

func TestBatchRunsManyCommandsInOneSessionWithTheirOwnResults(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	n.Set("osd_dump.json", `{"epoch":7}`)
	before := n.Started.Load()
	rules(n, "mon dump\texit\t13", "fs dump\tout\tline1\\nline2\\n")
	res := batch(t, r, context.Background(), limits,
		cephcmd.Status().Argv(), cephcmd.OSDDump().Argv(), cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv(), cephcmd.Versions().Argv())
	if n.Started.Load()-before != 1 {
		t.Errorf("%d sessions for the batch, want 1", n.Started.Load()-before)
	}
	for i, g := range res {
		if g.err != nil {
			t.Fatalf("item %d: %v", i, g.err)
		}
	}
	if !bytes.Contains(res[0].out.Stdout, []byte(fsidA)) || string(res[1].out.Stdout) != `{"epoch":7}` {
		t.Errorf("answers: %q %q", res[0].out.Stdout, res[1].out.Stdout)
	}
	if res[2].out.ExitCode != 13 || !bytes.Contains(res[2].out.Stderr, []byte("mon dump failed")) || len(res[2].out.Stdout) != 0 {
		t.Errorf("item with its own exit code and stderr: %+v", res[2].out)
	}
	if string(res[3].out.Stdout) != "line1\nline2\n" {
		t.Errorf("newlines must not change on the terminal: %q", res[3].out.Stdout)
	}
	if string(res[4].out.Stdout) != "{}\n" || res[4].out.ExitCode != 0 {
		t.Errorf("last: %+v", res[4].out)
	}
}

func fast(t *testing.T) {
	t.Helper()
	s, k := stallSlack, killGrace
	stallSlack, killGrace = 400*time.Millisecond, 1500*time.Millisecond
	t.Cleanup(func() { stallSlack, killGrace = s, k })
}

func warm(t *testing.T, r *Runner) {
	t.Helper()
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
}

// One command that hangs ends at its limit and ends the batch: the commands before it keep their answers, the ones
// after it are not run (the caller runs them in a new batch), and nothing is left running on the node.
func TestBatchHangingCommandHitsItsLimitOnceAndTheRestIsNotRun(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\thang")
	lim := cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: time.Second}
	start := time.Now()
	res := batch(t, r, context.Background(), lim, cephcmd.Status().Argv(), cephcmd.OSDDump().Argv(), cephcmd.MonDump().Argv())
	if res[0].err != nil || !bytes.Contains(res[0].out.Stdout, []byte(fsidA)) {
		t.Fatalf("the command before the hang keeps its answer: %+v", res[0])
	}
	if !errors.Is(res[1].err, context.DeadlineExceeded) {
		t.Fatalf("the hanging command hit its limit: %v", res[1].err)
	}
	if !errors.Is(res[2].err, cephcmd.ErrNotRun) {
		t.Fatalf("the command after it is not run: %v", res[2].err)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("the batch took %v for a limit of 1 s", d)
	}
	if res[0].at.After(res[1].at) {
		t.Error("the first answer came after the limit of the second")
	}
	waitFor(t, "the hanging command to end", func() bool { return n.Running() == 0 })
	waitFor(t, "no temporary file left on the node", func() bool { return n.TempFiles() == 0 })
	// the rest in a new batch
	res = batch(t, r, context.Background(), lim, cephcmd.MonDump().Argv())
	if res[0].err != nil {
		t.Fatal(res[0].err)
	}
}

func TestBatchHugeAnswerFailsOnlyItself(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\tbig\t6000000")
	lim := cephcmd.Limits{MaxBytes: 100000, MaxStderrBytes: 4096, Timeout: 10 * time.Second}
	before := n.BytesOut.Load()
	res := batch(t, r, context.Background(), lim, cephcmd.MonDump().Argv(), cephcmd.OSDDump().Argv(), cephcmd.FSDump().Argv())
	if res[0].err != nil || res[2].err != nil {
		t.Fatalf("the others keep their answers: %v %v", res[0].err, res[2].err)
	}
	if !errors.Is(res[1].err, cephcmd.ErrOutputTooLarge) {
		t.Fatalf("%v", res[1].err)
	}
	if sent := n.BytesOut.Load() - before; sent > 300000 {
		t.Errorf("%d bytes went over the link for an answer that was over its limit of 100000", sent)
	}
	waitFor(t, "the cut command to end", func() bool { return n.Running() == 0 })
}

func TestBatchAnswerWithEveryByteAndFramesInItArrivesUnchanged(t *testing.T) {
	for _, gz := range []bool{true, false} {
		t.Run(fmt.Sprintf("gzip=%v", gz), func(t *testing.T) { everyByte(t, gz) })
	}
}

func everyByte(t *testing.T, gz bool) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	if !gz {
		n.NoGzip()
	}
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	var all, octal strings.Builder
	for i := range 256 {
		all.WriteByte(byte(i))
		fmt.Fprintf(&octal, "\\0%03o", i)
	}
	// a standard output that imitates the frames of a batch, for each index, with the shape of the nonce
	fake := "\\n0123456789abcdef0123456789abcdef 1 S 0\\n\\n0123456789abcdef0123456789abcdef 0 E 0 - 0\\n"
	rules(n, "mon dump\tout\t"+octal.String(), "fs dump\tout\t"+fake)
	res := batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv(), cephcmd.Versions().Argv())
	if res[0].err != nil || string(res[0].out.Stdout) != all.String() {
		t.Errorf("bytes 0-255 changed on the terminal: %v %q", res[0].err, res[0].out.Stdout)
	}
	if res[1].err != nil || !strings.Contains(string(res[1].out.Stdout), "S 0") {
		t.Errorf("%v %q", res[1].err, res[1].out.Stdout)
	}
	if res[2].err != nil || string(res[2].out.Stdout) != "{}\n" {
		t.Errorf("the answer after them: %v %q", res[2].err, res[2].out.Stdout)
	}
}

func TestBatchLostConnectionInTheMiddleFailsTheRestAsTransport(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\trand\t600000")
	n.DropAfter.Store(20000)
	lim := cephcmd.Limits{MaxBytes: 16 << 20, MaxStderrBytes: 4096, Timeout: 20 * time.Second}
	res := batch(t, r, context.Background(), lim, cephcmd.MonDump().Argv(), cephcmd.OSDDump().Argv(), cephcmd.FSDump().Argv())
	if res[0].err != nil {
		t.Fatalf("the answer that came whole is kept: %v", res[0].err)
	}
	for _, g := range res[1:] {
		if !errors.Is(g.err, cephcmd.ErrTransport) {
			t.Fatalf("an answer that did not come back is a lost connection: %v", g.err)
		}
	}
	waitFor(t, "the command to end after the hangup", func() bool { return n.Running() == 0 })
	waitFor(t, "no temporary file left on the node", func() bool { return n.TempFiles() == 0 })
}

// A cancel ends what runs and keeps what was delivered. The answer of the first command is in transit on the link while
// the second already runs on the node, so the test cancels after the first answer was delivered, not after the second
// command started: the cancel is then a cancel of the hanging command and of what follows it, and the flake of 4 in 40
// (the cancel overtook the answer that was still on its way) is gone.
func TestBatchCancelLeavesNoProcessOnTheNode(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\thang")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	vs := []cephcmd.Vector{cephcmd.MonDump().Argv(), cephcmd.OSDDump().Argv(), cephcmd.FSDump().Argv()}
	items := make([]cephcmd.BatchItem, len(vs))
	for i, v := range vs {
		items[i] = cephcmd.BatchItem{Vector: v, Limits: limits}
	}
	res := make([]got, len(vs))
	var mu sync.Mutex
	first := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := r.RunBatch(ctx, items, func(i int, out cephcmd.Output, err error) {
			mu.Lock()
			res[i] = got{out, err, time.Now()}
			mu.Unlock()
			if i == 0 {
				close(first)
			}
		})
		if err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-first:
	case <-time.After(20 * time.Second):
		t.Fatal("the first answer was not delivered")
	}
	waitFor(t, "the hanging command to start", func() bool { return n.Running() == 1 })
	cancel()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if res[0].err != nil {
		t.Errorf("the finished answer is kept: %v", res[0].err)
	}
	for _, g := range res[1:] {
		if !errors.Is(g.err, context.Canceled) {
			t.Errorf("%v", g.err)
		}
	}
	waitFor(t, "nothing to run on the node", func() bool { return n.Running() == 0 })
	waitFor(t, "no temporary file left on the node", func() bool { return n.TempFiles() == 0 })
	if got := strings.Count(strings.Join(n.Calls(), "\n"), "fs dump"); got != 0 {
		t.Errorf("a command after the cancel started: %d", got)
	}
}

func TestBatchRefusesWhatIsNotAReadOfCeph(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	// with the users of the tools named, command() would accept the tool vector: only the guard of the batch keeps it out
	acc, err := NewAccess(c.Spec(connections.RunPlain))
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Access: acc, Run: connections.Run{Mode: connections.RunPlain, RBDUser: "rbd", RGWUser: "rgw"}, FSID: fsidA})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); acc.Close() })
	warm(t, r)
	rbd := rbdInfoVector(t)
	before := n.Started.Load()
	res := batch(t, r, context.Background(), limits, rbd, cephcmd.Status().Argv(), cephcmd.Vector{})
	if !errors.Is(res[0].err, cephcmd.ErrNotAllowed) || !errors.Is(res[2].err, cephcmd.ErrNotAllowed) {
		t.Errorf("a tool command and the zero vector stay out of a batch: %v %v", res[0].err, res[2].err)
	}
	if res[1].err != nil || n.Started.Load()-before != 1 {
		t.Errorf("the read still runs: %v", res[1].err)
	}
	for _, l := range n.Calls() {
		if strings.Contains(l, "rbd") {
			t.Errorf("sent: %s", l)
		}
	}
}

// At most MaxProcesses of ceph at once, with batches, singles and the status read all asking at the same time, and the
// status read does not wait for a batch.
func TestBatchesAndStatusNeverRunMoreThanThreeProcessesAndStatusIsNotBehindThem(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "mon dump\tsleep\t0.4", "fs dump\tsleep\t0.4", "versions\tsleep\t0.4")
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv(), cephcmd.Versions().Argv())
		}()
	}
	waitFor(t, "two batches to run", func() bool { return n.Running() >= 2 })
	for range 4 {
		start := time.Now()
		if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 700*time.Millisecond {
			t.Errorf("the status read waited %v behind the batches", d)
		}
	}
	wg.Wait()
	if most := n.MaxConcurrent(); most > MaxProcesses {
		t.Errorf("%d processes at once, at most %d", most, MaxProcesses)
	}
}

func TestBatchCompressesBigAnswersAndKeepsLimits(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\tbig\t3000000")
	lim := cephcmd.Limits{MaxBytes: 8 << 20, MaxStderrBytes: 4096, Timeout: 20 * time.Second}
	before := n.BytesOut.Load()
	res := batch(t, r, context.Background(), lim, cephcmd.OSDDump().Argv())
	if res[0].err != nil || len(res[0].out.Stdout) != 3000000 {
		t.Fatalf("%v %d", res[0].err, len(res[0].out.Stdout))
	}
	if sent := n.BytesOut.Load() - before; sent > 100000 {
		t.Errorf("%d bytes for 3000000 of text", sent)
	}
	// a bomb: the limit holds for what the answer unpacks to, not for what is sent
	res = batch(t, r, context.Background(), cephcmd.Limits{MaxBytes: 100000, MaxStderrBytes: 4096, Timeout: 20 * time.Second}, cephcmd.OSDDump().Argv())
	if !errors.Is(res[0].err, cephcmd.ErrOutputTooLarge) {
		t.Errorf("%v", res[0].err)
	}
}

// The time a command may run on the node and the time its answer needs on the link are two limits: a large answer on
// a slow link that takes longer than the limit of the command and the slack is still delivered.
func TestBatchLargeAnswerOnASlowLinkIsNotStalled(t *testing.T) {
	fast(t)
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\trand\t300000")
	n.SetLink(sshdtest.Link{RTT: 60 * time.Millisecond, BytesPerSecond: 150000})
	lim := cephcmd.Limits{MaxBytes: 4 << 20, MaxStderrBytes: 4096, Timeout: time.Second}
	start := time.Now()
	res := batch(t, r, context.Background(), lim, cephcmd.OSDDump().Argv(), cephcmd.MonDump().Argv())
	if res[0].err != nil || len(res[0].out.Stdout) != 600000 || res[1].err != nil {
		t.Fatalf("%v %d %v", res[0].err, len(res[0].out.Stdout), res[1].err)
	}
	if d := time.Since(start); d < lim.Timeout+stallSlack {
		t.Fatalf("the transfer took %v: the test does not cover the case", d)
	}
}

func TestBatchOnANodeWithoutTerminalOrTempSpaceRunsTheCommandsOneByOne(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	n.NoTerminal()
	before := n.Started.Load()
	res := batch(t, r, context.Background(), limits, cephcmd.Status().Argv(), cephcmd.MonDump().Argv())
	for i, g := range res {
		if g.err != nil {
			t.Fatalf("item %d: %v", i, g.err)
		}
	}
	if !bytes.Contains(res[0].out.Stdout, []byte(fsidA)) {
		t.Errorf("%q", res[0].out.Stdout)
	}
	if !r.noBatch.Load() {
		t.Error("the runner does not remember that the node cannot run batches")
	}
	if got := n.Started.Load() - before; got != 3 {
		t.Errorf("%d sessions: one that told so and one for each command", got)
	}
	// the same with no room for temporary files: the true reason, not an empty answer
	c2 := sshdtest.NewCluster(t)
	n2 := c2.Add("n1", fsidA)
	r2, _ := newRunner(t, c2, connections.RunPlain, fsidA)
	warm(t, r2)
	n2.NoTempSpace()
	res = batch(t, r2, context.Background(), limits, cephcmd.MonDump().Argv())
	if res[0].err != nil || res[0].out.ExitCode != 125 || !strings.Contains(string(res[0].out.Stderr), "temporary file") {
		t.Errorf("the reason is told as today: %v %+v", res[0].err, res[0].out)
	}
}

// A command that cannot be ended (it ignores TERM and ALRM, as a process of another user that the shell may not
// signal does) must not hold the batch for ever: the session ends and the rest runs by itself.
func TestBatchCommandThatCannotBeEndedDoesNotHoldTheRest(t *testing.T) {
	fast(t)
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\tignore")
	lim := cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: time.Second}
	start := time.Now()
	res := batch(t, r, context.Background(), lim, cephcmd.MonDump().Argv(), cephcmd.OSDDump().Argv(), cephcmd.FSDump().Argv())
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("the batch took %v", d)
	}
	if res[0].err != nil || !errors.Is(res[1].err, context.DeadlineExceeded) || !errors.Is(res[2].err, cephcmd.ErrNotRun) {
		t.Fatalf("%v %v %v", res[0].err, res[1].err, res[2].err)
	}
	// the rest runs by itself, within the limit of processes while the old one may still be there
	res = batch(t, r, context.Background(), lim, cephcmd.FSDump().Argv())
	if res[0].err != nil {
		t.Fatal(res[0].err)
	}
	if most := n.MaxConcurrent(); most > MaxProcesses {
		t.Errorf("%d processes at once", most)
	}
	waitFor(t, "the command to be killed by the node's script", func() bool { return n.Running() == 0 })
}

// A node that goes silent beyond the limit of the running command ends the session; its place stays taken until the
// node has had the time to end what it started, and the commands that did not run are given back.
func TestBatchSilentNodeEndsTheSessionAndKeepsItsPlaceForAWhile(t *testing.T) {
	fast(t)
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	n.SetLink(sshdtest.Link{BytesPerSecond: 8})
	lim := cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: time.Second}
	res := batch(t, r, context.Background(), lim, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	if !errors.Is(res[0].err, context.DeadlineExceeded) || !errors.Is(res[1].err, cephcmd.ErrNotRun) {
		t.Fatalf("%v %v", res[0].err, res[1].err)
	}
	if len(r.bulk) != 1 || len(r.procs) != 1 {
		t.Fatalf("the place of a batch that was closed must stay taken: bulk %d procs %d", len(r.bulk), len(r.procs))
	}
	waitFor(t, "the place to be free after the grace", func() bool { return len(r.bulk) == 0 && len(r.procs) == 0 })
}

func rbdInfoVector(t *testing.T) cephcmd.Vector {
	t.Helper()
	img, err := cephcmd.NewImageRef(cephcmd.PoolRef{Pool: "vms", Namespace: "k8s"}, "vm-100-disk-0")
	if err != nil {
		t.Fatal(err)
	}
	info, err := cephcmd.RBDInfoOf(img)
	if err != nil {
		t.Fatal(err)
	}
	return info.Argv()
}

// frameOf is what the script prints for one command.
func frameOf(nonce string, i int, body string, gz bool, exit int, flags, stderr string) string {
	g := 0
	if gz {
		g = 1
	}
	return fmt.Sprintf("\n%s %d S %d\n%s\n%s %d E %d %s %d\n%s", nonce, i, g, body, nonce, i, exit, flags, len(stderr), stderr)
}

func sinkOf(n int, lim cephcmd.Limits) (*batchSink, chan batchResult) {
	ch := make(chan batchResult, n+1)
	ls := make([]cephcmd.Limits, n)
	for i := range ls {
		ls[i] = lim
	}
	return &batchSink{marker: []byte("\nNONCE "), items: n, limits: ls, results: ch}, ch
}

// However the stream is cut into writes, the answers are the same; a standard output that holds lines that look like
// frames of any index and any kind changes nothing, and neither does text between frames.
func TestBatchSinkReadsFramesWhateverTheChunksAndImitations(t *testing.T) {
	lim := cephcmd.Limits{MaxBytes: 1 << 10, MaxStderrBytes: 64, Timeout: time.Second}
	imitation := "\nNONCE 1 S 0\n\nGUESS 0 E 0 - 0\n\nNONCE 1 E 9 T 3\nxyz\nNONCE 2 E 0 - 0\n\nNONCE  0 E 0 - 0\n"
	stream := "Alarm clock\n" + frameOf("NONCE", 0, imitation, false, 0, "-", "") + "[1] Done\n" +
		frameOf("NONCE", 1, `{"b":1}`, false, 13, "-", "boom") + frameOf("NONCE", 2, "", false, 0, "-", "")
	for _, size := range []int{1, 2, 3, 7, 16, 1000} {
		s, ch := sinkOf(3, lim)
		for off := 0; off < len(stream); off += size {
			_, _ = s.Write([]byte(stream[off:min(off+size, len(stream))]))
		}
		if s.failed() || len(ch) != 3 {
			t.Fatalf("chunk %d: failed=%v results=%d", size, s.failed(), len(ch))
		}
		r0, r1, r2 := <-ch, <-ch, <-ch
		if string(r0.out.Stdout) != imitation || r0.err != nil {
			t.Errorf("chunk %d: %q %v", size, r0.out.Stdout, r0.err)
		}
		if string(r1.out.Stdout) != `{"b":1}` || r1.out.ExitCode != 13 || string(r1.out.Stderr) != "boom" {
			t.Errorf("chunk %d: %+v", size, r1)
		}
		if r2.err != nil || len(r2.out.Stdout) != 0 {
			t.Errorf("chunk %d: %+v", size, r2)
		}
	}
}

func TestBatchSinkGarbledStreamsFailInsteadOfMixingAnswers(t *testing.T) {
	lim := cephcmd.Limits{MaxBytes: 1 << 10, MaxStderrBytes: 64, Timeout: time.Second}
	cases := map[string]string{
		"a frame of the wrong kind":       "\nNONCE 0 Q 1\n",
		"a header that is no number":      "\nNONCE 0 S 0\nx\nNONCE 0 E zz - 0\n",
		"a huge stderr length":            "\nNONCE 0 S 0\nx\nNONCE 0 E 0 - 99999999\n",
		"endless text before any frame":   strings.Repeat("x", 2*maxJunk),
		"a start line that never ends":    "\nNONCE 0 S " + strings.Repeat("1", 100),
		"a second answer for the first":   frameOf("NONCE", 0, "a", false, 0, "-", "") + frameOf("NONCE", 0, "b", false, 0, "-", ""),
		"frames of another session only":  frameOf("OTHER", 0, "a", false, 0, "-", ""),
		"index that jumps over a command": frameOf("NONCE", 1, "a", false, 0, "-", ""),
	}
	for name, stream := range cases {
		s, ch := sinkOf(2, lim)
		_, _ = s.Write([]byte(stream))
		n := len(ch)
		for range n {
			r := <-ch
			if r.k != 0 {
				t.Errorf("%s: an answer for command %d", name, r.k)
			}
		}
		if n > 1 {
			t.Errorf("%s: %d answers", name, n)
		}
		if name == "a second answer for the first" && (n != 1 || s.failed()) {
			// the second is junk after the last... it is ignored as text between frames, never an answer
			t.Errorf("%s: %d %v", name, n, s.failed())
		}
	}
}

func TestBatchSinkBoundsMemoryAndTellsTooLarge(t *testing.T) {
	lim := cephcmd.Limits{MaxBytes: 100, MaxStderrBytes: 8, Timeout: time.Second}
	s, ch := sinkOf(1, lim)
	_, _ = s.Write([]byte("\nNONCE 0 S 0\n"))
	for range 1000 {
		_, _ = s.Write([]byte(strings.Repeat("y", 4096)))
	}
	if s.body.Len() > 101 {
		t.Errorf("kept %d bytes of body", s.body.Len())
	}
	_, _ = s.Write([]byte("\nNONCE 0 E 141 - 20\n" + strings.Repeat("e", 20)))
	r := <-ch
	if !errors.Is(r.err, cephcmd.ErrOutputTooLarge) {
		t.Errorf("%+v", r)
	}
}

// A change of a person does not wait for batches that run: its session is not one of the places of the batches.
func TestChangeDoesNotWaitForRunningBatches(t *testing.T) {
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
	rules(n, "mon dump\tsleep\t0.8", "fs dump\tsleep\t0.8", "versions\tsleep\t0.8", "set noout\tout\t{}")
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
		}()
	}
	waitFor(t, "two batches to run", func() bool { return n.Running() >= 2 })
	w, err := cephgate.SetFlag(cephcmd.ChangeFlags[0])
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := cephgate.Send(context.Background(), gated{Model: model(), write: r.Write}, cephcmd.Tentacle, w); err != nil {
		var no *cephgate.Refusal
		if !errors.As(err, &no) {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("the change waited %v behind the batches", d)
	}
	wg.Wait()
}

// The check of a new connection reads `status`: the first read of `status` of the caller is that answer, not a second
// session.
func TestFirstStatusOfAConnectionIsTheCheckOfTheNode(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || !bytes.Contains(out.Stdout, []byte(fsidA)) {
		t.Fatalf("%v %q", err, out.Stdout)
	}
	if n.Started.Load() != 1 {
		t.Errorf("%d sessions for the connection and its first status, want 1", n.Started.Load())
	}
	// a second status is a read of its own
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil || n.Started.Load() != 2 {
		t.Errorf("%v %d", err, n.Started.Load())
	}
}

func TestBatchOnACephadmNode(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunCephadm, fsidA)
	warm(t, r)
	before := n.Started.Load()
	rules(n, "mon dump\tout\tm1")
	res := batch(t, r, context.Background(), limits, cephcmd.Status().Argv(), cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	for i, g := range res {
		if g.err != nil {
			t.Fatalf("%d: %v", i, g.err)
		}
	}
	if n.Started.Load()-before != 1 || string(res[1].out.Stdout) != "m1" {
		t.Errorf("%d sessions, %q", n.Started.Load()-before, res[1].out.Stdout)
	}
	if calls := n.Calls(); !strings.Contains(calls[len(calls)-1], "fs dump") {
		t.Errorf("%v", calls)
	}
}

// A node whose disk is full is not one whose commands hit their limit: the node says that it could not keep the answer,
// the command runs by itself with the same answer as ever, and the connection says once why it has no batches.
func TestBatchOnAFullDiskIsNotATimeLimitAndFallsBack(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	acc, err := NewAccess(c.Spec(connections.RunPlain))
	if err != nil {
		t.Fatal(err)
	}
	var notices []string
	var mu sync.Mutex
	r, err := New(Options{Access: acc, Run: connections.Run{Mode: connections.RunPlain}, FSID: fsidA,
		Notice: func(s string) { mu.Lock(); notices = append(notices, s); mu.Unlock() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); acc.Close() })
	warm(t, r)
	rules(n, "osd dump\trand\t30000")
	n.FileLimit(40) // 20 KB
	before := n.Started.Load()
	res := batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.OSDDump().Argv(), cephcmd.FSDump().Argv())
	for i, g := range res {
		if g.err != nil {
			t.Fatalf("item %d: %v (a full disk is no time limit)", i, g.err)
		}
	}
	if len(res[1].out.Stdout) != 60000 {
		t.Errorf("the answer of the command that did not fit: %d bytes", len(res[1].out.Stdout))
	}
	if got := n.Started.Load() - before; got != 3 {
		t.Errorf("%d sessions: the batch, and the two that it did not run", got)
	}
	info := r.Info()
	if !r.noBatch.Load() || !strings.Contains(info.BatchesOff, "temporary file") {
		t.Errorf("the connection does not say why it has no batches: %q", info.BatchesOff)
	}
	batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	mu.Lock()
	defer mu.Unlock()
	if len(notices) != 1 || !strings.Contains(notices[0], "temporary file") {
		t.Errorf("notices: %q", notices)
	}
}

// Only the watcher says that a command timed out: a real exit status 137 is 137.
func TestBatchRealExitStatus137IsNotATimeLimit(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "mon dump\texit\t137")
	res := batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	if res[0].err != nil || res[0].out.ExitCode != 137 || res[1].err != nil {
		t.Fatalf("%+v %+v", res[0], res[1])
	}
}

// config dump may hold secrets: it is never written in a file on the node by a batch, it runs by itself.
func TestBatchNeverStagesASensitiveCommand(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	before := n.Started.Load()
	// a limit of the file size of 0 blocks would break a batch that stages: a lone command writes no file
	n.FileLimit(1)
	res := batch(t, r, context.Background(), limits, cephcmd.ConfigDump().Argv(), cephcmd.MonDump().Argv())
	if res[0].err != nil || res[1].err != nil {
		t.Fatalf("%v %v", res[0].err, res[1].err)
	}
	if got := n.Started.Load() - before; got != 2 {
		t.Errorf("%d sessions: one batch for mon dump and one lone config dump", got)
	}
	calls := n.Calls()
	if !strings.Contains(strings.Join(calls, "\n"), "config dump") {
		t.Fatalf("%v", calls)
	}
}

// `head -c` cuts a big answer on the node also when it is compressed: what crosses the link is bounded by the limit.
func TestBatchCutsACompressedAnswerOnTheNode(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "osd dump\trand\t2000000")
	lim := cephcmd.Limits{MaxBytes: 100000, MaxStderrBytes: 4096, Timeout: 20 * time.Second}
	before := n.BytesOut.Load()
	res := batch(t, r, context.Background(), lim, cephcmd.OSDDump().Argv())
	if !errors.Is(res[0].err, cephcmd.ErrOutputTooLarge) {
		t.Fatalf("%v", res[0].err)
	}
	if sent := n.BytesOut.Load() - before; sent > 120000 {
		t.Errorf("%d bytes crossed the link for a limit of 100000 (4 MB of text)", sent)
	}
}

// A node that had no batches gets them again with a new connection.
func TestBatchesComeBackWithANewConnection(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	n.NoTerminal()
	batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	if !r.noBatch.Load() {
		t.Fatal("no batches are expected on a node without a terminal")
	}
	n.Terminal()
	n.DropConns()
	time.Sleep(400 * time.Millisecond)
	warm(t, r)
	before := n.Started.Load()
	res := batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	if res[0].err != nil || res[1].err != nil || r.noBatch.Load() || r.Info().BatchesOff != "" || n.Started.Load()-before != 1 {
		t.Errorf("%v %v off=%v sessions=%d", res[0].err, res[1].err, r.noBatch.Load(), n.Started.Load()-before)
	}
}

// The answer of the check of a connection is for the first read of `status` only, on that connection, and only for a
// moment.
func TestSeedIsOnlyForTheSameConnectionAndAMoment(t *testing.T) {
	r := &Runner{}
	remote := []string{"ceph", "status"}
	out := cephcmd.Output{Stdout: []byte("x")}
	mk := func(lease *sshaccess.Lease, at time.Time) {
		r.seed = &seed{lease: lease, remote: remote, out: out, at: at}
	}
	var a, b sshaccess.Lease
	mk(&a, time.Now())
	if _, ok := r.takeSeed(&b, remote); ok {
		t.Error("the answer of another connection was taken")
	}
	mk(&a, time.Now().Add(-2*seedAge))
	if _, ok := r.takeSeed(&a, remote); ok {
		t.Error("an old answer was taken")
	}
	mk(&a, time.Now())
	if _, ok := r.takeSeed(&a, []string{"ceph", "osd", "dump"}); ok {
		t.Error("the answer was given to another command")
	}
	mk(&a, time.Now())
	if got, ok := r.takeSeed(&a, remote); !ok || string(got.Stdout) != "x" {
		t.Error("the answer of the check was not taken")
	}
	if _, ok := r.takeSeed(&a, remote); ok {
		t.Error("taken twice")
	}
}

func TestBatchSinkKeepsStderrWithinItsBound(t *testing.T) {
	lim := cephcmd.Limits{MaxBytes: 1 << 10, MaxStderrBytes: 16, Timeout: time.Second}
	long := strings.Repeat("e", 5000)
	s, ch := sinkOf(2, lim)
	_, _ = s.Write([]byte(frameOf("NONCE", 0, "a", false, 3, "-", long) + frameOf("NONCE", 1, "b", false, 0, "-", "")))
	r0, r1 := <-ch, <-ch
	if len(r0.out.Stderr) != 16 || string(r1.out.Stdout) != "b" {
		t.Errorf("%d bytes of stderr kept, next answer %q", len(r0.out.Stderr), r1.out.Stdout)
	}
}

// The command that the batch did not run (the node has no batches) runs by itself and holds one place, not two.
func TestBatchFallbackHoldsOnePlaceForACommand(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	n.NoTerminal()
	rules(n, "mon dump\tsleep\t1", "fs dump\tsleep\t1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	}()
	waitFor(t, "a command to run by itself", func() bool { return r.noBatch.Load() && n.Running() == 1 })
	if len(r.procs) != 1 || len(r.bulk) != 0 {
		t.Errorf("a fallback command holds procs=%d bulk=%d, want 1 and 0", len(r.procs), len(r.bulk))
	}
	<-done
}

// A command that fails because the disk of the node is full says so: the part shows the node's own reason, not only an
// exit status. The free space is asked on the node only after a failure.
func TestFailureOnAFullDiskNamesTheReason(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "fs dump\texit\t120")
	full := "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 1000 0 100% /tmp\n"
	n.Set("df", full)
	_, err := cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump())
	var ce *cephcmd.Error
	if !errors.As(err, &ce) || ce.ExitCode != 120 || !strings.Contains(ce.Detail, "no free space") {
		t.Fatalf("one command: %v", err)
	}
	var detail string
	var ok bool
	if err := cephcmd.ExecBatch(context.Background(), r, 0, []cephcmd.AnyCommand{cephcmd.MonDump(), cephcmd.FSDump()}, func(i int, out cephcmd.Output, err error) {
		if i == 0 && err != nil {
			t.Errorf("mon dump: %v", err)
		}
		if i == 1 && errors.As(err, &ce) {
			detail, ok = ce.Detail, true
		}
	}); err != nil || !ok || !strings.Contains(detail, "no free space") {
		t.Fatalf("batch: %v %q", err, detail)
	}
	// with space left, the failure keeps the words of the command alone
	n.Set("df", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 10 990000 1% /tmp\n")
	_, err = cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump())
	if !errors.As(err, &ce) || strings.Contains(ce.Detail, "no free space") {
		t.Fatalf("%v", err)
	}
	// a good command asks nothing
	n.Unset("df")
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || out.ExitCode != 0 {
		t.Fatal(err)
	}
}

// ceph itself fails with exit 120 when it cannot write its error output to a full disk. When the node says that it has no
// room, the read is made again without a file for its error output, and has its answer; otherwise it fails as it did.
func TestReadOnAFullDiskIsMadeAgainWithoutAFileForItsErrors(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "fs dump\tneedsfile")
	n.Set("df", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 1000 0 100% /tmp\n")
	out, err := cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump())
	if err != nil || string(out.Stdout) != "{\"ok\":1}\n" {
		t.Fatalf("one command: %v %q", err, out.Stdout)
	}
	var got []byte
	if err := cephcmd.ExecBatch(context.Background(), r, 0, []cephcmd.AnyCommand{cephcmd.MonDump(), cephcmd.FSDump()}, func(i int, o cephcmd.Output, err error) {
		if err != nil {
			t.Errorf("item %d: %v", i, err)
		}
		if i == 1 {
			got = o.Stdout
		}
	}); err != nil || string(got) != "{\"ok\":1}\n" {
		t.Fatalf("batch: %v %q", err, got)
	}
	n.Set("df", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 10 990000 1% /tmp\n")
	r.mu.Lock()
	r.noFileUntil = time.Time{} // what the connection remembers of the full disk is another test's
	r.mu.Unlock()
	if _, err := cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump()); err == nil {
		t.Fatal("a failure with room on the disk was made good")
	}
}

func countCalls(n *sshdtest.Node, what string) int {
	c := 0
	for _, l := range n.Calls() {
		if strings.Contains(l, what) {
			c++
		}
	}
	return c
}

// Once the node has said that it has no room, the reads of the connection go without a file at once: one run for each
// command, not a batch, a single and a third again at each pass. A new connection forgets it.
func TestAFullDiskIsRememberedForTheConnection(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "fs dump\tneedsfile")
	n.Set("df", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 1000 0 100% /tmp\n")
	for range 3 {
		if _, err := cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump()); err != nil {
			t.Fatal(err)
		}
	}
	if got := countCalls(n, "fs dump"); got != 4 {
		t.Errorf("%d runs of fs dump for 3 reads: the first one twice, the others once", got)
	}
	before := n.Started.Load()
	res := batch(t, r, context.Background(), limits, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv())
	if res[0].err != nil || res[1].err != nil || n.Started.Load()-before != 2 {
		t.Errorf("a batch on a node with a full disk: %v %v, %d sessions, want one for each command", res[0].err, res[1].err, n.Started.Load()-before)
	}
	// a new connection forgets it
	n.DropConns()
	time.Sleep(400 * time.Millisecond)
	warm(t, r)
	if r.noFile() {
		t.Error("a new connection still reads without a file")
	}
}

// The note of a full disk and the read again belong to exit 120 only; the error output that the script keeps is bounded.
func TestNoteAndRetryOnlyForExit120AndStderrIsBounded(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	n.Set("df", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 1000 0 100% /tmp\n")
	rules(n, "fs dump\texit\t1")
	_, err := cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump())
	var ce *cephcmd.Error
	if !errors.As(err, &ce) || ce.ExitCode != 1 || countCalls(n, "fs dump") != 1 {
		t.Fatalf("a failure other than 120 was read again: %v, %d runs", err, countCalls(n, "fs dump"))
	}
	n.Unset("df")
	rules(n, "fs dump\terrbig")
	big := cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 1 << 20, Timeout: 20 * time.Second}
	res := batch(t, r, context.Background(), big, cephcmd.MonDump().Argv(), cephcmd.FSDump().Argv(), cephcmd.Versions().Argv())
	if res[1].err != nil || res[1].out.ExitCode != 1 || len(res[1].out.Stderr) != 60000 || res[2].err != nil || string(res[2].out.Stdout) != "{}\n" {
		t.Errorf("batch: %v exit %d, %d bytes of stderr, next %v %q", res[1].err, res[1].out.ExitCode, len(res[1].out.Stderr), res[2].err, res[2].out.Stdout)
	}
	out, err := r.Run(context.Background(), cephcmd.FSDump().Argv(), big)
	if err != nil || len(out.Stderr) != 65536 {
		t.Errorf("one command: %v, %d bytes of stderr", err, len(out.Stderr))
	}
}

// The Rook toolbox runs the script of 0.3.1, byte for byte: it takes no mode word, and a change of the script of the
// plain runner does not reach it.
func TestToolboxScriptIsTheOneOf031(t *testing.T) {
	sum := sha256.Sum256([]byte(toolboxScript))
	if got := hex.EncodeToString(sum[:]); got != "72d763b5a477f30618d489221c49a0542f4b86cd9c226f48e324a4fee8018f2a" {
		t.Errorf("toolboxScript changed: %s", got)
	}
}

// The full disk is remembered, but the script looks at the room at each read: when the space is back, a failing command
// keeps its error text.
func TestSpaceComingBackGivesTheErrorTextAgainWhileTheFullDiskIsRemembered(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	warm(t, r)
	rules(n, "fs dump\tneedsfile")
	n.Set("df", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 1000 0 100% /tmp\n")
	if _, err := cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump()); err != nil {
		t.Fatal(err)
	}
	if !r.noFile() {
		t.Fatal("the full disk is not remembered")
	}
	n.Set("df", "Filesystem 1024-blocks Used Available Capacity Mounted on\n/dev/x 1000 10 990000 1% /tmp\n")
	rules(n, "fs dump\texit\t13")
	_, err := cephcmd.Exec(context.Background(), r, 0, cephcmd.FSDump())
	var ce *cephcmd.Error
	if !errors.As(err, &ce) || ce.ExitCode != 13 || !strings.Contains(ce.Detail, "fs dump failed") {
		t.Fatalf("the error text is lost although the room is back: %v", err)
	}
	if !r.noFile() {
		t.Error("the memory was dropped by a read")
	}
}
