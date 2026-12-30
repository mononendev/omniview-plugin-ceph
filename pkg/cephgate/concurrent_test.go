package cephgate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
)

// world is what the gates of one schedule share: the model, a count of their reads and writes, and somebody else who
// marks one OSD out and another in (as an operator would) right before the read or write numbered foreignAt.
type world struct {
	m         *gatetest.Model
	tick      int
	foreignAt int
	firedAt   int
	// lastRead is the tick of each gate's newest read; broken says which write came after a read that saw the
	// operator's change.
	lastRead []int
	broken   string
}

// step counts one read or write of gate id, lets the operator act before it when its time has come, and notes a write
// whose gate read anything after the operator's change: the gate must have refused it.
func (w *world) step(id int, write bool) {
	w.tick++
	if w.tick == w.foreignAt {
		w.m.Lock()
		w.m.OSDs[22].In, w.m.OSDs[23].In = false, true
		w.m.InSince, w.m.Misplaced = time.Now(), w.m.Misplaced+1000
		w.m.Epoch++
		w.m.Unlock()
		w.firedAt = w.tick
	}
	switch {
	case !write:
		w.lastRead[id] = w.tick
	case w.firedAt > 0 && w.lastRead[id] >= w.firedAt && w.broken == "":
		w.broken = fmt.Sprintf("gate %d wrote after it had read the cluster at %d, after the operator's out and in at %d", id, w.lastRead[id], w.firedAt)
	}
}

// paced is the runner of one of several gates against one model. It stops before the first read of each judgement and
// before each write, until the scheduler lets it go on: the reads of one judgement are one event, and a write another.
type paced struct {
	id      int
	w       *world
	stop    chan bool // true: stopped before a write; false: before reads
	go_     chan struct{}
	reading bool
}

func (p *paced) Run(ctx context.Context, v cephcmd.Vector, l cephcmd.Limits) (cephcmd.Output, error) {
	if !p.reading {
		p.stop <- false
		<-p.go_
		p.reading = true
	}
	p.w.step(p.id, false)
	return p.w.m.Run(ctx, v, l)
}

func (p *paced) Write(ctx context.Context, t *cephgate.Ticket, l cephcmd.Limits) (cephcmd.Output, error) {
	p.stop <- true
	<-p.go_
	p.reading = false
	p.w.step(p.id, true)
	return p.w.m.Write(ctx, t, l)
}

func (p *paced) Close() error { return nil }

// schedule is what the gates of one test send, one write each: prep makes the model before, count is what is measured
// after each step, with the model locked.
type schedule struct {
	writes []cephgate.Write
	prep   func(m *gatetest.Model)
	count  func(m *gatetest.Model) int
}

// outs is a schedule of outs: it counts the OSDs out that were in at the start (the operator's out not counted).
func outs(t *testing.T, requests [][]int32) schedule {
	sc := schedule{count: func(m *gatetest.Model) int {
		k := 0
		for _, o := range m.OSDs {
			if !o.In && o.ID != 22 && o.ID != 23 {
				k++
			}
		}
		return k
	}}
	for _, ids := range requests {
		w, err := cephgate.Out(ids)
		if err != nil {
			t.Fatal(err)
		}
		sc.writes = append(sc.writes, w)
	}
	return sc
}

// event is one step of a schedule: which gate went on, and whether it was a write.
type event struct {
	gate  int
	write bool
}

// outcome is what one schedule did.
type outcome struct {
	choices [][2]int
	// most is the most OSDs out at once that were in at the start (the operator's out not counted).
	most   int
	fired  bool
	broken string
}

// runSchedule lets the gates send their outs on a fresh model in the order of prefix, then always the first gate it
// may take. With foreignAt > 0, osd.23 is out at the start, and the operator marks osd.22 out and osd.23 in right
// before the read or write numbered foreignAt.
func runSchedule(t *testing.T, sc schedule, prefix []int, foreignAt int) outcome {
	t.Helper()
	m := gatetest.Hosts(1, 6, 4)
	if foreignAt > 0 {
		m.OSDs[23].In = false
		m.Settle()
	}
	if sc.prep != nil {
		sc.prep(m)
	}
	n := len(sc.writes)
	w := &world{m: m, foreignAt: foreignAt, lastRead: make([]int, n)}
	runners := make([]*paced, n)
	finished := make(chan int, n)
	for i := range runners {
		runners[i] = &paced{id: i, w: w, stop: make(chan bool), go_: make(chan struct{})}
	}
	type at struct {
		write, done bool
	}
	state := make([]at, n)
	wait := func(i int) {
		select {
		case wr := <-runners[i].stop:
			state[i] = at{write: wr}
		case <-finished:
			state[i] = at{done: true}
		}
	}
	for i, wr := range sc.writes {
		go func() {
			_, err := cephgate.Send(context.Background(), runners[i], cephcmd.Tentacle, wr)
			var no *cephgate.Refusal
			if err != nil && !errors.As(err, &no) {
				t.Errorf("gate %d: %v", i, err)
			}
			finished <- i
		}()
		// Each gate runs alone up to its first stop.
		wait(i)
	}
	outNow := func() int {
		m.Lock()
		defer m.Unlock()
		return sc.count(m)
	}
	var o outcome
	var last *event
	for step := 0; ; step++ {
		var may []int
		for i, s := range state {
			// Two reads in a row commute, and so do two outs: only the order of the lower gate first is tried.
			if s.done || (last != nil && last.write == s.write && i < last.gate) {
				continue
			}
			may = append(may, i)
		}
		if len(may) == 0 {
			break
		}
		pick := 0
		if step < len(prefix) {
			pick = prefix[step]
		}
		o.choices = append(o.choices, [2]int{pick, len(may)})
		i := may[pick]
		last = &event{gate: i, write: state[i].write}
		runners[i].go_ <- struct{}{}
		wait(i)
		o.most = max(o.most, outNow())
	}
	o.fired, o.broken = w.firedAt > 0, w.broken
	return o
}

