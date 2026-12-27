package cluster

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Limits of the refresh load. The status lane reads `status` once per
// Interval. Every other part is read at most once per minGap (longer after a
// slow or big read, up to maxGap); a failed read waits minGap, then twice as
// long each time, up to maxBackoff; a denied or unsupported one waits the
// slow interval. The OSD map part runs at most 3 attempts of 3 commands plus
// the tree. So with the default Interval of 10 s, in any minute:
//
//	status                                       6
//	16 other parts, at most 2 reads each        32
//	OSD map, up to 9 more commands per read     18
//	                                            --
//	WorstCaseCommandsPerMinute                  56
//
// On-demand queries (ok-to-stop, safe-to-destroy, pg ls) come on top.
const (
	minGap     = 30 * time.Second
	maxGap     = 10 * time.Minute
	maxBackoff = 5 * time.Minute
	// gapPerDuration and gapPerMiB lengthen the gap after a slow or big read.
	gapPerDuration = 20
	gapPerMiB      = 15 * time.Second

	WorstCaseCommandsPerMinute = 6 + 16*2 + 2*(maxMapAttempts*3+1-1)
)

// partState is the bookkeeping of one part.
type partState struct {
	Status
	lastAttempt time.Time
	// notBefore holds the part back: the gap after a read, or the backoff
	// after a failure.
	notBefore time.Time
	failures  int
	// suspect: the data may be out of date because the connection or the
	// manager was gone; read again as soon as the part may.
	suspect bool
}

// state is the last good data of every part. It is guarded by Cluster.mu.
type state struct {
	parts map[Part]*partState
	conn  Connection
	seq   uint64
	// wrong is set for good when another cluster answers.
	wrong *FSIDMismatchError
	// mgrSince is when the manager was first seen missing.
	mgrSince time.Time

	monRelease cephcmd.Release

	status   *cephcmd.StatusReport
	health   *cephcmd.HealthDetailReport
	osd      *cephcmd.OSDDumpReport
	crush    *cephcmd.CrushDump
	crushMap *placement.CrushMap
	tree     *cephcmd.OSDTreeReport
	crushErr string // why crushMap is nil
	place    *placement.Snapshot
	placeErr string
	// what confirmPlacement ran on last
	confirmedPlace *placement.Snapshot
	confirmedPGs   *cephcmd.PGBriefReport

	usage     *cephcmd.OSDDFReport
	pgs       *cephcmd.PGBriefReport
	pgsEpoch  uint32
	df        *cephcmd.DFReport
	poolIO    []cephcmd.PoolIO
	autoscale []cephcmd.AutoscaleRow
	balancer  *cephcmd.BalancerReport
	progress  *cephcmd.ProgressReport
	config    []cephcmd.ConfigEntry
	meta      []cephcmd.OSDMeta
	mons      *cephcmd.MonDumpReport
	mgrs      *cephcmd.MgrDumpReport
	fs        *cephcmd.FSDumpReport
	versions  *cephcmd.VersionsReport
	devices   []cephcmd.Device
	crashes   []cephcmd.Crash

	// change detectors taken from status when the dependent part was read
	healthFP   string
	pgStatesFP string
	progressFP string
	mgrFP      string
	monEpoch   uint64
	fsEpoch    uint64
	usageEpoch uint32
	dfEpoch    uint32
}

func newState() *state {
	s := &state{parts: map[Part]*partState{}, conn: Connection{State: ConnOK}}
	for _, p := range Parts() {
		s.parts[p] = &partState{Status: Status{State: StatePending, Commands: partCommands[p]}}
	}
	return s
}

// release returns the major release used to check the table: the lowest
// running daemon release when known, else the monitors' minimum release.
func (s *state) release() cephcmd.Release {
	if s.versions != nil {
		if rs := s.versions.Releases(); len(rs) > 0 {
			return rs[0]
		}
	}
	if s.status != nil {
		if r, ok := cephcmd.ParseReleaseName(s.status.MonMap.MinMonReleaseName); ok {
			return r
		}
	}
	return s.monRelease
}

