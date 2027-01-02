package sshrunner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
	"github.com/omniviewdev/systems-broker/pkg/sshshell"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// Backoff bounds the wait between two attempts to reach the cluster after every node failed.
type Backoff struct {
	Min, Max time.Duration
}

// DefaultBackoff is the wait of a runner that is given none.
var DefaultBackoff = Backoff{Min: time.Second, Max: 30 * time.Second}

// Options configure a Runner.
type Options struct {
	Access *Access
	Run    connections.Run
	// FSID is the fsid the cluster must have, when it is known: a node that answers with another one is an error.
	// SetFSID gives it later.
	FSID    string
	Backoff Backoff
	// Changes is the opt-in of the connection (`changes: true`): only then does the runner run a command of the change
	// table, as Run.ChangeUser. Without it every change is refused before a connection is used.
	Changes bool
	// Notice is told once when batches of commands are off for a connection, with the reason.
	Notice func(string)
}

// ClusterMismatchError says that a node reached another cluster than the one the connection is for. It is not a
// reason to try the next node: the hosts of the connection are wrong.
type ClusterMismatchError struct {
	Node, Expected, Actual string
}

func (e *ClusterMismatchError) Error() string {
	return "node " + e.Node + " is in the cluster " + e.Actual + ", not " + e.Expected
}

// Info is what a person sees about the transport.
type Info struct {
	// Node is the node that runs ceph: the last one that answered, or the one that failed.
	Node string
	// State is "connected", "failed" or "lost"; empty before the first attempt.
	State string
	Since time.Time
	// Failure is why the node could not be used, in the words of the shared package.
	Failure *sshaccess.Error
	// Mismatch is set when the node reached another cluster.
	Mismatch *ClusterMismatchError
	// Passed are the nodes that were tried and did not answer before Node did, in the order they were tried. A dial
	// that reaches a node with the first try leaves it empty.
	Passed []Passed
	// BatchesOff is why the commands of this connection do not run in batches ("" when they do).
	BatchesOff string
}

// Passed is a node that was given up in favour of the next one.
type Passed struct {
	Node    string
	Title   string
	Message string
}

// Runner runs the commands of the table on the nodes of one cluster, over one SSH connection at a time.
type Runner struct {
	acc     *Access
	run     connections.Run
	backoff Backoff
	changes bool

	life   context.Context
	probe  probe
	cancel context.CancelFunc

	mu      sync.Mutex
	fsid    string
	lease   *sshaccess.Lease
	leased  int // index of the node of lease, or the node to start from
	dialing chan struct{}
	retryAt time.Time
	wait    time.Duration
	lastErr error
	closed  bool
	info    Info
	nowFn   func() time.Time
	// sessions bounds the sessions of this runner that are open at once: sshd allows few per connection (MaxSessions,
	// ten by default) and the plugin must leave some to others.
	sessions chan struct{}
	// trying is the node whose new connection is being checked, before it is the used one.
	trying string
	// tools is the lane of rbd and radosgw-admin: MaxToolSessions of the sessions at most.
	tools chan struct{}
	// procs and bulk bound the processes of ceph, rbd and radosgw-admin that the reads of this runner have on the node
	// at once (MaxProcesses), of which batches and tool commands at most MaxBulk.
	procs, bulk chan struct{}
	// change is the lane of the reads of the change gate (see cephcmd.ForChange): MaxChangeReads processes of its own, so that
	// a change does not wait for the refresh of a page and its 20 s from the first read to the send are not spent waiting.
	change chan struct{}
	// seed: see takeSeed.
	seed *seed
	// noFileUntil: until then the reads of this connection run without a file for their error output, because the node
	// said that it has no room (see noRoom); a new connection forgets it. Guarded by mu.
	noFileUntil time.Time
	// batchOff is why batches are off for this connection ("" when they are on); notice says it once. Guarded by mu.
	batchOff string
	notice   func(string)
	// noBatch: the node cannot run the batch script; the commands run one by one.
	noBatch atomic.Bool
}

// MaxChangeReads is how many reads of the change gate run at once: a batch and the stored configuration beside it.
const MaxChangeReads = 2

// MaxSessions is how many commands a runner runs at once on its connection.
const MaxSessions = 4

// interruptGrace is how long a command that is cancelled gets to end after the interrupt before its session is closed.
const interruptGrace = 2 * time.Second

var _ cephcmd.Runner = (*Runner)(nil)

