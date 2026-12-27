package sshrunner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
	"github.com/omniviewdev/systems-broker/pkg/sshshell"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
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

	life   context.Context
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
}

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
	return &Runner{acc: o.Access, run: o.Run, backoff: o.Backoff, fsid: o.FSID, life: ctx, cancel: cancel, nowFn: time.Now, sessions: make(chan struct{}, MaxSessions)}, nil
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
	return r.info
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
func (r *Runner) command(argv []string) ([]string, error) {
	if !validVector(argv) {
		return nil, fmt.Errorf("sshrunner: the argument vector is not a command of the table: %w", os.ErrInvalid)
	}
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
		out = append(out, "--", "ceph")
	case connections.RunPlain:
		out = []string{"ceph"}
		if r.run.Cluster != "" {
			out = append(out, "--cluster", r.run.Cluster)
		}
	default:
		return nil, fmt.Errorf("sshrunner: this mode cannot run on a node: %w", os.ErrInvalid)
	}
	if r.run.User != "" {
		out = append(out, "--id", r.run.User)
	}
	return append(out, argv...), nil
}

// Run runs one command of the table. See cephcmd.Runner.
func (r *Runner) Run(ctx context.Context, argv []string, limits cephcmd.Limits) (cephcmd.Output, error) {
	remote, err := r.command(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	lease, err := r.acquire(ctx)
	if err != nil {
		return cephcmd.Output{}, err
	}
	return r.exec(ctx, lease, remote, limits)
}

// failover says whether a failure of one node is a reason to try the next: the node could not be reached. A refused
// host key, a refused login and a mistake of the configuration are the same on every node and say something the
// person must see.
func failover(err error) bool {
	var failure *sshaccess.Error
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Class {
	case sshaccess.ClassNetwork, sshaccess.ClassJump, sshaccess.ClassConnectionLost, sshaccess.ClassNotAnswering,
		sshaccess.ClassUnknownFailure, sshaccess.ClassSessionLimit:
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
		if err := r.verify(ctx, lease, index); err != nil {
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
	status, _, err := cephcmd.Run(ctx, onLease{r: r, lease: lease}, 0, cephcmd.Status())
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

func (o onLease) Run(ctx context.Context, argv []string, limits cephcmd.Limits) (cephcmd.Output, error) {
	remote, err := o.r.command(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	return o.r.exec(ctx, o.lease, remote, limits)
}

// exec runs the remote command on the lease and reads what it printed. Cancelling ctx, the timeout and the limit end
// the session, and closing a session with a terminal hangs up on the node: the command ends there too.
func (r *Runner) exec(ctx context.Context, lease *sshaccess.Lease, remote []string, limits cephcmd.Limits) (cephcmd.Output, error) {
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
	select {
	case r.sessions <- struct{}{}:
		defer func() { <-r.sessions }()
	case <-ctx.Done():
		return cephcmd.Output{}, r.ended(ctx, lease, context.Cause(ctx))
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return cephcmd.Output{}, err
	}
	out := newSink(hex.EncodeToString(nonce[:]), limits.MaxBytes, limits.MaxStderrBytes)
	out.onLimit = func() { stop(errTooLarge) }
	stdin, input := io.Pipe()
	defer func() { _ = input.Close() }()
	argv := append([]string{"sh", "-c", script, "omniview-ceph", hex.EncodeToString(nonce[:]), nodeLimit(limits.Timeout)}, remote...)
	// The session does not follow ctx: a command that is cancelled is interrupted first, and the session is closed
	// when the command has ended on the node or after the grace.
	sctx, closeSession := context.WithCancel(context.WithoutCancel(ctx))
	defer closeSession()
	session, err := sshshell.Start(sctx, lease.Client(), &sshshell.Options{Stdin: stdin, Output: out, Term: "dumb", Command: argv, Rows: 24, Columns: 200})
	if err != nil {
		return cephcmd.Output{}, r.ended(ctx, lease, err)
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
		return cephcmd.Output{}, r.ended(ctx, lease, context.Cause(ctx))
	}
	if res.err != nil {
		return cephcmd.Output{}, r.ended(ctx, lease, res.err)
	}
	exit := res.exit
	if out.exceeded() {
		return cephcmd.Output{}, cephcmd.ErrOutputTooLarge
	}
	stdout, stderr, code, ok := out.result()
	if !ok {
		if exit.Signaled() || exit.Status == 0 {
			return cephcmd.Output{}, transport(errors.New("the session ended before the command reported its result"))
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

// ended maps the end of a session that did not finish to the error a Runner returns.
func (r *Runner) ended(ctx context.Context, lease *sshaccess.Lease, err error) error {
	switch {
	case errors.Is(context.Cause(ctx), errTooLarge) || errors.Is(err, errTooLarge):
		return cephcmd.ErrOutputTooLarge
	case context.Cause(ctx) != nil && errors.Is(context.Cause(ctx), ErrClosed):
		return transport(ErrClosed)
	case ctx.Err() != nil:
		return ctx.Err()
	case isSessionLimit(err):
		return transport(&SessionLimitError{Node: r.Info().Node})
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

// isSessionLimit says whether err is the refusal of a session by sshd: a channel that could not be opened.
func isSessionLimit(err error) bool {
	var refused *ssh.OpenChannelError
	return errors.As(err, &refused) && (refused.Reason == ssh.ResourceShortage || refused.Reason == ssh.ConnectionFailed)
}