// manager says whether the manager commands can run: false only when
// status says that no manager is active.
func (s *state) manager() bool {
	return s.status == nil || s.status.MgrMap == nil || s.status.MgrMap.Available
}

// causeOf maps a failed command to the cause code of its part.
func causeOf(kind cephcmd.Kind) string {
	switch kind {
	case cephcmd.KindTransport:
		return CauseConnectionLost
	case cephcmd.KindUnavailable:
		return CauseTimeout
	case cephcmd.KindDenied:
		return CauseDenied
	case cephcmd.KindUnsupported:
		return CauseUnsupported
	case cephcmd.KindNotFound:
		return CauseNotFound
	case cephcmd.KindMalformed:
		return CauseMalformed
	case cephcmd.KindTooLarge:
		return CauseTooLarge
	}
	return CauseFailed
}

// readGap is the time before a part that was read is read again.
func readGap(d time.Duration, bytes int) time.Duration {
	g := max(minGap, gapPerDuration*d, time.Duration(float64(gapPerMiB)*float64(bytes)/(1<<20)))
	return min(g, maxGap)
}

// backoff is the time before a part is tried again after its n-th failure
// in a row.
func backoff(n int) time.Duration {
	d := minGap
	for i := 1; i < n && d < maxBackoff; i++ {
		d *= 2
	}
	return min(d, maxBackoff)
}

// ok records a good read of p. c.mu must be held.
func (c *Cluster) ok(p Part, now time.Time, took time.Duration, bytes int) {
	ps := c.st.parts[p]
	ps.State, ps.Cause, ps.Detail = StateOK, "", ""
	ps.DataAt, ps.CheckedAt, ps.lastAttempt = now, now, now
	ps.failures, ps.suspect = 0, false
	if p != PartStatus {
		ps.notBefore = now.Add(c.jitter(readGap(took, bytes)))
	}
}

// fail records a failed read of p. c.mu must be held.
func (c *Cluster) fail(p Part, now time.Time, err error) {
	kind := cephcmd.KindOf(err)
	ps := c.st.parts[p]
	ps.CheckedAt, ps.lastAttempt = now, now
	ps.Cause, ps.Detail = causeOf(kind), err.Error()
	ps.failures++
	switch kind {
	case cephcmd.KindDenied:
		ps.State = StateDenied
	case cephcmd.KindUnsupported:
		ps.State = StateUnsupported
	default:
		if ps.HasData() {
			ps.State = StateStale
		} else {
			ps.State = StateFailed
		}
	}
	if p == PartStatus {
		return
	}
	wait := backoff(ps.failures)
	if kind == cephcmd.KindDenied || kind == cephcmd.KindUnsupported {
		wait = c.opts.SlowInterval
	}
	ps.notBefore = now.Add(c.jitter(wait))
}

// inconsistent records that a multi-command part could not be read at one
// epoch. c.mu must be held.
func (c *Cluster) inconsistent(p Part, now time.Time, detail string) {
	ps := c.st.parts[p]
	ps.CheckedAt, ps.lastAttempt = now, now
	ps.Cause, ps.Detail = CauseInconsistent, detail
	ps.failures++
	if ps.HasData() {
		ps.State = StateStale
	} else {
		ps.State = StateFailed
	}
	ps.notBefore = now.Add(c.jitter(backoff(ps.failures)))
}

// suspectAll marks every part (or the manager parts) for a new read when
// the connection or the manager returns. c.mu must be held.
func (c *Cluster) suspectAll(managerOnly bool) {
	for p, ps := range c.st.parts {
		if p != PartStatus && (!managerOnly || managerPart(p)) && ps.HasData() {
			ps.suspect = true
		}
	}
}

// due decides whether to read a part now. c.mu must be held.
func (c *Cluster) due(p Part, now time.Time, changed bool, every time.Duration) bool {
	ps := c.st.parts[p]
	if now.Before(ps.notBefore) {
		return false
	}
	if ps.State != StateOK || ps.suspect {
		return true
	}
	return changed || (every > 0 && now.Sub(ps.lastAttempt) >= every)
}

