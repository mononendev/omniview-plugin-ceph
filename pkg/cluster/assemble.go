package cluster

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// evidence is what decides whether a part is current, taken from the state at
// the time of a snapshot.
type evidence struct {
	conn Connection
	// status is the status part as recorded, age the time since its last
	// good read, and limit the age up to which it proves anything.
	status     Status
	age, limit time.Duration
	// noManager: the part is the manager's and status says none is active.
	noManager bool
	// suspect: read before the connection or the manager was interrupted;
	// changed: older than the version or the age the newest status allows.
	suspect, changed bool
}

// effective is the state of a part as a snapshot shows it. The one rule:
// a part is ok only by positive proof. The newest status was read
// successfully less than limit ago, on a connection that is ok, the part's
// own last read succeeded, and the part is current against that status
// (read after the interruption, at the version or within the age that the
// status allows). Anything else is not ok: a part with data is stale, with
// the cause of the first reason that fails; a part without data keeps its
// state and takes the cause when the connection or status explains it.
// Denied and unsupported parts keep their own state.
func effective(p Part, ps *partState, st *state, now time.Time) Status {
	e := evidence{conn: st.conn, status: st.parts[PartStatus].Status, limit: st.statusLimit,
		noManager: managerPart(p) && !st.manager(), suspect: ps.suspect}
	if !e.status.DataAt.IsZero() {
		e.age = now.Sub(e.status.DataAt)
	}
	// changed needs a current status; it is asked only when everything before it holds.
	e.changed = p != PartStatus && judge(p, ps.Status, e).State == StateOK && st.changed(p)
	return judge(p, ps.Status, e)
}

// judge applies the rule of effective to the evidence.
func judge(p Part, v Status, e evidence) Status {
	v.Commands = slices.Clone(v.Commands)
	if v.State == StateDenied || v.State == StateUnsupported {
		return v
	}
	cause, detail, outside := "", "", true // outside: a reason that also explains a part without data
	switch {
	case e.conn.State != ConnOK:
		cause, detail = causeOfConn(e.conn.State), e.conn.Detail
	case e.status.DataAt.IsZero():
		cause, detail = CauseStatusLate, "status has not been read"
	case p != PartStatus && e.status.State != StateOK:
		cause, detail = e.status.Cause, "the last status read failed: "+e.status.Detail
	case e.age > e.limit:
		cause, detail = CauseStatusLate, "the last good status is "+e.age.Truncate(time.Second).String()+" old"
	case e.noManager:
		cause, detail = CauseNoManager, "status says that no manager is active"
	default:
		outside = false
		switch {
		case p == PartStatus || v.State != StateOK:
			return v
		case e.suspect:
			cause, detail = CauseInterrupted, "read before the connection or the manager was interrupted"
		case e.changed:
			cause, detail = CauseChanged, "status reports a newer version"
		default:
			return v
		}
	}
	switch {
	case v.HasData():
		v.State, v.Cause, v.Detail = StateStale, cause, detail
	case outside:
		v.Cause, v.Detail = cause, detail
		if v.State == StateOK {
			v.State = StateFailed
		}
	}
	return v
}

// assemble builds an immutable snapshot from the state. Every value is
// copied or freshly built, except decoded reports that the state replaces
// (never mutates) on the next read.
func (c *Cluster) assemble(now time.Time) *Snapshot {
	st := c.st
	s := &Snapshot{
		FSID: c.opts.ExpectedFSID, Time: now, Seq: st.seq, Conn: st.conn, Sensitive: c.opts.Sensitive, Changes: c.opts.Changes,
		Parts: make(map[Part]Status, len(st.parts)),
	}
	s.marks = map[Part]*StatusMark{PartStatus: st.statusMark()}
	for p, ps := range st.parts {
		s.Parts[p] = effective(p, ps, st, now)
		if ps.mark != nil && ps.HasData() {
			s.marks[p] = ps.mark
		}
	}
	// The details are only as good as the PG list they are chosen from: without a good list they are not ok, and when
	// the list was tried and has no data, they failed with it.
	if pgs, d := s.Parts[PartPGs], s.Parts[PartPGDetails]; pgs.State != StateOK && (d.State == StateOK || d.State == StatePending) {
		switch {
		case d.State == StateOK:
			d.State = StateStale
		case pgs.State != StatePending && !pgs.HasData():
			d.State = StateFailed
		}
		d.Cause, d.Detail = pgs.Cause, "the placement group list is "+string(pgs.State)+": "+pgs.Detail
		s.Parts[PartPGDetails] = d
	}
	s.Manager = Manager{State: ManagerUnknown}
	if st.status != nil && st.status.MgrMap != nil {
		s.Manager.State = ManagerOK
		if !st.status.MgrMap.Available {
			s.Manager = Manager{State: ManagerNone, Since: st.mgrSince}
		}
	}
	s.Release = releaseInfo(st)

	if st.status != nil {
		assembleStatus(s, st)
	}
	if st.osd != nil {
		assembleMaps(s, st)
	}
	assembleServices(s, st)
	assembleMisc(s, st, c.opts.Sensitive)
	s.Times = st.times(s, now)
	return s
}

