package cephgate

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// source is where the gate takes the answers of its reads from. On a runner that runs batches, the reads of one judgement
// (the first ones, and the ones right before the write) go in one SSH session instead of one each: on a slow link every
// session costs three round trips. Nothing of the judgement changes with it: the commands are those that would run one by
// one, in the same order, and the gate takes them in that order, so that one that is missing, failed, was cut or came in
// another place is a refusal as before. A command whose answer may hold a secret (the stored configuration) is never put in
// a batch: it runs by itself, at once, in parallel with the batch.
//
// The judgement takes two sources: the first reads, and the reads right before the write (view.unchanged), which are
// planned only when the first ones have arrived and have been judged as far as they were before the second read. So the
// time between the second read and the write is that of a gate that reads command by command, and a refusal before it runs
// no second read.
type source struct {
	r       cephcmd.Runner
	br      cephcmd.BatchRunner
	release cephcmd.Release
	plan    []*planned
	next    int

	once sync.Once
	stop context.CancelFunc
	wg   sync.WaitGroup
}

type planned struct {
	cmd  cephcmd.AnyCommand
	done chan struct{}
	out  cephcmd.Output
	err  error
}

// errOutOfOrder is the error of a read that is not the next command of the plan.
var errOutOfOrder = errors.New("cephgate: the read is not the next command of the plan")

// newSource plans cmds, the reads that the gate takes next, in order. With a runner that cannot batch, or fewer than two
// commands that can go in a batch, it plans nothing and every read runs by itself. Nothing runs before the first read is
// asked for.
func newSource(r cephcmd.Runner, release cephcmd.Release, cmds ...cephcmd.AnyCommand) *source {
	s := &source{r: r, release: release}
	br, ok := r.(cephcmd.BatchRunner)
	batchable := 0
	for _, c := range cmds {
		if !c.Spec().Sensitive {
			batchable++
		}
	}
	if !ok || batchable < 2 {
		return s
	}
	s.br = br
	for _, c := range cmds {
		s.plan = append(s.plan, &planned{cmd: c, done: make(chan struct{})})
	}
	return s
}

// start runs the plan: the batch, and each command that may not go in it by itself.
func (s *source) start(ctx context.Context) {
	ctx, s.stop = context.WithCancel(cephcmd.ForChange(ctx))
	var batch []*planned
	var cmds []cephcmd.AnyCommand
	for _, p := range s.plan {
		if p.cmd.Spec().Sensitive {
			s.wg.Go(func() {
				p.out, p.err = cephcmd.Exec(ctx, s.r, s.release, p.cmd)
				close(p.done)
			})
			continue
		}
		batch = append(batch, p)
		cmds = append(cmds, p.cmd)
	}
	s.wg.Go(func() {
		_ = cephcmd.ExecBatch(ctx, s.br, s.release, cmds, func(i int, out cephcmd.Output, err error) {
			p := batch[i]
			select {
			case <-p.done:
			default:
				p.out, p.err = out, err
				close(p.done)
			}
		})
		// What the batch did not answer was not run.
		for _, p := range batch {
			select {
			case <-p.done:
			default:
				p.err = cephcmd.ErrNotRun
				close(p.done)
			}
		}
	})
}

// close ends what is still running, and waits for it.
func (s *source) close() {
	if s.stop != nil {
		s.stop()
	}
	s.wg.Wait()
}

// take returns the answer of the next command of the plan, which must be c.
func (s *source) take(ctx context.Context, c cephcmd.AnyCommand) (cephcmd.Output, error) {
	s.once.Do(func() { s.start(ctx) })
	if s.next >= len(s.plan) || !slices.Equal(s.plan[s.next].cmd.ArgvFor(s.release).Words(), c.ArgvFor(s.release).Words()) {
		return cephcmd.Output{}, errOutOfOrder
	}
	p := s.plan[s.next]
	s.next++
	select {
	case <-p.done:
	case <-ctx.Done():
		return cephcmd.Output{}, ctx.Err()
	}
	if p.err != nil && again(p.err) {
		// The batch could not serve the command (it could not keep its files, was cut, or a session was refused to it or to
		// the command beside it): read it by itself, as every read was, after the batch and the command beside it have ended, never beside them.
		for _, q := range s.plan {
			select {
			case <-q.done:
			case <-ctx.Done():
				return cephcmd.Output{}, ctx.Err()
			}
		}
		// A server that allows one session frees the place of the batch a moment after the batch has ended: ask a few times.
		var out cephcmd.Output
		var err error
		for attempt := range rereadAttempts {
			if attempt > 0 {
				select {
				case <-time.After(rereadPause):
				case <-ctx.Done():
					return cephcmd.Output{}, ctx.Err()
				}
			}
			if out, err = cephcmd.Exec(cephcmd.ForChange(ctx), s.r, s.release, p.cmd); err == nil || !again(err) {
				break
			}
		}
		return out, err
	}
	return p.out, p.err
}

// rereadAttempts and rereadPause are how often and how soon a read by itself is asked again when it is refused as a batch was.
const (
	rereadAttempts = 4
	rereadPause    = 250 * time.Millisecond
)

// again says whether the failure of a command that was read in a batch (or beside it) is one of the batch and not of the
// cluster: the command was not run, the session was not there, or the node could not keep the files of the batch (125).
// A command that ran and failed (an access that is denied, a time limit) is not read again.
func again(err error) bool {
	if errors.Is(err, cephcmd.ErrNotRun) {
		return true
	}
	var ce *cephcmd.Error
	return errors.As(err, &ce) && (ce.Kind == cephcmd.KindTransport || ce.ExitCode == 125)
}

// fetch runs c as cephcmd.Run does, from the plan of s when it has one.
func fetch[T any](ctx context.Context, s *source, c cephcmd.Command[T]) (T, []byte, error) {
	if s.plan == nil {
		return cephcmd.Run(cephcmd.ForChange(ctx), s.r, s.release, c)
	}
	var z T
	out, err := s.take(ctx, c)
	if err != nil {
		return z, nil, err
	}
	v, err := c.Decode(out.Stdout)
	if err != nil {
		return z, nil, err
	}
	return v, out.Stdout, nil
}