// wrongCluster ends the cluster for good: another cluster answers. c.mu
// must be held.
func (c *Cluster) wrongCluster(now time.Time, actual string) *FSIDMismatchError {
	if c.st.wrong == nil {
		c.st.wrong = &FSIDMismatchError{Expected: c.opts.ExpectedFSID, Actual: actual}
		c.st.conn = Connection{State: ConnMismatch, Since: now, Detail: c.st.wrong.Error(), ActualFSID: actual}
	}
	return c.st.wrong
}

// readStatus runs the status lane once: read `status`, record it, publish.
func (c *Cluster) readStatus(ctx context.Context) error {
	if err := c.halted(); err != nil {
		return err
	}
	if err := c.acquire(ctx, &c.statusLane); err != nil {
		return err
	}
	defer c.statusLane.Unlock()
	ctx, cancel := c.bind(ctx)
	defer cancel()
	c.mu.Lock()
	rel := c.st.release()
	c.mu.Unlock()

	status, _, err := cephcmd.Run(ctx, c.r, rel, cephcmd.Status())

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.wrong != nil {
		return c.st.wrong
	}
	now := c.now()
	st := c.st
	if err != nil {
		kind := cephcmd.KindOf(err)
		if kind == cephcmd.KindCanceled {
			if c.closed() {
				return ErrClosed
			}
			return ctx.Err()
		}
		c.fail(PartStatus, now, err)
		var conn ConnState
		switch kind {
		case cephcmd.KindTransport:
			conn = ConnLost
		case cephcmd.KindUnavailable:
			conn = ConnNoQuorum
		}
		if conn != "" {
			if st.conn.State != conn {
				st.conn = Connection{State: conn, Since: now}
			}
			st.conn.Detail = err.Error()
			c.suspectAll(false)
		}
		c.publish(now)
		return nil
	}
	if status.FSID != c.opts.ExpectedFSID {
		wrong := c.wrongCluster(now, status.FSID)
		c.publish(now)
		return wrong
	}
	hadManager := st.manager()
	st.status = status
	st.conn = Connection{State: ConnOK}
	c.ok(PartStatus, now, 0, 0)
	switch {
	case !st.manager() && st.mgrSince.IsZero():
		st.mgrSince = now
		c.suspectAll(true)
	case st.manager():
		st.mgrSince = time.Time{}
	}
	if !hadManager && st.manager() {
		c.suspectAll(true)
	}
	c.publish(now)
	return nil
}

// errStop ends a parts pass early: the connection is gone or ctx ended.
var errStop = errors.New("cluster: parts pass stopped")

// step is one part of the parts lane.
type step struct {
	part  Part
	every time.Duration
	// changed says, from status, that the part's data changed since it
	// was read; fp is what to remember once it is read.
	changed bool
	read    func(ctx context.Context, rel cephcmd.Release) error
}

// readParts runs the parts lane once: every part that is due, one command
// at a time, publishing after each part.
func (c *Cluster) readParts(ctx context.Context) error {
	if err := c.halted(); err != nil {
		return err
	}
	if err := c.acquire(ctx, &c.partsLane); err != nil {
		return err
	}
	defer c.partsLane.Unlock()
	ctx, cancel := c.bind(ctx)
	defer cancel()
	for _, p := range Parts() {
		if p == PartStatus {
			continue
		}
		c.mu.Lock()
		if c.st.wrong != nil {
			c.mu.Unlock()
			return c.st.wrong
		}
		if c.st.conn.State != ConnOK {
			c.mu.Unlock()
			return nil
		}
		now := c.now()
		s, ok := c.stepOf(p)
		if ok && managerPart(p) && !c.st.manager() {
			ok = false
		}
		if ok && !c.due(p, now, s.changed, s.every) {
			ok = false
		}
		rel := c.st.release()
		c.mu.Unlock()
		if !ok {
			continue
		}
		if err := s.read(ctx, rel); err != nil {
			if errors.Is(err, errStop) {
				if ctx.Err() != nil && c.closed() {
					return ErrClosed
				}
				return ctx.Err()
			}
			return err
		}
	}
	return c.confirmPlacement(ctx)
}

