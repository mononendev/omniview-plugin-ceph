package cephgate_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
)

// batching is a model that also runs batches, as a runner of SSH does: its commands one after the other, each answer
// delivered as its command ends. tamper changes what is delivered for the item at a position of a batch.
type batching struct {
	*gatetest.Model
	mu      sync.Mutex
	batches [][]string // the commands of each batch, by name, in order
	singles []string   // the commands that ran by themselves, by name
	// swap, when not 0, delivers the answer of the item swap-1 at the place of item swap and the other way round.
	swap int
	// failSingles makes every command that runs by itself fail as a lost connection does.
	failSingles bool
	// flaky is a command whose first run by itself fails as a lost connection or a refused session does.
	flaky string
	// done counts the items of the batches before: tamper and swap name the places of all the batches in a row.
	done   int
	tamper func(i int, out cephcmd.Output, err error) (cephcmd.Output, error, bool)
}

func name(v cephcmd.Vector) string { return strings.Join(v.Words(), " ") }

func (b *batching) Run(ctx context.Context, v cephcmd.Vector, l cephcmd.Limits) (cephcmd.Output, error) {
	b.mu.Lock()
	b.singles = append(b.singles, name(v))
	b.mu.Unlock()
	b.mu.Lock()
	first := b.flaky != "" && name(v) == b.flaky
	if first {
		b.flaky = ""
	}
	b.mu.Unlock()
	if b.failSingles || first {
		return cephcmd.Output{}, cephcmd.ErrTransport
	}
	return b.Model.Run(ctx, v, l)
}

func (b *batching) RunBatch(ctx context.Context, items []cephcmd.BatchItem, deliver func(int, cephcmd.Output, error)) error {
	var names []string
	for _, it := range items {
		names = append(names, name(it.Vector))
	}
	b.mu.Lock()
	b.batches = append(b.batches, names)
	b.mu.Unlock()
	base := b.done
	b.done += len(items)
	if b.swap > 0 && b.swap-1 >= base && b.swap < base+len(items) {
		outs := make([]cephcmd.Output, len(items))
		for i, it := range items {
			outs[i], _ = b.Model.Run(ctx, it.Vector, it.Limits)
		}
		outs[b.swap-1-base], outs[b.swap-base] = outs[b.swap-base], outs[b.swap-1-base]
		for i := range items {
			deliver(i, outs[i], nil)
		}
		return nil
	}
	for i, it := range items {
		out, err := b.Model.Run(ctx, it.Vector, it.Limits)
		if b.tamper != nil {
			var send bool
			if out, err, send = b.tamper(base+i, out, err); !send {
				continue
			}
		}
		deliver(i, out, err)
	}
	return nil
}

func words(c cephcmd.AnyCommand) string { return name(c.ArgvFor(cephcmd.Tentacle)) }

// The reads of a change before its judgement are one batch of the commands in the order they were read one by one, and the
// reads right before the write are another, planned when the first have been judged. The stored configuration, which may
// hold secrets, is the only read by itself.
func TestTheReadsOfAnOutGoInTwoBatchesInTheirOrder(t *testing.T) {
	b := &batching{Model: gatetest.Hosts(1, 4, 2)}
	if err := send2(t, b, must(t)(cephgate.Out([]int32{0}))); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{words(cephcmd.Status()), words(cephcmd.OSDDump()), words(cephcmd.OSDCrushDump()), words(cephcmd.PGDumpSummary())},
		{words(cephcmd.Status()), words(cephcmd.OSDDump())},
	}
	if !slices.EqualFunc(b.batches, want, slices.Equal) {
		t.Fatalf("batches %q, want %q", b.batches, want)
	}
	if !slices.Equal(b.singles, []string{words(cephcmd.ConfigDump())}) {
		t.Fatalf("by themselves: %q", b.singles)
	}
	if len(b.Writes) != 1 {
		t.Fatalf("writes: %v", b.Writes)
	}
}

// The second reads are asked for only after the first answers were judged: a refusal before them runs none.
func TestARefusalBeforeTheSecondReadsRunsNoneOfThem(t *testing.T) {
	m := gatetest.Hosts(1, 4, 2)
	m.NoMgr = true
	b := &batching{Model: m}
	err := send2(t, b, must(t)(cephgate.Out([]int32{0})))
	var no *cephgate.Refusal
	if !errors.As(err, &no) || len(b.batches) != 1 || b.Reads[cephcmd.CmdStatus] != 1 || b.Reads[cephcmd.CmdOSDDump] != 1 {
		t.Fatalf("%v, batches %q, reads %v", err, b.batches, b.Reads)
	}
}

