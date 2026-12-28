package cephcmd

import (
	"encoding/json"
	"slices"
	"strings"
)

// Optional values are pointers: nil means Ceph did not report the field,
// which is different from zero. Ceph omits the I/O and recovery rate fields
// of the PG map summary when there was no activity in its sampling window.

// StatusReport is the decoded output of `ceph status`.
type StatusReport struct {
	FSID          string
	Health        HealthSummary
	ElectionEpoch *uint64
	Quorum        []int
	QuorumNames   []string
	QuorumAgeSec  *uint64
	MonMap        StatusMonMap
	OSDMap        StatusOSDMap
	PGMap         StatusPGMap
	FSMap         *StatusFSMap  // nil when absent
	MgrMap        *StatusMgrMap // nil when absent
	// ProgressEvents are the events shown by `ceph status`, sorted by id.
	ProgressEvents []StatusProgressEvent
}

// StatusMonMap is the monitor map summary.
type StatusMonMap struct {
	Epoch             uint64
	NumMons           *int
	MinMonReleaseName string // "" when absent
}

// StatusOSDMap is the OSD map summary.
type StatusOSDMap struct {
	Epoch          uint32
	NumOSDs        *int
	NumUpOSDs      *int
	NumInOSDs      *int
	NumRemappedPGs *int
	// UpSince and InSince are the times (Unix seconds) of the last change of any OSD's up or in state.
	UpSince, InSince *int64
}

// StateCount is a PG state string and how many PGs are in it.
type StateCount struct {
	State string
	Count uint64
}

// StatusPGMap is the PG map summary.
type StatusPGMap struct {
	PGsByState []StateCount // sorted by state
	NumPGs     uint64
	NumPools   *uint64
	NumObjects *uint64

	DataBytes, BytesUsed, BytesAvail, BytesTotal *uint64

	DegradedObjects, DegradedTotal   *uint64
	DegradedRatio                    *float64
	MisplacedObjects, MisplacedTotal *uint64
	MisplacedRatio                   *float64
	UnfoundObjects, UnfoundTotal     *uint64
	UnfoundRatio                     *float64

	ReadBytesSec, WriteBytesSec *uint64
	ReadOpPerSec, WriteOpPerSec *uint64

	RecoveringObjectsPerSec, RecoveringBytesPerSec, RecoveringKeysPerSec *uint64
	NumObjectsRecovered, NumBytesRecovered, NumKeysRecovered             *uint64
}

// StatusFSMap is the file system map summary.
type StatusFSMap struct {
	Epoch     uint64
	ID        *int64
	Up, In    *int
	Max       *int
	UpStandby *int
	ByRank    []StatusFSRank
}

// StatusFSRank is one active MDS rank.
type StatusFSRank struct {
	FilesystemID int64
	Rank         int
	Name         string
	Status       string
}

// StatusMgrMap is the manager map summary.
type StatusMgrMap struct {
	Available   bool
	NumStandbys *int
	Modules     []string          // sorted
	Services    map[string]string // service name to URL
}

// StatusProgressEvent is a progress event shown by `ceph status`.
type StatusProgressEvent struct {
	ID       string
	Message  string
	Progress float64 // 0..1
}

// HealthSummary is the health of the cluster.
type HealthSummary struct {
	Status string // HEALTH_OK, HEALTH_WARN, HEALTH_ERR
	Checks []HealthCheck
	Mutes  []HealthMute
}

// HealthCheck is one check. Checks are sorted by code.
type HealthCheck struct {
	Code     string
	Severity string
	Message  string
	Count    *uint64
	Muted    bool
	// Details are the detail lines (health detail only).
	Details []string
}

// HealthMute is an active mute.
type HealthMute struct {
	Code    string
	Sticky  bool
	Summary string
	Count   *uint64
}

// HealthDetailReport is the decoded output of `ceph health detail`.
type HealthDetailReport struct {
	Health HealthSummary
}

// ---- decoding ---------------------------------------------------------------

type healthJSON struct {
	Status *string                    `json:"status"`
	Checks map[string]json.RawMessage `json:"checks"`
	Mutes  json.RawMessage            `json:"mutes"`
}

type checkJSON struct {
	Severity *string `json:"severity"`
	Summary  *struct {
		Message *string   `json:"message"`
		Count   *flexUint `json:"count"`
	} `json:"summary"`
	Detail *[]struct {
		Message *string `json:"message"`
	} `json:"detail"`
	Muted *flexBool `json:"muted"`
}

type muteJSON struct {
	Code    *string   `json:"code"`
	Sticky  *flexBool `json:"sticky"`
	Summary *string   `json:"summary"`
	Count   *flexUint `json:"count"`
}