// readOne runs one command of a part and records the result: set stores the
// value (c.mu held). It returns errStop when the pass must end.
func readOne[T any](c *Cluster, ctx context.Context, rel cephcmd.Release, p Part, cmd cephcmd.Command[T], set func(T)) error {
	start := time.Now()
	v, raw, err := cephcmd.Run(ctx, c.r, rel, cmd)
	took := time.Since(start)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if err != nil {
		return c.failed(p, now, err)
	}
	set(v)
	c.ok(p, now, took, len(raw))
	c.publish(now)
	return nil
}

// failed records a failed command of a part and decides whether the pass
// goes on. c.mu must be held.
func (c *Cluster) failed(p Part, now time.Time, err error) error {
	switch cephcmd.KindOf(err) {
	case cephcmd.KindCanceled:
		return errStop
	case cephcmd.KindTransport:
		c.fail(p, now, err)
		if c.st.conn.State != ConnLost {
			c.st.conn = Connection{State: ConnLost, Since: now}
		}
		c.st.conn.Detail = err.Error()
		c.suspectAll(false)
		c.publish(now)
		return errStop
	}
	c.fail(p, now, err)
	c.publish(now)
	return nil
}

// stepOf returns how to read a part. c.mu must be held.
func (c *Cluster) stepOf(p Part) (step, bool) {
	st, opts := c.st, c.opts
	var epoch uint32
	var healthFP, pgFP, progFP, mgrFP string
	var monEpoch, fsEpoch uint64
	fresh := st.status != nil && st.parts[PartStatus].State == StateOK
	if st.status != nil {
		s := st.status
		epoch = s.OSDMap.Epoch
		healthFP = healthFingerprint(s.Health)
		pgFP = pgStatesFingerprint(s.PGMap.PGsByState)
		progFP = progressFingerprint(s.ProgressEvents)
		mgrFP = mgrFingerprint(s.MgrMap)
		monEpoch = s.MonMap.Epoch
		if s.FSMap != nil {
			fsEpoch = s.FSMap.Epoch
		}
	}
	epochChanged := fresh && (st.osd == nil || st.osd.Epoch != epoch)
	simple := func(every time.Duration, changed bool, read func(context.Context, cephcmd.Release) error) (step, bool) {
		return step{part: p, every: every, changed: changed, read: read}, true
	}
	switch p {
	case PartVersions:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.Versions(), func(v *cephcmd.VersionsReport) { st.versions = v })
		})
	case PartHealth:
		return simple(opts.SlowInterval, fresh && healthFP != st.healthFP, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.HealthDetail(), func(v *cephcmd.HealthDetailReport) { st.health, st.healthFP = v, healthFP })
		})
	case PartOSDMap:
		return simple(opts.SlowInterval, epochChanged, c.readOSDMap)
	case PartPGs:
		return simple(opts.SlowInterval, fresh && (st.pgsEpoch != epoch || pgFP != st.pgStatesFP), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.PGDumpBrief(), func(v *cephcmd.PGBriefReport) {
				st.pgs, st.pgsEpoch, st.pgStatesFP = v, epoch, pgFP
			})
		})
	case PartUsage:
		return simple(opts.UsageInterval, fresh && st.usageEpoch != epoch, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.OSDDFTree(), func(v *cephcmd.OSDDFReport) { st.usage, st.usageEpoch = v, epoch })
		})
	case PartPoolUsage:
		return simple(opts.UsageInterval, fresh && st.dfEpoch != epoch, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.DFDetail(), func(v *cephcmd.DFReport) { st.df, st.dfEpoch = v, epoch })
		})
	case PartPoolIO:
		return simple(opts.UsageInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.PoolStats(), func(v []cephcmd.PoolIO) { st.poolIO = v })
		})
	case PartProgress:
		return simple(opts.SlowInterval, fresh && progFP != st.progressFP, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.Progress(), func(v *cephcmd.ProgressReport) { st.progress, st.progressFP = v, progFP })
		})
	case PartMons:
		return simple(opts.SlowInterval, fresh && monEpoch != st.monEpoch, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.MonDump(), func(v *cephcmd.MonDumpReport) { st.mons, st.monEpoch = v, monEpoch })
		})
	case PartMgrs:
		return simple(opts.SlowInterval, fresh && mgrFP != st.mgrFP, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.MgrDump(), func(v *cephcmd.MgrDumpReport) { st.mgrs, st.mgrFP = v, mgrFP })
		})
	case PartFS:
		return simple(opts.SlowInterval, fresh && fsEpoch != st.fsEpoch, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.FSDump(), func(v *cephcmd.FSDumpReport) { st.fs, st.fsEpoch = v, fsEpoch })
		})
	case PartAutoscale:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.AutoscaleStatus(), func(v []cephcmd.AutoscaleRow) { st.autoscale = v })
		})
	case PartBalancer:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.BalancerStatus(), func(v *cephcmd.BalancerReport) { st.balancer = v })
		})
	case PartMetadata:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.OSDMetadata(), func(v []cephcmd.OSDMeta) { st.meta = v })
		})
	case PartConfig:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.ConfigDump(), func(v []cephcmd.ConfigEntry) { st.config = v })
		})
	case PartDevices:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.DeviceLs(), func(v []cephcmd.Device) { st.devices = v })
		})
	case PartCrashes:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.CrashLs(), func(v []cephcmd.Crash) { st.crashes = v })
		})
	}
	return step{}, false
}

