package plugin

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

// Dialer reaches the hosts of a cluster and returns the runner of its ceph commands. The plugin owns the runner it is
// given: it closes it when the connection stops. It replaces the transport, for tests.
type Dialer func(ctx context.Context, spec connections.Spec) (cephcmd.Runner, error)

// session is the client of one started connection: one cluster, its runner, and the newest snapshot of its refresh loop.
type session struct {
	spec   connections.Spec
	runner cephcmd.Runner
	// acc is the SSH access of the connection; nil for a runner that a test gives. started is set when the start
	// succeeded: only then does a stop end the access, for a failed start keeps it to approve a host key.
	acc     *sshrunner.Access
	started atomic.Bool
	cluster *cluster.Cluster
	cancel  context.CancelFunc
	done    chan struct{}
	// life ends in close; work that outlives one call (an analysis shared by
	// several actions) runs under it.
	life context.Context

	entries entryCache
	// storage is what the storage explorer read (storage.go).
	storage storageStore
	// problems are the facts that the checks read (facts.go), with the risks that people accepted marked so.
	problems problemCache
	accepted *acceptedStore
	reports  reportCache
	// placements remembers the last full placement check of this connection, for a pull of settled data.
	placements analysis.PlacementMemory
	// simulations holds one token while a simulated failure is computed.
	simulations chan struct{}
	// changing is held while a change runs: one change at a time on a connection.
	changing sync.Mutex
	// wrote is the OSD map epoch read after this connection's last write: a dry run waits for a snapshot of it.
	wrote atomic.Uint32
	// reviewed are the facts of recent dry runs by revision, to say what differs when a run is refused.
	reviewed reviewedFacts
	// brokers run the broker on the hosts for the shelf views; nil without SSH. drives keeps what they read.
	brokers hostBrokers
	drives  drives
	// watching: the watcher of the starts runs.
	watching atomic.Bool
	// failedReads keeps why a read action failed, for the page that shows the failure.
	failedReads failedReads

	mu      sync.Mutex
	latest  *cluster.Snapshot
	version uint64
	changed chan struct{}
}

var errSessionClosed = errors.New("the connection is closed")

// newSession starts the refresh loop of an opened cluster. The loop has its own context: it ends in close, not with the
// context of the call that started the connection.
//
// moved is called when the node or the toolbox pod that runs ceph is another one than at the snapshot before.
func newSession(spec connections.Spec, runner cephcmd.Runner, acc *sshrunner.Access, c *cluster.Cluster, moved func()) *session {
	ctx, cancel := context.WithCancel(context.Background())
	s := &session{spec: spec, runner: runner, acc: acc, cluster: c, cancel: cancel, done: make(chan struct{}), life: ctx, changed: make(chan struct{}), simulations: make(chan struct{}, 1),
		brokers: newBrokers(spec, acc)}
	updates := c.Watch(ctx)
	go func() {
		defer close(s.done)
		node := ""
		for snapshot := range updates {
			s.publish(snapshot)
			if info := transportOf(s); info != nil && info.state == "connected" && info.node != node {
				if node != "" {
					// Not on this goroutine: the stop of the connection waits for it, perhaps under the lock that the
					// facts take.
					go moved()
				}
				node = info.node
			}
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

// touch wakes what follows the snapshots, with the same snapshot: the records are built again, as after a change of the
// accepted risks.
func (s *session) touch() {
	s.mu.Lock()
	if s.latest != nil {
		s.version++
		close(s.changed)
		s.changed = make(chan struct{})
	}
	s.mu.Unlock()
}

// acceptedOf is what the file of accepted risks of the cluster says now; empty for a session that a test builds.
func (s *session) acceptedOf(fsid string) acceptedState {
	if s.accepted == nil {
		return acceptedState{}
	}
	return s.accepted.state(fsid)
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

// close stops the loop, the brokers, the cluster and the runner, in that order, and returns the first error.
func (s *session) close() error {
	s.cancel()
	<-s.done
	if s.brokers != nil {
		s.brokers.Close()
	}
	s.storage.closeReaders()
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
