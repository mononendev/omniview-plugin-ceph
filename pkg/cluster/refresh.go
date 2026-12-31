package cluster

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Limits of the refresh load. The status lane reads `status` once per
// Interval. Every other part is read at most once per minGap (longer after a
// slow or big read, up to maxGap). When status reports a change of the OSD
// map, the PG states or the health, those parts are read again after
// changeFloor instead (longer after a slow or big read: the long gap stays
// for expensive reads). An OSD map read that needed another attempt waits
// mapCommandSpacing for each command it ran (2.5 s, 10 s for the usual 4),
// so that the OSD map runs fewer than 24 commands a minute plus one read of
// at most 10. A failed read waits minGap, then twice as long each time, up
// to maxBackoff; a denied or unsupported one waits the slow interval. A pass
// that read parts whose answers carry no fsid reads `status` once more for
// the monitor parts and once for the manager parts, before their data is
// kept. So with the default Interval of 10 s, in any minute:
//
//	status                                                6
//	status after a pass, at most 2 per pass              12
//	OSD map on change: < 24 + one read of 10 commands    33
//	PGs, PG details and health on change: 6 reads each   18
//	14 other parts, at most 2 reads each                 28
//	cluster log, at most 2 reads of 2 commands each       4
//	                                                     --
//	WorstCaseCommandsPerMinute                          101
//
// Nothing else runs: there are no on-demand queries.
const (
	minGap     = 30 * time.Second
	maxGap     = 10 * time.Minute
	maxBackoff = 5 * time.Minute
	// gapPerDuration and gapPerMiB lengthen the gap after a slow or big read.
	gapPerDuration = 20
	gapPerMiB      = 15 * time.Second
	// changeFloor, changePerDuration and changePerMiB make the gap of a
	// part that status reports as changed.
	changeFloor       = 10 * time.Second
	changePerDuration = 5
	changePerMiB      = 5 * time.Second

	// mapCommandSpacing is the time an OSD map read waits on a change for
	// each command it ran, after a read that needed another attempt.
	mapCommandSpacing = changeFloor / 4

	WorstCaseCommandsPerMinute = 6 + 2*6 + (24 - 1 + maxMapAttempts*3 + 1) + 3*6 + 14*2 + 2*2
)

// fastOnChange are the parts read after changeFloor when status reports a
// change: what shows an OSD that just failed.
func fastOnChange(p Part) bool {
	return p == PartOSDMap || p == PartPGs || p == PartPGDetails || p == PartHealth
}

// changeGap is the time before a part of fastOnChange that was read is read
// again when status reports a change.
func changeGap(d time.Duration, bytes int) time.Duration {
	g := max(changeFloor, changePerDuration*d, time.Duration(float64(changePerMiB)*float64(bytes)/(1<<20)))
	return min(g, maxGap)
}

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
	// changeAt is when a part of fastOnChange may be read again because
	// status reports a change; zero for the others.
	changeAt time.Time
	// readStart is when the command of the last good read started, and
	// readAfter the number of status reads done by then: its answer is at
	// least as new as each of them.
	readStart time.Time
	readAfter uint64
	// mark is what status said at the start of the read kept.
	mark *StatusMark
}

