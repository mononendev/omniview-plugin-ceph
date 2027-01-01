package plugin

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// recorder is an emitter that remembers what it was given, in order.
type recorder struct {
	mu    sync.Mutex
	calls []string
	rows  int
}

func (r *recorder) add(call string, rows int) {
	r.mu.Lock()
	r.calls = append(r.calls, call)
	r.rows += rows
	r.mu.Unlock()
}
func (r *recorder) Snapshot(_ context.Context, o []resource.SourceObservation) error {
	r.add("snapshot", len(o))
	return nil
}
func (r *recorder) EndSnapshot(context.Context, resource.SourceCoverage, string) error {
	r.add("end", 0)
	return nil
}
func (r *recorder) Changes(context.Context, []resource.SourceChange, *resource.SourceCoverage) error {
	r.add("changes", 0)
	return nil
}
func (r *recorder) Reset(context.Context, string, string) error { r.add("reset", 0); return nil }
func (r *recorder) seen() ([]string, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...), r.rows
}

// sessionWithoutSnapshot is a session of the lab that has read nothing yet, and the snapshot that the lab has read.
func sessionWithoutSnapshot(t *testing.T) (*session, *cluster.Snapshot, *kind) {
	t.Helper()
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "lab")
	real, ok := h.sessionOf(t, "lab")
	if !ok {
		t.Fatal("no session")
	}
	snap, _ := real.current()
	k, ok := kindByType(typeOSD)
	if !ok {
		t.Fatal("no kind")
	}
	bare := &session{spec: real.spec, changed: make(chan struct{}), done: make(chan struct{})}
	return bare, snap, k
}

func runSource(ctx context.Context, k *kind, s *session, point *resource.ResourceAddress, emit resource.SourceEmitter) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- k.source(ctx, s, resource.SourceRequest{Target: target("lab", typeOSD, resource.QueryScope{}), Point: point}, emit)
	}()
	return done
}

func waitCalls(t *testing.T, r *recorder, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if calls, _ := r.seen(); len(calls) >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("calls %v", func() []string { c, _ := r.seen(); return c }())
		}
	}
}

// While the first read of the cluster is on its way the session is begun (an empty first batch) and gives no row and no
// commit; the real snapshot then arrives as rows and the end of the snapshot.
func TestTheSessionIsBegunBeforeTheFirstDataWhileTheReadIsHeld(t *testing.T) {
	s, snap, k := sessionWithoutSnapshot(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &recorder{}
	done := runSource(ctx, k, s, nil, rec)
	waitCalls(t, rec, 1)
	time.Sleep(100 * time.Millisecond)
	if calls, rows := rec.seen(); len(calls) != 1 || calls[0] != "snapshot" || rows != 0 {
		t.Fatalf("before the data: %v %d rows", calls, rows)
	}
	s.publish(snap)
	waitCalls(t, rec, 3)
	calls, rows := rec.seen()
	if calls[1] != "snapshot" || calls[2] != "end" || rows == 0 {
		t.Fatalf("after the data: %v %d rows", calls, rows)
	}
	cancel()
	<-done
}

// A point read has no long wait: nothing is sent before its data.
func TestAPointReadIsNotBegunEarly(t *testing.T) {
	s, _, k := sessionWithoutSnapshot(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := &recorder{}
	done := runSource(ctx, k, s, &resource.ResourceAddress{ID: "0"}, rec)
	time.Sleep(150 * time.Millisecond)
	if calls, _ := rec.seen(); len(calls) != 0 {
		t.Fatalf("%v", calls)
	}
	cancel()
	<-done
}

// A first read that fails after the session was begun still ends as a failure, not as an empty list.
func TestAFailingFirstReadStillFailsAfterTheBegin(t *testing.T) {
	s, snap, k := sessionWithoutSnapshot(t)
	rec := &recorder{}
	done := runSource(context.Background(), k, s, nil, rec)
	waitCalls(t, rec, 1)
	wrong := *snap
	wrong.Conn = cluster.Connection{State: cluster.ConnMismatch, ActualFSID: "other"}
	s.publish(&wrong)
	select {
	case err := <-done:
		var w *wrongClusterError
		if !errors.As(err, &w) {
			t.Fatalf("%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no failure")
	}
	if calls, rows := rec.seen(); rows != 0 || len(calls) != 1 {
		t.Fatalf("%v %d", calls, rows)
	}
}

// With the real client the host's side gets the begin at once while the first read is held, and the rows after it.
func TestTheRealClientIsBegunWhileTheFirstReadIsHeld(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "lab")
	s, _ := h.sessionOf(t, "lab")
	snap, _ := s.current()
	pinned, _ := h.pinned(ctx, t, "lab")
	s.mu.Lock()
	s.latest = nil
	s.mu.Unlock()
	stream, err := h.client.OpenSourceStream(pinned, resource.SourceOpenRequest{
		SessionID: "begin-osd", Generation: "g1", Target: target("lab", typeOSD, resource.QueryScope{}), Mode: resource.SourceModeSnapshotAndUpdates,
		Acquisition: resource.SourceAcquisition{Kind: resource.SourceAcquisitionEnumerate},
		Limits:      resource.SourceLimits{MaxFrameBytes: 1 << 20, MaxBatchItems: 100},
		Binding:     resource.RepresentationBinding{Representation: nativeRepresentation()},
	})
	if err != nil {
		s.publish(snap)
		t.Fatal(err)
	}
	defer stream.Close()
	// The read is held until the first frame has come: a begin that came only with the data would not prove the early begin.
	first := make(chan error, 1)
	var frame resource.SourceFrame
	go func() {
		var err error
		frame, err = stream.Recv()
		first <- err
	}()
	select {
	case err := <-first:
		if err != nil || frame.Begin == nil {
			s.publish(snap)
			t.Fatalf("first frame %+v %v", frame, err)
		}
	case <-time.After(10 * time.Second):
		s.publish(snap)
		t.Fatal("no begin while the read was held")
	}
	if held, _ := s.current(); held != nil {
		t.Fatal("the read was not held when the begin came")
	}
	s.publish(snap)
	rows := 0
	for {
		frame, err := stream.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if frame.Snapshot != nil {
			rows += len(frame.Snapshot.Observations)
		}
		if frame.SnapshotEnd != nil {
			break
		}
	}
	if rows == 0 {
		t.Fatal("no rows after the begin")
	}
}
