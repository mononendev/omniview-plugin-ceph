package cephcmd

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// paceClock is a clock that a wait moves.
type paceClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *paceClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *paceClock) wait(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
	return nil
}

func newPaceClock() *paceClock { return &paceClock{t: time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)} }

func take(t *testing.T, p *Pace, class PaceClass, deadline time.Time) {
	t.Helper()
	done, err := p.Take(context.Background(), class, deadline)
	if err != nil {
		t.Fatal(err)
	}
	done()
}

// A list leaves PaceReserve commands of the minute to an opened object, and no class runs more than PaceRate.
func TestAListLeavesRoomForAnOpenedObject(t *testing.T) {
	c := newPaceClock()
	p := NewPace(c.now, c.wait)
	start := c.now()
	for range PaceRate - PaceReserve {
		take(t, p, PaceList, time.Time{})
	}
	if _, err := p.Take(context.Background(), PaceList, start.Add(time.Second)); !errors.Is(err, ErrPaceDeadline) {
		t.Fatalf("a list ran into the reserve: %v", err)
	}
	for range PaceReserve {
		take(t, p, PaceOpened, start.Add(time.Second))
	}
	if !c.now().Equal(start) {
		t.Fatal("an opened object waited for a list")
	}
	if _, err := p.Take(context.Background(), PaceOpened, start.Add(time.Second)); !errors.Is(err, ErrPaceDeadline) {
		t.Fatalf("more than %d commands in a minute: %v", PaceRate, err)
	}
	take(t, p, PaceOpened, time.Time{})
	if got := c.now().Sub(start); got != time.Minute {
		t.Fatalf("the 31st command waited %s", got)
	}
}

// One command at a time; a waiting opened object goes before every waiting list command.
func TestAnOpenedObjectGoesFirst(t *testing.T) {
	p := NewPace(nil, nil)
	first, err := p.Take(context.Background(), PaceList, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []PaceClass
	var wg sync.WaitGroup
	ask := func(class PaceClass) {
		defer wg.Done()
		done, err := p.Take(context.Background(), class, time.Time{})
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		order = append(order, class)
		mu.Unlock()
		done()
	}
	wg.Add(3)
	go ask(PaceList)
	go ask(PaceList)
	// The lists wait for the lane before the opened object asks.
	time.Sleep(20 * time.Millisecond)
	go ask(PaceOpened)
	for {
		p.mu.Lock()
		n := p.opened
		p.mu.Unlock()
		if n == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	first()
	wg.Wait()
	if len(order) != 3 || order[0] != PaceOpened {
		t.Fatalf("order %v", order)
	}
}

// A caller that leaves while it waits takes nothing and keeps no one waiting.
func TestALeavingCallerTakesNothing(t *testing.T) {
	p := NewPace(nil, nil)
	held, err := p.Take(context.Background(), PaceList, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := p.Take(ctx, PaceOpened, time.Time{})
		errc <- err
	}()
	time.Sleep(10 * time.Millisecond)
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	held()
	held()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.opened != 0 || p.busy || len(p.starts) != 1 {
		t.Fatalf("opened %d, busy %v, starts %d", p.opened, p.busy, len(p.starts))
	}
}

// A caller with a deadline does not wait for a long command of another caller beyond it: an opened image is told
// "ask again" instead of waiting for a minute-long S3 list read.
func TestABlockedCallerKeepsItsDeadline(t *testing.T) {
	p := NewPace(nil, nil)
	held, err := p.Take(context.Background(), PaceList, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	start := time.Now()
	if _, err := p.Take(context.Background(), PaceOpened, start.Add(50*time.Millisecond)); !errors.Is(err, ErrPaceBusy) || !errors.Is(err, ErrPaceDeadline) {
		t.Fatalf("%v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Errorf("waited %s", waited)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.opened != 0 {
		t.Errorf("a caller that left still waits: %d", p.opened)
	}
}
