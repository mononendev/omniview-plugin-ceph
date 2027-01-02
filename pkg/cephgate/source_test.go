package cephgate

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// script is a batch runner whose batch is whatever a test makes of it.
type script struct {
	run func(ctx context.Context, items []cephcmd.BatchItem, deliver func(int, cephcmd.Output, error)) error
}

func (script) Run(context.Context, cephcmd.Vector, cephcmd.Limits) (cephcmd.Output, error) {
	return cephcmd.Output{}, errors.New("by itself")
}

func (script) Close() error { return nil }

func (s script) RunBatch(ctx context.Context, items []cephcmd.BatchItem, deliver func(int, cephcmd.Output, error)) error {
	return s.run(ctx, items, deliver)
}

// A read that is not the next command of the plan is refused, and does not take the place of the next.
func TestAReadOutOfOrderIsNotTakenFromThePlan(t *testing.T) {
	s := newSource(script{run: func(context.Context, []cephcmd.BatchItem, func(int, cephcmd.Output, error)) error { return nil }}, cephcmd.Tentacle,
		cephcmd.Status(), cephcmd.OSDDump())
	defer s.close()
	if _, err := s.take(context.Background(), cephcmd.OSDDump()); !errors.Is(err, errOutOfOrder) {
		t.Fatalf("%v", err)
	}
	if _, err := s.take(context.Background(), cephcmd.Status()); errors.Is(err, errOutOfOrder) {
		t.Fatalf("the next command was refused after a wrong one: %v", err)
	}
	s.next = 2
	if _, err := s.take(context.Background(), cephcmd.Status()); !errors.Is(err, errOutOfOrder) {
		t.Fatalf("a read after the end of the plan: %v", err)
	}
}

// A read whose context ends while it waits for its answer gets the error of the context, and no answer.
func TestAReadWhoseContextEndsGetsNoAnswer(t *testing.T) {
	block := make(chan struct{})
	s := newSource(script{run: func(ctx context.Context, _ []cephcmd.BatchItem, _ func(int, cephcmd.Output, error)) error {
		select {
		case <-block:
		case <-ctx.Done():
		}
		return nil
	}}, cephcmd.Tentacle, cephcmd.Status(), cephcmd.OSDDump())
	defer close(block)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	out, err := s.take(ctx, cephcmd.Status())
	if !errors.Is(err, context.DeadlineExceeded) || len(out.Stdout) != 0 {
		t.Fatalf("%q %v", out.Stdout, err)
	}
	s.close()
}

// An answer is delivered once: a second delivery of the same item does not change it.
func TestTheFirstAnswerOfAnItemStands(t *testing.T) {
	s := newSource(script{run: func(_ context.Context, items []cephcmd.BatchItem, deliver func(int, cephcmd.Output, error)) error {
		deliver(0, cephcmd.Output{Stdout: []byte("first")}, nil)
		deliver(0, cephcmd.Output{Stdout: []byte("second")}, nil)
		deliver(1, cephcmd.Output{}, nil)
		return nil
	}}, cephcmd.Tentacle, cephcmd.Status(), cephcmd.OSDDump())
	defer s.close()
	out, err := s.take(context.Background(), cephcmd.Status())
	if err != nil || string(out.Stdout) != "first" {
		t.Fatalf("%q %v", out.Stdout, err)
	}
}

// What is still running when the judgement ends is cancelled: close returns soon, and the batch saw its context end.
func TestCloseCancelsTheBatchThatIsStillRunning(t *testing.T) {
	ended := make(chan struct{})
	s := newSource(script{run: func(ctx context.Context, _ []cephcmd.BatchItem, deliver func(int, cephcmd.Output, error)) error {
		deliver(0, cephcmd.Output{ExitCode: 13}, nil)
		<-ctx.Done()
		close(ended)
		return nil
	}}, cephcmd.Tentacle, cephcmd.Status(), cephcmd.OSDDump())
	_, _ = s.take(context.Background(), cephcmd.Status())
	done := make(chan struct{})
	go func() { s.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("close waits for a batch that nobody cancelled")
	}
	select {
	case <-ended:
	default:
		t.Fatal("the batch did not see its context end")
	}
}

// The reads of the gate are marked for the runner: a batch of them does not take the places of a refresh.
func TestTheBatchOfTheGateIsMarkedForAChange(t *testing.T) {
	marked := make(chan bool, 1)
	s := newSource(script{run: func(ctx context.Context, _ []cephcmd.BatchItem, _ func(int, cephcmd.Output, error)) error {
		marked <- cephcmd.IsForChange(ctx)
		return nil
	}}, cephcmd.Tentacle, cephcmd.Status(), cephcmd.OSDDump())
	defer s.close()
	_, _ = s.take(context.Background(), cephcmd.Status())
	if !<-marked {
		t.Fatal("the batch is not marked")
	}
}