// confirmPlacement lets the reported PG sets settle what the maps leave open:
// an exception of the OSD map can name an OSD that was removed, whose reweight
// no command reports. The engine takes it as 0 and marks each PG that depends
// on it, until the cluster is seen to place those PGs in the same way.
func (c *Cluster) confirmPlacement(ctx context.Context) error {
	c.mu.Lock()
	place, pgs, epoch := c.st.place, c.st.pgs, c.st.pgsEpoch
	if place == nil || pgs == nil || epoch != place.Key().Epoch || (c.st.confirmedPlace == place && c.st.confirmedPGs == pgs) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	seen := make(map[placement.PGID]placement.PGStatus, len(pgs.PGs))
	for _, pg := range pgs.PGs {
		// The sets of these are not current.
		if cephcmd.HasState(pg.State, "unknown") || cephcmd.HasState(pg.State, "stale") {
			continue
		}
		seen[placement.PGID(pg.PGID)] = placement.PGStatus{State: pg.State, Acting: pg.Acting, Up: pg.Up}
	}
	// Without an answer the marks stay, which is the careful reading.
	ps, _, err := place.ConfirmAssumedReweights(ctx, seen)
	if err != nil {
		ps = place
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.place != place || c.st.pgs != pgs {
		return nil // newer data arrived meanwhile
	}
	c.st.place = ps
	c.st.confirmedPlace, c.st.confirmedPGs = ps, pgs
	if ps != place {
		c.publish(c.now())
	}
	return nil
}

// readOSDMap reads `osd dump`, `osd crush dump` and `osd tree <epoch>` so
// that they describe one epoch. The tree is read at the dump's epoch. The
// CRUSH dump has no version of its own: when it must be read, `osd dump`
// is read again afterwards; an unchanged crush_version proves that the
// CRUSH dump in between belongs to it (CRUSH changes always raise it).
// Without crush_version the epoch must be unchanged instead.
func (c *Cluster) readOSDMap(ctx context.Context, rel cephcmd.Release) error {
	const p = PartOSDMap
	start := time.Now()
	bytes := 0
	fail := func(err error) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.failed(p, c.now(), err)
	}
	wrong := func(actual string) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		now := c.now()
		w := c.wrongCluster(now, actual)
		c.publish(now)
		return w
	}
	c.mu.Lock()
	prevCrush, prevMap, prevErr := c.st.crush, c.st.crushMap, c.st.crushErr
	var prevVersion *uint64
	if c.st.osd != nil {
		prevVersion = c.st.osd.CrushVersion
	}
	c.mu.Unlock()
	for attempt := 1; attempt <= maxMapAttempts; attempt++ {
		dump, dumpRaw, err := cephcmd.Run(ctx, c.r, rel, cephcmd.OSDDump())
		if err != nil {
			return fail(err)
		}
		bytes += len(dumpRaw)
		if dump.FSID != c.opts.ExpectedFSID {
			return wrong(dump.FSID)
		}
		crush, crushMap, crushErr := prevCrush, prevMap, prevErr
		reuse := crush != nil && dump.CrushVersion != nil && prevVersion != nil && *dump.CrushVersion == *prevVersion
		if !reuse {
			cd, cdRaw, err := cephcmd.Run(ctx, c.r, rel, cephcmd.OSDCrushDump())
			if err != nil {
				return fail(err)
			}
			again, againRaw, err := cephcmd.Run(ctx, c.r, rel, cephcmd.OSDDump())
			if err != nil {
				return fail(err)
			}
			bytes += len(cdRaw) + len(againRaw)
			same := false
			if dump.CrushVersion != nil && again.CrushVersion != nil {
				same = *dump.CrushVersion == *again.CrushVersion
			} else {
				same = dump.Epoch == again.Epoch
			}
			if !same {
				c.mu.Lock()
				c.inconsistent(p, c.now(), fmt.Sprintf("CRUSH map changed while reading (attempt %d of %d)", attempt, maxMapAttempts))
				c.mu.Unlock()
				continue
			}
			dump, dumpRaw = again, againRaw
			crush, crushErr = cd, ""
			if crushMap, err = placement.ParseCrushMap(cdRaw); err != nil {
				crushMap, crushErr = nil, err.Error()
			}
		}
		tree, treeRaw, err := cephcmd.Run(ctx, c.r, rel, cephcmd.OSDTree(dump.Epoch))
		if err != nil {
			return fail(err)
		}
		bytes += len(treeRaw)
		var place *placement.Snapshot
		placeErr := ""
		if crushMap == nil {
			placeErr = crushErr
		} else if om, err := placement.ParseOSDMap(dumpRaw); err != nil {
			placeErr = err.Error()
		} else if pt, err := placement.ParseOSDTree(treeRaw); err != nil {
			placeErr = err.Error()
		} else if ps, err := placement.New(crushMap, om, pt, c.opts.Placement); err != nil {
			placeErr = err.Error()
		} else {
			place = ps
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		st := c.st
		st.osd, st.crush, st.crushMap, st.crushErr, st.tree = dump, crush, crushMap, crushErr, tree
		st.place, st.placeErr = place, placeErr
		now := c.now()
		c.ok(p, now, time.Since(start), bytes)
		c.publish(now)
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.publish(c.now())
	return nil
}

// ---- fingerprints of status fields ---------------------------------------------

func healthFingerprint(h cephcmd.HealthSummary) string {
	var b strings.Builder
	b.WriteString(h.Status)
	for _, c := range h.Checks {
		b.WriteByte('|')
		b.WriteString(c.Code)
		b.WriteByte(':')
		b.WriteString(c.Severity)
		b.WriteByte(':')
		b.WriteString(c.Message)
		if c.Muted {
			b.WriteString(":m")
		}
	}
	for _, m := range h.Mutes {
		b.WriteString("|mute:")
		b.WriteString(m.Code)
	}
	return b.String()
}

func pgStatesFingerprint(sc []cephcmd.StateCount) string {
	var b strings.Builder
	for _, s := range sc {
		b.WriteString(s.State)
		b.WriteByte('=')
		b.WriteString(strconv.FormatUint(s.Count, 10))
		b.WriteByte('|')
	}
	return b.String()
}

func progressFingerprint(ev []cephcmd.StatusProgressEvent) string {
	var b strings.Builder
	for _, e := range ev {
		b.WriteString(e.ID)
		b.WriteByte('=')
		b.WriteString(strconv.FormatFloat(e.Progress, 'g', 4, 64))
		b.WriteByte('|')
	}
	return b.String()
}

func mgrFingerprint(m *cephcmd.StatusMgrMap) string {
	if m == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%t|%v|", m.Available, m.NumStandbys != nil && *m.NumStandbys > 0)
	if m.NumStandbys != nil {
		b.WriteString(strconv.Itoa(*m.NumStandbys))
	}
	b.WriteString(strings.Join(m.Modules, ","))
	return b.String()
}
