// Package cluster keeps a refreshed, typed view of one Ceph cluster, read
// through a cephcmd.Runner with the fixed command table.
//
// Two lanes read a cluster. The status lane reads `status` every Interval and
// publishes a snapshot as soon as it has it; nothing else can delay it. The
// parts lane reads every other part, one command at a time, and publishes a
// snapshot after each part. At most two commands run at once for a cluster,
// and only one of them is not `status`: the big reads are expensive for the
// monitors and the manager. Nothing fans out to OSDs.
//
// Parts are read by change: the big maps only when the OSD map epoch, CRUSH
// version, PG state counts or another version in `status` changed, or when
// their (longer) interval elapsed, and never sooner than a gap after their
// last read (30 s, longer after a slow or big read). A part whose read failed
// waits with exponential backoff. The OSD dump, CRUSH dump and OSD tree are
// read so that they belong to one epoch.
//
// A failed read keeps the last good data with its read time. When `status`
// fails (connection lost, no quorum) or another cluster answers, every part
// is stale with that cause; without an active manager the manager's commands
// are not run and their parts say so. Snapshot.Freshness gives the oldest
// read time of the parts an answer uses.
package cluster

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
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

// minInterval is the shortest status cadence (a variable for tests).
var minInterval = 2 * time.Second

const (
	defaultInterval      = 10 * time.Second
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
	r      cephcmd.Runner
	opts   Options
	now    func() time.Time
	jitter func(time.Duration) time.Duration

	mu sync.Mutex // guards st, subs and publishing; never held during a command
	st *state
	// staged keep the reads of a pass whose answers carry no fsid until
	// status confirms the fsid after them; guarded by mu, used in the parts lane.
	staged []func()
	latest atomic.Pointer[Snapshot]
	subs   map[chan *Snapshot]struct{}

	statusLane sync.Mutex // the status command
	partsLane  sync.Mutex // every other command, one at a time

	loops     sync.Once
	kick      chan struct{} // status lane to parts lane: status was read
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
	c := &Cluster{r: r, opts: opts, now: time.Now, jitter: jitter, done: make(chan struct{}), kick: make(chan struct{}, 1),
		subs: map[chan *Snapshot]struct{}{}}
	c.stop, c.stopFunc = context.WithCancel(context.Background())
	c.st = newState()
	c.st.interval = opts.Interval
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

// jitter lengthens a delay by 0 to 20 %, so that the clusters of one plugin
// and the parts of one cluster do not fall into step. It never shortens a
// delay: the gaps and cadences are lower bounds.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return d + time.Duration(rand.Float64()*0.2*float64(d))
}

// FSID returns the cluster identity.
func (c *Cluster) FSID() string { return c.opts.ExpectedFSID }

// Close stops the lanes and Watch, and cancels the commands in flight. It
// does not close the Runner. It returns when no command of this cluster runs.
func (c *Cluster) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
		c.stopFunc()
	})
	waitIdle(&c.statusLane)
	waitIdle(&c.partsLane)
	return nil
}