// New builds a runner. It connects to nothing until the first Run.
func New(o Options) (*Runner, error) {
	if o.Access == nil || len(o.Access.Nodes) == 0 {
		return nil, errors.New("sshrunner: the cluster has no node to run ceph on")
	}
	if o.Backoff.Min <= 0 || o.Backoff.Max < o.Backoff.Min {
		o.Backoff = DefaultBackoff
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Runner{acc: o.Access, run: o.Run, backoff: o.Backoff, changes: o.Changes, fsid: o.FSID, life: ctx, cancel: cancel, nowFn: time.Now, sessions: make(chan struct{}, MaxSessions), tools: make(chan struct{}, MaxToolSessions),
		procs: make(chan struct{}, MaxProcesses), bulk: make(chan struct{}, MaxBulk), change: make(chan struct{}, MaxChangeReads), notice: o.Notice}, nil
}

// SetFSID states the fsid the cluster must have. Every node that is used afterwards is checked against it.
func (r *Runner) SetFSID(fsid string) {
	r.mu.Lock()
	r.fsid = fsid
	r.mu.Unlock()
}

// Info says which node runs ceph and how the transport is.
func (r *Runner) Info() Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	info := r.info
	info.BatchesOff = r.batchOff
	return info
}

// Reset forgets the wait after a failure, so that the next Run dials at once. It is called after a host key was
// approved.
func (r *Runner) Reset() {
	r.mu.Lock()
	r.retryAt, r.wait = time.Time{}, 0
	r.mu.Unlock()
}

// Close ends the commands that run, releases the lease and refuses later runs. It does not close the access: the
// connection's SSH may be needed to approve a host key.
func (r *Runner) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	lease := r.lease
	r.lease = nil
	r.mu.Unlock()
	r.cancel()
	if lease != nil {
		lease.Release()
	}
	return nil
}

// ErrClosed is returned by a run after Close.
var ErrClosed = errors.New("sshrunner: closed")

// command is the argument vector that runs argv on a node. argv must be the complete vector of a command of the
// typed table of cephcmd: its prefix, its fixed arguments, its parameters in the form of its constructor, and
// `--format json`; anything else is refused before a connection is used.
//
// A vector of the tool table (rbd, radosgw-admin) runs that program as its own cephx user from the cluster file, and
// is refused when the file names none: it never runs as the read user of ceph or as client.admin.
func (r *Runner) command(argv []string) ([]string, error) {
	if !validVector(argv) {
		// Not a read of ceph: a read of the tool table, or refused (toolCommand says why).
		program, user, err := toolCommand(r.run, argv)
		if err != nil {
			return nil, err
		}
		out, err := r.remoteAs(string(program), user, argv[1:])
		if err == nil && !identityOnce(out, len(argv)-1, user) {
			return nil, fmt.Errorf("sshrunner: the vector does not name its one cephx user once: %w", cephcmd.ErrNotAllowed)
		}
		return out, err
	}
	return r.remote(argv, false)
}

// toolCommand checks a vector of the tool table and names the program and its cephx user.
func toolCommand(run connections.Run, argv []string) (cephcmd.Program, string, error) {
	program, ok := toolVector(argv)
	if !ok {
		// The plugin built it: its fault, never a reason to doubt the connection.
		return "", "", fmt.Errorf("sshrunner: the argument vector is not a command of the table: %w", cephcmd.ErrNotAllowed)
	}
	user := run.ToolUser(program)
	if user == "" {
		return "", "", fmt.Errorf("sshrunner: the cluster file names no cephx user for %s: %w", program, ErrNoToolUser)
	}
	return program, user, nil
}

// ErrNoToolUser says that the cluster file names no cephx user for rbd or radosgw-admin: that part is off. It wraps
// cephcmd.ErrNotAllowed: the command did not leave this computer.
var ErrNoToolUser = fmt.Errorf("no user for the program: %w", cephcmd.ErrNotAllowed)

// MaxToolSessions is how many commands of rbd and radosgw-admin a runner runs at once: one, so that a slow or hanging
// one never takes the sessions of the health reads.
const MaxToolSessions = 1