// state is the last good data of every part. It is guarded by Cluster.mu.
type state struct {
	parts map[Part]*partState
	conn  Connection
	seq   uint64
	// okSince is when the connection last became ok; lastReset when the
	// gaps were last reset after a break; resetPending: a break was followed
	// by no reset yet.
	okSince, lastReset time.Time
	resetPending       bool
	// refusal is the error of the last status that the cluster refused,
	// until a status succeeds again.
	refusal string
	// wrong is set for good when another cluster answers.
	wrong *FSIDMismatchError
	// mgrSince is when the manager was first seen missing.
	mgrSince time.Time

	monRelease cephcmd.Release

	status   *cephcmd.StatusReport
	statusAt time.Time // when status was read
	// statusStarted is when the command of the status held began, on the real clock: an older read does not replace it.
	statusStarted time.Time
	health        *cephcmd.HealthDetailReport
	osd           *cephcmd.OSDDumpReport
	crush         *cephcmd.CrushDump
	crushMap      *placement.CrushMap
	tree          *cephcmd.OSDTreeReport
	crushErr      string // why crushMap is nil
	place         *placement.Snapshot
	placeErr      string
	// what confirmPlacement ran on last
	confirmedPlace *placement.Snapshot
	confirmedPGs   *cephcmd.PGBriefReport

	usage    *cephcmd.OSDDFReport
	pgs      *cephcmd.PGBriefReport
	pgsEpoch uint32
	// pgsUnconfirmed: the last PG read is the first at a new epoch.
	pgsUnconfirmed bool
	pgDetails      *cephcmd.PGDetailReport
	// pgDetailsEpoch is the OSD map epoch current when pgDetails was read, as pgsEpoch.
	pgDetailsEpoch uint32
	// located are the last details that located the objects of each PG that is not clean in the PG list. Replaced, never
	// changed: snapshots share it.
	located   map[cephcmd.PGID]cephcmd.PGDetail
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
	log       *cephcmd.LogReport
	// logFlags are the flags of the OSD map when the log was read, and logDown its down OSDs: the log is read again when
	// they change.
	logFlags, logDown string
	// osdUp maps each OSD to the time, by the monitors' clock, of the newest OSD map that this connection read with it up:
	// it went down after that. osdDown maps each down OSD whose down epoch is a map that this connection read to that
	// map's time: when it went down.
	osdUp   map[int32]time.Time
	osdDown map[int32]downMark
	// firstSeen are the keys of Times.Seen: when this connection first saw each check, flag and down OSD.
	firstSeen map[string]time.Time
	// undated are the raised checks, set flags and down OSDs ("check:CODE", "flag:NAME", DownKey) that the long read of
	// the log did not date: it is not read again for them until they clear.
	undated map[string]bool
	// degraded is the count of degraded objects of the last status while PG_DEGRADED is raised, and degradedFell when
	// it last fell: whether a recovery makes progress.
	degraded     *uint64
	degradedFell *time.Time

	// interval is the status cadence: values that change all the time are
	// current while they are less than one interval older than a change.
	interval time.Duration
	// statusLimit is the age of the last good status up to which it proves
	// a part current: the longest regular gap between two status reads.
	statusLimit time.Duration
	// seen holds the versions of the newest status and when status first
	// reported each of them.
	seen versions
	// statusReads counts the good status reads; seenIn holds the read that
	// first reported each present version, seenAt its time.
	statusReads uint64
	seenIn      seenMarks[uint64]
	seenAt      seenMarks[time.Time]
}

// seenMarks hold one mark for each version that status reports.
type seenMarks[T any] struct {
	epoch, healthCodes, healthText, checkCodes, pgStates, progress, mgr, mon, fs T
}

// see records the versions of a new status read at now. c.mu must be held.
func (s *state) see(now time.Time) {
	v := s.reported()
	first := s.statusReads == 0
	s.statusReads++
	mark := func(changed bool, in *uint64, at *time.Time) {
		if first || changed {
			*in, *at = s.statusReads, now
		}
	}
	in, at := &s.seenIn, &s.seenAt
	mark(v.epoch != s.seen.epoch, &in.epoch, &at.epoch)
	mark(v.healthCodes != s.seen.healthCodes, &in.healthCodes, &at.healthCodes)
	mark(v.health != s.seen.health, &in.healthText, &at.healthText)
	mark(v.checkCodes != s.seen.checkCodes, &in.checkCodes, &at.checkCodes)
	mark(v.pgStates != s.seen.pgStates, &in.pgStates, &at.pgStates)
	mark(v.progress != s.seen.progress, &in.progress, &at.progress)
	mark(v.mgr != s.seen.mgr, &in.mgr, &at.mgr)
	mark(v.monEpoch != s.seen.monEpoch, &in.mon, &at.mon)
	mark(v.fsEpoch != s.seen.fsEpoch, &in.fs, &at.fs)
	s.seen = v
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
	ps.DataAt, ps.CheckedAt = now, now
	ps.failures, ps.suspect = 0, false
	c.gap(p, now, took, bytes)
}

