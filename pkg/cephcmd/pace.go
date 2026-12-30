package cephcmd

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// The pace of the tool commands of one connection: rbd and radosgw-admin together. It is the one place that says how
// fast the storage explorer reads: both readers of a connection take the same Pace.
const (
	// PaceRate is the most tool commands that start in any minute on one connection, of both programs together.
	PaceRate = 30
	// PaceReserve of them are kept for an opened object: the details of a list start only while more than that many
	// are left in the minute, so a person who opens an image or a bucket is not kept waiting by a long list.
	PaceReserve = 6
)

// PaceClass says who asks for a command: a person who opened one object goes before the details of a list.
type PaceClass int

// The classes of a command, in the order they go.
const (
	// PaceList reads a list and the details of its rows.
	PaceList PaceClass = iota
	// PaceOpened reads one object that a person or an agent opened.
	PaceOpened
)

// ErrPaceDeadline says that the right to run a command would come after the caller's deadline: the commands of the
// minute are used up. Nothing was run.
var ErrPaceDeadline = errors.New("cephcmd: the pace of tool commands gives no command before the deadline")

// ErrPaceBusy says that another command held the lane until the caller's deadline (an S3 list read can take a minute).
// It is an ErrPaceDeadline. Nothing was run.
var ErrPaceBusy = fmt.Errorf("cephcmd: another tool command runs until the deadline: %w", ErrPaceDeadline)

// Pace lets the tool commands of one connection run one at a time and at most PaceRate a minute; a command of an
// opened object goes before the waiting commands of a list, and lists leave PaceReserve a minute to opened objects. It
// is safe for concurrent use.
type Pace struct {
	now  func() time.Time
	wait func(context.Context, time.Duration) error

	mu      sync.Mutex
	busy    bool
	starts  []time.Time // the starts of the last minute, oldest first
	opened  int         // opened-object callers that wait
	changed chan struct{}
}

// NewPace returns the pace of a connection. now and wait are the clock and its wait; nil is the real clock.
func NewPace(now func() time.Time, wait func(context.Context, time.Duration) error) *Pace {
	if now == nil {
		now = time.Now
	}
	if wait == nil {
		wait = sleepFor
	}
	return &Pace{now: now, wait: wait, changed: make(chan struct{})}
}

func sleepFor(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Take waits for the right to run one command and returns the function that ends it; the caller runs the command and
// then calls done once. It returns ErrPaceDeadline, without waiting, when the minute gives no command before deadline
// (the zero time is none), and the context's error when the caller leaves.
func (p *Pace) Take(ctx context.Context, class PaceClass, deadline time.Time) (done func(), err error) {
	waiting := false
	defer func() {
		if waiting {
			p.mu.Lock()
			p.opened--
			p.signal()
			p.mu.Unlock()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		now := p.now()
		i := 0
		for i < len(p.starts) && now.Sub(p.starts[i]) >= time.Minute {
			i++
		}
		p.starts = p.starts[i:]
		limit := PaceRate
		if class == PaceList {
			limit -= PaceReserve
		}
		if class == PaceOpened && !waiting {
			waiting = true
			p.opened++
		}
		blocked := p.busy || (class == PaceList && p.opened > 0)
		if !blocked && len(p.starts) < limit {
			p.busy = true
			p.starts = append(p.starts, now)
			p.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					p.mu.Lock()
					p.busy = false
					p.signal()
					p.mu.Unlock()
				})
			}, nil
		}
		if blocked {
			// Another command runs (an S3 list read can take a minute): the caller waits for it only until its deadline.
			changed := p.changed
			p.mu.Unlock()
			var late <-chan time.Time
			if !deadline.IsZero() {
				t := time.NewTimer(deadline.Sub(now))
				defer t.Stop()
				late = t.C
			}
			select {
			case <-changed:
				continue
			case <-late:
				return nil, ErrPaceBusy
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		need := p.starts[len(p.starts)-limit].Add(time.Minute).Sub(now)
		p.mu.Unlock()
		if !deadline.IsZero() && now.Add(need).After(deadline) {
			return nil, ErrPaceDeadline
		}
		if err := p.wait(ctx, need); err != nil {
			return nil, err
		}
	}
}

// signal wakes the callers that wait for the lane or for the opened objects to go first. It is called with mu held.
func (p *Pace) signal() {
	close(p.changed)
	p.changed = make(chan struct{})
}