// toolLane takes the one place of the tool commands when argv is one, and returns its release.
func toolLane(ctx context.Context, lane chan struct{}, argv []string) (func(), error) {
	if len(argv) == 0 || !slices.Contains(cephcmd.Programs, cephcmd.Program(argv[0])) {
		return func() {}, nil
	}
	select {
	case lane <- struct{}{}:
		return func() { <-lane }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// changeCommand is the vector that runs the write of an approval of the change gate on a node: only when the
// connection opted in, as the change user, and only a vector that reads as a change here too.
func (r *Runner) changeCommand(t *cephgate.Ticket) ([]string, error) {
	argv, err := changeVector(r.changes, t)
	if err != nil {
		return nil, err
	}
	return r.remote(argv, true)
}

// optedIn refuses a change on a connection without the opt-in.
func optedIn(changes bool) error {
	if !changes {
		return fmt.Errorf("sshrunner: this connection makes no changes: %w", cephcmd.ErrNotAllowed)
	}
	return nil
}

// changeUsable refuses, before a connection is used, a write without the opt-in or without an approval that can still
// be taken.
func changeUsable(changes bool, t *cephgate.Ticket) error {
	if err := optedIn(changes); err != nil {
		return err
	}
	return t.Usable()
}

// changeVector takes the vector of an approval: refused without the opt-in, without a valid approval, or when it does
// not read as a command of the change table. A runner calls it once it is connected, right before it sends: the
// approval runs out after a while, and a slow connection must not carry an old judgement to the cluster.
func changeVector(changes bool, t *cephgate.Ticket) ([]string, error) {
	if err := optedIn(changes); err != nil {
		return nil, err
	}
	argv, err := t.Argv()
	if err != nil {
		return nil, err
	}
	if !validChangeVector(argv) {
		return nil, fmt.Errorf("sshrunner: the argument vector is not a change of the table: %w", cephcmd.ErrNotAllowed)
	}
	return argv, nil
}

func (r *Runner) remote(argv []string, change bool) ([]string, error) {
	return r.remoteAs("ceph", changeUser(r.run, change), argv)
}

// remoteAs is the vector that runs program as the cephx user on a node, in the mode of the connection.
func (r *Runner) remoteAs(program, user string, argv []string) ([]string, error) {
	r.mu.Lock()
	fsid := r.fsid
	r.mu.Unlock()
	var out []string
	switch r.run.Mode {
	case connections.RunCephadm:
		out = []string{"cephadm", "shell"}
		if fsid != "" {
			out = append(out, "--fsid", fsid)
		}
		out = append(out, "--", program)
	case connections.RunPlain:
		out = []string{program}
		if r.run.Cluster != "" {
			out = append(out, "--cluster", r.run.Cluster)
		}
	default:
		return nil, fmt.Errorf("sshrunner: this mode cannot run on a node: %w", os.ErrInvalid)
	}
	if user != "" {
		out = append(out, "--id", user)
	}
	return append(out, argv...), nil
}

// changeUser is the cephx user of a command: the change user for a change when the file names one, else the user of
// the reads.
func changeUser(run connections.Run, change bool) string {
	if change && run.ChangeUser != "" {
		return run.ChangeUser
	}
	return run.User
}

// Run runs one command of the read table. See cephcmd.Runner. A change is refused here: see Write.
func (r *Runner) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	remote, err := r.command(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	release, err := toolLane(ctx, r.tools, argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	defer release()
	// The process of the command counts among the MaxProcesses; a tool command is bulk work (see MaxBulk).
	if isToolVector(argv) {
		if err := r.bulkLane(ctx); err != nil {
			return cephcmd.Output{}, err
		}
		defer r.bulkRelease()
	} else if cephcmd.IsForChange(ctx) {
		if err := r.changeLane(ctx); err != nil {
			return cephcmd.Output{}, err
		}
		defer func() { <-r.change }()
	} else {
		if err := r.procLane(ctx); err != nil {
			return cephcmd.Output{}, err
		}
		defer func() { <-r.procs }()
	}
	return r.send(ctx, remote, limits)
}

// isToolVector says whether argv is a vector of rbd or radosgw-admin.
func isToolVector(argv []string) bool {
	return len(argv) > 0 && slices.Contains(cephcmd.Programs, cephcmd.Program(argv[0]))
}

// Write runs the write that the change gate approved with t, once. See cephgate.Target.
// The approval is taken only after the connection is there: see changeVector.
func (r *Runner) Write(ctx context.Context, t *cephgate.Ticket, limits cephcmd.Limits) (cephcmd.Output, error) {
	if err := changeUsable(r.changes, t); err != nil {
		return cephcmd.Output{}, err
	}
	lease, err := r.connected(ctx)
	if err != nil {
		return cephcmd.Output{}, err
	}
	remote, err := r.changeCommand(t)
	if err != nil {
		return cephcmd.Output{}, err
	}
	// A change is never sent twice: its result is read from the cluster instead.
	return r.exec(ctx, lease, remote, limits)
}

// connected is the lease of the connection, dialled when there is none.
func (r *Runner) connected(ctx context.Context) (*sshaccess.Lease, error) {
	lease, err := r.acquire(ctx)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		// The command never reached a node: not connected within the time.
		return nil, transport(err)
	}
	return lease, err
}

// seed is the answer of the check of a new connection, `status`, kept for the next read of `status`.
type seed struct {
	lease  *sshaccess.Lease
	remote []string
	out    cephcmd.Output
	at     time.Time
}

// seedAge is how old the answer of the check of a connection may be when a read of `status` takes it.
const seedAge = 3 * time.Second

// takeSeed gives the answer of the check of the connection to the read of remote, once, when it is that command on this
// connection and the answer is a moment old.
func (r *Runner) takeSeed(lease *sshaccess.Lease, remote []string) (cephcmd.Output, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sd := r.seed
	r.seed = nil
	if sd == nil || sd.lease != lease || !slices.Equal(sd.remote, remote) || time.Since(sd.at) > seedAge {
		return cephcmd.Output{}, false
	}
	return sd.out, true
}

func (r *Runner) send(ctx context.Context, remote []string, limits cephcmd.Limits) (cephcmd.Output, error) {
	lease, err := r.connected(ctx)
	if err != nil {
		return cephcmd.Output{}, err
	}
	if out, ok := r.takeSeed(lease, remote); ok {
		return out, nil
	}
	if r.noFile() {
		return r.execMode(ctx, lease, remote, limits, true)
	}
	out, err := r.exec(ctx, lease, remote, limits)
	if err == nil && noRoom(out) && ctx.Err() == nil {
		// ceph (a program of Python) fails with exit 120 when it cannot write its error output to the full disk of the node:
		// the command only reads, once more without a file for it, and so do the next ones for a while.
		r.setNoFile(noFileFor)
		return r.execMode(ctx, lease, remote, limits, true)
	}
	if errors.Is(err, errNoResult) && ctx.Err() == nil {
		// sshd now and then ends a session with the last of its output not delivered (seen when the command is over and
		// the shell leaves at once). The marker tells that the answer is incomplete, and the commands only read: once
		// more, on the same connection.
		return r.exec(ctx, lease, remote, limits)
	}
	return out, err
}

// errNoResult is the end of a session that did not report the result of its command.
var errNoResult = errors.New("the session ended before the command reported its result")

// failover says whether a failure of one node is a reason to try the next: the node could not be reached, or its host
// is this computer and was not dialled. A refused host key, a refused login and a mistake of the configuration are the
// same on every node and say something the person must see.
func failover(err error) bool {
	var failure *sshaccess.Error
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Class {
	case sshaccess.ClassNetwork, sshaccess.ClassJump, sshaccess.ClassConnectionLost, sshaccess.ClassNotAnswering,
		sshaccess.ClassUnknownFailure, sshaccess.ClassSessionLimit, sshaccess.ClassAddressRefused:
		return true
	}
	return false
}

// transport marks err as a failure of the transport, so that the commands read it as a lost connection.
func transport(err error) error { return fmt.Errorf("%w: %w", cephcmd.ErrTransport, err) }

// acquire returns the lease of the connection, dialling the nodes in order when there is none.
func (r *Runner) acquire(ctx context.Context) (*sshaccess.Lease, error) {
	for {
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return nil, transport(ErrClosed)
		}
		if l := r.lease; l != nil {
			select {
			case <-l.Ended():
				r.lost(l)
			default:
				r.mu.Unlock()
				return l, nil
			}
		}
		if wait := r.nowFn().Sub(r.retryAt); wait < 0 && r.lastErr != nil {
			err := r.lastErr
			r.mu.Unlock()
			return nil, transport(err)
		}
		if r.dialing != nil {
			done := r.dialing
			r.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-r.life.Done():
				return nil, transport(ErrClosed)
			}
		}
		done := make(chan struct{})
		r.dialing = done
		start := r.leased
		r.mu.Unlock()

		lease, err := r.dial(ctx, start)

		r.mu.Lock()
		r.dialing = nil
		close(done)
		if err != nil {
			r.mu.Unlock()
			return nil, err
		}
		if r.closed {
			r.mu.Unlock()
			lease.lease.Release()
			return nil, transport(ErrClosed)
		}
		r.lease, r.leased = lease.lease, lease.index
		// what a node cannot do is known of that node only
		r.noBatch.Store(false)
		r.batchOff = ""
		r.noFileUntil = time.Time{}
		r.lastErr, r.wait, r.retryAt = nil, 0, time.Time{}
		r.info = Info{Node: r.acc.Nodes[lease.index].Name, State: "connected", Since: r.nowFn(), Passed: lease.passed}
		r.mu.Unlock()
		return lease.lease, nil
	}
}