func releaseInfo(st *state) ReleaseInfo {
	var ri ReleaseInfo
	if st.versions != nil {
		for line := range st.versions.ByType["overall"] {
			ri.Versions = append(ri.Versions, line)
		}
		slices.Sort(ri.Versions)
		rs := st.versions.Releases()
		ri.Mixed = len(rs) > 1
	}
	if r := st.release(); r != 0 {
		ri.Major, ri.Name = int(r), r.String()
		ri.Tested = r >= cephcmd.OldestSupported && r <= cephcmd.NewestTested
	}
	return ri
}

func assembleStatus(s *Snapshot, st *state) {
	ss := st.status
	pg := ss.PGMap
	h := &Health{Status: ss.Health.Status}
	var detail map[string]cephcmd.HealthCheck
	if st.health != nil {
		detail = make(map[string]cephcmd.HealthCheck, len(st.health.Health.Checks))
		for _, c := range st.health.Health.Checks {
			detail[c.Code] = c
		}
		h.DetailsAt = s.Parts[PartHealth].DataAt
	}
	for _, c := range ss.Health.Checks {
		hc := HealthCheck{Code: c.Code, Severity: c.Severity, Message: c.Message, Count: c.Count, Muted: c.Muted}
		if d, ok := detail[c.Code]; ok {
			hc.Muted = hc.Muted || d.Muted
			n := min(len(d.Details), MaxHealthDetails)
			hc.Details = slices.Clone(d.Details[:n])
			hc.DetailsTruncated = len(d.Details) > n
		}
		h.Checks = append(h.Checks, hc)
	}
	s.Health = h

	s.Capacity = &Capacity{TotalBytes: pg.BytesTotal, UsedBytes: pg.BytesUsed, AvailBytes: pg.BytesAvail, DataBytes: pg.DataBytes}
	s.IO = &IO{
		Client:   Rates{ReadBytesSec: pg.ReadBytesSec, WriteBytesSec: pg.WriteBytesSec, ReadOpsSec: pg.ReadOpPerSec, WriteOpsSec: pg.WriteOpPerSec},
		Recovery: RecoveryRates{BytesSec: pg.RecoveringBytesPerSec, ObjectsSec: pg.RecoveringObjectsPerSec, KeysSec: pg.RecoveringKeysPerSec},
	}
	rec := &Recovery{DegradedObjects: pg.DegradedObjects, DegradedTotal: pg.DegradedTotal, DegradedRatio: pg.DegradedRatio,
		MisplacedObjects: pg.MisplacedObjects, MisplacedTotal: pg.MisplacedTotal, MisplacedRatio: pg.MisplacedRatio,
		UnfoundObjects: pg.UnfoundObjects, Rates: s.IO.Recovery, Events: []ProgressEvent{}}
	if st.progress != nil {
		for _, e := range st.progress.Events {
			pe := ProgressEvent{ID: e.ID, Message: e.Message, Progress: *e.Progress} // required in events
			if e.StartedAt != nil && *e.StartedAt > 0 && *e.StartedAt < math.MaxInt32*4 {
				sec, frac := math.Modf(*e.StartedAt)
				t := time.Unix(int64(sec), int64(frac*1e9)).UTC()
				pe.StartedAt = &t
			}
			rec.Events = append(rec.Events, pe)
		}
	} else {
		for _, e := range ss.ProgressEvents {
			rec.Events = append(rec.Events, ProgressEvent{ID: e.ID, Message: e.Message, Progress: e.Progress})
		}
	}
	s.Recovery = rec
	s.PGStates = make([]StateCount, len(pg.PGsByState))
	for i, sc := range pg.PGsByState {
		s.PGStates[i] = StateCount{State: sc.State, Count: sc.Count}
	}
}

