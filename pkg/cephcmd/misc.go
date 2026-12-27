package cephcmd

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// ---- df detail ---------------------------------------------------------------------

// DFReport is the decoded output of `ceph df detail`. Sizes are bytes.
type DFReport struct {
	Stats   DFStats
	ByClass []DFClass // sorted by class
	Pools   []DFPool  // by id
}

// DFStats is the raw capacity of the cluster or of one device class.
type DFStats struct {
	TotalBytes        *uint64
	TotalAvailBytes   *uint64
	TotalUsedBytes    *uint64
	TotalUsedRawBytes *uint64
	TotalUsedRawRatio *float64
	NumOSDs           *int
}

// DFClass is the capacity of one device class.
type DFClass struct {
	Class string
	DFStats
}

// DFPool is the usage of one pool.
type DFPool struct {
	ID          int64
	Name        string
	Stored      *uint64
	StoredRaw   *uint64
	Objects     *uint64
	BytesUsed   *uint64
	PercentUsed *float64 // fraction 0..1 as Ceph reports it
	MaxAvail    *uint64
	QuotaBytes  *uint64
	QuotaObjs   *uint64
	AvailRaw    *uint64
	RdOps       *uint64 // cumulative
	WrOps       *uint64
	RdBytes     *uint64
	WrBytes     *uint64
}

type dfStatsJSON struct {
	TotalBytes        *flexUint `json:"total_bytes"`
	TotalAvailBytes   *flexUint `json:"total_avail_bytes"`
	TotalUsedBytes    *flexUint `json:"total_used_bytes"`
	TotalUsedRawBytes *flexUint `json:"total_used_raw_bytes"`
	TotalUsedRawRatio *float64  `json:"total_used_raw_ratio"`
	NumOSDs           *int      `json:"num_osds"`
}

func (s *dfStatsJSON) decode(path string) (DFStats, error) {
	if s.TotalUsedRawRatio != nil {
		if err := finite(*s.TotalUsedRawRatio, path+".total_used_raw_ratio"); err != nil {
			return DFStats{}, err
		}
	}
	return DFStats{TotalBytes: u64p(s.TotalBytes), TotalAvailBytes: u64p(s.TotalAvailBytes), TotalUsedBytes: u64p(s.TotalUsedBytes),
		TotalUsedRawBytes: u64p(s.TotalUsedRawBytes), TotalUsedRawRatio: s.TotalUsedRawRatio, NumOSDs: s.NumOSDs}, nil
}