// lost drops the lease l whose connection ended. r.mu is held and is released.
func (r *Runner) lost(l *sshaccess.Lease) {
	r.lease = nil
	var failure *sshaccess.Error
	errors.As(l.Err(), &failure)
	if !errors.Is(l.Err(), sshaccess.ErrClosed) {
		r.info = Info{Node: r.info.Node, State: "lost", Since: r.nowFn(), Failure: failure, Passed: r.info.Passed}
	}
	r.mu.Unlock()
	l.Release()
	r.mu.Lock()
}

type dialed struct {
	lease  *sshaccess.Lease
	index  int
	passed []Passed
}

// passedNode words why a node was given up, in the words of the shared package when it has them.
func passedNode(node string, err error) Passed {
	var failure *sshaccess.Error
	if errors.As(err, &failure) {
		return Passed{Node: node, Title: failure.Title, Message: failure.Message}
	}
	return Passed{Node: node, Title: "No answer", Message: "ceph did not answer on this node."}
}

// dial acquires the first node that answers, from start on and round the list once. A node that cannot be reached
// gives way to the next; every other failure ends the attempt. After every node failed, the next attempt waits.
func (r *Runner) dial(ctx context.Context, start int) (dialed, error) {
	nodes := r.acc.Nodes
	var last error
	var passed []Passed
	for i := range nodes {
		index := (start + i) % len(nodes)
		lease, err := r.acc.Acquire(ctx, nodes[index].Name)
		if err != nil {
			if ctx.Err() != nil {
				return dialed{}, ctx.Err()
			}
			last = err
			r.noteFailure(index, err, passed)
			if failover(err) {
				passed = append(passed, passedNode(nodes[index].Name, err))
				continue
			}
			return dialed{}, r.fail(err)
		}
		r.mu.Lock()
		r.trying = nodes[index].Name
		r.mu.Unlock()
		err = r.verify(ctx, lease, index)
		r.mu.Lock()
		r.trying = ""
		r.mu.Unlock()
		if err != nil {
			lease.Release()
			if ctx.Err() != nil {
				return dialed{}, ctx.Err()
			}
			var mismatch *ClusterMismatchError
			if errors.As(err, &mismatch) {
				r.mu.Lock()
				r.info = Info{Node: nodes[index].Name, State: "failed", Since: r.nowFn(), Mismatch: mismatch, Passed: slices.Clone(passed)}
				r.mu.Unlock()
				return dialed{}, r.fail(err)
			}
			last = err
			r.noteFailure(index, err, passed)
			passed = append(passed, passedNode(nodes[index].Name, err))
			continue
		}
		return dialed{lease: lease, index: index, passed: passed}, nil
	}
	return dialed{}, r.fail(last)
}