// waitIdle returns when no command runs in the lane.
func waitIdle(lane *sync.Mutex) {
	lane.Lock()
	defer lane.Unlock()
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

// halted returns the error that ended the cluster for good: Close, or
// another cluster answering.
func (c *Cluster) halted() error {
	if c.closed() {
		return ErrClosed
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.wrong != nil {
		return c.st.wrong
	}
	return nil
}

// Snapshot reads `status`, then the parts that are due, and returns the
// newest snapshot. Failures of parts are in Snapshot.Parts and
// Snapshot.Conn; the error is non-nil only when ctx ends, after Close, or
// when another cluster answers (*FSIDMismatchError: the snapshot marks
// ConnMismatch, every part is stale, and no command runs again).
func (c *Cluster) Snapshot(ctx context.Context) (*Snapshot, error) {
	if err := c.readStatus(ctx); err != nil {
		return c.latest.Load(), err
	}
	if err := c.readParts(ctx); err != nil {
		return c.latest.Load(), err
	}
	return c.latest.Load(), nil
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

// acquire takes a lane unless ctx ends or the cluster is closed.
func (c *Cluster) acquire(ctx context.Context, lane *sync.Mutex) error {
	for {
		if c.closed() {
			return ErrClosed
		}
		if lane.TryLock() {
			if c.closed() {
				lane.Unlock()
				return ErrClosed
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return ErrClosed
		case <-time.After(5 * time.Millisecond):
		}
	}
}

// Watch sends each new snapshot: one after every `status` and one after
// every part read. The first value is the newest snapshot, when there is
// one. A slow receiver gets the newest snapshot (older unsent ones are
// dropped). The channel is closed when ctx ends or Close is called; it is
// not closed when the connection is lost or another cluster answers:
// Snapshot.Conn reports that. The first Watch starts the lanes, which run
// until Close.
func (c *Cluster) Watch(ctx context.Context) <-chan *Snapshot {
	in := make(chan *Snapshot, 1)
	out := make(chan *Snapshot, 1)
	c.mu.Lock()
	c.subs[in] = struct{}{}
	if s := c.latest.Load(); s != nil {
		in <- s
	}
	c.mu.Unlock()
	c.loops.Do(func() {
		go c.statusLoop()
		go c.partsLoop()
	})
	go func() {
		defer close(out)
		defer func() {
			c.mu.Lock()
			delete(c.subs, in)
			c.mu.Unlock()
		}()
		for {
			select {
			case s := <-in:
				select {
				case <-out:
				default:
				}
				out <- s
			case <-ctx.Done():
				return
			case <-c.done:
				return
			}
		}
	}()
	return out
}

// statusLoop reads status every Interval and wakes the parts lane.
func (c *Cluster) statusLoop() {
	for {
		start := time.Now()
		err := c.readStatus(c.stop)
		if err != nil && c.halted() != nil {
			return
		}
		select {
		case c.kick <- struct{}{}:
		default:
		}
		wait := max(c.opts.Interval-time.Since(start), c.opts.Interval/4)
		t := time.NewTimer(c.jitter(wait))
		select {
		case <-c.done:
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// partsLoop reads the parts that are due after each status read.
func (c *Cluster) partsLoop() {
	for {
		select {
		case <-c.done:
			return
		case <-c.kick:
		}
		if err := c.readParts(c.stop); err != nil && c.halted() != nil {
			return
		}
	}
}

// publish assembles a snapshot from the state and sends it to the watchers.
// c.mu must be held.
func (c *Cluster) publish(now time.Time) *Snapshot {
	c.st.seq++
	snap := c.assemble(now)
	c.latest.Store(snap)
	for ch := range c.subs {
		select {
		case <-ch:
		default:
		}
		ch <- snap
	}
	return snap
}

// runParts executes one on-demand command in the parts lane.
func runParts[T any](ctx context.Context, c *Cluster, cmd cephcmd.Command[T]) (T, error) {
	var z T
	if err := c.halted(); err != nil {
		return z, err
	}
	if err := c.acquire(ctx, &c.partsLane); err != nil {
		return z, err
	}
	defer c.partsLane.Unlock()
	ctx, cancel := c.bind(ctx)
	defer cancel()
	c.mu.Lock()
	rel := c.st.release()
	c.mu.Unlock()
	v, _, err := cephcmd.Run(ctx, c.r, rel, cmd)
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
	return runParts(ctx, c, cmd)
}

// SafeToDestroy asks the cluster whether the OSDs can be destroyed without
// reducing data durability. It changes nothing.
func (c *Cluster) SafeToDestroy(ctx context.Context, ids []int32) (*cephcmd.SafeToDestroyReport, error) {
	cmd, err := cephcmd.OSDSafeToDestroy(ids)
	if err != nil {
		return nil, err
	}
	return runParts(ctx, c, cmd)
}

// PGsInState lists PGs in any of the states (problem states only), at most
// limit rows, with object counts and stamps.
func (c *Cluster) PGsInState(ctx context.Context, states []cephcmd.PGState, limit int) (*cephcmd.PGListReport, error) {
	cmd, err := cephcmd.PGLsByState(states, limit)
	if err != nil {
		return nil, err
	}
	return runParts(ctx, c, cmd)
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

// partOrder is the order of a parts pass: the monitor parts, the OSD map
// first, then the manager parts, so that a manager that does not answer
// holds no monitor part back.
var partOrder = func() []Part {
	out := []Part{PartOSDMap}
	for _, mgr := range []bool{false, true} {
		for _, p := range Parts() {
			if p != PartStatus && p != PartOSDMap && managerPart(p) == mgr {
				out = append(out, p)
			}
		}
	}
	return out
}()

// managerPart reports whether every command of the part is served by the
// manager, so that the part cannot be read without an active one.
func managerPart(p Part) bool {
	for _, n := range partCommands[p] {
		if spec, ok := cephcmd.Lookup(n); !ok || spec.Service != cephcmd.ServiceMgr {
			return false
		}
	}
	return len(partCommands[p]) > 0
}

// PartCommands returns the commands that fill a part.
func PartCommands(p Part) []cephcmd.Name { return slices.Clone(partCommands[p]) }