// parentIndex maps every non-shadow item to its parent bucket.
func parentIndex(cd *cephcmd.CrushDump) (map[int32]int32, map[int32]*cephcmd.CrushBucket) {
	parent := map[int32]int32{}
	byID := make(map[int32]*cephcmd.CrushBucket, len(cd.Buckets))
	for i := range cd.Buckets {
		b := &cd.Buckets[i]
		byID[b.ID] = b
		if b.Shadow {
			continue
		}
		for _, it := range b.Items {
			parent[it.ID] = b.ID
		}
	}
	return parent, byID
}

func assembleMaps(s *Snapshot, st *state) {
	od := st.osd
	s.Epoch = od.Epoch
	s.CrushVersion = od.CrushVersion
	s.Flags = slices.Clone(od.Flags)
	if od.FullRatio > 0 && od.BackfillFullRatio > 0 && od.NearFullRatio > 0 {
		s.Ratios = &Ratios{Full: od.FullRatio, BackfillFull: od.BackfillFullRatio, NearFull: od.NearFullRatio}
	}
	s.placement = st.place
	s.PlacementError = st.placeErr

	ruleName := map[int64]string{}
	var parent map[int32]int32
	var bucketByID map[int32]*cephcmd.CrushBucket
	deviceClass := map[int32]string{}
	deviceName := map[int32]string{}
	if cd := st.crush; cd != nil {
		parent, bucketByID = parentIndex(cd)
		for _, t := range cd.Types {
			s.CrushTypes = append(s.CrushTypes, CrushType{ID: t.ID, Name: t.Name})
		}
		for _, d := range cd.Devices {
			deviceClass[d.ID], deviceName[d.ID] = d.Class, d.Name
		}
		for _, b := range cd.Buckets {
			if b.Shadow {
				continue
			}
			cb := CrushBucket{ID: b.ID, Name: b.Name, Type: b.TypeName, Alg: b.Alg, Children: make([]int32, len(b.Items))}
			var w uint64
			for i, it := range b.Items {
				cb.Children[i] = it.ID
				w += uint64(it.Weight)
			}
			cb.Weight = float64(w) / 65536
			if p, ok := parent[b.ID]; ok {
				cb.Parent = &p
			}
			s.CrushBuckets = append(s.CrushBuckets, cb)
			if b.TypeName == "host" {
				h := Host{Name: b.Name, ID: b.ID, OSDs: devicesBelow(bucketByID, b.ID), Parents: []string{}}
				seen := map[int32]bool{b.ID: true}
				for p, ok := parent[b.ID]; ok && !seen[p]; p, ok = parent[p] {
					seen[p] = true
					if pb := bucketByID[p]; pb != nil {
						h.Parents = append(h.Parents, pb.Name)
					}
				}
				s.Hosts = append(s.Hosts, h)
			}
		}
		slices.SortFunc(s.CrushBuckets, func(a, b CrushBucket) int { return int(b.ID) - int(a.ID) })
		slices.SortFunc(s.Hosts, func(a, b Host) int { return strings.Compare(a.Name, b.Name) })
		for _, r := range cd.Rules {
			ruleName[r.ID] = r.Name
			s.CrushRules = append(s.CrushRules, summarizeRule(r))
		}
	}

	// OSDs: union of the OSD map, CRUSH devices and tree.
	osds := map[int32]*OSD{}
	get := func(id int32) *OSD {
		o := osds[id]
		if o == nil {
			o = &OSD{ID: id, Name: "osd." + strconv.Itoa(int(id))}
			osds[id] = o
		}
		return o
	}
	for _, o := range od.OSDs {
		x := get(o.ID)
		x.Exists, x.Up, x.In, x.UUID = true, o.Up, o.In, o.UUID
		x.Destroyed = slices.Contains(o.State, "destroyed")
		x.NoOut = slices.Contains(o.State, "noout")
		if !o.Up {
			x.DownSince = st.downSince(o)
		}
		w, pa := o.Weight, o.PrimaryAffinity
		x.Reweight, x.PrimaryAffinity = &w, &pa
	}
	for id, cls := range deviceClass {
		if strings.HasPrefix(deviceName[id], "device") {
			continue // placeholder for a gap in device ids
		}
		x := get(id)
		x.Class = cls
		if n := deviceName[id]; n != "" {
			x.Name = n
		}
	}
	if st.tree != nil {
		for _, list := range [][]cephcmd.TreeNode{st.tree.Nodes, st.tree.Stray} {
			for _, n := range list {
				if n.ID < 0 {
					continue
				}
				x := get(n.ID)
				x.CrushWeight = n.CrushWeight
				if x.Class == "" {
					x.Class = n.DeviceClass
				}
				if !x.Exists && n.Reweight != nil {
					x.Reweight = n.Reweight
				}
				if n.Status == "destroyed" {
					x.Destroyed = true
				}
			}
		}
	}
	if st.usage != nil {
		for _, list := range [][]cephcmd.DFNode{st.usage.Nodes, st.usage.Stray} {
			for _, n := range list {
				if n.ID < 0 {
					continue
				}
				x := get(n.ID)
				x.KB, x.KBUsed, x.KBAvail, x.KBUsedOMAP, x.KBUsedMeta = n.KB, n.KBUsed, n.KBAvail, n.KBUsedOMAP, n.KBUsedMeta
				x.Utilization, x.Var, x.PGs = n.Utilization, n.Var, n.PGs
			}
		}
	}
	s.meta = st.meta
	for _, m := range st.meta {
		x, ok := osds[m.ID]
		if !ok {
			continue
		}
		x.Hostname, x.Version, x.ObjectStore, x.Rotational = m.Hostname, m.CephVersion, m.ObjectStore, m.Rotational
		x.Devices = slices.Clone(m.Devices)
		for _, dev := range m.Devices {
			if id, ok := m.DeviceIDs[dev]; ok && id != "" {
				x.DeviceIDs = append(x.DeviceIDs, id)
			}
		}
		x.DedicatedDB, x.BdevBytes = m.DedicatedDB, m.BdevSize
	}
	for id, x := range osds {
		seen := map[int32]bool{}
		for p, ok := parent[id]; ok && !seen[p]; p, ok = parent[p] {
			seen[p] = true
			if b := bucketByID[p]; b != nil && b.TypeName == "host" {
				x.Host = b.Name
				break
			}
		}
	}
	if st.crush != nil {
		markNoOut(osds, st.crush, od)
	}
	s.OSDs = make([]OSD, 0, len(osds))
	for _, x := range osds {
		s.OSDs = append(s.OSDs, *x)
	}
	slices.SortFunc(s.OSDs, func(a, b OSD) int { return int(a.ID) - int(b.ID) })

	// EC profiles.
	for name, vals := range od.ECProfiles {
		p := ECProfile{Name: name, Values: maps(vals), Plugin: vals["plugin"],
			FailureDomain: vals["crush-failure-domain"], DeviceClass: vals["crush-device-class"]}
		p.K, p.M = atoiPtr(vals["k"]), atoiPtr(vals["m"])
		s.ECProfiles = append(s.ECProfiles, p)
	}
	slices.SortFunc(s.ECProfiles, func(a, b ECProfile) int { return strings.Compare(a.Name, b.Name) })

	// Pools.
	dfByID := map[int64]cephcmd.DFPool{}
	if st.df != nil {
		for _, p := range st.df.Pools {
			dfByID[p.ID] = p
		}
	}
	ioByID := map[int64]cephcmd.PoolIO{}
	for _, p := range st.poolIO {
		ioByID[p.ID] = p
	}
	asByID := map[int64]cephcmd.AutoscaleRow{}
	for _, a := range st.autoscale {
		asByID[a.PoolID] = a
	}
	for _, p := range od.Pools {
		x := Pool{ID: p.ID, Name: p.Name, Type: string(p.Type), Size: p.Size, MinSize: p.MinSize, CrushRule: p.CrushRule,
			RuleName: ruleName[p.CrushRule], PGNum: p.PGNum, PGPNum: p.PGPNum, PGNumTarget: p.PGNumTarget,
			Flags: nonNil(slices.Clone(p.Flags)), Applications: nonNil(slices.Clone(p.Applications)), ECProfile: p.ECProfile,
			AutoscaleMode: p.AutoscaleMode, QuotaMaxBytes: p.QuotaMaxBytes, QuotaMaxObjects: p.QuotaMaxObjects}
		if p.Type == cephcmd.PoolErasure {
			if prof, ok := od.ECProfiles[p.ECProfile]; ok {
				x.K, x.M = atoiPtr(prof["k"]), atoiPtr(prof["m"])
			}
		}
		if d, ok := dfByID[p.ID]; ok {
			x.Stored, x.Objects, x.Used, x.PercentUsed, x.MaxAvail = d.Stored, d.Objects, d.BytesUsed, d.PercentUsed, d.MaxAvail
		}
		if io, ok := ioByID[p.ID]; ok {
			x.IO = &Rates{ReadBytesSec: io.ReadBytesSec, WriteBytesSec: io.WriteBytesSec, ReadOpsSec: io.ReadOpPerSec, WriteOpsSec: io.WriteOpPerSec}
			x.Recovery = &RecoveryRates{BytesSec: io.RecoveringBytesPerSec, ObjectsSec: io.RecoveringObjectsPerSec, KeysSec: io.RecoveringKeysPerSec}
		}
		if a, ok := asByID[p.ID]; ok {
			x.Autoscale = &Autoscale{PGNumIdeal: a.PGNumIdeal, PGNumFinal: a.PGNumFinal, WouldAdjust: a.WouldAdjust, Bulk: a.Bulk,
				TargetRatio: a.TargetRatio, TargetBytes: a.TargetBytes}
		}
		s.Pools = append(s.Pools, x)
	}

	// Problem PGs.
	if st.pgDetails != nil {
		s.details, s.detailsEpoch, s.located = st.pgDetails.PGs, st.pgDetailsEpoch, st.located
	}
	if st.pgs != nil {
		s.pgs, s.pgsEpoch, s.PGsUnconfirmed = st.pgs.PGs, st.pgsEpoch, st.pgsUnconfirmed
		for _, pg := range st.pgs.PGs {
			if pg.State == "active+clean" {
				continue
			}
			s.ProblemPGsTotal++
			if len(s.ProblemPGs) >= MaxProblemPGs {
				s.ProblemPGsTruncated = true
				continue
			}
			s.ProblemPGs = append(s.ProblemPGs, PG{ID: pg.PGID.String(), Pool: pg.PGID.Pool, State: pg.State,
				Up: slices.Clone(pg.Up), Acting: slices.Clone(pg.Acting), UpPrimary: pg.UpPrimary, ActingPrimary: pg.ActingPrimary})
		}
	}
	nonNilAll(s)
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// nonNilAll makes list fields empty instead of null in JSON, so that an
// empty list and an absent part are told apart by Parts, not by null.
func nonNilAll(s *Snapshot) {
	s.Flags = nonNil(s.Flags)
	s.Hosts = nonNil(s.Hosts)
	s.OSDs = nonNil(s.OSDs)
	s.Pools = nonNil(s.Pools)
	s.CrushTypes = nonNil(s.CrushTypes)
	s.CrushBuckets = nonNil(s.CrushBuckets)
	s.CrushRules = nonNil(s.CrushRules)
	s.ECProfiles = nonNil(s.ECProfiles)
	s.PGStates = nonNil(s.PGStates)
	s.ProblemPGs = nonNil(s.ProblemPGs)
	s.Mons = nonNil(s.Mons)
	s.Mgrs = nonNil(s.Mgrs)
	s.MDSs = nonNil(s.MDSs)
	s.Filesystems = nonNil(s.Filesystems)
	s.Config = nonNil(s.Config)
	s.Devices = nonNil(s.Devices)
	s.Crashes = nonNil(s.Crashes)
}

func maps(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// devicesBelow returns the devices of a bucket and of the buckets under it, sorted: a host can hold its OSDs in
// buckets of its own, such as shelves.
// markNoOut sets OSD.NoOut for the group flags of the OSD map as Ceph applies them (OSDMap::is_noout): noout on the
// device class of the OSD, or on a bucket of its location, which follows the first bucket that holds each item.
func markNoOut(osds map[int32]*OSD, cd *cephcmd.CrushDump, od *cephcmd.OSDDumpReport) {
	nodes := map[string]bool{}
	for name, flags := range od.CrushNodeFlags {
		if slices.Contains(flags, "noout") {
			nodes[name] = true
		}
	}
	classes := map[string]bool{}
	for name, flags := range od.DeviceClassFlags {
		if slices.Contains(flags, "noout") {
			classes[name] = true
		}
	}
	if len(nodes) == 0 && len(classes) == 0 {
		return
	}
	parent, name := map[int32]int32{}, map[int32]string{}
	buckets := slices.Clone(cd.Buckets)
	slices.SortFunc(buckets, func(a, b cephcmd.CrushBucket) int { return int(b.ID) - int(a.ID) }) // bucket index order
	for _, b := range buckets {
		if b.Shadow {
			continue
		}
		name[b.ID] = b.Name
		for _, it := range b.Items {
			if _, ok := parent[it.ID]; !ok {
				parent[it.ID] = b.ID
			}
		}
	}
	for id, x := range osds {
		if classes[x.Class] {
			x.NoOut = true
			continue
		}
		seen := map[int32]bool{}
		for p, ok := parent[id]; ok && !seen[p] && !x.NoOut; p, ok = parent[p] {
			seen[p] = true
			x.NoOut = nodes[name[p]]
		}
	}
}

func devicesBelow(buckets map[int32]*cephcmd.CrushBucket, id int32) []int32 {
	out := []int32{}
	seen := map[int32]bool{id: true}
	for stack := []int32{id}; len(stack) > 0; {
		b := buckets[stack[len(stack)-1]]
		stack = stack[:len(stack)-1]
		if b == nil {
			continue
		}
		for _, it := range b.Items {
			if seen[it.ID] {
				continue
			}
			seen[it.ID] = true
			if it.ID >= 0 {
				out = append(out, it.ID)
			} else {
				stack = append(stack, it.ID)
			}
		}
	}
	slices.Sort(out)
	return out
}

func atoiPtr(s string) *int {
	v, err := strconv.Atoi(s)
	if err != nil {
		return nil
	}
	return &v
}

var ruleTypes = map[int]string{1: "replicated", 3: "erasure", 4: "msr_firstn", 5: "msr_indep"}

// summarizeRule renders the steps as text and finds the take root, the
// device class and the failure domain (the type of the first choose step
// after take: copies are spread over distinct buckets of that type).
func summarizeRule(r cephcmd.CrushRule) CrushRule {
	out := CrushRule{ID: r.ID, Name: r.Name, Type: ruleTypes[r.Type], Steps: []string{}}
	if out.Type == "" {
		out.Type = strconv.Itoa(r.Type)
	}
	for _, st := range r.Steps {
		switch {
		case st.Op == "take":
			name := st.ItemName
			if name == "" && st.Item != nil {
				name = strconv.Itoa(int(*st.Item))
			}
			base, class, hasClass := strings.Cut(name, "~")
			if out.Root == "" {
				out.Root = base
				if hasClass {
					out.Class = class
				}
			}
			if hasClass {
				out.Steps = append(out.Steps, "take "+base+" class "+class)
			} else {
				out.Steps = append(out.Steps, "take "+name)
			}
		case strings.HasPrefix(st.Op, "choose"):
			verb, mode, _ := strings.Cut(st.Op, "_")
			num := 0
			if st.Num != nil {
				num = int(*st.Num)
			}
			text := verb
			if mode != "" {
				text += " " + mode
			}
			text += " " + strconv.Itoa(num) + " type " + st.Type
			out.Steps = append(out.Steps, text)
			if out.FailureDomain == "" {
				out.FailureDomain = st.Type
			}
		case st.Op == "emit":
			out.Steps = append(out.Steps, "emit")
		default:
			text := strings.ReplaceAll(st.Op, "_", " ")
			if st.Num != nil {
				text += " " + strconv.Itoa(int(*st.Num))
			} else if st.Arg1 != nil {
				text += " " + strconv.FormatInt(*st.Arg1, 10)
			}
			out.Steps = append(out.Steps, text)
		}
	}
	return out
}

func assembleServices(s *Snapshot, st *state) {
	if st.mons != nil {
		var quorum []int
		known := false
		if st.status != nil && st.status.Quorum != nil {
			quorum, known = st.status.Quorum, true
		} else if st.mons.Quorum != nil {
			quorum, known = st.mons.Quorum, true
		}
		for _, m := range st.mons.Mons {
			x := Mon{Name: m.Name, Rank: m.Rank, Addrs: nonNil(slices.Clone(m.Addrs))}
			if known {
				in := slices.Contains(quorum, m.Rank)
				x.InQuorum = &in
			}
			s.Mons = append(s.Mons, x)
		}
		slices.SortFunc(s.Mons, func(a, b Mon) int { return strings.Compare(a.Name, b.Name) })
	}
	if st.mgrs != nil {
		if st.mgrs.ActiveName != "" {
			s.Mgrs = append(s.Mgrs, Mgr{Name: st.mgrs.ActiveName, Active: true})
		}
		for _, n := range st.mgrs.Standbys {
			s.Mgrs = append(s.Mgrs, Mgr{Name: n})
		}
		slices.SortFunc(s.Mgrs, func(a, b Mgr) int { return strings.Compare(a.Name, b.Name) })
	}
	if st.fs != nil {
		for _, f := range st.fs.Filesystems {
			s.Filesystems = append(s.Filesystems, Filesystem{Name: f.Name, ID: f.ID, MetadataPool: f.MetadataPool,
				DataPools: nonNil(slices.Clone(f.DataPools)), MaxMDS: f.MaxMDS, Failed: nonNil(slices.Clone(f.Failed)),
				Damaged: nonNil(slices.Clone(f.Damaged))})
			for _, m := range f.MDS {
				s.MDSs = append(s.MDSs, MDS{Name: m.Name, Filesystem: f.Name, Rank: m.Rank, State: m.State})
			}
		}
		for _, m := range st.fs.Standbys {
			s.MDSs = append(s.MDSs, MDS{Name: m.Name, Rank: -1, State: m.State})
		}
		slices.SortFunc(s.Filesystems, func(a, b Filesystem) int { return strings.Compare(a.Name, b.Name) })
		slices.SortFunc(s.MDSs, func(a, b MDS) int { return strings.Compare(a.Name, b.Name) })
	}
}

func assembleMisc(s *Snapshot, st *state, sensitive bool) {
	if b := st.balancer; b != nil {
		s.Balancer = &Balancer{Active: b.Active, Mode: b.Mode, LastResult: b.OptimizeResult, NoOptimizationNeeded: b.NoOptimizationNeeded}
	}
	if st.df != nil && s.Capacity != nil {
		for _, c := range st.df.ByClass {
			s.Capacity.ByClass = append(s.Capacity.ByClass, ClassCapacity{Class: c.Class, TotalBytes: c.TotalBytes,
				UsedBytes: c.TotalUsedRawBytes, AvailBytes: c.TotalAvailBytes})
		}
	}
	if s.Capacity != nil {
		s.Capacity.ByClass = nonNil(s.Capacity.ByClass)
	}
	for _, e := range st.config {
		o := ConfigOption{Section: e.Section, Name: e.Name, Mask: e.Mask, Level: e.Level, RuntimeUpdatable: e.CanUpdateAtRuntime,
			Secret: cephcmd.IsSecretOption(e.Name)}
		if sensitive && !o.Secret {
			o.Value = e.Value
		} else {
			o.ValueHidden = true
		}
		s.Config = append(s.Config, o)
	}
	slices.SortFunc(s.Config, func(a, b ConfigOption) int {
		if c := strings.Compare(a.Section, b.Section); c != 0 {
			return c
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.Mask, b.Mask)
	})
	for _, d := range st.devices {
		x := Device{ID: d.ID, Daemons: nonNil(slices.Clone(d.Daemons)), Hosts: []string{},
			LifeExpectancyMin: d.LifeExpectancyMin, LifeExpectancyMax: d.LifeExpectancyMax, WearLevel: d.WearLevel}
		for _, l := range d.Locations {
			if l.Host != "" && !slices.Contains(x.Hosts, l.Host) {
				x.Hosts = append(x.Hosts, l.Host)
			}
		}
		slices.Sort(x.Hosts)
		slices.Sort(x.Daemons)
		s.Devices = append(s.Devices, x)
	}
	for _, c := range st.crashes {
		s.Crashes = append(s.Crashes, Crash{ID: c.ID, Timestamp: c.Timestamp, Entity: c.Entity, Archived: c.Archived})
	}
	nonNilAll(s)
}