func (r *Runner) noteFailure(index int, err error, passed []Passed) {
	var failure *sshaccess.Error
	errors.As(err, &failure)
	r.mu.Lock()
	r.info = Info{Node: r.acc.Nodes[index].Name, State: "failed", Since: r.nowFn(), Failure: failure, Passed: slices.Clone(passed)}
	r.mu.Unlock()
}

// fail records the failure of an attempt and sets the wait before the next one.
func (r *Runner) fail(err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch r.wait {
	case 0:
		r.wait = r.backoff.Min
	default:
		r.wait = min(r.wait*2, r.backoff.Max)
	}
	r.retryAt, r.lastErr = r.nowFn().Add(r.wait), err
	return transport(err)
}

// verify reads `status` on the node and compares its fsid with the one the connection is for. It runs on every new
// connection, so a node of another cluster is never used, and the first node is checked like the others.
func (r *Runner) verify(ctx context.Context, lease *sshaccess.Lease, index int) error {
	r.mu.Lock()
	want := r.fsid
	r.mu.Unlock()
	if want == "" {
		return nil
	}
	started := time.Now()
	status, raw, err := cephcmd.Run(ctx, onLease{r: r, lease: lease}, 0, cephcmd.Status())
	if err == nil {
		// The answer is a read of `status` like any other: the call that made the connection gets it instead of reading
		// it again, if it asks for `status` within a moment.
		if remote, rerr := r.command(cephcmd.Status().Argv().Words()); rerr == nil {
			r.mu.Lock()
			r.seed = &seed{lease: lease, remote: remote, out: cephcmd.Output{Stdout: raw}, at: started}
			r.mu.Unlock()
		}
	}
	if err != nil {
		var cmd *cephcmd.Error
		if errors.As(err, &cmd) && cmd.Kind != cephcmd.KindTransport && cmd.Kind != cephcmd.KindUnavailable && cmd.Kind != cephcmd.KindCanceled {
			// The node answers, and ceph on it refuses or fails: the caller's first command says so in its own words.
			return nil
		}
		return err
	}
	if status.FSID != want {
		return &ClusterMismatchError{Node: r.acc.Nodes[index].Name, Expected: want, Actual: status.FSID}
	}
	return nil
}