var healthStatuses = []string{"HEALTH_OK", "HEALTH_WARN", "HEALTH_ERR"}

func decodeHealth(h *healthJSON, path string, details bool) (HealthSummary, error) {
	var out HealthSummary
	st, err := need(h.Status, joinPath(path, "status"))
	if err != nil {
		return out, err
	}
	if !slices.Contains(healthStatuses, st) {
		return out, perr(joinPath(path, "status"), "unknown health status")
	}
	out.Status = st
	codes := make([]string, 0, len(h.Checks))
	for c := range h.Checks {
		codes = append(codes, c)
	}
	slices.Sort(codes)
	for _, code := range codes {
		p := joinPath(path, "checks."+code)
		if !validCode(code) {
			return out, perr(joinPath(path, "checks"), "invalid health check code")
		}
		var c checkJSON
		if err := unmarshal(h.Checks[code], &c, p); err != nil {
			return out, err
		}
		sev, err := need(c.Severity, joinPath(p, "severity"))
		if err != nil {
			return out, err
		}
		if !slices.Contains(healthStatuses, sev) {
			return out, perr(joinPath(p, "severity"), "unknown severity")
		}
		if c.Summary == nil {
			return out, perr(joinPath(p, "summary"), "missing")
		}
		msg, err := need(c.Summary.Message, joinPath(p, "summary.message"))
		if err != nil {
			return out, err
		}
		hc := HealthCheck{Code: code, Severity: sev, Message: msg, Count: u64p(c.Summary.Count)}
		if c.Muted != nil {
			hc.Muted = bool(*c.Muted)
		}
		if details && c.Detail != nil {
			hc.Details = make([]string, 0, len(*c.Detail))
			for i, d := range *c.Detail {
				m, err := need(d.Message, index(joinPath(p, "detail"), i)+".message")
				if err != nil {
					return out, err
				}
				hc.Details = append(hc.Details, m)
			}
		}
		out.Checks = append(out.Checks, hc)
	}
	if !isNull(h.Mutes) {
		mp := joinPath(path, "mutes")
		err := eachElem(h.Mutes, mp, func(i int, m *muteJSON) error {
			code, err := need(m.Code, index(mp, i)+".code")
			if err != nil {
				return err
			}
			hm := HealthMute{Code: code, Count: u64p(m.Count)}
			if m.Sticky != nil {
				hm.Sticky = bool(*m.Sticky)
			}
			if m.Summary != nil {
				hm.Summary = *m.Summary
			}
			out.Mutes = append(out.Mutes, hm)
			return nil
		})
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// validCode accepts health check codes: upper case letters, digits and
// underscores.
func validCode(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func decodeHealthDetail(b []byte) (*HealthDetailReport, error) {
	var h healthJSON
	if err := unmarshal(b, &h, ""); err != nil {
		return nil, err
	}
	hs, err := decodeHealth(&h, "", true)
	if err != nil {
		return nil, err
	}
	return &HealthDetailReport{Health: hs}, nil
}

type statusJSON struct {
	FSID          *string     `json:"fsid"`
	Health        *healthJSON `json:"health"`
	ElectionEpoch *flexUint   `json:"election_epoch"`
	Quorum        []int       `json:"quorum"`
	QuorumNames   []string    `json:"quorum_names"`
	QuorumAge     *flexUint   `json:"quorum_age"`
	MonMap        *struct {
		Epoch             *flexUint `json:"epoch"`
		NumMons           *int      `json:"num_mons"`
		MinMonReleaseName *string   `json:"min_mon_release_name"`
	} `json:"monmap"`
	OSDMap *struct {
		Epoch          *uint32 `json:"epoch"`
		NumOSDs        *int    `json:"num_osds"`
		NumUpOSDs      *int    `json:"num_up_osds"`
		NumInOSDs      *int    `json:"num_in_osds"`
		NumRemappedPGs *int    `json:"num_remapped_pgs"`
		OSDUpSince     *int64  `json:"osd_up_since"`
		OSDInSince     *int64  `json:"osd_in_since"`
	} `json:"osdmap"`
	PGMap *struct {
		PGsByState *[]struct {
			StateName *string   `json:"state_name"`
			Count     *flexUint `json:"count"`
		} `json:"pgs_by_state"`
		NumPGs     *flexUint `json:"num_pgs"`
		NumPools   *flexUint `json:"num_pools"`
		NumObjects *flexUint `json:"num_objects"`
		DataBytes  *flexUint `json:"data_bytes"`
		BytesUsed  *flexUint `json:"bytes_used"`
		BytesAvail *flexUint `json:"bytes_avail"`
		BytesTotal *flexUint `json:"bytes_total"`

		DegradedObjects  *flexUint `json:"degraded_objects"`
		DegradedTotal    *flexUint `json:"degraded_total"`
		DegradedRatio    *float64  `json:"degraded_ratio"`
		MisplacedObjects *flexUint `json:"misplaced_objects"`
		MisplacedTotal   *flexUint `json:"misplaced_total"`
		MisplacedRatio   *float64  `json:"misplaced_ratio"`
		UnfoundObjects   *flexUint `json:"unfound_objects"`
		UnfoundTotal     *flexUint `json:"unfound_total"`
		UnfoundRatio     *float64  `json:"unfound_ratio"`

		ReadBytesSec  *flexUint `json:"read_bytes_sec"`
		WriteBytesSec *flexUint `json:"write_bytes_sec"`
		ReadOpPerSec  *flexUint `json:"read_op_per_sec"`
		WriteOpPerSec *flexUint `json:"write_op_per_sec"`

		RecoveringObjectsPerSec *flexUint `json:"recovering_objects_per_sec"`
		RecoveringBytesPerSec   *flexUint `json:"recovering_bytes_per_sec"`
		RecoveringKeysPerSec    *flexUint `json:"recovering_keys_per_sec"`
		NumObjectsRecovered     *flexUint `json:"num_objects_recovered"`
		NumBytesRecovered       *flexUint `json:"num_bytes_recovered"`
		NumKeysRecovered        *flexUint `json:"num_keys_recovered"`
	} `json:"pgmap"`
	FSMap *struct {
		Epoch     *flexUint `json:"epoch"`
		ID        *int64    `json:"id"`
		Up        *int      `json:"up"`
		In        *int      `json:"in"`
		Max       *int      `json:"max"`
		UpStandby *int      `json:"up:standby"`
		ByRank    *[]struct {
			FilesystemID *int64  `json:"filesystem_id"`
			Rank         *int    `json:"rank"`
			Name         *string `json:"name"`
			Status       *string `json:"status"`
		} `json:"by_rank"`
	} `json:"fsmap"`
	MgrMap *struct {
		Available   *flexBool         `json:"available"`
		NumStandbys *int              `json:"num_standbys"`
		Modules     []string          `json:"modules"`
		Services    map[string]string `json:"services"`
	} `json:"mgrmap"`
	ProgressEvents map[string]struct {
		Message  *string  `json:"message"`
		Progress *float64 `json:"progress"`
	} `json:"progress_events"`
}

func ratio(p *float64, path string) (*float64, error) {
	if p == nil {
		return nil, nil
	}
	if err := finite(*p, path); err != nil {
		return nil, err
	}
	if *p < 0 || *p > 1 {
		return nil, perr(path, "ratio outside 0..1")
	}
	return p, nil
}

func decodeStatus(b []byte) (*StatusReport, error) {
	var s statusJSON
	if err := unmarshal(b, &s, ""); err != nil {
		return nil, err
	}
	fsid, err := need(s.FSID, "fsid")
	if err != nil {
		return nil, err
	}
	if !ValidFSID(fsid) {
		return nil, perr("fsid", "not a UUID")
	}
	if s.Health == nil {
		return nil, perr("health", "missing")
	}
	out := &StatusReport{FSID: strings.ToLower(fsid), Quorum: s.Quorum, QuorumNames: s.QuorumNames,
		ElectionEpoch: u64p(s.ElectionEpoch), QuorumAgeSec: u64p(s.QuorumAge)}
	if out.Health, err = decodeHealth(s.Health, "health", false); err != nil {
		return nil, err
	}
	if s.MonMap != nil {
		if s.MonMap.Epoch != nil {
			out.MonMap.Epoch = uint64(*s.MonMap.Epoch)
		}
		out.MonMap.NumMons = s.MonMap.NumMons
		if s.MonMap.MinMonReleaseName != nil {
			out.MonMap.MinMonReleaseName = *s.MonMap.MinMonReleaseName
		}
	}
	if s.OSDMap == nil {
		return nil, perr("osdmap", "missing")
	}
	if out.OSDMap.Epoch, err = need(s.OSDMap.Epoch, "osdmap.epoch"); err != nil {
		return nil, err
	}
	out.OSDMap.NumOSDs, out.OSDMap.NumUpOSDs, out.OSDMap.NumInOSDs = s.OSDMap.NumOSDs, s.OSDMap.NumUpOSDs, s.OSDMap.NumInOSDs
	out.OSDMap.NumRemappedPGs = s.OSDMap.NumRemappedPGs
	out.OSDMap.UpSince, out.OSDMap.InSince = s.OSDMap.OSDUpSince, s.OSDMap.OSDInSince
	if s.PGMap == nil {
		return nil, perr("pgmap", "missing")
	}
	pg := s.PGMap
	n, err := need(pg.NumPGs, "pgmap.num_pgs")
	if err != nil {
		return nil, err
	}
	out.PGMap.NumPGs = uint64(n)
	if pg.PGsByState != nil {
		for i, st := range *pg.PGsByState {
			p := index("pgmap.pgs_by_state", i)
			name, err := need(st.StateName, p+".state_name")
			if err != nil {
				return nil, err
			}
			c, err := need(st.Count, p+".count")
			if err != nil {
				return nil, err
			}
			out.PGMap.PGsByState = append(out.PGMap.PGsByState, StateCount{State: name, Count: uint64(c)})
		}
		slices.SortFunc(out.PGMap.PGsByState, func(a, b StateCount) int { return strings.Compare(a.State, b.State) })
	}
	m := &out.PGMap
	m.NumPools, m.NumObjects = u64p(pg.NumPools), u64p(pg.NumObjects)
	m.DataBytes, m.BytesUsed, m.BytesAvail, m.BytesTotal = u64p(pg.DataBytes), u64p(pg.BytesUsed), u64p(pg.BytesAvail), u64p(pg.BytesTotal)
	m.DegradedObjects, m.DegradedTotal = u64p(pg.DegradedObjects), u64p(pg.DegradedTotal)
	m.MisplacedObjects, m.MisplacedTotal = u64p(pg.MisplacedObjects), u64p(pg.MisplacedTotal)
	m.UnfoundObjects, m.UnfoundTotal = u64p(pg.UnfoundObjects), u64p(pg.UnfoundTotal)
	if m.DegradedRatio, err = ratio(pg.DegradedRatio, "pgmap.degraded_ratio"); err != nil {
		return nil, err
	}
	if m.MisplacedRatio, err = ratio(pg.MisplacedRatio, "pgmap.misplaced_ratio"); err != nil {
		return nil, err
	}
	if m.UnfoundRatio, err = ratio(pg.UnfoundRatio, "pgmap.unfound_ratio"); err != nil {
		return nil, err
	}
	m.ReadBytesSec, m.WriteBytesSec = u64p(pg.ReadBytesSec), u64p(pg.WriteBytesSec)
	m.ReadOpPerSec, m.WriteOpPerSec = u64p(pg.ReadOpPerSec), u64p(pg.WriteOpPerSec)
	m.RecoveringObjectsPerSec, m.RecoveringBytesPerSec, m.RecoveringKeysPerSec =
		u64p(pg.RecoveringObjectsPerSec), u64p(pg.RecoveringBytesPerSec), u64p(pg.RecoveringKeysPerSec)
	m.NumObjectsRecovered, m.NumBytesRecovered, m.NumKeysRecovered =
		u64p(pg.NumObjectsRecovered), u64p(pg.NumBytesRecovered), u64p(pg.NumKeysRecovered)

	if f := s.FSMap; f != nil {
		fm := &StatusFSMap{ID: f.ID, Up: f.Up, In: f.In, Max: f.Max, UpStandby: f.UpStandby}
		if f.Epoch != nil {
			fm.Epoch = uint64(*f.Epoch)
		}
		if f.ByRank != nil {
			for i, r := range *f.ByRank {
				p := index("fsmap.by_rank", i)
				if r.FilesystemID == nil || r.Rank == nil || r.Name == nil || r.Status == nil {
					return nil, perr(p, "filesystem_id, rank, name and status are required")
				}
				fm.ByRank = append(fm.ByRank, StatusFSRank{FilesystemID: *r.FilesystemID, Rank: *r.Rank, Name: *r.Name, Status: *r.Status})
			}
		}
		out.FSMap = fm
	}
	if g := s.MgrMap; g != nil {
		mm := &StatusMgrMap{NumStandbys: g.NumStandbys, Modules: slices.Sorted(slices.Values(g.Modules)), Services: g.Services}
		if g.Available != nil {
			mm.Available = bool(*g.Available)
		}
		out.MgrMap = mm
	}
	for id, ev := range s.ProgressEvents {
		p := "progress_events." + id
		msg, err := need(ev.Message, p+".message")
		if err != nil {
			return nil, err
		}
		pr, err := need(ev.Progress, p+".progress")
		if err != nil {
			return nil, err
		}
		if err := finite(pr, p+".progress"); err != nil {
			return nil, err
		}
		out.ProgressEvents = append(out.ProgressEvents, StatusProgressEvent{ID: id, Message: msg, Progress: pr})
	}
	slices.SortFunc(out.ProgressEvents, func(a, b StatusProgressEvent) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// ValidFSID reports whether s is a UUID in canonical text form.
func ValidFSID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range 36 {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		}
	}
	return true
}
