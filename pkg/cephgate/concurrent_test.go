package cephgate_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
)

// paced is the runner of one of several gates against one model. It stops before the first read of each judgement and
// before each write, until the scheduler lets it go on: the reads of one judgement are one event, and a write another.
type paced struct {
	m       *gatetest.Model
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
	return p.m.Run(ctx, v, l)
}

func (p *paced) Write(ctx context.Context, t *cephgate.Ticket, l cephcmd.Limits) (cephcmd.Output, error) {
	p.stop <- true
	<-p.go_
	p.reading = false
	return p.m.Write(ctx, t, l)
}

func (p *paced) Close() error { return nil }

// event is one step of a schedule: which gate went on, and whether it was a write.
type event struct {
	gate  int
	write bool
}

// runSchedule lets the gates send their outs on a fresh model in the order of prefix, then always the first gate it
// may take, and returns the choices made (with how many there were) and the most OSDs that were out at once.
func runSchedule(t *testing.T, requests [][]int32, prefix []int) (choices [][2]int, most int) {
	t.Helper()
	m := gatetest.Hosts(1, 6, 4)
	n := len(requests)
	runners := make([]*paced, n)
	finished := make(chan int, n)
	for i := range runners {
		runners[i] = &paced{m: m, stop: make(chan bool), go_: make(chan struct{})}
	}
	type at struct {
		write, done bool
	}
	state := make([]at, n)
	wait := func(i int) {
		select {
		case w := <-runners[i].stop:
			state[i] = at{write: w}
		case <-finished:
			state[i] = at{done: true}
		}
	}
	for i, ids := range requests {
		w, err := cephgate.Out(ids)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := cephgate.Send(context.Background(), runners[i], cephcmd.Tentacle, w)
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
		k := 0
		for _, o := range m.OSDs {
			if !o.In {
				k++
			}
		}
		return k
	}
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
		choices = append(choices, [2]int{pick, len(may)})
		i := may[pick]
		last = &event{gate: i, write: state[i].write}
		runners[i].go_ <- struct{}{}
		wait(i)
		most = max(most, outNow())
	}
	return choices, most
}

// Several processes, each with a gate of its own, send outs to one cluster at the same moment. Whatever the order of
// their reads and writes, at most cephcmd.MaxChangeOSDs + N - 1 OSDs are out at once: a gate judges the whole state
// right before each OSD it sends, so only the writes of the other N - 1 gates that read the same state before can come
// on top of the limit. Every order is tried; the most is reached, so the bound is exact.
func TestSeveralGatesPassTheLimitByAtMostNMinusOne(t *testing.T) {
	for _, requests := range [][][]int32{
		{{0, 1}, {4, 5}},
		{{0, 1}, {4}, {8}, {12}},
		{{0, 1, 2, 3}, {4, 5, 6, 7}},
		{{0, 1, 2, 3}, {4}, {8}, {12}},
	} {
		t.Run(fmt.Sprint(requests), func(t *testing.T) {
			n := len(requests)
			if raceOn && n > 2 && len(requests[0]) > 2 {
				t.Skip("every order of four gates takes minutes with the race detector; hack/change-safety.sh runs it without")
			}
			bound := cephcmd.MaxChangeOSDs + n - 1
			var prefix []int
			runs, most := 0, 0
			for {
				choices, m := runSchedule(t, requests, prefix)
				runs++
				most = max(most, m)
				if m > bound {
					t.Fatalf("order %v: %d OSDs out at once, more than %d", choices, m, bound)
				}
				// The next order: the last choice with one left untried, one further.
				k := len(choices) - 1
				for k >= 0 && choices[k][0]+1 >= choices[k][1] {
					k--
				}
				if k < 0 {
					break
				}
				prefix = make([]int, k+1)
				for j := range k {
					prefix[j] = choices[j][0]
				}
				prefix[k] = choices[k][0] + 1
			}
			reach := len(requests[0]) + n - 1
			if most != reach {
				t.Fatalf("%d orders, at most %d OSDs out at once, not %d: the test proves little", runs, most, reach)
			}
			t.Logf("%d orders, at most %d out", runs, most)
		})
	}
}