// onLease runs commands on one lease, for the check of a new connection.
type onLease struct {
	r     *Runner
	lease *sshaccess.Lease
}

func (o onLease) Close() error { return nil }

func (o onLease) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	remote, err := o.r.command(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	return o.r.exec(ctx, o.lease, remote, limits)
}

// exec runs the remote command on the lease and reads what it printed. Cancelling ctx, the timeout and the limit end
// the session, and closing a session with a terminal hangs up on the node: the command ends there too.
func (r *Runner) exec(ctx context.Context, lease *sshaccess.Lease, remote []string, limits cephcmd.Limits) (cephcmd.Output, error) {
	return r.execMode(ctx, lease, remote, limits, false)
}

// noSpaceNote is the start of the line that the script prints when a command failed and the node has no free space in
// its temporary directory.
const noSpaceNote = "omniview: the node has no free space"

// execMode is exec; noStderr runs the command with its standard error thrown away, so that no temporary file is needed.
func (r *Runner) execMode(ctx context.Context, lease *sshaccess.Lease, remote []string, limits cephcmd.Limits, noStderr bool) (cephcmd.Output, error) {
	if limits.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limits.Timeout)
		defer cancel()
	}
	// A stop of the connection ends the run too.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		select {
		case <-r.life.Done():
			stop(ErrClosed)
		case <-ctx.Done():
		}
	}()
	// A command that ran out of time may have to wait for the liveness of the node: it gives its place back before.
	giveBack := func() {}
	end := func(ctx context.Context, lease *sshaccess.Lease, err error) error {
		giveBack()
		return r.ended(ctx, lease, err)
	}
	select {
	case r.sessions <- struct{}{}:
		giveBack = sync.OnceFunc(func() { <-r.sessions })
		defer giveBack()
	case <-ctx.Done():
		return cephcmd.Output{}, end(ctx, lease, context.Cause(ctx))
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return cephcmd.Output{}, err
	}
	out := newSink(hex.EncodeToString(nonce[:]), limits.MaxBytes, limits.MaxStderrBytes)
	out.onLimit = func() { stop(errTooLarge) }
	stdin, input := io.Pipe()
	defer func() { _ = input.Close() }()
	mode := "0"
	if noStderr {
		mode = "1"
	}
	argv := append([]string{"sh", "-c", script, "omniview-ceph", hex.EncodeToString(nonce[:]), nodeLimit(limits.Timeout), mode}, remote...)
	// The session does not follow ctx: a command that is cancelled is interrupted first, and the session is closed
	// when the command has ended on the node or after the grace.
	sctx, closeSession := context.WithCancel(context.WithoutCancel(ctx))
	defer closeSession()
	session, err := sshshell.Start(sctx, lease.Client(), &sshshell.Options{Stdin: stdin, Output: out, Term: "dumb", Command: argv, Rows: 24, Columns: 200})
	if err != nil {
		return cephcmd.Output{}, end(ctx, lease, err)
	}
	defer func() { _ = session.Close() }()
	type result struct {
		exit sshshell.Exit
		err  error
	}
	done := make(chan result, 1)
	go func() {
		exit, err := session.Wait()
		done <- result{exit, err}
	}()
	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		// ^C on the terminal is the interrupt: the shell of the script gets SIGINT, and ends the command and its group.
		go func() { _, _ = input.Write([]byte{3}) }()
		select {
		case <-done:
		case <-time.After(interruptGrace):
		}
		return cephcmd.Output{}, end(ctx, lease, context.Cause(ctx))
	}
	if res.err != nil {
		return cephcmd.Output{}, end(ctx, lease, res.err)
	}
	if ctx.Err() != nil {
		// The command ended while it was being ended, with the status of its interrupt: that is not an answer.
		return cephcmd.Output{}, end(ctx, lease, context.Cause(ctx))
	}
	exit := res.exit
	if out.exceeded() {
		return cephcmd.Output{}, cephcmd.ErrOutputTooLarge
	}
	stdout, stderr, code, ok := out.result()
	if !ok {
		if exit.Signaled() || exit.Status == 0 {
			return cephcmd.Output{}, transport(errNoResult)
		}
		return cephcmd.Output{Stderr: stderr, ExitCode: exit.Status}, nil
	}
	return cephcmd.Output{Stdout: stdout, Stderr: stderr, ExitCode: code}, nil
}