// gap holds a part back after a read that ran to its end, kept or not: the
// gap grows with the time and the size of the read. c.mu must be held.
func (c *Cluster) gap(p Part, now time.Time, took time.Duration, bytes int) {
	ps := c.st.parts[p]
	ps.lastAttempt = now
	if p != PartStatus {
		ps.notBefore = now.Add(c.jitter(readGap(took, bytes)))
	}
	if fastOnChange(p) {
		ps.changeAt = now.Add(c.jitter(changeGap(took, bytes)))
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
	fast := changed && ps.failures == 0 && !ps.changeAt.IsZero() && !now.Before(ps.changeAt)
	if now.Before(ps.notBefore) && !fast {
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

	startedAt := time.Now()
	status, _, sl, err := run(c, ctx, rel, cephcmd.Status())

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.wrong != nil {
		return c.st.wrong
	}
	now := c.now()
	if sl != nil {
		now, startedAt = sl.at, sl.started
	}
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
		var ce *cephcmd.Error
		switch {
		case kind == cephcmd.KindTransport:
			conn = ConnLost
		case kind == cephcmd.KindUnavailable && errors.As(err, &ce) && ce.TimeLimit:
			// Only Ceph's own answer proves that the monitors do not answer.
			conn = ConnNoAnswer
		case kind == cephcmd.KindUnavailable:
			conn = ConnNoQuorum
		}
		if kind == cephcmd.KindDenied {
			st.refusal = err.Error()
		}
		if conn != "" {
			if st.conn.State != conn {
				st.conn = Connection{State: conn, Since: now}
			}
			st.conn.Detail = err.Error()
			st.conn.Busy = conn == ConnNoAnswer && errors.Is(err, cephcmd.ErrUploading)
			if st.refusal != "" && conn == ConnNoQuorum {
				// Without a key ceph sometimes prints only "timed out": the refusal is the more likely cause.
				st.conn.Detail += "; before this, ceph refused the key of this connection (" + st.refusal + "), which is the more likely cause"
			}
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
	if startedAt.Before(st.statusStarted) {
		// A read of `status` that began before the one held (a confirmation of a batch that came after the status lane's
		// own newer read) is no newer data: it only confirms the cluster for the pass.
		return nil
	}
	st.statusStarted = startedAt
	c.acceptStatus(now, status)
	return nil
}

// acceptStatus records a status of this cluster that was read at now, and publishes. c.mu must be held.
func (c *Cluster) acceptStatus(now time.Time, status *cephcmd.StatusReport) {
	st := c.st
	hadManager := st.manager()
	recovered := st.conn.State != ConnOK
	refused := st.refusal != ""
	st.refusal = ""
	st.status, st.statusAt = status, now
	st.noteProgress(now)
	st.see(now)
	st.conn = Connection{State: ConnOK}
	switch {
	case refused:
		// The key works again: the parts it refused are read in the next pass, not after the slow interval.
		st.okSince = now
		c.resetGaps(now, true)
	case recovered:
		st.okSince = now
		// A single break is followed at once; on a link that flaps, only after one interval without a break.
		st.resetPending = true
		if st.lastReset.IsZero() || now.Sub(st.lastReset) >= resetWindow {
			c.resetGaps(now, false)
		}
	case st.resetPending && now.Sub(st.okSince) >= c.opts.Interval:
		c.resetGaps(now, false)
	}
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
}

// resetWindow is the shortest time between two resets of the gaps that
// follow a break of the connection without one interval of good connection.
const resetWindow = time.Minute

// resetGaps lets every part be read again as soon as a pass reaches it: what
// failed or was slow while the connection was bad says nothing about the
// cluster. denied: also the parts that were refused, when the refusal was
// the key's and the key works again. c.mu must be held.
func (c *Cluster) resetGaps(now time.Time, denied bool) {
	st := c.st
	for p, ps := range st.parts {
		if p != PartStatus && (denied || ps.State != StateDenied) && ps.State != StateUnsupported {
			ps.notBefore, ps.changeAt, ps.failures = time.Time{}, time.Time{}, 0
		}
	}
	st.lastReset, st.resetPending = now, false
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
	for {
		err := c.readPass(ctx)
		if !errors.Is(err, errInvalidated) {
			return err
		}
		// The cluster was changed during the pass: what it read is not used. With several changes in a row, the pass
		// starts again once, after the last of them.
		for {
			seen := c.gen.Load()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.done:
				return ErrClosed
			case <-time.After(changeSettle):
			}
			if c.gen.Load() == seen {
				break
			}
		}
	}
}

// errInvalidated ends a parts pass at its next part: a change was made to the cluster (Invalidate).
var errInvalidated = errors.New("cluster: parts pass ended, the cluster was changed")

// changeSettle is how long after a change the next pass waits for a further one (a variable for tests).
var changeSettle = 300 * time.Millisecond

func (c *Cluster) readPass(ctx context.Context) error {
	if err := c.halted(); err != nil {
		return err
	}
	if err := c.acquire(ctx, &c.partsLane); err != nil {
		return err
	}
	defer c.partsLane.Unlock()
	ctx, cancel := c.bind(ctx)
	defer cancel()
	defer func() {
		c.mu.Lock()
		c.staged, c.stagedPGs = nil, nil
		c.mu.Unlock()
	}()
	var batches *plan
	c.mu.Lock()
	c.passGen = c.gen.Load()
	c.mu.Unlock()
	// mgrTimedOut: a manager command of this pass timed out; the other
	// manager parts wait for the next pass.
	mgrTimedOut := false
	order := slices.Clone(partOrder)
	c.mu.Lock()
	// The manager parts tried longest ago go first, so that one that times out does not hold the others back.
	first := slices.IndexFunc(order, managerPart)
	// the placement groups stay first, the other manager parts go by the time of their last try
	slices.SortStableFunc(order[first+2:], func(a, b Part) int {
		return c.st.parts[a].lastAttempt.Compare(c.st.parts[b].lastAttempt)
	})
	c.mu.Unlock()
	// The commands of the pass are read in one or two batches, planned now; the loop below asks for them as before.
	c.mu.Lock()
	pending := 0
	for _, p := range order {
		if c.st.parts[p].State == StatePending {
			pending++
		}
	}
	// A pass that reads most parts for the first time confirms and publishes the first parts at once (earlyCommit); any
	// other pass confirms once for the monitor parts and once for the manager parts, as it always did.
	c.cold = pending >= batchParallelParts
	c.mu.Unlock()
	if batches = c.planBatch(ctx, order); batches != nil {
		ctx = context.WithValue(ctx, planKey{}, batches)
		defer batches.close()
	}
	// errEnd ends the pass without an error: the connection is not ok any more.
	errEnd := errors.New("end of the pass")
	// part reads one part of the pass if it is due.
	part := func(p Part) error {
		c.mu.Lock()
		if c.gen.Load() != c.passGen {
			c.mu.Unlock()
			return errInvalidated
		}
		if c.st.wrong != nil {
			c.mu.Unlock()
			return c.st.wrong
		}
		if c.st.conn.State != ConnOK {
			c.mu.Unlock()
			return errEnd
		}
		now := c.now()
		s, ok := c.stepOf(p)
		if ok && managerPart(p) && (!c.st.manager() || mgrTimedOut) {
			ok = false
		}
		if ok && !c.due(p, now, s.changed, s.every) {
			ok = false
		}
		rel := c.st.release()
		failures := c.st.parts[p].failures
		c.mu.Unlock()
		if !ok {
			return c.commitEarly(ctx, p)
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
		if managerPart(p) {
			c.mu.Lock()
			ps := c.st.parts[p]
			mgrTimedOut = mgrTimedOut || (ps.failures > failures && ps.Cause == CauseTimeout)
			c.mu.Unlock()
		}
		return c.commitEarly(ctx, p)
	}
	done := map[Part]bool{}
	for i, p := range order {
		if i == first {
			if err := c.commit(ctx, "mon2"); err != nil {
				return err
			}
		}
		if done[p] {
			continue
		}
		if err := part(p); err != nil {
			if err == errEnd {
				return nil
			}
			return err
		}
		// With two batches the manager's batch is far ahead by now: the placement groups, which a source of the host
		// waits for, are taken as soon as the first monitor parts are, when their answers are there (never waited for,
		// so that a manager that hangs holds no monitor part back).
		if c.cold && earlyCommit[p] == "mon1" && batches != nil && batches.mgrEarlyReady() {
			for _, q := range []Part{PartPGs, PartPGDetails} {
				done[q] = true
				if err := part(q); err != nil {
					if err == errEnd {
						return nil
					}
					return err
				}
			}
		}
	}
	if err := c.commit(ctx, "mgr2"); err != nil {
		return err
	}
	return c.confirmPlacement(ctx)
}

// commitEarly confirms and publishes what the pass staged so far when p is the end of the first monitor parts or the
// first manager parts.
func (c *Cluster) commitEarly(ctx context.Context, p Part) error {
	if label, ok := earlyCommit[p]; ok && c.cold {
		return c.commit(ctx, label)
	}
	return nil
}

// commit keeps the staged reads of the pass when `status`, read after them,
// still reports this cluster. Otherwise they are dropped and nothing of them
// is published: without that status, an answer that carries no fsid may be
// another cluster's. A dropped read still waits its gap, so that a link that
// flaps does not read a part on every pass.
func (c *Cluster) commit(ctx context.Context, label string) error {
	c.mu.Lock()
	n := len(c.staged)
	if gen := c.gen.Load(); n > 0 && c.passGen != gen {
		// The cluster was changed after the pass began: what it read describes the cluster before. Nothing of it is kept,
		// and nothing holds the parts back from being read again.
		c.staged, c.stagedPGs, c.passGen = nil, nil, gen
		c.mu.Unlock()
		// The status of the cluster now says what has changed; the pass starts again.
		if err := c.readStatus(ctx); err != nil {
			return err
		}
		return errInvalidated
	}
	c.mu.Unlock()
	if n == 0 {
		return nil
	}
	// The read of `status` that confirms the pass is the one planned after its commands, when there is one.
	err := c.readStatus(context.WithValue(ctx, labelKey{}, label))
	c.mu.Lock()
	defer c.mu.Unlock()
	staged := c.staged
	c.staged, c.stagedPGs = nil, nil
	if err != nil || c.st.conn.State != ConnOK || c.st.parts[PartStatus].State != StateOK {
		for _, r := range staged {
			r.drop()
		}
		return err
	}
	for _, r := range staged {
		r.keep()
	}
	c.publish(c.now())
	return nil
}

// stagedRead is a read of a pass that waits for commit: keep stores it, drop
// only holds its part back for its gap. Both need c.mu.
type stagedRead struct {
	keep, drop func()
}

// readOne runs one command of a part. A failure is recorded at once; a good
// answer is staged: set stores the value (c.mu held) when commit keeps it.
// It returns errStop when the pass must end.
func readOne[T any](c *Cluster, ctx context.Context, rel cephcmd.Release, p Part, cmd cephcmd.Command[T], set func(T)) error {
	c.mu.Lock()
	began, after, mark := c.now(), c.st.statusReads, c.st.statusMark()
	c.mu.Unlock()
	start := time.Now()
	v, raw, sl, err := run(c, ctx, rel, cmd)
	took := time.Since(start)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if sl != nil {
		// The command was read earlier, in a batch: its time is the time of its read.
		began, after, mark, now, took = sl.began, sl.after, sl.mark, sl.at, sl.took
	}
	if err != nil {
		return c.failed(p, now, err)
	}
	if pgs, ok := any(v).(*cephcmd.PGBriefReport); ok {
		c.stagedPGs, c.stagedPGsStart, c.stagedPGsAfter = pgs, began, after
	}
	c.staged = append(c.staged, stagedRead{
		keep: func() {
			set(v)
			c.ok(p, now, took, len(raw))
			c.st.parts[p].readStart, c.st.parts[p].readAfter, c.st.parts[p].mark = began, after, mark
		},
		drop: func() { c.gap(p, now, took, len(raw)) },
	})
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

// versions are what status reports of the versions of the parts.
type versions struct {
	epoch uint32
	// healthCodes are the status and the checks without their texts, which
	// carry numbers that change all the time.
	healthCodes, health, pgStates, progress, mgr string
	// checkCodes are the codes of the health checks only.
	checkCodes        string
	monEpoch, fsEpoch uint64
}

// reported returns the versions of the newest status (zero without one).
func (s *state) reported() (v versions) {
	if s.status == nil {
		return v
	}
	r := s.status
	v.epoch = r.OSDMap.Epoch
	v.health = healthFingerprint(r.Health)
	v.healthCodes = healthCodes(r.Health)
	for _, c := range r.Health.Checks {
		v.checkCodes += c.Code + "|"
	}
	v.pgStates = pgStatesFingerprint(r.PGMap.PGsByState)
	v.progress = progressFingerprint(r.ProgressEvents)
	v.mgr = mgrFingerprint(r.MgrMap)
	v.monEpoch = r.MonMap.Epoch
	if r.FSMap != nil {
		v.fsEpoch = r.FSMap.Epoch
	}
	return v
}

// changed says that the data of part p is known to be older than what the
// newest status reports. A part is current when it was read after the status
// that first reported the present version, or when its own content is that
// version (the OSD map epoch). Values that change all the time (PG state
// counts, health texts with numbers, progress, usage between epochs) are
// current while they were read less than one interval before the status
// that first reported their present value. An OSD that changes state changes
// the epoch, which is never taken by age: the OSD map and the PGs follow it.
func (s *state) changed(p Part) bool {
	ps := s.parts[p]
	if s.status == nil || !ps.HasData() {
		return false
	}
	// before: the read started before the status that first reported the version.
	before := func(in uint64) bool { return ps.readAfter < in }
	// aged: and more than one interval before it.
	aged := func(in uint64, at time.Time) bool { return before(in) && at.Sub(ps.readStart) > s.interval }
	in, at := s.seenIn, s.seenAt
	switch p {
	case PartOSDMap:
		return s.osd == nil || s.osd.Epoch < s.seen.epoch
	case PartHealth:
		return before(in.healthCodes) || aged(in.healthText, at.healthText)
	case PartPGs:
		return before(in.epoch) || aged(in.pgStates, at.pgStates)
	case PartPGDetails:
		// Also when the PGs were read after the details.
		return before(in.epoch) || aged(in.pgStates, at.pgStates) || s.parts[PartPGs].readStart.After(ps.readStart)
	case PartUsage, PartPoolUsage:
		return aged(in.epoch, at.epoch)
	case PartProgress:
		return aged(in.progress, at.progress)
	case PartMons:
		return before(in.mon)
	case PartMgrs:
		return before(in.mgr)
	case PartFS:
		return before(in.fs)
	case PartAutoscale, PartBalancer, PartMetadata:
		// Pools, their settings, upmaps and OSDs change the OSD map epoch.
		return aged(in.epoch, at.epoch)
	case PartVersions:
		// A daemon that restarts with another version changes its map.
		return aged(in.epoch, at.epoch) || before(in.mon) || before(in.mgr)
	case PartDevices, PartCrashes:
		// A new crash or device warning raises a health check.
		return before(in.checkCodes)
	case PartLog:
		// A check that is raised or cleared, and a flag that is set or cleared, is a line of the log.
		return before(in.checkCodes) || (s.osd != nil && (s.logFlags != strings.Join(s.osd.Flags, ",") || s.logDown != downIDs(s.osd)))
	}
	return false
}

// stepOf returns how to read a part. c.mu must be held.
func (c *Cluster) stepOf(p Part) (step, bool) {
	st, opts := c.st, c.opts
	v := st.reported()
	epoch := v.epoch
	simple := func(every time.Duration, changed bool, read func(context.Context, cephcmd.Release) error) (step, bool) {
		return step{part: p, every: every, changed: changed, read: read}, true
	}
	switch p {
	case PartVersions:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.Versions(), func(v *cephcmd.VersionsReport) { st.versions = v })
		})
	case PartHealth:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.HealthDetail(), func(v *cephcmd.HealthDetailReport) { st.health = v })
		})
	case PartOSDMap:
		return simple(opts.SlowInterval, st.changed(p), c.readOSDMap)
	case PartPGs:
		// A first read at a new epoch is read once more, in case the manager was behind.
		return simple(opts.SlowInterval, st.changed(p) || st.pgsUnconfirmed, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.PGDumpBrief(), func(v *cephcmd.PGBriefReport) {
				st.pgsUnconfirmed = st.pgs != nil && st.pgsEpoch != epoch
				st.pgs, st.pgsEpoch = v, epoch
			})
		})
	case PartPGDetails:
		// Only from a good PG list, the one of this pass first: without a PG in a listed state no command runs, and
		// the list is empty from the moment of that PG list.
		pgs, began, after, changed := c.stagedPGs, c.stagedPGsStart, c.stagedPGsAfter, true
		if pgs == nil {
			pgs, began, after, changed = st.pgs, st.parts[PartPGs].readStart, st.parts[PartPGs].readAfter, st.changed(p)
			if pgs == nil || st.parts[PartPGs].State != StateOK {
				return step{}, false
			}
		}
		return simple(opts.SlowInterval, changed, func(ctx context.Context, rel cephcmd.Release) error {
			if slices.ContainsFunc(pgs.PGs, func(b cephcmd.PGBrief) bool { return cephcmd.InPGLs(b.State) }) {
				return readOne(c, ctx, rel, p, cephcmd.PGLsNotClean(), func(v *cephcmd.PGDetailReport) {
					st.pgDetails, st.pgDetailsEpoch = v, epoch
					st.remember(v)
				})
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			now := c.now()
			c.staged = append(c.staged, stagedRead{
				keep: func() {
					st.pgDetails, st.pgDetailsEpoch = &cephcmd.PGDetailReport{PGs: []cephcmd.PGDetail{}}, epoch
					c.ok(p, now, 0, 0)
					st.parts[p].readStart, st.parts[p].readAfter = began, after
				},
				drop: func() { c.gap(p, now, 0, 0) },
			})
			return nil
		})
	case PartUsage:
		return simple(opts.UsageInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.OSDDFTree(), func(v *cephcmd.OSDDFReport) { st.usage = v })
		})
	case PartPoolUsage:
		return simple(opts.UsageInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.DFDetail(), func(v *cephcmd.DFReport) { st.df = v })
		})
	case PartPoolIO:
		return simple(opts.UsageInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.PoolStats(), func(v []cephcmd.PoolIO) { st.poolIO = v })
		})
	case PartProgress:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.Progress(), func(v *cephcmd.ProgressReport) { st.progress = v })
		})
	case PartMons:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.MonDump(), func(v *cephcmd.MonDumpReport) { st.mons = v })
		})
	case PartMgrs:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.MgrDump(), func(v *cephcmd.MgrDumpReport) { st.mgrs = v })
		})
	case PartFS:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.FSDump(), func(v *cephcmd.FSDumpReport) { st.fs = v })
		})
	case PartAutoscale:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.AutoscaleStatus(), func(v []cephcmd.AutoscaleRow) { st.autoscale = v })
		})
	case PartBalancer:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.BalancerStatus(), func(v *cephcmd.BalancerReport) { st.balancer = v })
		})
	case PartMetadata:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.OSDMetadata(), func(v []cephcmd.OSDMeta) { st.meta = v })
		})
	case PartConfig:
		return simple(opts.SlowInterval, false, func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.ConfigDump(), func(v []cephcmd.ConfigEntry) { st.config = v })
		})
	case PartDevices:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.DeviceLs(), func(v []cephcmd.Device) { st.devices = v })
		})
	case PartCrashes:
		return simple(opts.SlowInterval, st.changed(p), func(ctx context.Context, rel cephcmd.Release) error {
			return readOne(c, ctx, rel, p, cephcmd.CrashLs(), func(v []cephcmd.Crash) { st.crashes = v })
		})
	case PartLog:
		// Read at the start and when something changes, never by age: the log says nothing new of what did not change.
		return simple(0, st.changed(p), c.readLog)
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
	c.mu.Lock()
	began, after, mark := c.now(), c.st.statusReads, c.st.statusMark()
	c.mu.Unlock()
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
	commands := 0
	// Commands that were read in a batch keep the time of their read: the start of the first, the end of the last. A read
	// that the pass made by itself is as late as it is.
	var first, last *slot
	direct := false
	note := func(sl *slot) {
		if sl == nil {
			direct = true
			return
		}
		if first == nil {
			first = sl
		}
		last = sl
	}
	for attempt := 1; attempt <= maxMapAttempts; attempt++ {
		commands++
		dump, dumpRaw, sl, err := run(c, ctx, rel, cephcmd.OSDDump())
		note(sl)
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
			commands += 2
			cd, cdRaw, sl, err := run(c, ctx, rel, cephcmd.OSDCrushDump())
			note(sl)
			if err != nil {
				return fail(err)
			}
			again, againRaw, sl, err := run(c, ctx, rel, cephcmd.OSDDump())
			note(sl)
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
		commands++
		tree, treeRaw, sl, err := run(c, ctx, rel, cephcmd.OSDTree(dump.Epoch))
		note(sl)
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
		st.noteOSDs(dump)
		now, took := c.now(), time.Since(start)
		if first != nil && !direct {
			// Every command of the part came from a batch.
			began, after, mark, now = first.began, first.after, first.mark, last.at
			took = last.at.Sub(first.at) + first.took
		} else if first != nil {
			began, after, mark = first.began, first.after, first.mark
		}
		c.ok(p, now, took, bytes)
		st.parts[p].readStart, st.parts[p].readAfter, st.parts[p].mark = began, after, mark
		if attempt > 1 {
			// A map that changed while it was read waits for each command it ran, within the command bound.
			st.parts[p].changeAt = now.Add(c.jitter(max(changeGap(took, bytes), time.Duration(commands)*mapCommandSpacing)))
		}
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

// healthCodes is the health status and the checks without their messages.
func healthCodes(h cephcmd.HealthSummary) string {
	var b strings.Builder
	b.WriteString(h.Status)
	for _, c := range h.Checks {
		b.WriteByte('|')
		b.WriteString(c.Code)
		b.WriteByte(':')
		b.WriteString(c.Severity)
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

// StatusLimit is how old the last good `status` may be for a snapshot to
// show any part as ok: the status lane starts a read at most 1.2 × interval
// after the last (the jitter), and the read takes at most the timeout of the
// status command. So a state that the cluster changed is shown as ok for at
// most StatusLimit, when the change is in a version that status reports
// (an OSD map epoch, a health check), or one interval more for values that
// change all the time (PG counts, health texts, usage).
func StatusLimit(interval time.Duration) time.Duration {
	spec, _ := cephcmd.Lookup(cephcmd.CmdStatus)
	return interval*6/5 + spec.Timeout
}

// statusMark is what the last status said, or nil before one was read.
func (st *state) statusMark() *StatusMark {
	s := st.status
	if s == nil {
		return nil
	}
	m := &StatusMark{At: st.statusAt, Epoch: s.OSDMap.Epoch, OSDs: s.OSDMap.NumOSDs, Up: s.OSDMap.NumUpOSDs, In: s.OSDMap.NumInOSDs,
		UpSince: s.OSDMap.UpSince, InSince: s.OSDMap.InSince, Checks: make([]string, 0, len(s.Health.Checks)), PGStates: make([]StateCount, 0, len(s.PGMap.PGsByState))}
	for _, c := range s.Health.Checks {
		m.Checks = append(m.Checks, c.Code)
	}
	for _, sc := range s.PGMap.PGsByState {
		m.PGStates = append(m.PGStates, StateCount{State: sc.State, Count: sc.Count})
	}
	return m
}

// remember keeps the details of v that locate objects, and the earlier ones of PGs that the PG list shows not clean.
func (st *state) remember(v *cephcmd.PGDetailReport) {
	located := map[cephcmd.PGID]cephcmd.PGDetail{}
	if st.pgs != nil {
		for _, b := range st.pgs.PGs {
			if d, ok := st.located[b.PGID]; ok && b.State != "active+clean" {
				located[b.PGID] = d
			}
		}
	}
	for _, d := range v.PGs {
		if d.Located && (len(d.AvailNoMissing) > 0 || len(d.Locations) > 0) {
			located[d.PGID] = d
		}
	}
	st.located = located
}

// noteProgress notes when the count of degraded objects last fell while PG_DEGRADED is raised. It starts again when the
// check clears, and with the connection: before a second status, nothing is known of progress.
func (st *state) noteProgress(now time.Time) {
	s := st.status
	raised := slices.ContainsFunc(s.Health.Checks, func(c cephcmd.HealthCheck) bool { return c.Code == "PG_DEGRADED" })
	n := s.PGMap.DegradedObjects
	if !raised || n == nil {
		st.degraded, st.degradedFell = nil, nil
		return
	}
	if st.degraded != nil && *n < *st.degraded {
		at := now.UTC().Truncate(time.Second)
		st.degradedFell = &at
	}
	v := *n
	st.degraded = &v
}