// everyOrder runs every order of the gates' events, with the operator at foreignAt (0: none), and calls see on each.
func everyOrder(t *testing.T, sc schedule, foreignAt int, see func(outcome)) {
	var prefix []int
	for {
		o := runSchedule(t, sc, prefix, foreignAt)
		see(o)
		// The next order: the last choice with one left untried, one further.
		k := len(o.choices) - 1
		for k >= 0 && o.choices[k][0]+1 >= o.choices[k][1] {
			k--
		}
		if k < 0 {
			return
		}
		prefix = make([]int, k+1)
		for j := range k {
			prefix[j] = o.choices[j][0]
		}
		prefix[k] = o.choices[k][0] + 1
	}
}

// Several processes, each with a gate of its own, send outs to one cluster at the same moment. Whatever the order of
// their reads and writes, at most cephcmd.MaxChangeOSDs + N - 1 OSDs go out: a gate judges the whole state right
// before each OSD it sends, so only the writes of the other N - 1 gates that read the same state before can come on
// top of the limit. Every order is tried; the most is reached, so the bound is exact.
func TestSeveralGatesPassTheLimitByAtMostNMinusOne(t *testing.T) {
	cases := [][][]int32{{{0, 1}, {4, 5}}, {{0, 1}, {4}, {8}, {12}}, {{0, 1, 2, 3}, {4, 5, 6, 7}}}
	if !raceOn {
		// Every order of four gates of 4 and 1 OSDs takes minutes with the race detector; the job "Change safety" runs
		// the tests without it.
		cases = append(cases, [][]int32{{0, 1, 2, 3}, {4}, {8}, {12}})
	}
	for _, requests := range cases {
		t.Run(fmt.Sprint(requests), func(t *testing.T) {
			n := len(requests)
			bound := cephcmd.MaxChangeOSDs + n - 1
			runs, most := 0, 0
			everyOrder(t, outs(t, requests), 0, func(o outcome) {
				runs++
				most = max(most, o.most)
				if o.most > bound {
					t.Fatalf("order %v: %d OSDs out at once, more than %d", o.choices, o.most, bound)
				}
			})
			reach := len(requests[0]) + n - 1
			if most != reach {
				t.Fatalf("%d orders, at most %d OSDs out at once, not %d: the test proves little", runs, most, reach)
			}
			t.Logf("%d orders, at most %d out", runs, most)
		})
	}
}

// Somebody else marks one OSD out and another in at any moment of the gates' reads and writes: between the status and
// the OSD map, between the reads and the write, or between two OSDs. A gate that read anything after it never writes
// (the counts stay the same, so only reading the status again shows it), and the bound holds.
func TestAnOperatorAtAnyMomentStopsTheGates(t *testing.T) {
	for _, requests := range [][][]int32{{{0, 1, 2}}, {{0, 1}, {4, 5}}} {
		t.Run(fmt.Sprint(requests), func(t *testing.T) {
			bound := cephcmd.MaxChangeOSDs + len(requests) - 1
			runs := 0
			for at := 1; ; at++ {
				fired := false
				everyOrder(t, outs(t, requests), at, func(o outcome) {
					runs++
					fired = fired || o.fired
					if o.broken != "" || o.most > bound {
						t.Fatalf("operator at %d, order %v: %s; %d out", at, o.choices, o.broken, o.most)
					}
				})
				if !fired {
					break
				}
			}
			t.Logf("%d runs", runs)
		})
	}
}

// Several processes set flags at the same moment: each judges the flags it read, so N processes together can leave
// at most MaxProtectionsOff + N - 1 of the four protections off, also noout with norecover or nobackfill. Every order is
// tried, and the bound is reached. The plugin says so after the write (pkg/plugin), and every later set or out is
// refused until a flag is cleared (TestFlagsOverTheLimitRefuseSetsAndOuts).
func TestSeveralGatesSetFlagsPastTheLimitByAtMostNMinusOne(t *testing.T) {
	for _, flags := range [][]cephcmd.Flag{{cephcmd.FlagNoOut, cephcmd.FlagNoRecover}, {cephcmd.FlagNoOut, cephcmd.FlagNoBackfill, cephcmd.FlagNoRecover}} {
		t.Run(fmt.Sprint(flags), func(t *testing.T) {
			sc := schedule{prep: func(m *gatetest.Model) { m.Flags = []string{"norebalance"} }, count: func(m *gatetest.Model) int {
				k := 0
				for _, f := range m.Flags {
					if f == "noout" || f == "norebalance" || f == "nobackfill" || f == "norecover" {
						k++
					}
				}
				return k
			}}
			for _, f := range flags {
				sc.writes = append(sc.writes, must(t)(cephgate.SetFlag(f)))
			}
			bound := cephgate.MaxProtectionsOff + len(flags) - 1
			most := 0
			everyOrder(t, sc, 0, func(o outcome) {
				most = max(most, o.most)
				if o.most > bound {
					t.Fatalf("order %v: %d protections off, more than %d", o.choices, o.most, bound)
				}
			})
			if most != bound {
				t.Fatalf("at most %d protections off, not %d: the test proves little", most, bound)
			}
		})
	}
}
