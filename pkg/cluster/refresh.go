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

// partState is the bookkeeping of one part.
type partState struct {
	Status
	lastAttempt time.Time
}

// state is the last good data of every part. It is guarded by Cluster.mu.
type state struct {
	parts map[Part]*partState
	conn  Connection
	seq   uint64

	monRelease cephcmd.Release

	status    *cephcmd.StatusReport
	health    *cephcmd.HealthDetailReport
	osd       *cephcmd.OSDDumpReport
	crush     *cephcmd.CrushDump
	crushMap  *placement.CrushMap
	tree      *cephcmd.OSDTreeReport
	crushErr  string // why crushMap is nil
	place     *placement.Snapshot
	placeErr  string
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
}

func newState() *state {
	s := &state{parts: map[Part]*partState{}, conn: Connection{State: ConnOK}}
	for _, p := range Parts() {
		s.parts[p] = &partState{Status: Status{State: StateFailed, Cause: "not read", Commands: partCommands[p]}}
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

// errAbort ends a cycle early: the transport is gone or ctx ended.
var errAbort = errors.New("cluster: refresh aborted")

type refresher struct {
	c   *Cluster
	ctx context.Context
	st  *state
	now time.Time
	rel cephcmd.Release
}

func (r *refresher) ok(p Part) {
	ps := r.st.parts[p]
	ps.State, ps.Cause, ps.Detail = StateOK, "", ""
	ps.DataAt, ps.CheckedAt = r.now, r.now
	ps.lastAttempt = r.now
	r.st.conn = Connection{State: ConnOK}
}

// fail records a failed read of p and reports whether the cycle must stop.
func (r *refresher) fail(p Part, err error) error {
	kind := cephcmd.KindOf(err)
	ps := r.st.parts[p]
	if kind == cephcmd.KindCanceled {
		return errAbort
	}
	ps.CheckedAt, ps.lastAttempt = r.now, r.now
	ps.Cause, ps.Detail = kind.String(), err.Error()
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
	if kind == cephcmd.KindTransport {
		if r.st.conn.State != ConnLost {
			r.st.conn = Connection{State: ConnLost, Since: r.now}
		}
		r.st.conn.Detail = err.Error()
		return errAbort
	}
	return nil
}

// inconsistent records that a multi-command part could not be read at one
// epoch.
func (r *refresher) inconsistent(p Part, detail string) {
	ps := r.st.parts[p]
	ps.CheckedAt, ps.lastAttempt = r.now, r.now
	ps.Cause, ps.Detail = "inconsistent", detail
	if ps.HasData() {
		ps.State = StateStale
	} else {
		ps.State = StateFailed
	}
}

// want decides whether to read a part in this cycle.
func (r *refresher) want(p Part, changed bool, every time.Duration) bool {
	ps := r.st.parts[p]
	if ps.lastAttempt.IsZero() {
		return true
	}
	since := r.now.Sub(ps.lastAttempt)
	switch ps.State {
	case StateDenied, StateUnsupported:
		return since >= r.c.opts.SlowInterval
	case StateOK:
		return changed || (every > 0 && since >= every)
	}
	return true
}

func run[T any](r *refresher, cmd cephcmd.Command[T]) (T, error) {
	v, _, err := cephcmd.Run(r.ctx, r.c.r, r.rel, cmd)
	return v, err
}

// readSimple reads a one-command part and stores the value with set.
func readSimple[T any](r *refresher, p Part, cmd cephcmd.Command[T], set func(T)) error {
	v, err := run(r, cmd)
	if err != nil {
		return r.fail(p, err)
	}
	set(v)
	r.ok(p)
	return nil
}

func (c *Cluster) refreshLocked(ctx context.Context) (*Snapshot, error) {
	st := c.st
	r := &refresher{c: c, ctx: ctx, st: st, now: c.now(), rel: st.release()}
	err := r.cycle()
	var mm *FSIDMismatchError
	if errors.As(err, &mm) {
		st.conn = Connection{State: ConnMismatch, Since: r.now, Detail: mm.Error()}
	}
	st.seq++
	snap := c.assemble(r.now)
	c.latest.Store(snap)
	if mm != nil {
		return snap, mm
	}
	if err := ctx.Err(); err != nil {
		return snap, err
	}
	return snap, nil
}

func (r *refresher) cycle() error {
	st := r.st
	opts := r.c.opts

	status, _, err := cephcmd.Run(r.ctx, r.c.r, r.rel, cephcmd.Status())
	if err != nil {
		if r.fail(PartStatus, err) != nil {
			return errAbort
		}
		if k := cephcmd.KindOf(err); k == cephcmd.KindUnavailable {
			return errAbort
		}
	} else {
		if status.FSID != opts.ExpectedFSID {
			return &FSIDMismatchError{Expected: opts.ExpectedFSID, Actual: status.FSID}
		}
		st.status = status
		r.ok(PartStatus)
		r.rel = st.release()
	}

	var epoch uint32
	var healthFP, pgFP, progFP, mgrFP string
	var monEpoch, fsEpoch uint64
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
	freshStatus := err == nil
	epochChanged := freshStatus && (st.osd == nil || st.osd.Epoch != epoch)

	steps := []struct {
		part    Part
		changed bool
		every   time.Duration
		read    func() error
	}{
		{PartVersions, false, opts.SlowInterval, func() error {
			return readSimple(r, PartVersions, cephcmd.Versions(), func(v *cephcmd.VersionsReport) {
				st.versions = v
				r.rel = st.release()
			})
		}},
		{PartHealth, freshStatus && healthFP != st.healthFP, opts.SlowInterval, func() error {
			return readSimple(r, PartHealth, cephcmd.HealthDetail(), func(v *cephcmd.HealthDetailReport) {
				st.health, st.healthFP = v, healthFP
			})
		}},
		{PartOSDMap, epochChanged, opts.SlowInterval, r.readOSDMap},
		{PartPGs, epochChanged || (freshStatus && pgFP != st.pgStatesFP), opts.SlowInterval, func() error {
			return readSimple(r, PartPGs, cephcmd.PGDumpBrief(), func(v *cephcmd.PGBriefReport) {
				st.pgs, st.pgsEpoch, st.pgStatesFP = v, epoch, pgFP
			})
		}},
		{PartUsage, epochChanged, opts.UsageInterval, func() error {
			return readSimple(r, PartUsage, cephcmd.OSDDFTree(), func(v *cephcmd.OSDDFReport) { st.usage = v })
		}},
		{PartPoolUsage, epochChanged, opts.UsageInterval, func() error {
			return readSimple(r, PartPoolUsage, cephcmd.DFDetail(), func(v *cephcmd.DFReport) { st.df = v })
		}},
		{PartPoolIO, false, opts.UsageInterval, func() error {
			return readSimple(r, PartPoolIO, cephcmd.PoolStats(), func(v []cephcmd.PoolIO) { st.poolIO = v })
		}},
		{PartProgress, freshStatus && progFP != st.progressFP, opts.SlowInterval, func() error {
			return readSimple(r, PartProgress, cephcmd.Progress(), func(v *cephcmd.ProgressReport) {
				st.progress, st.progressFP = v, progFP
			})
		}},
		{PartMons, freshStatus && monEpoch != st.monEpoch, opts.SlowInterval, func() error {
			return readSimple(r, PartMons, cephcmd.MonDump(), func(v *cephcmd.MonDumpReport) {
				st.mons, st.monEpoch = v, monEpoch
			})
		}},
		{PartMgrs, freshStatus && mgrFP != st.mgrFP, opts.SlowInterval, func() error {
			return readSimple(r, PartMgrs, cephcmd.MgrDump(), func(v *cephcmd.MgrDumpReport) {
				st.mgrs, st.mgrFP = v, mgrFP
			})
		}},
		{PartFS, freshStatus && fsEpoch != st.fsEpoch, opts.SlowInterval, func() error {
			return readSimple(r, PartFS, cephcmd.FSDump(), func(v *cephcmd.FSDumpReport) {
				st.fs, st.fsEpoch = v, fsEpoch
			})
		}},
		{PartAutoscale, false, opts.SlowInterval, func() error {
			return readSimple(r, PartAutoscale, cephcmd.AutoscaleStatus(), func(v []cephcmd.AutoscaleRow) { st.autoscale = v })
		}},
		{PartBalancer, false, opts.SlowInterval, func() error {
			return readSimple(r, PartBalancer, cephcmd.BalancerStatus(), func(v *cephcmd.BalancerReport) { st.balancer = v })
		}},
		{PartMetadata, false, opts.SlowInterval, func() error {
			return readSimple(r, PartMetadata, cephcmd.OSDMetadata(), func(v []cephcmd.OSDMeta) { st.meta = v })
		}},
		{PartConfig, false, opts.SlowInterval, func() error {
			return readSimple(r, PartConfig, cephcmd.ConfigDump(), func(v []cephcmd.ConfigEntry) { st.config = v })
		}},
		{PartDevices, false, opts.SlowInterval, func() error {
			return readSimple(r, PartDevices, cephcmd.DeviceLs(), func(v []cephcmd.Device) { st.devices = v })
		}},
		{PartCrashes, false, opts.SlowInterval, func() error {
			return readSimple(r, PartCrashes, cephcmd.CrashLs(), func(v []cephcmd.Crash) { st.crashes = v })
		}},
	}
	for _, s := range steps {
		if !r.want(s.part, s.changed, s.every) {
			continue
		}
		if err := s.read(); err != nil {
			return err
		}
	}
	return nil
}

// readOSDMap reads `osd dump`, `osd crush dump` and `osd tree <epoch>` so
// that they describe one epoch. The tree is read at the dump's epoch. The
// CRUSH dump has no version of its own: when it must be read, `osd dump`
// is read again afterwards; an unchanged crush_version proves that the
// CRUSH dump in between belongs to it (CRUSH changes always raise it).
// Without crush_version the epoch must be unchanged instead.
func (r *refresher) readOSDMap() error {
	st := r.st
	for attempt := 1; attempt <= maxMapAttempts; attempt++ {
		dump, dumpRaw, err := cephcmd.Run(r.ctx, r.c.r, r.rel, cephcmd.OSDDump())
		if err != nil {
			return r.fail(PartOSDMap, err)
		}
		if dump.FSID != r.c.opts.ExpectedFSID {
			return &FSIDMismatchError{Expected: r.c.opts.ExpectedFSID, Actual: dump.FSID}
		}
		crush, crushMap, crushErr := st.crush, st.crushMap, st.crushErr
		reuse := crush != nil && st.osd != nil && dump.CrushVersion != nil && st.osd.CrushVersion != nil &&
			*dump.CrushVersion == *st.osd.CrushVersion
		if !reuse {
			cd, cdRaw, err := cephcmd.Run(r.ctx, r.c.r, r.rel, cephcmd.OSDCrushDump())
			if err != nil {
				return r.fail(PartOSDMap, err)
			}
			again, againRaw, err := cephcmd.Run(r.ctx, r.c.r, r.rel, cephcmd.OSDDump())
			if err != nil {
				return r.fail(PartOSDMap, err)
			}
			same := false
			if dump.CrushVersion != nil && again.CrushVersion != nil {
				same = *dump.CrushVersion == *again.CrushVersion
			} else {
				same = dump.Epoch == again.Epoch
			}
			if !same {
				r.inconsistent(PartOSDMap, fmt.Sprintf("CRUSH map changed while reading (attempt %d of %d)", attempt, maxMapAttempts))
				continue
			}
			dump, dumpRaw = again, againRaw
			crush, crushErr = cd, ""
			if crushMap, err = placement.ParseCrushMap(cdRaw); err != nil {
				crushMap, crushErr = nil, err.Error()
			}
		}
		tree, treeRaw, err := cephcmd.Run(r.ctx, r.c.r, r.rel, cephcmd.OSDTree(dump.Epoch))
		if err != nil {
			return r.fail(PartOSDMap, err)
		}
		st.osd, st.crush, st.crushMap, st.crushErr, st.tree = dump, crush, crushMap, crushErr, tree
		st.place, st.placeErr = nil, ""
		if crushMap == nil {
			st.placeErr = crushErr
		} else if om, err := placement.ParseOSDMap(dumpRaw); err != nil {
			st.placeErr = err.Error()
		} else if pt, err := placement.ParseOSDTree(treeRaw); err != nil {
			st.placeErr = err.Error()
		} else if ps, err := placement.New(crushMap, om, pt, r.c.opts.Placement); err != nil {
			st.placeErr = err.Error()
		} else {
			st.place = ps
		}
		r.ok(PartOSDMap)
		return nil
	}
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
