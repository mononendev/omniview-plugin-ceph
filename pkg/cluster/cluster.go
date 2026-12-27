// Package cluster keeps a refreshed, typed view of one Ceph cluster, read
// through a cephcmd.Runner with the fixed command table.
//
// Refresh is driven by change: `status` is read on every cycle; the big maps
// are read only when the OSD map epoch, CRUSH version, PG state counts or
// another version in `status` changed, or when their (longer) interval
// elapsed. The OSD dump, CRUSH dump and OSD tree are read so that they belong
// to one epoch, or the part is marked stale and retried. A failed read keeps
// the last good data with its age.
//
// One command runs at a time for each cluster: the commands are served by
// the same monitors and manager, the big ones are expensive there, and the
// exec transport may be a single session. Nothing fans out to OSDs.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Options configure a Cluster.
type Options struct {
	// ExpectedFSID is the identity of the cluster (required). Use Probe to
	// learn it when a connection is first set up.
	ExpectedFSID string
	// Sensitive opts in to configuration values (secret options stay
	// hidden). Object names are only ever given by the caller.
	Sensitive bool
	// Interval is the status cadence of Watch; 0 means 10 s, minimum 2 s.
	Interval time.Duration
	// UsageInterval bounds the age of OSD and pool usage; 0 means 30 s.
	UsageInterval time.Duration
	// SlowInterval bounds the age of slowly changing parts (metadata,
	// configuration, versions, devices, crashes, autoscaler, balancer); 0
	// means 5 min.
	SlowInterval time.Duration
	// Placement configures the placement engine.
	Placement placement.Options
}

const (
	defaultInterval      = 10 * time.Second
	minInterval          = 2 * time.Second
	defaultUsageInterval = 30 * time.Second
	defaultSlowInterval  = 5 * time.Minute
	// maxMapAttempts bounds the reads of a consistent OSD map part.
	maxMapAttempts = 3
)

func (o *Options) normalize() error {
	if !cephcmd.ValidFSID(o.ExpectedFSID) {
		return errors.New("cluster: ExpectedFSID must be the cluster fsid (UUID); use Probe to learn it")
	}
	o.ExpectedFSID = strings.ToLower(o.ExpectedFSID)
	if o.Interval == 0 {
		o.Interval = defaultInterval
	}
	if o.Interval < minInterval {
		o.Interval = minInterval
	}
	if o.UsageInterval == 0 {
		o.UsageInterval = defaultUsageInterval
	}
	if o.UsageInterval < o.Interval {
		o.UsageInterval = o.Interval
	}
	if o.SlowInterval == 0 {
		o.SlowInterval = defaultSlowInterval
	}
	if o.SlowInterval < o.UsageInterval {
		o.SlowInterval = o.UsageInterval
	}
	return nil
}

// FSIDMismatchError: the runner reaches a cluster with another fsid. Fsids
// are not secret.
type FSIDMismatchError struct {
	Expected, Actual string
}

func (e *FSIDMismatchError) Error() string {
	return fmt.Sprintf("cluster: expected fsid %s, cluster reports %s", e.Expected, e.Actual)
}

// ReleaseError: the cluster runs a release older than the oldest supported.
type ReleaseError struct {
	Release cephcmd.Release
}

func (e *ReleaseError) Error() string {
	return fmt.Sprintf("cluster: release %s (%d) is older than %s (%d), the oldest supported",
		e.Release, int(e.Release), cephcmd.OldestSupported, int(cephcmd.OldestSupported))
}

// ErrClosed is returned after Close.
var ErrClosed = errors.New("cluster: closed")

// ProbeResult identifies a cluster.
type ProbeResult struct {
	FSID    string
	Release cephcmd.Release // 0 when the monitors do not report it
}

// Probe reads `status` once and returns the fsid and the release of the
// monitors. It does not keep the runner.
func Probe(ctx context.Context, r cephcmd.Runner) (ProbeResult, error) {
	st, _, err := cephcmd.Run(ctx, r, 0, cephcmd.Status())
	if err != nil {
		return ProbeResult{}, err
	}
	res := ProbeResult{FSID: st.FSID}
	if rel, ok := cephcmd.ParseReleaseName(st.MonMap.MinMonReleaseName); ok {
		res.Release = rel
	}
	return res, nil
}