// A flag is read command by command, twice: a batch of one is the command itself.
func TestTheReadsOfAFlagAreSingleCommands(t *testing.T) {
	b := &batching{Model: gatetest.Hosts(1, 4, 2)}
	w := must(t)(cephgate.SetFlag(cephcmd.FlagNoOut))
	if _, err := cephgate.Send(context.Background(), b, cephcmd.Tentacle, w); err != nil {
		t.Fatal(err)
	}
	want := []string{words(cephcmd.OSDDump()), words(cephcmd.OSDDump())}
	if len(b.batches) != 0 || !slices.Equal(b.singles, want) {
		t.Fatalf("batches %q, by themselves %q", b.batches, b.singles)
	}
}

// The dry run reads what the judgement reads, and not the reads right before a write: one batch, no second reads.
func TestTheDryRunReadsOneBatchWithoutTheSecondReads(t *testing.T) {
	b := &batching{Model: gatetest.Hosts(1, 4, 2)}
	if err := cephgate.Check(context.Background(), b, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{0}))); err != nil {
		t.Fatal(err)
	}
	if len(b.batches) != 1 || len(b.batches[0]) != 4 || b.Reads[cephcmd.CmdOSDDump] != 1 || b.Reads[cephcmd.CmdStatus] != 1 {
		t.Fatalf("batches %q, reads %v", b.batches, b.Reads)
	}
}

func send2(t *testing.T, b *batching, w cephgate.Write) error {
	t.Helper()
	_, err := cephgate.Send(context.Background(), b, cephcmd.Tentacle, w)
	return err
}

// Every read of the judgement is a command of its own that ran after the ones before it: the second status and the second
// OSD map are read again, not taken from the first, so that a change of somebody else between them is seen.
func TestTheSecondReadsInABatchSeeAChangeAfterTheFirst(t *testing.T) {
	for _, at := range []cephcmd.Name{cephcmd.CmdOSDDump, cephcmd.CmdStatus} {
		b := &batching{Model: gatetest.Hosts(1, 4, 2)}
		b.OnRead = func(n cephcmd.Name, count int) {
			if n == at && count == 2 {
				b.OSDs[2].In = false
				b.Epoch++
				b.InSince = b.InSince.Add(1)
			}
		}
		err := send2(t, b, must(t)(cephgate.Out([]int32{0})))
		var no *cephgate.Refusal
		if !errors.As(err, &no) || len(b.Writes) != 0 {
			t.Fatalf("a change at the second %s: %v, writes %v", at, err, b.Writes)
		}
		if b.Reads[cephcmd.CmdOSDDump] != 2 || b.Reads[cephcmd.CmdStatus] != 2 {
			t.Fatalf("reads: %v", b.Reads)
		}
	}
}

// One answer that fails, is missing, was cut with all after it, or is in the place of its neighbour, at each place of the
// batch, and the one by itself: the write is refused and nothing is sent.
func TestABatchWithAFailedMissingCutOrMixedUpAnswerIsRefusedAtEachPlace(t *testing.T) {
	const n = 6 // four of the first batch and two of the second
	type fault func(i, at int, out cephcmd.Output, err error) (cephcmd.Output, error, bool)
	faults := map[string]fault{
		"failed": func(i, at int, out cephcmd.Output, err error) (cephcmd.Output, error, bool) {
			if i == at {
				return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil, true
			}
			return out, err, true
		},
		"missing": func(i, at int, out cephcmd.Output, err error) (cephcmd.Output, error, bool) { return out, err, i != at },
		"cut": func(i, at int, out cephcmd.Output, err error) (cephcmd.Output, error, bool) {
			if i >= at {
				return cephcmd.Output{}, cephcmd.ErrNotRun, true
			}
			return out, err, true
		},
		"empty": func(i, at int, out cephcmd.Output, err error) (cephcmd.Output, error, bool) {
			if i == at {
				return cephcmd.Output{}, nil, true
			}
			return out, err, true
		},
		"not json": func(i, at int, out cephcmd.Output, err error) (cephcmd.Output, error, bool) {
			if i == at {
				return cephcmd.Output{Stdout: []byte("{\"x\":")}, nil, true
			}
			return out, err, true
		},
	}
	// A command that ran and failed or said nothing useful is refused and not read again. One that the batch did not run or
	// did not answer is read by itself, as every read was; where that fails too, it is refused.
	byItself := map[string]bool{"missing": true, "cut": true}
	for fname, f := range faults {
		for at := range n {
			for _, singlesFail := range []bool{false, true} {
				b := &batching{Model: gatetest.Hosts(1, 4, 2), failSingles: singlesFail}
				b.tamper = func(i int, out cephcmd.Output, err error) (cephcmd.Output, error, bool) { return f(i, at, out, err) }
				err := send2(t, b, must(t)(cephgate.Out([]int32{0})))
				var no *cephgate.Refusal
				served := byItself[fname] && !singlesFail
				switch {
				case served && (err != nil || len(b.Writes) != 1):
					t.Errorf("%s at place %d, read by itself: %v, writes %v", fname, at, err, b.Writes)
				case !served && (!errors.As(err, &no) || len(b.Writes) != 0):
					t.Errorf("%s at place %d (reads by themselves fail: %v): %v, writes %v", fname, at, singlesFail, err, b.Writes)
				}
			}
		}
	}
	// The answers of two neighbours delivered each in the place of the other.
	for at := range n - 1 {
		if at == 3 {
			continue // the neighbours of two batches
		}
		b := &batching{Model: gatetest.Hosts(1, 4, 2), swap: at + 1}
		err := send2(t, b, must(t)(cephgate.Out([]int32{0})))
		var no *cephgate.Refusal
		if !errors.As(err, &no) || len(b.Writes) != 0 {
			t.Errorf("answers %d and %d swapped: %v, writes %v", at, at+1, err, b.Writes)
		}
	}
	// The read by itself fails: the stored configuration.
	m := gatetest.Hosts(1, 4, 2)
	m.Fail = map[cephcmd.Name]bool{cephcmd.CmdConfigDump: true}
	b := &batching{Model: m}
	err := send2(t, b, must(t)(cephgate.Out([]int32{0})))
	var no *cephgate.Refusal
	if !errors.As(err, &no) || len(b.Writes) != 0 {
		t.Errorf("the stored configuration failed: %v, writes %v", err, b.Writes)
	}
}