// SessionLimitError says that the node refused one more session on the connection: sshd allows few at once
// (MaxSessions), other users of the connection may hold them, and commands that were cancelled end on the node only
// after a moment.
type SessionLimitError struct{ Node string }

func (e *SessionLimitError) Error() string {
	return "node " + e.Node + " refused another SSH session: the limit of sessions per connection (MaxSessions in sshd_config) is reached"
}

// aliveWait is how long the node's sshd has to answer a keepalive request. aliveWaitBusy is how long it has while an
// upload to another host of the cluster fills the link of this computer: its bytes prove nothing of this node, but they
// delay its answer, and 20 s is the time in which a healthy link under a full window answers; only no answer in that time is
// lost. Tests shorten both.
var (
	aliveWait     = 2 * time.Second
	aliveWaitBusy = 20 * time.Second
)

// alive says whether the sshd of the connection answers a request at all within wait, whatever the answer: a command that
// ran out of time on a node whose sshd still answers was too slow there; one whose sshd is silent never came back. ctx
// ends the wait without an answer: it is the life of the runner, so that leaving the page does not hold it.
func alive(ctx context.Context, lease *sshaccess.Lease, wait time.Duration) bool {
	replied := make(chan error, 1)
	go func() {
		_, _, err := lease.Client().SendRequest("keepalive@openssh.com", true, nil)
		replied <- err
	}()
	select {
	case err := <-replied:
		return err == nil
	case <-time.After(wait):
		return false
	case <-ctx.Done():
		return false
	}
}

// probe is the one liveness question of a connection. Every late command that asks while it is out shares it, and its
// answer is valid for probeValid: eight commands that are late at once wait for one keepalive, not for eight in turn.
type probe struct {
	mu sync.Mutex
	// flight is the question that is out, asked on flightLease with flightWait.
	flight      chan struct{}
	flightLease *sshaccess.Lease
	flightWait  time.Duration
	// The last answer: ok, made at, on lease, with wait.
	ok    bool
	at    time.Time
	lease *sshaccess.Lease
	wait  time.Duration
}

// probeValid is how long the answer of a liveness question is used again.
const probeValid = 2 * time.Second

// ask returns whether the node answered. The question is shared by the connection's late commands and its answer is used
// again for probeValid, but only on the lease it was asked on (a new lease is a new connection), and a negative answer
// only for an asker that would have waited no longer than the question did. ctx ends the wait.
func (p *probe) ask(ctx context.Context, lease *sshaccess.Lease, wait time.Duration) bool {
	for {
		p.mu.Lock()
		if p.flight == nil && p.lease == lease && time.Since(p.at) < probeValid && (p.ok || p.wait >= wait) {
			defer p.mu.Unlock()
			return p.ok
		}
		if p.flight == nil || p.flightLease != lease {
			flight := make(chan struct{})
			p.flight, p.flightLease, p.flightWait = flight, lease, wait
			go func() {
				ok := alive(ctx, lease, wait)
				p.mu.Lock()
				p.ok, p.at, p.lease, p.wait = ok, time.Now(), lease, wait
				if p.flight == flight {
					p.flight = nil
				}
				p.mu.Unlock()
				close(flight)
			}()
		}
		flight, flightWait := p.flight, p.flightWait
		p.mu.Unlock()
		select {
		case <-flight:
		case <-ctx.Done():
			return false
		}
		p.mu.Lock()
		ok, shorter := p.ok, !p.ok && flightWait < wait
		p.mu.Unlock()
		if !shorter {
			return ok
		}
	}
}