func decodeDF(b []byte) (*DFReport, error) {
	var d struct {
		Stats   *dfStatsJSON           `json:"stats"`
		ByClass map[string]dfStatsJSON `json:"stats_by_class"`
		Pools   json.RawMessage        `json:"pools"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	if d.Stats == nil {
		return nil, perr("stats", "missing")
	}
	out := &DFReport{}
	var err error
	if out.Stats, err = d.Stats.decode("stats"); err != nil {
		return nil, err
	}
	for c, s := range d.ByClass {
		st, err := s.decode("stats_by_class." + c)
		if err != nil {
			return nil, err
		}
		out.ByClass = append(out.ByClass, DFClass{Class: c, DFStats: st})
	}
	slices.SortFunc(out.ByClass, func(a, b DFClass) int { return strings.Compare(a.Class, b.Class) })
	if isNull(d.Pools) {
		return nil, perr("pools", "missing")
	}
	err = eachElem(d.Pools, "pools", func(i int, p *struct {
		Name  *string `json:"name"`
		ID    *int64  `json:"id"`
		Stats *struct {
			Stored      *flexUint `json:"stored"`
			StoredRaw   *flexUint `json:"stored_raw"`
			Objects     *flexUint `json:"objects"`
			BytesUsed   *flexUint `json:"bytes_used"`
			PercentUsed *float64  `json:"percent_used"`
			MaxAvail    *flexUint `json:"max_avail"`
			QuotaBytes  *flexUint `json:"quota_bytes"`
			QuotaObjs   *flexUint `json:"quota_objects"`
			AvailRaw    *flexUint `json:"avail_raw"`
			Rd          *flexUint `json:"rd"`
			Wr          *flexUint `json:"wr"`
			RdBytes     *flexUint `json:"rd_bytes"`
			WrBytes     *flexUint `json:"wr_bytes"`
		} `json:"stats"`
	}) error {
		pp := index("pools", i)
		dp := DFPool{}
		var err error
		if dp.ID, err = need(p.ID, pp+".id"); err != nil {
			return err
		}
		if dp.Name, err = need(p.Name, pp+".name"); err != nil {
			return err
		}
		if p.Stats == nil {
			return perr(pp+".stats", "missing")
		}
		s := p.Stats
		if s.PercentUsed != nil {
			if err := finite(*s.PercentUsed, pp+".stats.percent_used"); err != nil {
				return err
			}
		}
		dp.Stored, dp.StoredRaw, dp.Objects, dp.BytesUsed = u64p(s.Stored), u64p(s.StoredRaw), u64p(s.Objects), u64p(s.BytesUsed)
		dp.PercentUsed, dp.MaxAvail, dp.QuotaBytes, dp.QuotaObjs, dp.AvailRaw = s.PercentUsed, u64p(s.MaxAvail), u64p(s.QuotaBytes), u64p(s.QuotaObjs), u64p(s.AvailRaw)
		dp.RdOps, dp.WrOps, dp.RdBytes, dp.WrBytes = u64p(s.Rd), u64p(s.Wr), u64p(s.RdBytes), u64p(s.WrBytes)
		out.Pools = append(out.Pools, dp)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out.Pools, func(a, b DFPool) int { return cmpInt(a.ID, b.ID) })
	return out, nil
}

func cmpInt[T ~int | ~int32 | ~int64 | ~uint32 | ~uint64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ---- osd pool stats -------------------------------------------------------------------

// PoolIO is the current client and recovery rate of one pool.
type PoolIO struct {
	ID   int64
	Name string

	ReadBytesSec, WriteBytesSec *uint64
	ReadOpPerSec, WriteOpPerSec *uint64

	RecoveringObjectsPerSec, RecoveringBytesPerSec, RecoveringKeysPerSec *uint64
}

func decodePoolStats(b []byte) ([]PoolIO, error) {
	out := []PoolIO{}
	err := eachElem(b, "", func(i int, p *struct {
		PoolName     *string `json:"pool_name"`
		PoolID       *int64  `json:"pool_id"`
		RecoveryRate *struct {
			Objects *flexUint `json:"recovering_objects_per_sec"`
			Bytes   *flexUint `json:"recovering_bytes_per_sec"`
			Keys    *flexUint `json:"recovering_keys_per_sec"`
		} `json:"recovery_rate"`
		ClientIORate *struct {
			ReadBytes  *flexUint `json:"read_bytes_sec"`
			WriteBytes *flexUint `json:"write_bytes_sec"`
			ReadOps    *flexUint `json:"read_op_per_sec"`
			WriteOps   *flexUint `json:"write_op_per_sec"`
		} `json:"client_io_rate"`
	}) error {
		pp := index("", i)
		io := PoolIO{}
		var err error
		if io.ID, err = need(p.PoolID, pp+".pool_id"); err != nil {
			return err
		}
		if io.Name, err = need(p.PoolName, pp+".pool_name"); err != nil {
			return err
		}
		if r := p.RecoveryRate; r != nil {
			io.RecoveringObjectsPerSec, io.RecoveringBytesPerSec, io.RecoveringKeysPerSec = u64p(r.Objects), u64p(r.Bytes), u64p(r.Keys)
		}
		if c := p.ClientIORate; c != nil {
			io.ReadBytesSec, io.WriteBytesSec, io.ReadOpPerSec, io.WriteOpPerSec = u64p(c.ReadBytes), u64p(c.WriteBytes), u64p(c.ReadOps), u64p(c.WriteOps)
		}
		out = append(out, io)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b PoolIO) int { return cmpInt(a.ID, b.ID) })
	return out, nil
}

// ---- erasure-code profiles ------------------------------------------------------------

func decodeStringList(b []byte) ([]string, error) {
	var v []string
	if err := unmarshal(b, &v, ""); err != nil {
		return nil, err
	}
	if v == nil {
		return nil, perr("", "expected array")
	}
	slices.Sort(v)
	return v, nil
}

func decodeStringMap(b []byte) (map[string]string, error) {
	var v map[string]string
	if err := unmarshal(b, &v, ""); err != nil {
		return nil, err
	}
	if v == nil {
		return nil, perr("", "expected object")
	}
	return v, nil
}

// ---- autoscale-status ---------------------------------------------------------------------

// AutoscaleRow is one pool of `osd pool autoscale-status`.
type AutoscaleRow struct {
	PoolID               int64
	PoolName             string
	Mode                 string
	PGNumTarget          *uint32
	PGNumIdeal           *uint32
	PGNumFinal           *uint32
	WouldAdjust          *bool
	Bias                 *float64
	Bulk                 *bool
	RawUsedRate          *float64
	CapacityRatio        *float64
	ActualCapacityRatio  *float64
	TargetBytes          *uint64
	TargetRatio          *float64
	EffectiveTargetRatio *float64
	LogicalUsed          *uint64
	RawUsed              *uint64
	SubtreeCapacity      *uint64
	CrushRootID          *int64
}

// autoscaleJSON is printed by the pg_autoscaler module (Python): every
// number may be a float.
type autoscaleJSON struct {
	PoolID               *pyInt    `json:"pool_id"`
	PoolName             *string   `json:"pool_name"`
	Mode                 *string   `json:"pg_autoscale_mode"`
	PGNumTarget          *pyInt    `json:"pg_num_target"`
	PGNumIdeal           *pyInt    `json:"pg_num_ideal"`
	PGNumFinal           *pyInt    `json:"pg_num_final"`
	WouldAdjust          *flexBool `json:"would_adjust"`
	Bias                 *float64  `json:"bias"`
	Bulk                 *flexBool `json:"bulk"`
	RawUsedRate          *float64  `json:"raw_used_rate"`
	CapacityRatio        *float64  `json:"capacity_ratio"`
	ActualCapacityRatio  *float64  `json:"actual_capacity_ratio"`
	TargetBytes          *pyQty    `json:"target_bytes"`
	TargetRatio          *float64  `json:"target_ratio"`
	EffectiveTargetRatio *float64  `json:"effective_target_ratio"`
	LogicalUsed          *pyQty    `json:"logical_used"`
	RawUsed              *pyQty    `json:"raw_used"`
	SubtreeCapacity      *pyQty    `json:"subtree_capacity"`
	CrushRootID          *pyInt    `json:"crush_root_id"`
}

func decodeAutoscale(b []byte) ([]AutoscaleRow, error) {
	out := []AutoscaleRow{}
	err := eachElem(b, "", func(i int, r *autoscaleJSON) error {
		p := index("", i)
		row := AutoscaleRow{WouldAdjust: boolp(r.WouldAdjust), Bias: r.Bias, Bulk: boolp(r.Bulk), RawUsedRate: r.RawUsedRate,
			CapacityRatio: r.CapacityRatio, ActualCapacityRatio: r.ActualCapacityRatio, TargetBytes: qtyp(r.TargetBytes),
			TargetRatio: r.TargetRatio, EffectiveTargetRatio: r.EffectiveTargetRatio, LogicalUsed: qtyp(r.LogicalUsed),
			RawUsed: qtyp(r.RawUsed), SubtreeCapacity: qtyp(r.SubtreeCapacity), CrushRootID: intp(r.CrushRootID)}
		id, err := need(r.PoolID, p+".pool_id")
		if err != nil {
			return err
		}
		row.PoolID = int64(id)
		if row.PoolName, err = need(r.PoolName, p+".pool_name"); err != nil {
			return err
		}
		for _, f := range []struct {
			v    *pyInt
			dst  **uint32
			name string
		}{{r.PGNumTarget, &row.PGNumTarget, "pg_num_target"}, {r.PGNumIdeal, &row.PGNumIdeal, "pg_num_ideal"}, {r.PGNumFinal, &row.PGNumFinal, "pg_num_final"}} {
			if *f.dst, err = pgCount(f.v, p+"."+f.name); err != nil {
				return err
			}
		}
		row.Mode = str(r.Mode)
		for _, f := range []struct {
			v    *float64
			name string
		}{{r.Bias, "bias"}, {r.RawUsedRate, "raw_used_rate"}, {r.CapacityRatio, "capacity_ratio"},
			{r.ActualCapacityRatio, "actual_capacity_ratio"}, {r.TargetRatio, "target_ratio"}, {r.EffectiveTargetRatio, "effective_target_ratio"}} {
			if f.v != nil {
				if err := finite(*f.v, p+"."+f.name); err != nil {
					return err
				}
			}
		}
		out = append(out, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b AutoscaleRow) int { return cmpInt(a.PoolID, b.PoolID) })
	return out, nil
}

// ---- balancer status -------------------------------------------------------------------------

// BalancerReport is the decoded output of `ceph balancer status`.
type BalancerReport struct {
	Active               bool
	Mode                 string
	NoOptimizationNeeded *bool
	OptimizeResult       string
	LastOptimizeStarted  string
	LastOptimizeDuration string
	Plans                []string
}

func decodeBalancer(b []byte) (*BalancerReport, error) {
	var d struct {
		Active               *flexBool `json:"active"`
		Mode                 *string   `json:"mode"`
		NoOptimizationNeeded *flexBool `json:"no_optimization_needed"`
		OptimizeResult       *string   `json:"optimize_result"`
		LastOptimizeStarted  *string   `json:"last_optimize_started"`
		LastOptimizeDuration *string   `json:"last_optimize_duration"`
		Plans                []string  `json:"plans"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	act, err := need(d.Active, "active")
	if err != nil {
		return nil, err
	}
	mode, err := need(d.Mode, "mode")
	if err != nil {
		return nil, err
	}
	return &BalancerReport{Active: bool(act), Mode: mode, NoOptimizationNeeded: boolp(d.NoOptimizationNeeded),
		OptimizeResult: str(d.OptimizeResult), LastOptimizeStarted: str(d.LastOptimizeStarted),
		LastOptimizeDuration: str(d.LastOptimizeDuration), Plans: d.Plans}, nil
}

// ---- progress json -------------------------------------------------------------------------------

// ProgressReport is the decoded output of `ceph progress json`.
type ProgressReport struct {
	Events    []ProgressEvent // in progress, sorted by start, then id
	Completed []ProgressEvent // finished, as reported (most recent last)
}

// ProgressEvent is one event of the progress module.
type ProgressEvent struct {
	ID             string
	Message        string
	Progress       float64  // 0..1
	StartedAt      *float64 // Unix seconds
	FinishedAt     *float64
	Failed         bool
	FailureMessage string
}

type progressEventJSON struct {
	ID             *string   `json:"id"`
	Message        *string   `json:"message"`
	Progress       *float64  `json:"progress"`
	StartedAt      *float64  `json:"started_at"`
	FinishedAt     *float64  `json:"finished_at"`
	Failed         *flexBool `json:"failed"`
	FailureMessage *string   `json:"failure_message"`
}

func decodeProgressEvents(raw json.RawMessage, path string) ([]ProgressEvent, error) {
	out := []ProgressEvent{}
	if isNull(raw) {
		return out, nil
	}
	err := eachElem(raw, path, func(i int, e *progressEventJSON) error {
		p := index(path, i)
		ev := ProgressEvent{StartedAt: e.StartedAt, FinishedAt: e.FinishedAt, FailureMessage: str(e.FailureMessage)}
		var err error
		if ev.ID, err = need(e.ID, p+".id"); err != nil {
			return err
		}
		if ev.Message, err = need(e.Message, p+".message"); err != nil {
			return err
		}
		if ev.Progress, err = need(e.Progress, p+".progress"); err != nil {
			return err
		}
		for _, f := range []struct {
			v    *float64
			name string
		}{{&ev.Progress, "progress"}, {e.StartedAt, "started_at"}, {e.FinishedAt, "finished_at"}} {
			if f.v != nil {
				if err := finite(*f.v, p+"."+f.name); err != nil {
					return err
				}
			}
		}
		if e.Failed != nil {
			ev.Failed = bool(*e.Failed)
		}
		out = append(out, ev)
		return nil
	})
	return out, err
}

func decodeProgress(b []byte) (*ProgressReport, error) {
	var d struct {
		Events    json.RawMessage `json:"events"`
		Completed json.RawMessage `json:"completed"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	if isNull(d.Events) {
		return nil, perr("events", "missing")
	}
	out := &ProgressReport{}
	var err error
	if out.Events, err = decodeProgressEvents(d.Events, "events"); err != nil {
		return nil, err
	}
	if out.Completed, err = decodeProgressEvents(d.Completed, "completed"); err != nil {
		return nil, err
	}
	slices.SortStableFunc(out.Events, func(a, b ProgressEvent) int {
		var sa, sb float64
		if a.StartedAt != nil {
			sa = *a.StartedAt
		}
		if b.StartedAt != nil {
			sb = *b.StartedAt
		}
		if c := cmpFloat(sa, sb); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ---- config dump --------------------------------------------------------------------------

// ConfigEntry is one stored option of the monitor configuration database.
// Value is sensitive: see IsSecretOption and cluster options.
type ConfigEntry struct {
	Section            string
	Name               string
	Value              string
	Level              string
	CanUpdateAtRuntime *bool
	Mask               string
	LocationType       string
	LocationValue      string
}

func decodeConfigDump(b []byte) ([]ConfigEntry, error) {
	out := []ConfigEntry{}
	err := eachElem(b, "", func(i int, e *struct {
		Section            *string   `json:"section"`
		Name               *string   `json:"name"`
		Value              *string   `json:"value"`
		Level              *string   `json:"level"`
		CanUpdateAtRuntime *flexBool `json:"can_update_at_runtime"`
		Mask               *string   `json:"mask"`
		LocationType       *string   `json:"location_type"`
		LocationValue      *string   `json:"location_value"`
	}) error {
		p := index("", i)
		c := ConfigEntry{Level: str(e.Level), CanUpdateAtRuntime: boolp(e.CanUpdateAtRuntime), Mask: str(e.Mask),
			LocationType: str(e.LocationType), LocationValue: str(e.LocationValue)}
		var err error
		if c.Section, err = need(e.Section, p+".section"); err != nil {
			return err
		}
		if c.Name, err = need(e.Name, p+".name"); err != nil {
			return err
		}
		if c.Value, err = need(e.Value, p+".value"); err != nil {
			return err
		}
		out = append(out, c)
		return nil
	})
	return out, err
}

// secretTokens are words of option names that mark secret values.
var secretTokens = []string{"key", "keys", "keyring", "keyfile", "secret", "secrets", "password", "passwd",
	"pass", "token", "tokens", "credential", "credentials", "cert", "certificate", "private", "auth", "sasl", "jwt"}

// IsSecretOption reports whether a configuration option or metadata key may
// hold a secret. Its value is never returned, even when the connection
// opts in to configuration values.
func IsSecretOption(name string) bool {
	for w := range strings.FieldsFuncSeq(strings.ToLower(name), func(r rune) bool {
		return r == '_' || r == '-' || r == '/' || r == '.' || r == ' '
	}) {
		if slices.Contains(secretTokens, w) {
			return true
		}
	}
	return false
}

// ---- osd metadata ---------------------------------------------------------------------------

// OSDMeta is the metadata of one OSD. Unknown keys are not kept.
type OSDMeta struct {
	ID                 int32
	Hostname           string
	CephVersion        string // ceph_version_short, else ceph_version
	CephRelease        string
	ObjectStore        string
	Rotational         *bool
	DefaultDeviceClass string
	Devices            []string          // kernel names, e.g. "sda"
	DeviceIDs          map[string]string // kernel name to vendor_model_serial
	BdevSize           *uint64
	DedicatedDB        *bool
	DedicatedWAL       *bool
	DBDevices          []string
	FrontAddr          string
	BackAddr           string
	Kernel             string
	Distro             string
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func metaBool(s string, path string) (*bool, error) {
	switch s {
	case "":
		return nil, nil
	case "1", "true":
		t := true
		return &t, nil
	case "0", "false":
		f := false
		return &f, nil
	}
	return nil, perr(path, "expected \"0\" or \"1\"")
}

func decodeOSDMetadata(b []byte) ([]OSDMeta, error) {
	out := []OSDMeta{}
	seen := map[int32]bool{}
	err := eachElem(b, "", func(i int, m *map[string]json.RawMessage) error {
		p := index("", i)
		rawID, ok := (*m)["id"]
		if !ok {
			return perr(p+".id", "missing")
		}
		var id64 int64
		if err := unmarshal(rawID, &id64, p+".id"); err != nil {
			return err
		}
		id, err := osdID(id64, p+".id")
		if err != nil {
			return err
		}
		if seen[id] {
			return perr(p+".id", "duplicate OSD id")
		}
		seen[id] = true
		get := func(k string) (string, error) {
			raw, ok := (*m)[k]
			if !ok {
				return "", nil
			}
			var s string
			if err := unmarshal(raw, &s, p+"."+k); err != nil {
				return "", err
			}
			return s, nil
		}
		md := OSDMeta{ID: id}
		fields := []struct {
			key string
			dst *string
		}{{"hostname", &md.Hostname}, {"ceph_version_short", &md.CephVersion}, {"ceph_release", &md.CephRelease},
			{"osd_objectstore", &md.ObjectStore}, {"default_device_class", &md.DefaultDeviceClass},
			{"front_addr", &md.FrontAddr}, {"back_addr", &md.BackAddr}, {"kernel_version", &md.Kernel}, {"distro_description", &md.Distro}}
		for _, f := range fields {
			if *f.dst, err = get(f.key); err != nil {
				return err
			}
		}
		if md.CephVersion == "" {
			if md.CephVersion, err = get("ceph_version"); err != nil {
				return err
			}
		}
		var s string
		if s, err = get("rotational"); err != nil {
			return err
		}
		if md.Rotational, err = metaBool(s, p+".rotational"); err != nil {
			return err
		}
		if s, err = get("bluefs_dedicated_db"); err != nil {
			return err
		}
		if md.DedicatedDB, err = metaBool(s, p+".bluefs_dedicated_db"); err != nil {
			return err
		}
		if s, err = get("bluefs_dedicated_wal"); err != nil {
			return err
		}
		if md.DedicatedWAL, err = metaBool(s, p+".bluefs_dedicated_wal"); err != nil {
			return err
		}
		if s, err = get("devices"); err != nil {
			return err
		}
		md.Devices = splitList(s)
		if s, err = get("bluefs_db_devices"); err != nil {
			return err
		}
		md.DBDevices = splitList(s)
		if s, err = get("device_ids"); err != nil {
			return err
		}
		for _, pair := range splitList(s) {
			dev, did, ok := strings.Cut(pair, "=")
			if !ok || dev == "" {
				return perr(p+".device_ids", "expected dev=id pairs")
			}
			if md.DeviceIDs == nil {
				md.DeviceIDs = map[string]string{}
			}
			md.DeviceIDs[dev] = did
		}
		if s, err = get("bluestore_bdev_size"); err != nil {
			return err
		}
		if s != "" {
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return perr(p+".bluestore_bdev_size", "expected a decimal integer")
			}
			md.BdevSize = &v
		}
		out = append(out, md)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b OSDMeta) int { return cmpInt(a.ID, b.ID) })
	return out, nil
}

// ---- mon dump ------------------------------------------------------------------------------------

// MonDumpReport is the decoded output of `ceph mon dump`.
type MonDumpReport struct {
	Epoch             uint64
	FSID              string
	MinMonReleaseName string
	Mons              []Mon // by rank
	Quorum            []int // ranks; nil when absent
}

// Mon is one monitor.
type Mon struct {
	Rank       int
	Name       string
	PublicAddr string   // legacy "ip:port/nonce"
	Addrs      []string // addrvec "type:addr"
}

func decodeMonDump(b []byte) (*MonDumpReport, error) {
	var d struct {
		Epoch             *flexUint       `json:"epoch"`
		FSID              *string         `json:"fsid"`
		MinMonReleaseName *string         `json:"min_mon_release_name"`
		Mons              json.RawMessage `json:"mons"`
		Quorum            []int           `json:"quorum"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	ep, err := need(d.Epoch, "epoch")
	if err != nil {
		return nil, err
	}
	fsid, err := need(d.FSID, "fsid")
	if err != nil {
		return nil, err
	}
	if !ValidFSID(fsid) {
		return nil, perr("fsid", "not a UUID")
	}
	out := &MonDumpReport{Epoch: uint64(ep), FSID: strings.ToLower(fsid), MinMonReleaseName: str(d.MinMonReleaseName), Quorum: d.Quorum}
	if isNull(d.Mons) {
		return nil, perr("mons", "missing")
	}
	err = eachElem(d.Mons, "mons", func(i int, m *struct {
		Rank        *int    `json:"rank"`
		Name        *string `json:"name"`
		PublicAddr  *string `json:"public_addr"`
		PublicAddrs *struct {
			Addrvec []struct {
				Type *string `json:"type"`
				Addr *string `json:"addr"`
			} `json:"addrvec"`
		} `json:"public_addrs"`
	}) error {
		p := index("mons", i)
		mon := Mon{PublicAddr: str(m.PublicAddr)}
		var err error
		if mon.Rank, err = need(m.Rank, p+".rank"); err != nil {
			return err
		}
		if mon.Name, err = need(m.Name, p+".name"); err != nil {
			return err
		}
		if m.PublicAddrs != nil {
			for _, a := range m.PublicAddrs.Addrvec {
				mon.Addrs = append(mon.Addrs, str(a.Type)+":"+str(a.Addr))
			}
		}
		out.Mons = append(out.Mons, mon)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out.Mons, func(a, b Mon) int { return cmpInt(a.Rank, b.Rank) })
	return out, nil
}

// ---- mgr dump ----------------------------------------------------------------------------------

// MgrDumpReport keeps the fields of `ceph mgr dump` that the plugin shows.
type MgrDumpReport struct {
	Epoch      uint64
	ActiveName string // "" when no manager is active
	ActiveGID  *uint64
	Available  bool
	Standbys   []string          // names, sorted
	Modules    []string          // enabled modules, sorted
	Services   map[string]string // service name to URL
}

func decodeMgrDump(b []byte) (*MgrDumpReport, error) {
	var d struct {
		Epoch      *flexUint `json:"epoch"`
		ActiveName *string   `json:"active_name"`
		ActiveGID  *flexUint `json:"active_gid"`
		Available  *flexBool `json:"available"`
		Standbys   []struct {
			Name *string `json:"name"`
		} `json:"standbys"`
		Modules  []string          `json:"modules"`
		Services map[string]string `json:"services"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	ep, err := need(d.Epoch, "epoch")
	if err != nil {
		return nil, err
	}
	av, err := need(d.Available, "available")
	if err != nil {
		return nil, err
	}
	out := &MgrDumpReport{Epoch: uint64(ep), ActiveName: str(d.ActiveName), ActiveGID: u64p(d.ActiveGID), Available: bool(av),
		Modules: slices.Sorted(slices.Values(d.Modules)), Services: d.Services}
	for i, s := range d.Standbys {
		n, err := need(s.Name, index("standbys", i)+".name")
		if err != nil {
			return nil, err
		}
		out.Standbys = append(out.Standbys, n)
	}
	slices.Sort(out.Standbys)
	return out, nil
}

// ---- fs dump ------------------------------------------------------------------------------------

// FSDumpReport is the decoded output of `ceph fs dump`.
type FSDumpReport struct {
	Epoch       uint64
	Filesystems []Filesystem // by id
	Standbys    []MDS        // by name
}

// Filesystem is one CephFS file system.
type Filesystem struct {
	ID           int64
	Name         string
	MaxMDS       int
	MetadataPool int64
	DataPools    []int64
	Failed       []int
	Damaged      []int
	MDS          []MDS // by rank, then name
}

// MDS is one metadata server daemon.
type MDS struct {
	GID   uint64
	Name  string
	Rank  int // -1 for standbys
	State string
}

type mdsJSON struct {
	GID   *flexUint `json:"gid"`
	Name  *string   `json:"name"`
	Rank  *int      `json:"rank"`
	State *string   `json:"state"`
}

func (m *mdsJSON) decode(p string) (MDS, error) {
	var out MDS
	g, err := need(m.GID, p+".gid")
	if err != nil {
		return out, err
	}
	out.GID = uint64(g)
	if out.Name, err = need(m.Name, p+".name"); err != nil {
		return out, err
	}
	if out.Rank, err = need(m.Rank, p+".rank"); err != nil {
		return out, err
	}
	if out.State, err = need(m.State, p+".state"); err != nil {
		return out, err
	}
	return out, nil
}

func decodeFSDump(b []byte) (*FSDumpReport, error) {
	var d struct {
		Epoch       *flexUint       `json:"epoch"`
		Filesystems json.RawMessage `json:"filesystems"`
		Standbys    json.RawMessage `json:"standbys"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	ep, err := need(d.Epoch, "epoch")
	if err != nil {
		return nil, err
	}
	out := &FSDumpReport{Epoch: uint64(ep)}
	if !isNull(d.Filesystems) {
		err = eachElem(d.Filesystems, "filesystems", func(i int, f *struct {
			ID     *int64 `json:"id"`
			MDSMap *struct {
				FSName       *string            `json:"fs_name"`
				MaxMDS       *int               `json:"max_mds"`
				MetadataPool *int64             `json:"metadata_pool"`
				DataPools    []int64            `json:"data_pools"`
				Failed       []int              `json:"failed"`
				Damaged      []int              `json:"damaged"`
				Info         map[string]mdsJSON `json:"info"`
			} `json:"mdsmap"`
		}) error {
			p := index("filesystems", i)
			fs := Filesystem{}
			var err error
			if fs.ID, err = need(f.ID, p+".id"); err != nil {
				return err
			}
			if f.MDSMap == nil {
				return perr(p+".mdsmap", "missing")
			}
			mm := f.MDSMap
			if fs.Name, err = need(mm.FSName, p+".mdsmap.fs_name"); err != nil {
				return err
			}
			if fs.MaxMDS, err = need(mm.MaxMDS, p+".mdsmap.max_mds"); err != nil {
				return err
			}
			if fs.MetadataPool, err = need(mm.MetadataPool, p+".mdsmap.metadata_pool"); err != nil {
				return err
			}
			fs.DataPools, fs.Failed, fs.Damaged = mm.DataPools, mm.Failed, mm.Damaged
			for k, m := range mm.Info {
				md, err := m.decode(p + ".mdsmap.info." + k)
				if err != nil {
					return err
				}
				fs.MDS = append(fs.MDS, md)
			}
			slices.SortFunc(fs.MDS, func(a, b MDS) int {
				if c := cmpInt(a.Rank, b.Rank); c != 0 {
					return c
				}
				return strings.Compare(a.Name, b.Name)
			})
			out.Filesystems = append(out.Filesystems, fs)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out.Filesystems, func(a, b Filesystem) int { return cmpInt(a.ID, b.ID) })
	if !isNull(d.Standbys) {
		err = eachElem(d.Standbys, "standbys", func(i int, m *mdsJSON) error {
			md, err := m.decode(index("standbys", i))
			if err != nil {
				return err
			}
			out.Standbys = append(out.Standbys, md)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.SortFunc(out.Standbys, func(a, b MDS) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// ---- versions ----------------------------------------------------------------------------------

// VersionsReport is the decoded output of `ceph versions`: per daemon type
// ("mon", "mgr", "osd", "mds", "rgw", ..., "overall"), version line to
// daemon count.
type VersionsReport struct {
	ByType map[string]map[string]int
}

// Releases returns the distinct major releases running, sorted.
func (v *VersionsReport) Releases() []Release {
	var out []Release
	for line := range v.ByType["overall"] {
		if r, ok := ParseVersionString(line); ok && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	slices.Sort(out)
	return out
}

func decodeVersions(b []byte) (*VersionsReport, error) {
	var d map[string]map[string]int
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	if d == nil {
		return nil, perr("", "expected object")
	}
	for t, m := range d {
		for _, n := range m {
			if n < 0 {
				return nil, perr(t, "negative count")
			}
		}
	}
	return &VersionsReport{ByType: d}, nil
}

// ---- ok-to-stop, safe-to-destroy ------------------------------------------------------------------

// OKToStopReport is the answer of `ceph osd ok-to-stop`. A refusal without
// a report is an *Error instead.
type OKToStopReport struct {
	OK                   bool
	OSDs                 []int32
	NumOKPGs             *int
	NumNotOKPGs          *int
	BadBecomeInactive    []string
	OKBecomeDegraded     []string
	OKBecomeMoreDegraded []string
}

func decodeOKToStop(b []byte) (*OKToStopReport, error) {
	var d struct {
		OK                   *flexBool `json:"ok_to_stop"`
		OSDs                 []int64   `json:"osds"`
		NumOKPGs             *int      `json:"num_ok_pgs"`
		NumNotOKPGs          *int      `json:"num_not_ok_pgs"`
		BadBecomeInactive    []string  `json:"bad_become_inactive"`
		OKBecomeDegraded     []string  `json:"ok_become_degraded"`
		OKBecomeMoreDegraded []string  `json:"ok_become_more_degraded"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	ok, err := need(d.OK, "ok_to_stop")
	if err != nil {
		return nil, err
	}
	osds, err := osdSet(d.OSDs, "osds")
	if err != nil {
		return nil, err
	}
	return &OKToStopReport{OK: bool(ok), OSDs: osds, NumOKPGs: d.NumOKPGs, NumNotOKPGs: d.NumNotOKPGs,
		BadBecomeInactive: d.BadBecomeInactive, OKBecomeDegraded: d.OKBecomeDegraded, OKBecomeMoreDegraded: d.OKBecomeMoreDegraded}, nil
}

// SafeToDestroyReport is the answer of `ceph osd safe-to-destroy`.
type SafeToDestroyReport struct {
	Safe         []int32
	Active       []int32
	MissingStats []int32
	StoredPGs    []int32
}

func decodeSafeToDestroy(b []byte) (*SafeToDestroyReport, error) {
	var d struct {
		Safe         *[]int64 `json:"safe_to_destroy"`
		Active       []int64  `json:"active"`
		MissingStats []int64  `json:"missing_stats"`
		StoredPGs    []int64  `json:"stored_pgs"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	safe, err := need(d.Safe, "safe_to_destroy")
	if err != nil {
		return nil, err
	}
	out := &SafeToDestroyReport{}
	if out.Safe, err = osdSet(safe, "safe_to_destroy"); err != nil {
		return nil, err
	}
	if out.Active, err = osdSet(d.Active, "active"); err != nil {
		return nil, err
	}
	if out.MissingStats, err = osdSet(d.MissingStats, "missing_stats"); err != nil {
		return nil, err
	}
	if out.StoredPGs, err = osdSet(d.StoredPGs, "stored_pgs"); err != nil {
		return nil, err
	}
	return out, nil
}

// ---- device ls ----------------------------------------------------------------------------------

// Device is one physical device known to the devicehealth module.
type Device struct {
	ID                  string // vendor_model_serial
	Locations           []DeviceLocation
	Daemons             []string // "osd.3", ...
	LifeExpectancyMin   string
	LifeExpectancyMax   string
	LifeExpectancyStamp string
	WearLevel           *float64
}

// DeviceLocation is where a device is attached.
type DeviceLocation struct {
	Host string
	Dev  string
	Path string
}

func decodeDeviceLs(b []byte) ([]Device, error) {
	out := []Device{}
	err := eachElem(b, "", func(i int, d *struct {
		DevID    *string `json:"devid"`
		Location []struct {
			Host *string `json:"host"`
			Dev  *string `json:"dev"`
			Path *string `json:"path"`
		} `json:"location"`
		Daemons []string `json:"daemons"`
		LEMin   *string  `json:"life_expectancy_min"`
		LEMax   *string  `json:"life_expectancy_max"`
		LEStamp *string  `json:"life_expectancy_stamp"`
		Wear    *float64 `json:"wear_level"`
	}) error {
		p := index("", i)
		dev := Device{Daemons: d.Daemons, LifeExpectancyMin: str(d.LEMin), LifeExpectancyMax: str(d.LEMax),
			LifeExpectancyStamp: str(d.LEStamp), WearLevel: d.Wear}
		var err error
		if dev.ID, err = need(d.DevID, p+".devid"); err != nil {
			return err
		}
		if d.Wear != nil {
			if err := finite(*d.Wear, p+".wear_level"); err != nil {
				return err
			}
		}
		for _, l := range d.Location {
			dev.Locations = append(dev.Locations, DeviceLocation{Host: str(l.Host), Dev: str(l.Dev), Path: str(l.Path)})
		}
		out = append(out, dev)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b Device) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// ---- crash ls -----------------------------------------------------------------------------------

// Crash is one crash report (metadata only; no backtrace).
type Crash struct {
	ID         string
	Timestamp  string
	Entity     string // "osd.3"
	Archived   bool
	ArchivedAt string
}

func decodeCrashLs(b []byte) ([]Crash, error) {
	out := []Crash{}
	err := eachElem(b, "", func(i int, c *struct {
		CrashID    *string `json:"crash_id"`
		Timestamp  *string `json:"timestamp"`
		EntityName *string `json:"entity_name"`
		Archived   *string `json:"archived"`
	}) error {
		p := index("", i)
		cr := Crash{Timestamp: str(c.Timestamp), Entity: str(c.EntityName)}
		var err error
		if cr.ID, err = need(c.CrashID, p+".crash_id"); err != nil {
			return err
		}
		if c.Archived != nil && *c.Archived != "" {
			cr.Archived, cr.ArchivedAt = true, *c.Archived
		}
		out = append(out, cr)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b Crash) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}
