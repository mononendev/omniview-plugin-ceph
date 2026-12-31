package cluster

import (
	"slices"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// Part is a unit of the snapshot that is read and fails independently.
type Part string

// Parts of a snapshot, with the commands that fill them.
const (
	PartStatus Part = "status" // status
	PartHealth Part = "health" // health detail
	PartOSDMap Part = "osdmap" // osd dump, osd crush dump, osd tree (one epoch)
	PartUsage  Part = "usage"  // osd df tree
	PartPGs    Part = "pgs"    // pg dump pgs_brief
	// PartPGDetails: pg ls of the PGs in a state that pgs shows where objects may sit outside the sets (cephcmd.InPGLs);
	// read only when the newest pgs has such a PG, else an empty list.
	PartPGDetails Part = "pg_details"
	PartPoolUsage Part = "pool_usage" // df detail
	PartPoolIO    Part = "pool_io"    // osd pool stats
	PartAutoscale Part = "autoscale"  // osd pool autoscale-status
	PartBalancer  Part = "balancer"   // balancer status
	PartProgress  Part = "progress"   // progress json
	PartConfig    Part = "config"     // config dump
	PartMetadata  Part = "metadata"   // osd metadata
	PartMons      Part = "mons"       // mon dump
	PartMgrs      Part = "mgrs"       // mgr dump
	PartFS        Part = "fs"         // fs dump
	PartVersions  Part = "versions"   // versions
	PartDevices   Part = "devices"    // device ls
	PartCrashes   Part = "crashes"    // crash ls
	// PartLog: the health lines of the cluster log, read at the start and when the raised checks or the flags change.
	PartLog Part = "log" // log last N info cluster
)

// Parts lists every part in a fixed order.
func Parts() []Part {
	return []Part{PartStatus, PartHealth, PartOSDMap, PartUsage, PartPGs, PartPGDetails, PartPoolUsage, PartPoolIO,
		PartAutoscale, PartBalancer, PartProgress, PartConfig, PartMetadata, PartMons, PartMgrs, PartFS,
		PartVersions, PartDevices, PartCrashes, PartLog}
}

// State is the state of a part.
type State string

const (
	// StateOK: the data is from the last read, which succeeded.
	StateOK State = "ok"
	// StateDenied: the credentials may not run the command; no data, or
	// (when DataAt is set) data from before the denial.
	StateDenied State = "denied"
	// StateUnsupported: the release or an unloaded manager module does not
	// offer the command. No data.
	StateUnsupported State = "unsupported"
	// StateStale: the last read failed or was inconsistent; the data is the
	// last good one, of age Time - DataAt.
	StateStale State = "stale"
	// StateFailed: attempted, no good read so far.
	StateFailed State = "failed"
	// StatePending: not attempted yet. Cause is set when a read cannot be
	// attempted now (the connection is lost, no active manager).
	StatePending State = "pending"
)

// Causes of a part that is not ok. They are stable codes.
const (
	CauseConnectionLost = "connection_lost"
	CauseWrongCluster   = "wrong_cluster"
	CauseNoQuorum       = "no_quorum"
	// CauseNoAnswer: status did not finish in time (see ConnNoAnswer).
	CauseNoAnswer     = "no_answer"
	CauseNoManager    = "no_active_manager"
	CauseDenied       = "denied"
	CauseUnsupported  = "unsupported"
	CauseNotFound     = "not_found"
	CauseTimeout      = "timeout"
	CauseTooLarge     = "too_large"
	CauseMalformed    = "malformed"
	CauseInconsistent = "inconsistent"
	CauseFailed       = "failed"
	// CauseChanged: status reports a newer version of the part (an OSD map
	// epoch, a health or PG state fingerprint, ...) than the one read.
	CauseChanged = "changed"
	// CauseInterrupted: the part was read before the connection or the
	// manager was interrupted, and not since.
	CauseInterrupted = "interrupted"
	// CauseStatusLate: no good status was read within its limit (1.2 ×
	// Interval + the status timeout), so nothing proves the part current.
	CauseStatusLate = "status_late"
)

// Status is the state of one part.
type Status struct {
	State State `json:"state"`
	// DataAt is when the data shown was read; zero when there is none.
	DataAt time.Time `json:"data_at,omitzero"`
	// CheckedAt is the last attempt.
	CheckedAt time.Time `json:"checked_at,omitzero"`
	// Cause is one of the Cause codes; empty when State is ok.
	Cause string `json:"cause,omitempty"`
	// Detail is a bounded message without secrets or command output.
	Detail string `json:"detail,omitempty"`
	// Commands names the table entries of the part (for "denied: <command>").
	Commands []cephcmd.Name `json:"commands"`
}

// HasData reports whether the part carries data (fresh or stale).
func (p Status) HasData() bool { return !p.DataAt.IsZero() }

// ConnState is the state of the runner.
type ConnState string

const (
	ConnOK ConnState = "ok"
	// ConnLost: the runner cannot reach the hosts.
	ConnLost ConnState = "lost"
	// ConnNoQuorum: Ceph answered that the monitors do not answer (no
	// quorum, or the monitors are not reachable from the host).
	ConnNoQuorum ConnState = "no_quorum"
	// ConnNoAnswer: `status` did not finish within its time limit. Nothing
	// proves why: the monitors may have no quorum, or the link to the host
	// may be too slow.
	ConnNoAnswer ConnState = "no_answer"
	// ConnMismatch: the runner now reaches a cluster with another fsid; no
	// data from it is used, and the cluster reads nothing again.
	ConnMismatch ConnState = "mismatch"
)

// causeOfConn is the part cause for a connection that is not ok.
func causeOfConn(s ConnState) string {
	switch s {
	case ConnLost:
		return CauseConnectionLost
	case ConnNoQuorum:
		return CauseNoQuorum
	case ConnNoAnswer:
		return CauseNoAnswer
	case ConnMismatch:
		return CauseWrongCluster
	}
	return ""
}

// Connection describes the runner at the time of the snapshot.
type Connection struct {
	State ConnState `json:"state"`
	// Since is when the connection left the ok state; zero when ok.
	Since  time.Time `json:"since,omitzero"`
	Detail string    `json:"detail,omitempty"`
	// Busy: the status came late because the broker is being uploaded to a host of the cluster and fills the link; bytes
	// arrive, so the connection is not lost. Only with ConnNoAnswer.
	Busy bool `json:"busy,omitempty"`
	// ActualFSID is the fsid of the cluster that answered (mismatch only).
	ActualFSID string `json:"actual_fsid,omitempty"`
}

// ManagerState says whether a manager is active.
type ManagerState string

const (
	ManagerOK ManagerState = "ok"
	// ManagerNone: status says that no manager is active; the manager
	// commands are not run.
	ManagerNone ManagerState = "none"
	// ManagerUnknown: status was not read or does not say.
	ManagerUnknown ManagerState = "unknown"
)

// Manager is the state of the active manager.
type Manager struct {
	State ManagerState `json:"state"`
	Since time.Time    `json:"since,omitzero"` // when it was first seen missing
}

// Freshness says how current the data of an answer is.
type Freshness struct {
	// At is the time of the snapshot.
	At time.Time `json:"at"`
	// OldestAt is the oldest read time of the parts used; nil when none of
	// them has data.
	OldestAt *time.Time `json:"oldest_at,omitempty"`
	// Connection is the connection at the time of the snapshot.
	Connection Connection `json:"connection"`
	// Stale: a part used is not ok, or the connection is not ok.
	Stale bool `json:"stale"`
	// Parts are the parts used, so that a reader can tell which one makes the
	// answer stale.
	Parts []Part `json:"parts"`
}

// Freshness says how current the given parts of the snapshot are. It is
// the one rule for records, actions and metrics.
func (s *Snapshot) Freshness(parts ...Part) Freshness {
	f := Freshness{At: s.Time, Connection: s.Conn, Stale: s.Conn.State != ConnOK, Parts: slices.Clone(parts)}
	for _, p := range parts {
		st := s.Parts[p]
		if st.State != StateOK {
			f.Stale = true
		}
		if st.HasData() && (f.OldestAt == nil || st.DataAt.Before(*f.OldestAt)) {
			at := st.DataAt
			f.OldestAt = &at
		}
	}
	return f
}

// ReleaseInfo is the Ceph release of the cluster.
type ReleaseInfo struct {
	Major int    `json:"major"` // 18, 19, 20; 0 when unknown
	Name  string `json:"name"`  // "reef", "squid", "tentacle"
	// Mixed: daemons run more than one major release (upgrade in progress).
	Mixed bool `json:"mixed"`
	// Versions are the distinct version strings of all daemons, sorted.
	Versions []string `json:"versions,omitempty"`
	// Tested: the major release is one the plugin is tested against.
	Tested bool `json:"tested"`
}

// Snapshot is an immutable view of one cluster. Callers must not modify
// it or the slices and maps it holds. Every list is sorted by its key, so
// equal cluster state gives equal values.
type Snapshot struct {
	FSID      string          `json:"fsid"`
	Time      time.Time       `json:"time"`
	Seq       uint64          `json:"seq"` // increases with every new snapshot of a Cluster
	Release   ReleaseInfo     `json:"release"`
	Conn      Connection      `json:"conn"`
	Manager   Manager         `json:"manager"`
	Parts     map[Part]Status `json:"parts"`
	Sensitive bool            `json:"sensitive"` // values of the opt-in data are present
	Changes   bool            `json:"changes"`   // the connection offers the guarded changes

	// OSD map identity (PartOSDMap). Zero when the part has no data.
	Epoch        uint32  `json:"epoch"`
	CrushVersion *uint64 `json:"crush_version,omitempty"`
	// Flags are the cluster flags (noout, norebalance, ...), sorted.
	Flags []string `json:"flags"`
	// Ratios are nil when the OSD map has none set (0).
	Ratios *Ratios `json:"ratios,omitempty"`

	Health   *Health   `json:"health,omitempty"`   // PartStatus, details from PartHealth
	Capacity *Capacity `json:"capacity,omitempty"` // PartStatus, by class from PartPoolUsage
	IO       *IO       `json:"io,omitempty"`       // PartStatus
	Recovery *Recovery `json:"recovery,omitempty"` // PartStatus, events from PartProgress

	Hosts               []Host        `json:"hosts"`         // PartOSDMap (+ PartUsage, PartMetadata)
	OSDs                []OSD         `json:"osds"`          // PartOSDMap (+ PartUsage, PartMetadata)
	Pools               []Pool        `json:"pools"`         // PartOSDMap (+ PartPoolUsage, PartPoolIO, PartAutoscale)
	CrushTypes          []CrushType   `json:"crush_types"`   // PartOSDMap
	CrushBuckets        []CrushBucket `json:"crush_buckets"` // PartOSDMap
	CrushRules          []CrushRule   `json:"crush_rules"`   // PartOSDMap
	ECProfiles          []ECProfile   `json:"ec_profiles"`   // PartOSDMap
	PGStates            []StateCount  `json:"pg_states"`     // PartStatus
	ProblemPGs          []PG          `json:"problem_pgs"`   // PartPGs: PGs not exactly active+clean, at most MaxProblemPGs
	ProblemPGsTotal     int           `json:"problem_pgs_total"`
	ProblemPGsTruncated bool          `json:"problem_pgs_truncated"`
	// PGsUnconfirmed: the PGs were read once since the OSD map epoch changed.
	// pg dump carries no epoch, and a manager that lags answers with an older
	// map; the PGs are read again after a short floor.
	PGsUnconfirmed bool           `json:"pgs_unconfirmed"`
	Mons           []Mon          `json:"mons"`        // PartMons (+ quorum from PartStatus)
	Mgrs           []Mgr          `json:"mgrs"`        // PartMgrs
	MDSs           []MDS          `json:"mdss"`        // PartFS
	Filesystems    []Filesystem   `json:"filesystems"` // PartFS
	Balancer       *Balancer      `json:"balancer,omitempty"`
	Config         []ConfigOption `json:"config"`  // PartConfig
	Devices        []Device       `json:"devices"` // PartDevices
	Crashes        []Crash        `json:"crashes"` // PartCrashes
	// Times says from when the raised health checks, the set flags and the down OSDs have been so.
	Times Times `json:"times"`

	// PlacementError explains why Placement is nil while PartOSDMap has
	// data (the engine refused or could not load the maps).
	PlacementError string `json:"placement_error,omitempty"`

	placement    *placement.Snapshot
	pgs          []cephcmd.PGBrief
	pgsEpoch     uint32
	details      []cephcmd.PGDetail
	detailsEpoch uint32
	// marks are what status said before the read of a part, and for PartStatus now.
	marks   map[Part]*StatusMark
	located map[cephcmd.PGID]cephcmd.PGDetail
	meta    []cephcmd.OSDMeta
}

// Placement returns the placement engine snapshot of the OSD map part, or
// nil when the part has no data or the engine could not load it (see
// PlacementErr).
func (s *Snapshot) Placement() *placement.Snapshot { return s.placement }

// PGBriefs returns every PG of `pg dump pgs_brief` (PartPGs), sorted by id,
// and the OSD map epoch current when it was read. Do not modify.
func (s *Snapshot) PGBriefs() ([]cephcmd.PGBrief, uint32) { return s.pgs, s.pgsEpoch }

// StatusMark is what status said at one moment: for a reader that compares the cluster now with the cluster when a
// part was read. Do not modify.
type StatusMark struct {
	// At is when that status was read.
	At time.Time
	// Epoch is its OSD map epoch; OSDs, Up and In the counts of OSDs (nil: not reported).
	Epoch        uint32
	OSDs, Up, In *int
	// UpSince and InSince are the times (Unix seconds) of the last change of any OSD's up or in state (nil: not
	// reported).
	UpSince, InSince *int64
	// Checks are the codes of its health checks; PGStates the number of PGs by state.
	Checks   []string
	PGStates []StateCount
}

// StatusMark returns what status said at the start of the read of the data of p that the snapshot holds, and for
// PartStatus the newest status. nil when not known.
func (s *Snapshot) StatusMark(p Part) *StatusMark { return s.marks[p] }

// KnownLocations returns, for each PG that the PG list shows not clean, the last details of `pg ls` that located its
// objects: for a PG that pg ls now lists without them (for example while it peers), or no longer lists. Do not modify.
func (s *Snapshot) KnownLocations() map[cephcmd.PGID]cephcmd.PGDetail { return s.located }

// PGDetails returns the PGs of `pg ls` (PartPGDetails), sorted by id: where the objects of each PG in a listed state
// are, and the OSD map epoch current when it was read (as PGBriefs). nil when the part has no data. Do not modify.
func (s *Snapshot) PGDetails() ([]cephcmd.PGDetail, uint32) { return s.details, s.detailsEpoch }

// OSDMetadata returns the metadata of every OSD of `osd metadata` (PartMetadata), sorted by id, with the devices of
// each role. Do not modify.
func (s *Snapshot) OSDMetadata() []cephcmd.OSDMeta { return s.meta }

// Part returns the status of a part.
func (s *Snapshot) Part(p Part) Status { return s.Parts[p] }

// Times says from when what is wrong now has been so. The cluster dates a down OSD (osd_xinfo down_stamp) and, in
// its log, a health check and a flag of the OSD map; Seen holds when this connection first saw each of them, for what
// the cluster does not date. Only what is raised, set or down now is in them.
type Times struct {
	// Checks maps the code of a raised health check to when Ceph raised it, as the cluster log says.
	Checks map[string]time.Time `json:"checks"`
	// Flags maps a cluster flag that is set to when it was set, as the cluster log says.
	Flags map[string]time.Time `json:"flags"`
	// Seen maps "check:CODE", "flag:NAME" and "down:ID" to when this connection first saw it. It starts again with
	// the connection.
	Seen map[string]time.Time `json:"seen"`
	// DegradedFell is when the count of degraded objects last fell while PG_DEGRADED is raised, as this connection saw
	// it: a recovery that makes progress. nil when it has not fallen since the connection began or the check was raised.
	DegradedFell *time.Time `json:"degraded_fell,omitempty"`
}

// Since is when a thing of Times began: the cluster's time, or else when this connection first saw it (seen true).
// The cluster's time is never later than when this connection first saw it, nor later than now: the monitors' clock
// can differ from this computer's. ok is false when neither is known.
func (t Times) Since(key string, cluster *time.Time, now time.Time) (at time.Time, seen, ok bool) {
	first, known := t.Seen[key]
	if cluster != nil {
		at = *cluster
		if known && first.Before(at) {
			at = first
		}
		if at.After(now) {
			at = now
		}
		return at, false, true
	}
	return first, true, known
}

// MaxProblemPGs bounds Snapshot.ProblemPGs.
const MaxProblemPGs = 2000

// Ratios are the full ratios of the OSD map.
type Ratios struct {
	Full         float64 `json:"full"`
	BackfillFull float64 `json:"backfillfull"`
	NearFull     float64 `json:"nearfull"`
}

// Health is the health of the cluster.
type Health struct {
	Status string        `json:"status"` // HEALTH_OK, HEALTH_WARN, HEALTH_ERR
	Checks []HealthCheck `json:"checks"` // by code
	// DetailsAt is when the details were read (PartHealth); zero when none.
	DetailsAt time.Time `json:"details_at,omitzero"`
}

// HealthCheck is one health check.
type HealthCheck struct {
	Code     string   `json:"code"`
	Severity string   `json:"severity"`
	Message  string   `json:"message"`
	Count    *uint64  `json:"count,omitempty"`
	Muted    bool     `json:"muted"`
	Details  []string `json:"details,omitempty"` // at most MaxHealthDetails
	// DetailsTruncated: Ceph listed more detail lines.
	DetailsTruncated bool `json:"details_truncated"`
}

// MaxHealthDetails bounds HealthCheck.Details.
const MaxHealthDetails = 50

// Capacity is raw capacity in bytes.
type Capacity struct {
	TotalBytes *uint64         `json:"total_bytes,omitempty"`
	UsedBytes  *uint64         `json:"used_bytes,omitempty"`
	AvailBytes *uint64         `json:"avail_bytes,omitempty"`
	DataBytes  *uint64         `json:"data_bytes,omitempty"` // stored by clients, before replication
	ByClass    []ClassCapacity `json:"by_class"`
}

// ClassCapacity is the raw capacity of a device class.
type ClassCapacity struct {
	Class      string  `json:"class"`
	TotalBytes *uint64 `json:"total_bytes,omitempty"`
	UsedBytes  *uint64 `json:"used_bytes,omitempty"`
	AvailBytes *uint64 `json:"avail_bytes,omitempty"`
}

// Rates are client I/O rates. Nil: Ceph reported no value (no activity in
// its sampling window or field absent), which is not zero.
type Rates struct {
	ReadBytesSec  *uint64 `json:"read_bytes_sec,omitempty"`
	WriteBytesSec *uint64 `json:"write_bytes_sec,omitempty"`
	ReadOpsSec    *uint64 `json:"read_ops_sec,omitempty"`
	WriteOpsSec   *uint64 `json:"write_ops_sec,omitempty"`
}

// RecoveryRates are recovery rates.
type RecoveryRates struct {
	BytesSec   *uint64 `json:"bytes_sec,omitempty"`
	ObjectsSec *uint64 `json:"objects_sec,omitempty"`
	KeysSec    *uint64 `json:"keys_sec,omitempty"`
}

// IO is the cluster-wide I/O.
type IO struct {
	Client   Rates         `json:"client"`
	Recovery RecoveryRates `json:"recovery"`
}

// Recovery is the recovery state.
type Recovery struct {
	DegradedObjects  *uint64         `json:"degraded_objects,omitempty"`
	DegradedTotal    *uint64         `json:"degraded_total,omitempty"`
	DegradedRatio    *float64        `json:"degraded_ratio,omitempty"`
	MisplacedObjects *uint64         `json:"misplaced_objects,omitempty"`
	MisplacedTotal   *uint64         `json:"misplaced_total,omitempty"`
	MisplacedRatio   *float64        `json:"misplaced_ratio,omitempty"`
	UnfoundObjects   *uint64         `json:"unfound_objects,omitempty"`
	Rates            RecoveryRates   `json:"rates"`
	Events           []ProgressEvent `json:"events"` // in progress
}

// ProgressEvent is an event of the progress module.
type ProgressEvent struct {
	ID        string     `json:"id"`
	Message   string     `json:"message"`
	Progress  float64    `json:"progress"` // 0..1
	StartedAt *time.Time `json:"started_at,omitempty"`
}

// StateCount is a PG state and its count.
type StateCount struct {
	State string `json:"state"`
	Count uint64 `json:"count"`
}

// Host is a CRUSH bucket of type host (non-shadow) with its OSDs.
type Host struct {
	Name string  `json:"name"` // key
	ID   int32   `json:"id"`   // bucket id
	OSDs []int32 `json:"osds"` // sorted; also those in buckets below the host
	// Parents is the chain of ancestors from the parent to the root.
	Parents []string `json:"parents"`
}

// OSD is one OSD. Pointers are nil when the part that fills them has no
// data or Ceph did not report the value.
type OSD struct {
	ID    int32  `json:"id"` // key
	Name  string `json:"name"`
	Host  string `json:"host,omitempty"` // CRUSH host, "" when not under a host
	Class string `json:"class,omitempty"`
	// UUID is the OSD's uuid in the OSD map: an OSD made again under the same id gets another one.
	UUID      string `json:"uuid,omitempty"`
	Exists    bool   `json:"exists"`
	Up        bool   `json:"up"`
	In        bool   `json:"in"`
	Destroyed bool   `json:"destroyed"`
	// NoOut: Ceph does not mark the OSD out while it is down, because of a noout flag on the OSD, on its device class
	// or on a CRUSH bucket above it. The cluster-wide flag is in Snapshot.Flags.
	NoOut bool `json:"noout,omitempty"`
	// DownSince is when the monitors marked the OSD down, for an OSD that is down and whose map says it.
	DownSince       *time.Time `json:"down_since,omitempty"`
	CrushWeight     *float64   `json:"crush_weight,omitempty"` // TiB-based
	Reweight        *float64   `json:"reweight,omitempty"`     // 0..1
	PrimaryAffinity *float64   `json:"primary_affinity,omitempty"`
	// Usage (PartUsage).
	KB          *uint64  `json:"kb,omitempty"`
	KBUsed      *uint64  `json:"kb_used,omitempty"`
	KBAvail     *uint64  `json:"kb_avail,omitempty"`
	KBUsedOMAP  *uint64  `json:"kb_used_omap,omitempty"`
	KBUsedMeta  *uint64  `json:"kb_used_meta,omitempty"`
	Utilization *float64 `json:"utilization,omitempty"` // percent
	Var         *float64 `json:"var,omitempty"`
	PGs         *int     `json:"pgs,omitempty"`
	// Metadata (PartMetadata).
	Hostname    string   `json:"hostname,omitempty"` // as the daemon reports it
	Version     string   `json:"version,omitempty"`
	ObjectStore string   `json:"objectstore,omitempty"`
	Rotational  *bool    `json:"rotational,omitempty"`
	Devices     []string `json:"devices,omitempty"`
	DeviceIDs   []string `json:"device_ids,omitempty"`
	DedicatedDB *bool    `json:"dedicated_db,omitempty"`
	BdevBytes   *uint64  `json:"bdev_bytes,omitempty"`
}

// Pool is one pool.
type Pool struct {
	ID              int64    `json:"id"` // key
	Name            string   `json:"name"`
	Type            string   `json:"type"` // "replicated" or "erasure"
	Size            int      `json:"size"`
	MinSize         int      `json:"min_size"`
	CrushRule       int64    `json:"crush_rule"`
	RuleName        string   `json:"rule_name,omitempty"`
	PGNum           uint32   `json:"pg_num"`
	PGPNum          uint32   `json:"pgp_num"`
	PGNumTarget     *uint32  `json:"pg_num_target,omitempty"`
	Flags           []string `json:"flags"`
	Applications    []string `json:"applications"`
	ECProfile       string   `json:"ec_profile,omitempty"`
	K               *int     `json:"k,omitempty"`
	M               *int     `json:"m,omitempty"`
	AutoscaleMode   string   `json:"autoscale_mode,omitempty"`
	QuotaMaxBytes   *uint64  `json:"quota_max_bytes,omitempty"`
	QuotaMaxObjects *uint64  `json:"quota_max_objects,omitempty"`
	// Usage (PartPoolUsage).
	Stored      *uint64  `json:"stored,omitempty"`
	Objects     *uint64  `json:"objects,omitempty"`
	Used        *uint64  `json:"used,omitempty"`
	PercentUsed *float64 `json:"percent_used,omitempty"` // fraction
	MaxAvail    *uint64  `json:"max_avail,omitempty"`
	// I/O (PartPoolIO).
	IO       *Rates         `json:"io,omitempty"`
	Recovery *RecoveryRates `json:"recovery,omitempty"`
	// Autoscaler (PartAutoscale).
	Autoscale *Autoscale `json:"autoscale,omitempty"`
}

// Autoscale is the autoscaler view of a pool.
type Autoscale struct {
	PGNumIdeal  *uint32  `json:"pg_num_ideal,omitempty"`
	PGNumFinal  *uint32  `json:"pg_num_final,omitempty"`
	WouldAdjust *bool    `json:"would_adjust,omitempty"`
	Bulk        *bool    `json:"bulk,omitempty"`
	TargetRatio *float64 `json:"target_ratio,omitempty"`
	TargetBytes *uint64  `json:"target_bytes,omitempty"`
}

// ECProfile is an erasure-code profile. Values are not secret.
type ECProfile struct {
	Name          string            `json:"name"` // key
	K             *int              `json:"k,omitempty"`
	M             *int              `json:"m,omitempty"`
	Plugin        string            `json:"plugin,omitempty"`
	FailureDomain string            `json:"failure_domain,omitempty"`
	DeviceClass   string            `json:"device_class,omitempty"`
	Values        map[string]string `json:"values"`
}

// CrushType is a bucket type.
type CrushType struct {
	ID   int32  `json:"id"`
	Name string `json:"name"`
}

// CrushBucket is a non-shadow bucket.
type CrushBucket struct {
	ID       int32   `json:"id"` // key
	Name     string  `json:"name"`
	Type     string  `json:"type"`
	Parent   *int32  `json:"parent,omitempty"`
	Children []int32 `json:"children"` // bucket ids (negative) and OSD ids, in item order
	Weight   float64 `json:"weight"`   // sum of item weights, TiB-based (16.16 / 65536)
	Alg      string  `json:"alg"`
}

// CrushRule is a rule with a readable step summary.
type CrushRule struct {
	ID    int64  `json:"id"` // key
	Name  string `json:"name"`
	Type  string `json:"type"` // "replicated", "erasure", "msr_firstn", "msr_indep", or the number
	Root  string `json:"root,omitempty"`
	Class string `json:"class,omitempty"`
	// FailureDomain is the bucket type of the first choose step ("host",
	// "osd", ...); "" when the rule has none. A rule with several choose
	// steps says the rest in Steps.
	FailureDomain string   `json:"failure_domain,omitempty"`
	Steps         []string `json:"steps"` // e.g. "take default class hdd", "chooseleaf firstn 0 type host"
}

// PG is a placement group that is not exactly active+clean.
type PG struct {
	ID            string  `json:"id"` // key, "<pool>.<hex>"
	Pool          int64   `json:"pool"`
	State         string  `json:"state"`
	Up            []int32 `json:"up"` // cephcmd.NoOSD marks a hole
	Acting        []int32 `json:"acting"`
	UpPrimary     int32   `json:"up_primary"`
	ActingPrimary int32   `json:"acting_primary"`
}

// Mon is a monitor.
type Mon struct {
	Name     string   `json:"name"` // key
	Rank     int      `json:"rank"`
	Addrs    []string `json:"addrs"`
	InQuorum *bool    `json:"in_quorum,omitempty"` // nil when quorum is unknown
}

// Mgr is a manager daemon.
type Mgr struct {
	Name   string `json:"name"` // key
	Active bool   `json:"active"`
}

// MDS is a metadata server.
type MDS struct {
	Name       string `json:"name"`                 // key
	Filesystem string `json:"filesystem,omitempty"` // "" for standbys
	Rank       int    `json:"rank"`                 // -1 for standbys
	State      string `json:"state"`
}

// Filesystem is a CephFS file system.
type Filesystem struct {
	Name         string  `json:"name"` // key
	ID           int64   `json:"id"`
	MetadataPool int64   `json:"metadata_pool"`
	DataPools    []int64 `json:"data_pools"`
	MaxMDS       int     `json:"max_mds"`
	Failed       []int   `json:"failed"`
	Damaged      []int   `json:"damaged"`
}

// Balancer is the balancer module state.
type Balancer struct {
	Active bool   `json:"active"`
	Mode   string `json:"mode"`
	// LastResult is the last optimisation result text of the module.
	LastResult           string `json:"last_result,omitempty"`
	NoOptimizationNeeded *bool  `json:"no_optimization_needed,omitempty"`
}

// ConfigOption is one stored option. Value is empty and ValueHidden true
// unless the connection opts in (Options.Sensitive); values of options
// whose names mark secrets are never returned.
type ConfigOption struct {
	Section          string `json:"section"`
	Name             string `json:"name"`
	Mask             string `json:"mask,omitempty"`
	Level            string `json:"level,omitempty"`
	Value            string `json:"value,omitempty"`
	ValueHidden      bool   `json:"value_hidden"`
	Secret           bool   `json:"secret"`
	RuntimeUpdatable *bool  `json:"runtime_updatable,omitempty"`
}

// Device is a physical device known to the devicehealth module.
type Device struct {
	ID                string   `json:"id"` // key, vendor_model_serial
	Hosts             []string `json:"hosts"`
	Daemons           []string `json:"daemons"`
	LifeExpectancyMin string   `json:"life_expectancy_min,omitempty"`
	LifeExpectancyMax string   `json:"life_expectancy_max,omitempty"`
	WearLevel         *float64 `json:"wear_level,omitempty"`
}

// Crash is a crash report (metadata).
type Crash struct {
	ID        string `json:"id"` // key
	Timestamp string `json:"timestamp"`
	Entity    string `json:"entity"`
	Archived  bool   `json:"archived"`
}

// CauseWords says a cause in words for a person; "" for no cause.
func CauseWords(cause string) string {
	switch cause {
	case CauseConnectionLost:
		return "the connection to the hosts of the cluster is lost"
	case CauseNoAnswer:
		return "the cluster's status did not come within its time limit: the monitors may have no quorum, or the link to the hosts is too slow"
	case CauseNoQuorum:
		return "ceph waited for the monitors in vain: they have no quorum or are not reachable, or ceph hangs on the host"
	case CauseWrongCluster:
		return "the hosts now reach another cluster"
	case CauseNoManager:
		return "no manager is active"
	case CauseTimeout:
		return "the command timed out"
	case CauseTooLarge:
		return "the answer is larger than the plugin reads"
	case CauseMalformed:
		return "the answer could not be decoded"
	case CauseInconsistent:
		return "the maps changed while they were read"
	case CauseNotFound:
		return "the cluster has no such object"
	case CauseFailed:
		return "the command failed"
	case CauseChanged:
		return "the cluster reports a newer version, which is being read"
	case CauseStatusLate:
		return "the cluster's status was not read in time, so the data cannot be shown as current"
	case CauseInterrupted:
		return "it was read before the connection or the manager was interrupted, and is being read again"
	}
	return ""
}