// Cluster is the refreshed view of one cluster. Its methods are safe for
// concurrent use. The caller owns the Runner: Close does not close it.
type Cluster struct {
	r    cephcmd.Runner
	opts Options
	now  func() time.Time

	mu     sync.Mutex // one refresh or command at a time
	st     *state
	latest atomic.Pointer[Snapshot]

	done      chan struct{}
	closeOnce sync.Once
	// stop ends commands in flight when the cluster is closed.
	stop     context.Context
	stopFunc context.CancelFunc
}

// Open verifies that the runner reaches the cluster ExpectedFSID and that
// its release is supported, by reading `status`. It reads nothing else;
// Snapshot and Watch read the rest.
func Open(ctx context.Context, r cephcmd.Runner, opts Options) (*Cluster, error) {
	if r == nil {
		return nil, errors.New("cluster: runner is nil")
	}
	if err := opts.normalize(); err != nil {
		return nil, err
	}
	c := &Cluster{r: r, opts: opts, now: time.Now, done: make(chan struct{})}
	c.stop, c.stopFunc = context.WithCancel(context.Background())
	c.st = newState()
	p, err := Probe(ctx, r)
	if err != nil {
		return nil, err
	}
	if p.FSID != opts.ExpectedFSID {
		return nil, &FSIDMismatchError{Expected: opts.ExpectedFSID, Actual: p.FSID}
	}
	if p.Release != 0 && p.Release < cephcmd.OldestSupported {
		return nil, &ReleaseError{Release: p.Release}
	}
	c.st.monRelease = p.Release
	return c, nil
}

// FSID returns the cluster identity.
func (c *Cluster) FSID() string { return c.opts.ExpectedFSID }

// Close stops Watch loops and cancels the command in flight. It does not
// close the Runner. It returns when no command of this cluster runs.
func (c *Cluster) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
		c.stopFunc()
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	return nil
}

func (c *Cluster) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// Latest returns the last snapshot without reading, or nil before the
// first refresh.
func (c *Cluster) Latest() *Snapshot { return c.latest.Load() }

// Snapshot runs one refresh cycle and returns the new snapshot. Failures of
// parts are in Snapshot.Parts and Snapshot.Conn; the error is non-nil only
// when ctx ends, after Close, or when the cluster's fsid changed
// (*FSIDMismatchError, with the snapshot marking ConnMismatch and keeping
// the earlier data).
func (c *Cluster) Snapshot(ctx context.Context) (*Snapshot, error) {
	if err := c.lock(ctx); err != nil {
		return nil, err
	}
	defer c.mu.Unlock()
	ctx, cancel := c.bind(ctx)
	defer cancel()
	s, err := c.refreshLocked(ctx)
	if c.closed() {
		return s, ErrClosed
	}
	return s, err
}