// The stored configuration runs beside the batch, and where the server takes one session at a time its session is refused: it
// is read again by itself, after the batch, and the change goes on.
func TestARefusedSessionOfTheConfigurationIsReadAgainAfterTheBatch(t *testing.T) {
	b := &batching{Model: gatetest.Hosts(1, 4, 2), flaky: words(cephcmd.ConfigDump())}
	if err := send2(t, b, must(t)(cephgate.Out([]int32{0}))); err != nil {
		t.Fatal(err)
	}
	if len(b.Writes) != 1 || len(b.singles) != 2 {
		t.Fatalf("writes %v, singles %q", b.Writes, b.singles)
	}
}

// silent answers the first command and then says nothing, as a node that has stopped: a command ends only with its context.
type silent struct {
	*gatetest.Model
	mu sync.Mutex
	n  int
}

func (s *silent) Run(ctx context.Context, v cephcmd.Vector, l cephcmd.Limits) (cephcmd.Output, error) {
	s.mu.Lock()
	s.n++
	n := s.n
	s.mu.Unlock()
	if n > 1 {
		<-ctx.Done()
		return cephcmd.Output{}, ctx.Err()
	}
	return s.Model.Run(ctx, v, l)
}

// silentBatches is a silent node that runs batches: the first command of a batch answers, and the batch then hangs.
type silentBatches struct{ *silent }

func (s silentBatches) RunBatch(ctx context.Context, items []cephcmd.BatchItem, deliver func(int, cephcmd.Output, error)) error {
	for i, it := range items {
		out, err := s.Run(ctx, it.Vector, it.Limits)
		if err != nil {
			return nil
		}
		deliver(i, out, nil)
	}
	return nil
}

// With a node that is silent from the second command on, the change is refused when the 20 s of the judgement are over:
// each command has a limit of 30 s, and a read that is asked again must not wait for its own limit again.
func TestASilentNodeRefusesAChangeAtTwentySeconds(t *testing.T) {
	for name, mk := range map[string]func(*gatetest.Model) cephgate.Target{
		"single commands": func(m *gatetest.Model) cephgate.Target { return &silent{Model: m} },
		"batches":         func(m *gatetest.Model) cephgate.Target { return silentBatches{&silent{Model: m}} },
	} {
		synctest.Test(t, func(t *testing.T) {
			target := mk(gatetest.Hosts(1, 4, 2))
			start := time.Now()
			_, err := cephgate.Send(context.Background(), target, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{0})))
			var no *cephgate.Refusal
			if !errors.As(err, &no) || !strings.Contains(no.Reason, "took longer than 20s") {
				t.Fatalf("%s: %v", name, err)
			}
			if d := time.Since(start); d > 21*time.Second {
				t.Errorf("%s: refused after %s", name, d)
			}
		})
	}
}