// lateAnswer says what a command that ran out of time means for the node: whether the node answered at all, and whether
// the answer is late because the broker is uploaded. Bytes that arrive at this very node, seen between two looks, prove it
// at once. Otherwise the keepalive is asked, once for the connection, with aliveWait, or with aliveWaitBusy while an upload
// runs; the mark "busy" is what the uploads say at the end of that wait.
func (r *Runner) lateAnswer(lease *sshaccess.Lease) (answered, busy bool) {
	node := r.currentNode()
	same, any := r.acc.Uploads.Moving(node)
	if same {
		return true, true
	}
	wait := aliveWait
	if any {
		wait = aliveWaitBusy
	}
	if answered = r.probe.ask(r.life, lease, wait); !answered {
		return false, false
	}
	same, any = r.acc.Uploads.Moving(node)
	return true, same || any
}

// Node is the node the commands run on now ("" before the first connection): a reader that proved something of the
// node's programs proves it again when this changes.
func (r *Runner) Node() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.info.Node
}

// currentNode is the node a failure belongs to: the one being checked, else the used one.
func (r *Runner) currentNode() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trying != "" {
		return r.trying
	}
	return r.info.Node
}

// ended maps the end of a session that did not finish to the error a Runner returns.
func (r *Runner) ended(ctx context.Context, lease *sshaccess.Lease, err error) error {
	switch {
	case errors.Is(context.Cause(ctx), errTooLarge) || errors.Is(err, errTooLarge):
		return cephcmd.ErrOutputTooLarge
	case context.Cause(ctx) != nil && errors.Is(context.Cause(ctx), ErrClosed):
		return transport(ErrClosed)
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		answered, busy := r.lateAnswer(lease)
		switch {
		case !answered:
			// The time ran out and the node's sshd gave no sign of life: the answer did not come back.
			return transport(fmt.Errorf("the node did not answer within the time limit: %w", ctx.Err()))
		case busy:
			// An upload fills the link and the node's answer is late: it is slow, not lost.
			return fmt.Errorf("%w: %w", cephcmd.ErrUploading, ctx.Err())
		}
		return ctx.Err()
	case ctx.Err() != nil:
		return ctx.Err()
	case isNoTerminal(err):
		return transport(&NoTerminalError{Node: r.currentNode()})
	case isSessionLimit(err):
		return transport(&SessionLimitError{Node: r.currentNode()})
	case errors.Is(err, sshshell.ErrConnectionLost) || errors.Is(err, sshshell.ErrOutcomeUnknown):
		select {
		case <-lease.Ended():
		case <-time.After(100 * time.Millisecond):
		}
		if lerr := lease.Err(); lerr != nil && !errors.Is(lerr, sshaccess.ErrClosed) {
			return transport(lerr)
		}
		return transport(err)
	}
	return transport(err)
}

// NoTerminalError says that the node did not give the session a terminal: the key has the `no-pty` option in
// authorized_keys, sshd has `PermitTTY no`, or the node has no free terminal left (a full /dev/pts, or a limit of
// pseudo terminals). The runner needs one: closing it is what ends a command on the node when the connection is lost.
type NoTerminalError struct{ Node string }

func (e *NoTerminalError) Error() string {
	return "node " + e.Node + " refused a terminal for the SSH session"
}

// isNoTerminal says whether err is the refusal of a pty request.
func isNoTerminal(err error) bool {
	return err != nil && strings.Contains(err.Error(), "pty-req failed")
}

// isSessionLimit says whether err is the refusal of a session by sshd: a channel that could not be opened.
func isSessionLimit(err error) bool {
	var refused *ssh.OpenChannelError
	return errors.As(err, &refused) && (refused.Reason == ssh.ResourceShortage || refused.Reason == ssh.ConnectionFailed)
}

// noRoom says that a command failed with exit 120 and the node said that it has no free space for its temporary files.
func noRoom(out cephcmd.Output) bool {
	return out.ExitCode == 120 && bytes.Contains(out.Stderr, []byte(noSpaceNote))
}

// noFileFor is how long the reads of a connection go without a file for their error output after the node said that it
// has no room for one.
const noFileFor = 5 * time.Minute

func (r *Runner) setNoFile(d time.Duration) {
	r.mu.Lock()
	r.noFileUntil = time.Now().Add(d)
	r.mu.Unlock()
}

// noFile says that the reads run without a file for their error output now.
func (r *Runner) noFile() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return time.Now().Before(r.noFileUntil)
}