// bind returns ctx that also ends when the cluster is closed.
func (c *Cluster) bind(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.stop, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// lock takes the cluster lock unless ctx ends or the cluster is closed.
func (c *Cluster) lock(ctx context.Context) error {
	for {
		if c.closed() {
			return ErrClosed
		}
		if c.mu.TryLock() {
			if c.closed() {
				c.mu.Unlock()
				return ErrClosed
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return ErrClosed
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// Watch refreshes every Options.Interval and sends each new snapshot. The
// first value is sent after the first refresh. A slow receiver gets the
// newest snapshot (older unsent ones are dropped). The channel is closed
// when ctx ends or Close is called; it is not closed when the connection
// is lost: Snapshot.Conn reports that, and refreshes continue. Several
// watchers share refreshes: a watcher does not refresh when the latest
// snapshot is younger than the interval.
func (c *Cluster) Watch(ctx context.Context) <-chan *Snapshot {
	out := make(chan *Snapshot, 1)
	go func() {
		defer close(out)
		send := func(s *Snapshot) {
			if s == nil {
				return
			}
			select {
			case <-out:
			default:
			}
			out <- s
		}
		var sent uint64
		for {
			s := c.latest.Load()
			if s == nil || c.now().Sub(s.Time) >= c.opts.Interval {
				if err := c.lock(ctx); err != nil {
					return
				}
				s = c.latest.Load()
				if s == nil || c.now().Sub(s.Time) >= c.opts.Interval {
					rctx, cancel := c.bind(ctx)
					s, _ = c.refreshLocked(rctx)
					cancel()
				}
				c.mu.Unlock()
			}
			if s != nil && s.Seq != sent {
				sent = s.Seq
				send(s)
			}
			wait := c.opts.Interval
			if s != nil {
				wait = c.opts.Interval - c.now().Sub(s.Time)
				if wait < 50*time.Millisecond {
					wait = 50 * time.Millisecond
				}
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-c.done:
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
	return out
}

// run executes one on-demand command under the cluster lock.
func runLocked[T any](ctx context.Context, c *Cluster, cmd cephcmd.Command[T]) (T, error) {
	var z T
	if err := c.lock(ctx); err != nil {
		return z, err
	}
	defer c.mu.Unlock()
	ctx, cancel := c.bind(ctx)
	defer cancel()
	v, _, err := cephcmd.Run(ctx, c.r, c.st.release(), cmd)
	if err != nil && c.closed() {
		return z, ErrClosed
	}
	return v, err
}

// OKToStop asks the cluster whether the OSDs can be stopped. It changes
// nothing. max 0 omits --max.
func (c *Cluster) OKToStop(ctx context.Context, ids []int32, max int) (*cephcmd.OKToStopReport, error) {
	cmd, err := cephcmd.OSDOKToStop(ids, max)
	if err != nil {
		return nil, err
	}
	return runLocked(ctx, c, cmd)
}

// SafeToDestroy asks the cluster whether the OSDs can be destroyed without
// reducing data durability. It changes nothing.
func (c *Cluster) SafeToDestroy(ctx context.Context, ids []int32) (*cephcmd.SafeToDestroyReport, error) {
	cmd, err := cephcmd.OSDSafeToDestroy(ids)
	if err != nil {
		return nil, err
	}
	return runLocked(ctx, c, cmd)
}

// PGsInState lists PGs in any of the states (problem states only), at most
// limit rows, with object counts and stamps.
func (c *Cluster) PGsInState(ctx context.Context, states []cephcmd.PGState, limit int) (*cephcmd.PGListReport, error) {
	cmd, err := cephcmd.PGLsByState(states, limit)
	if err != nil {
		return nil, err
	}
	return runLocked(ctx, c, cmd)
}

// partCommands names the commands of each part.
var partCommands = map[Part][]cephcmd.Name{
	PartStatus:    {cephcmd.CmdStatus},
	PartHealth:    {cephcmd.CmdHealthDetail},
	PartOSDMap:    {cephcmd.CmdOSDDump, cephcmd.CmdOSDCrushDump, cephcmd.CmdOSDTree},
	PartUsage:     {cephcmd.CmdOSDDFTree},
	PartPGs:       {cephcmd.CmdPGDumpBrief},
	PartPoolUsage: {cephcmd.CmdDFDetail},
	PartPoolIO:    {cephcmd.CmdPoolStats},
	PartAutoscale: {cephcmd.CmdAutoscaleStatus},
	PartBalancer:  {cephcmd.CmdBalancerStatus},
	PartProgress:  {cephcmd.CmdProgress},
	PartConfig:    {cephcmd.CmdConfigDump},
	PartMetadata:  {cephcmd.CmdOSDMetadata},
	PartMons:      {cephcmd.CmdMonDump},
	PartMgrs:      {cephcmd.CmdMgrDump},
	PartFS:        {cephcmd.CmdFSDump},
	PartVersions:  {cephcmd.CmdVersions},
	PartDevices:   {cephcmd.CmdDeviceLs},
	PartCrashes:   {cephcmd.CmdCrashLs},
}

// PartCommands returns the commands that fill a part.
func PartCommands(p Part) []cephcmd.Name { return slices.Clone(partCommands[p]) }
