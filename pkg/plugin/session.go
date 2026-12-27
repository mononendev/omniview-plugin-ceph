package plugin

import (
	"context"
	"errors"
	"sync"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// Dialer reaches the hosts of a cluster and returns the runner of its ceph commands. The plugin owns the runner it is
// given: it closes it when the connection stops.
type Dialer func(ctx context.Context, spec connections.Spec) (cephcmd.Runner, error)

// TransportUnavailableError says that this build has no way to reach the hosts of a cluster.
type TransportUnavailableError struct{ Hosts []string }

func (e *TransportUnavailableError) Error() string {
	return "Running ceph on the hosts of this cluster needs the SSH transport, which this release does not include yet."
}

// NoTransport is the dialer of a build without a transport: every connection says why it cannot start.
func NoTransport(_ context.Context, spec connections.Spec) (cephcmd.Runner, error) {
	return nil, &TransportUnavailableError{Hosts: spec.Hosts}
}

// session is the client of one started connection: one cluster, its runner, and the newest snapshot of its refresh loop.
type session struct {
	spec    connections.Spec
	runner  cephcmd.Runner
	cluster *cluster.Cluster
	cancel  context.CancelFunc
	done    chan struct{}
	// life ends in close; work that outlives one call (an analysis shared by
	// several actions) runs under it.
	life context.Context

	entries entryCache
	reports reportCache
	// simulations holds one token while a simulated failure is computed.
	simulations chan struct{}

	mu      sync.Mutex
	latest  *cluster.Snapshot
	version uint64
	changed chan struct{}
}

var errSessionClosed = errors.New("the connection is closed")

// newSession starts the refresh loop of an opened cluster. The loop has its own context: it ends in close, not with the
// context of the call that started the connection.
func newSession(spec connections.Spec, runner cephcmd.Runner, c *cluster.Cluster) *session {
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{spec: spec, runner: runner, cluster: c, cancel: cancel, done: make(chan struct{}), life: ctx, changed: make(chan struct{}), simulations: make(chan struct{}, 1)}
	updates := c.Watch(ctx)
	go func() {
		defer close(s.done)
		for snapshot := range updates {
			s.publish(snapshot)
		}
	}()
	return s
}

func (s *session) publish(snapshot *cluster.Snapshot) {
	s.mu.Lock()
	if s.latest == nil || snapshot.Seq >= s.latest.Seq {
		s.latest = snapshot
		s.version++
		close(s.changed)
		s.changed = make(chan struct{})
	}
	s.mu.Unlock()
}

// current returns the newest snapshot, or nil before the first one.
func (s *session) current() (*cluster.Snapshot, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.latest, s.version
}

// next waits for a snapshot newer than version. It returns when ctx ends or the session closes.
func (s *session) next(ctx context.Context, version uint64) (*cluster.Snapshot, uint64, error) {
	for {
		s.mu.Lock()
		snapshot, v, changed := s.latest, s.version, s.changed
		s.mu.Unlock()
		if snapshot != nil && v > version {
			return snapshot, v, nil
		}
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-s.done:
			return nil, 0, errSessionClosed
		case <-changed:
		}
	}
}

// close stops the loop, the cluster and the runner, in that order, and returns the first error.
func (s *session) close() error {
	s.cancel()
	<-s.done
	return errors.Join(s.cluster.Close(), s.runner.Close())
}

// registry holds the started sessions of the plugin, by connection id, for the capabilities that do not own the
// connection lifecycle (the metrics).
type registry struct {
	mu       sync.RWMutex
	sessions map[string]*session
}

func newRegistry() *registry { return &registry{sessions: map[string]*session{}} }

func (r *registry) set(id string, s *session) {
	r.mu.Lock()
	r.sessions[id] = s
	r.mu.Unlock()
}

// remove drops the session of id, only while it is still s: a later start of the connection keeps its own.
func (r *registry) remove(id string, s *session) {
	r.mu.Lock()
	if r.sessions[id] == s {
		delete(r.sessions, id)
	}
	r.mu.Unlock()
}

func (r *registry) get(id string) (*session, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.sessions[id]
	return s, ok
}
