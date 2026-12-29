package cephcmd

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ---- osd dump -------------------------------------------------------------------

// OSDDumpReport is the decoded output of `ceph osd dump`, the fields the
// plugin shows. The placement engine decodes the same bytes itself.
type OSDDumpReport struct {
	FSID  string
	Epoch uint32
	// Modified is when the monitors made this epoch of the map, by their clock; zero when the map does not say.
	Modified          time.Time
	CrushVersion      *uint64
	Flags             []string // flags_set, sorted
	FullRatio         float64
	BackfillFullRatio float64
	NearFullRatio     float64
	RequireOSDRelease string
	RequireMinCompat  string
	MaxOSD            int32
	Pools             []Pool     // by id
	OSDs              []OSDState // existing OSDs, by id

	PGUpmapCount        int
	PGUpmapItemsCount   int
	PGUpmapPrimaryCount int
	PGTempCount         int

	// ECProfiles maps profile name to its key/value pairs.
	ECProfiles map[string]map[string]string
	// CrushNodeFlags and DeviceClassFlags map a bucket or class name to
	// flags set on it (noout, noin, noup, nodown).
	CrushNodeFlags   map[string][]string
	DeviceClassFlags map[string][]string
	StretchMode      *bool
}

// OSDState is one existing OSD in the OSD map.
type OSDState struct {
	ID              int32
	UUID            string
	Up              bool
	In              bool
	Weight          float64 // reweight 0..1
	PrimaryAffinity float64 // 0..1
	UpFrom          *uint64
	UpThru          *uint64
	DownAt          *uint64
	LostAt          *uint64
	State           []string // "exists", "up", "destroyed", ...
	// DownStamp is osd_xinfo down_stamp; nil when the map gives no time. It is not always when the OSD last went down:
	// OSDMap::apply_incremental sets it to the time of the epoch that marks the OSD down, and then copies the
	// incremental's new_xinfo over it, which a clean stop (prepare_mark_me_down, "down and dead"), a refused connection
	// (force_failure) and `osd down --definitely-dead` take from the old map. Then it keeps the time of an older down.
	DownStamp *time.Time
}

// PoolType is the type of a pool.
type PoolType string

const (
	PoolReplicated PoolType = "replicated"
	PoolErasure    PoolType = "erasure"
)

// Pool is one pool from `osd dump` or `osd pool ls detail`.
type Pool struct {
	ID              int64
	Name            string
	Type            PoolType
	Size            int
	MinSize         int
	CrushRule       int64
	PGNum           uint32
	PGPNum          uint32
	PGNumTarget     *uint32
	PGPNumTarget    *uint32
	Flags           []string // flags_names
	ECProfile       string   // "" for replicated pools
	AutoscaleMode   string
	QuotaMaxBytes   *uint64 // 0 means no quota (as Ceph reports it)
	QuotaMaxObjects *uint64
	Applications    []string // sorted
	TargetSizeBytes *uint64
	TargetSizeRatio *float64
	PGNumMin        *uint32
	PGNumMax        *uint32
	StretchPool     bool
}

type osdDumpJSON struct {
	FSID              *string                      `json:"fsid"`
	Epoch             *uint32                      `json:"epoch"`
	Modified          *string                      `json:"modified"`
	CrushVersion      *flexUint                    `json:"crush_version"`
	FlagsSet          []string                     `json:"flags_set"`
	FullRatio         *float64                     `json:"full_ratio"`
	BackfillFullRatio *float64                     `json:"backfillfull_ratio"`
	NearFullRatio     *float64                     `json:"nearfull_ratio"`
	RequireOSDRelease *string                      `json:"require_osd_release"`
	RequireMinCompat  *string                      `json:"require_min_compat_client"`
	MaxOSD            *int32                       `json:"max_osd"`
	Pools             json.RawMessage              `json:"pools"`
	OSDs              json.RawMessage              `json:"osds"`
	XInfo             []json.RawMessage            `json:"osd_xinfo"`
	PGUpmap           []json.RawMessage            `json:"pg_upmap"`
	PGUpmapItems      []json.RawMessage            `json:"pg_upmap_items"`
	PGUpmapPrimaries  []json.RawMessage            `json:"pg_upmap_primaries"`
	PGTemp            []json.RawMessage            `json:"pg_temp"`
	ECProfiles        map[string]map[string]string `json:"erasure_code_profiles"`
	CrushNodeFlags    map[string][]string          `json:"crush_node_flags"`
	DeviceClassFlags  map[string][]string          `json:"device_class_flags"`
	StretchMode       *struct {
		Enabled *flexBool `json:"stretch_mode_enabled"`
	} `json:"stretch_mode"`
}

// osdXInfoJSON is the part of an entry of osd_xinfo that the plugin reads.
type osdXInfoJSON struct {
	OSD       *int64  `json:"osd"`
	DownStamp *string `json:"down_stamp"`
}

type osdStateJSON struct {
	OSD             *int64    `json:"osd"`
	UUID            *string   `json:"uuid"`
	Up              *flexBool `json:"up"`
	In              *flexBool `json:"in"`
	Weight          *float64  `json:"weight"`
	PrimaryAffinity *float64  `json:"primary_affinity"`
	UpFrom          *flexUint `json:"up_from"`
	UpThru          *flexUint `json:"up_thru"`
	DownAt          *flexUint `json:"down_at"`
	LostAt          *flexUint `json:"lost_at"`
	State           []string  `json:"state"`
}

func unit(p *float64, path string) (float64, error) {
	v, err := need(p, path)
	if err != nil {
		return 0, err
	}
	if err := finite(v, path); err != nil {
		return 0, err
	}
	if v < 0 || v > 1 {
		return 0, perr(path, "value outside 0..1")
	}
	return v, nil
}

func decodeOSDDump(b []byte) (*OSDDumpReport, error) {
	var d osdDumpJSON
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	fsid, err := need(d.FSID, "fsid")
	if err != nil {
		return nil, err
	}
	if !ValidFSID(fsid) {
		return nil, perr("fsid", "not a UUID")
	}
	out := &OSDDumpReport{FSID: strings.ToLower(fsid), CrushVersion: u64p(d.CrushVersion),
		ECProfiles: d.ECProfiles, CrushNodeFlags: d.CrushNodeFlags, DeviceClassFlags: d.DeviceClassFlags,
		PGUpmapCount: len(d.PGUpmap), PGUpmapItemsCount: len(d.PGUpmapItems),
		PGUpmapPrimaryCount: len(d.PGUpmapPrimaries), PGTempCount: len(d.PGTemp)}
	if out.Epoch, err = need(d.Epoch, "epoch"); err != nil {
		return nil, err
	}
	// The time is an addition, like down_stamp: a map whose time cannot be read is read all the same.
	if d.Modified != nil {
		if at, err := time.Parse(logStamp, *d.Modified); err == nil && at.Unix() > 0 {
			out.Modified = at.UTC()
		}
	}
	if out.MaxOSD, err = need(d.MaxOSD, "max_osd"); err != nil {
		return nil, err
	}
	if out.MaxOSD < 0 || out.MaxOSD > maxOSDID {
		return nil, perr("max_osd", "out of range")
	}
	if out.FullRatio, err = unit(d.FullRatio, "full_ratio"); err != nil {
		return nil, err
	}
	if out.BackfillFullRatio, err = unit(d.BackfillFullRatio, "backfillfull_ratio"); err != nil {
		return nil, err
	}
	if out.NearFullRatio, err = unit(d.NearFullRatio, "nearfull_ratio"); err != nil {
		return nil, err
	}
	if d.RequireOSDRelease != nil {
		out.RequireOSDRelease = *d.RequireOSDRelease
	}
	if d.RequireMinCompat != nil {
		out.RequireMinCompat = *d.RequireMinCompat
	}
	out.Flags = slices.Sorted(slices.Values(d.FlagsSet))
	if d.StretchMode != nil && d.StretchMode.Enabled != nil {
		out.StretchMode = boolp(d.StretchMode.Enabled)
	}
	if isNull(d.Pools) {
		return nil, perr("pools", "missing")
	}
	if out.Pools, err = decodePools(d.Pools, "pools", "pool"); err != nil {
		return nil, err
	}
	if isNull(d.OSDs) {
		return nil, perr("osds", "missing")
	}
	seen := map[int32]bool{}
	err = eachElem(d.OSDs, "osds", func(i int, o *osdStateJSON) error {
		p := index("osds", i)
		raw, err := need(o.OSD, p+".osd")
		if err != nil {
			return err
		}
		id, err := osdID(raw, p+".osd")
		if err != nil {
			return err
		}
		if id >= out.MaxOSD {
			return perr(p+".osd", "id not below max_osd")
		}
		if seen[id] {
			return perr(p+".osd", "duplicate OSD id")
		}
		seen[id] = true
		up, err := need(o.Up, p+".up")
		if err != nil {
			return err
		}
		in, err := need(o.In, p+".in")
		if err != nil {
			return err
		}
		w, err := unit(o.Weight, p+".weight")
		if err != nil {
			return err
		}
		pa, err := unit(o.PrimaryAffinity, p+".primary_affinity")
		if err != nil {
			return err
		}
		st := OSDState{ID: id, Up: bool(up), In: bool(in), Weight: w, PrimaryAffinity: pa,
			UpFrom: u64p(o.UpFrom), UpThru: u64p(o.UpThru), DownAt: u64p(o.DownAt), LostAt: u64p(o.LostAt), State: o.State}
		if o.UUID != nil {
			st.UUID = *o.UUID
		}
		out.OSDs = append(out.OSDs, st)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out.OSDs, func(a, b OSDState) int { return int(a.ID) - int(b.ID) })
	// The time is an addition: an entry that cannot be read leaves its OSD without one, and the map is read all the same.
	for _, raw := range d.XInfo {
		var x osdXInfoJSON
		if json.Unmarshal(raw, &x) != nil || x.OSD == nil || x.DownStamp == nil {
			continue
		}
		at, err := time.Parse(logStamp, *x.DownStamp)
		if err != nil || at.Unix() <= 0 {
			continue // "0.000000": never marked down
		}
		at = at.UTC()
		if i, ok := slices.BinarySearchFunc(out.OSDs, int32(*x.OSD), func(o OSDState, id int32) int { return int(o.ID) - int(id) }); ok && *x.OSD == int64(int32(*x.OSD)) {
			out.OSDs[i].DownStamp = &at
		}
	}
	return out, nil
}

type poolJSON struct {
	Pool *int64 `json:"pool"` // osd dump
	// PoolID is the id in osd pool ls detail, which has no "pool".
	PoolID          *int64                     `json:"pool_id"`
	PoolName        *string                    `json:"pool_name"`
	Type            *int64                     `json:"type"`
	Size            *int                       `json:"size"`
	MinSize         *int                       `json:"min_size"`
	CrushRule       *int64                     `json:"crush_rule"`
	PGNum           *uint32                    `json:"pg_num"`
	PGPNum          *uint32                    `json:"pg_placement_num"`
	PGNumTarget     *uint32                    `json:"pg_num_target"`
	PGPNumTarget    *uint32                    `json:"pg_placement_num_target"`
	FlagsNames      *string                    `json:"flags_names"`
	ECProfile       *string                    `json:"erasure_code_profile"`
	AutoscaleMode   *string                    `json:"pg_autoscale_mode"`
	QuotaMaxBytes   *flexUint                  `json:"quota_max_bytes"`
	QuotaMaxObjects *flexUint                  `json:"quota_max_objects"`
	AppMetadata     map[string]json.RawMessage `json:"application_metadata"`
	Options         map[string]json.RawMessage `json:"options"`
	IsStretchPool   *flexBool                  `json:"is_stretch_pool"`
}

const maxPGNum = 1 << 22

// decodePools decodes the pools of osd dump (the id is "pool") or of osd pool ls detail (the id is "pool_id").
func decodePools(raw json.RawMessage, path, idKey string) ([]Pool, error) {
	var out []Pool
	seen := map[int64]bool{}
	err := eachElem(raw, path, func(i int, pj *poolJSON) error {
		if idKey == "pool_id" {
			pj.Pool = pj.PoolID
		}
		p, err := decodePool(pj, index(path, i), idKey)
		if err != nil {
			return err
		}
		if seen[p.ID] {
			return perr(index(path, i)+"."+idKey, "duplicate pool id")
		}
		seen[p.ID] = true
		out = append(out, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b Pool) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return out, nil
}

func decodePool(pj *poolJSON, p, idKey string) (Pool, error) {
	var out Pool
	var err error
	if out.ID, err = need(pj.Pool, p+"."+idKey); err != nil {
		return out, err
	}
	if out.ID < 0 {
		return out, perr(p+"."+idKey, "negative pool id")
	}
	if out.Name, err = need(pj.PoolName, p+".pool_name"); err != nil {
		return out, err
	}
	t, err := need(pj.Type, p+".type")
	if err != nil {
		return out, err
	}
	switch t {
	case 1:
		out.Type = PoolReplicated
	case 3:
		out.Type = PoolErasure
	default:
		return out, perr(p+".type", "unknown pool type")
	}
	if out.Size, err = need(pj.Size, p+".size"); err != nil {
		return out, err
	}
	if out.MinSize, err = need(pj.MinSize, p+".min_size"); err != nil {
		return out, err
	}
	if out.Size < 1 || out.Size > 256 || out.MinSize < 0 || out.MinSize > out.Size {
		return out, perr(p+".size", "size or min_size out of range")
	}
	if out.CrushRule, err = need(pj.CrushRule, p+".crush_rule"); err != nil {
		return out, err
	}
	if out.PGNum, err = need(pj.PGNum, p+".pg_num"); err != nil {
		return out, err
	}
	if out.PGPNum, err = need(pj.PGPNum, p+".pg_placement_num"); err != nil {
		return out, err
	}
	if out.PGNum == 0 || out.PGNum > maxPGNum || out.PGPNum == 0 || out.PGPNum > out.PGNum {
		return out, perr(p+".pg_num", "pg_num or pg_placement_num out of range")
	}
	out.PGNumTarget, out.PGPNumTarget = pj.PGNumTarget, pj.PGPNumTarget
	if pj.FlagsNames != nil && *pj.FlagsNames != "" {
		out.Flags = strings.Split(*pj.FlagsNames, ",")
	}
	if pj.ECProfile != nil && out.Type == PoolErasure {
		out.ECProfile = *pj.ECProfile
	}
	if pj.AutoscaleMode != nil {
		out.AutoscaleMode = *pj.AutoscaleMode
	}
	out.QuotaMaxBytes, out.QuotaMaxObjects = u64p(pj.QuotaMaxBytes), u64p(pj.QuotaMaxObjects)
	for app := range pj.AppMetadata {
		out.Applications = append(out.Applications, app)
	}
	slices.Sort(out.Applications)
	if pj.IsStretchPool != nil {
		out.StretchPool = bool(*pj.IsStretchPool)
	}
	for key, raw := range pj.Options {
		op := p + ".options." + key
		switch key {
		case "target_size_bytes":
			var v flexUint
			if err := unmarshal(raw, &v, op); err != nil {
				return out, err
			}
			out.TargetSizeBytes = u64p(&v)
		case "target_size_ratio":
			var v float64
			if err := unmarshal(raw, &v, op); err != nil {
				return out, err
			}
			if err := finite(v, op); err != nil {
				return out, err
			}
			out.TargetSizeRatio = &v
		case "pg_num_min", "pg_num_max":
			var v flexUint
			if err := unmarshal(raw, &v, op); err != nil {
				return out, err
			}
			if v > maxPGNum {
				return out, perr(op, "out of range")
			}
			u := uint32(v)
			if key == "pg_num_min" {
				out.PGNumMin = &u
			} else {
				out.PGNumMax = &u
			}
		}
	}
	return out, nil
}

func decodePoolList(b []byte) ([]Pool, error) {
	pools, err := decodePools(b, "", "pool_id")
	if err != nil {
		return nil, err
	}
	if pools == nil {
		pools = []Pool{}
	}
	return pools, nil
}

// ---- osd crush dump ---------------------------------------------------------------

// CrushDump is the decoded output of `ceph osd crush dump`. Weights are
// 16.16 fixed point as Ceph stores them (65536 = 1.0).
type CrushDump struct {
	Devices    []CrushDevice
	Types      []CrushType
	Buckets    []CrushBucket // by id descending (-1, -2, ...)
	Rules      []CrushRule   // by id
	Tunables   CrushTunables
	ChooseArgs []int64 // keys of choose_args (pool id, -1 for the default set), sorted
}

// CrushDevice is a device (OSD) of the CRUSH map.
type CrushDevice struct {
	ID    int32
	Name  string
	Class string // "" when unset
}

// CrushType is a bucket type.
type CrushType struct {
	ID   int32
	Name string
}

// CrushBucket is a bucket. Shadow buckets (one per device class, named
// "<bucket>~<class>") are flagged.
type CrushBucket struct {
	ID       int32
	Name     string
	TypeID   int32
	TypeName string
	Weight   uint32
	Alg      string
	Hash     string
	Items    []CrushItem
	Shadow   bool
	Class    string // device class of a shadow bucket
}

// CrushItem is an item of a bucket, in position order.
type CrushItem struct {
	ID     int32
	Weight uint32
}

// CrushRule is a rule.
type CrushRule struct {
	ID    int64
	Name  string
	Type  int // 1 replicated, 3 erasure, 4/5 MSR
	Steps []CrushStep
}

// CrushStep is a rule step. Op is the step name, or "opcode:<n>" for steps
// that Ceph dumps without a name.
type CrushStep struct {
	Op       string
	Item     *int32
	ItemName string
	Num      *int32
	Type     string
	Arg1     *int64
}

// CrushTunables holds the tunables the plugin shows.
type CrushTunables struct {
	Profile                string
	ChooseTotalTries       *uint32
	ChooseleafDescendOnce  *uint32
	ChooseleafVaryR        *uint32
	ChooseleafStable       *uint32
	StrawCalcVersion       *uint32
	MinimumRequiredVersion string
	MSRDescents            *uint32 // Squid and later
	MSRCollisionTries      *uint32 // Squid and later
}

type crushJSON struct {
	Devices    json.RawMessage            `json:"devices"`
	Types      json.RawMessage            `json:"types"`
	Buckets    json.RawMessage            `json:"buckets"`
	Rules      json.RawMessage            `json:"rules"`
	Tunables   *crushTunablesJSON         `json:"tunables"`
	ChooseArgs map[string]json.RawMessage `json:"choose_args"`
}

type crushTunablesJSON struct {
	Profile                *string `json:"profile"`
	ChooseTotalTries       *uint32 `json:"choose_total_tries"`
	ChooseleafDescendOnce  *uint32 `json:"chooseleaf_descend_once"`
	ChooseleafVaryR        *uint32 `json:"chooseleaf_vary_r"`
	ChooseleafStable       *uint32 `json:"chooseleaf_stable"`
	StrawCalcVersion       *uint32 `json:"straw_calc_version"`
	MinimumRequiredVersion *string `json:"minimum_required_version"`
	MSRDescents            *uint32 `json:"msr_descents"`
	MSRCollisionTries      *uint32 `json:"msr_collision_tries"`
}

func decodeCrushDump(b []byte) (*CrushDump, error) {
	var d crushJSON
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	out := &CrushDump{}
	for _, f := range []struct {
		raw  json.RawMessage
		name string
	}{{d.Devices, "devices"}, {d.Types, "types"}, {d.Buckets, "buckets"}, {d.Rules, "rules"}} {
		if isNull(f.raw) {
			return nil, perr(f.name, "missing")
		}
	}
	err := eachElem(d.Devices, "devices", func(i int, v *struct {
		ID    *int64  `json:"id"`
		Name  *string `json:"name"`
		Class *string `json:"class"`
	}) error {
		p := index("devices", i)
		raw, err := need(v.ID, p+".id")
		if err != nil {
			return err
		}
		id, err := osdID(raw, p+".id")
		if err != nil {
			return err
		}
		name, err := need(v.Name, p+".name")
		if err != nil {
			return err
		}
		dev := CrushDevice{ID: id, Name: name}
		if v.Class != nil {
			dev.Class = *v.Class
		}
		out.Devices = append(out.Devices, dev)
		return nil
	})
	if err != nil {
		return nil, err
	}
	typeNames := map[int32]string{}
	err = eachElem(d.Types, "types", func(i int, v *struct {
		TypeID *int32  `json:"type_id"`
		Name   *string `json:"name"`
	}) error {
		p := index("types", i)
		id, err := need(v.TypeID, p+".type_id")
		if err != nil {
			return err
		}
		name, err := need(v.Name, p+".name")
		if err != nil {
			return err
		}
		if _, dup := typeNames[id]; dup {
			return perr(p+".type_id", "duplicate type id")
		}
		typeNames[id] = name
		out.Types = append(out.Types, CrushType{ID: id, Name: name})
		return nil
	})
	if err != nil {
		return nil, err
	}
	err = eachElem(d.Buckets, "buckets", func(i int, v *struct {
		ID       *int32  `json:"id"`
		Name     *string `json:"name"`
		TypeID   *int32  `json:"type_id"`
		TypeName *string `json:"type_name"`
		Weight   *uint32 `json:"weight"`
		Alg      *string `json:"alg"`
		Hash     *string `json:"hash"`
		Items    *[]struct {
			ID     *int32  `json:"id"`
			Weight *uint32 `json:"weight"`
		} `json:"items"`
	}) error {
		p := index("buckets", i)
		id, err := need(v.ID, p+".id")
		if err != nil {
			return err
		}
		if id >= 0 {
			return perr(p+".id", "bucket id must be negative")
		}
		bk := CrushBucket{ID: id}
		if bk.Name, err = need(v.Name, p+".name"); err != nil {
			return err
		}
		if bk.TypeID, err = need(v.TypeID, p+".type_id"); err != nil {
			return err
		}
		if v.TypeName != nil {
			bk.TypeName = *v.TypeName
		} else {
			bk.TypeName = typeNames[bk.TypeID]
		}
		if v.Weight != nil {
			bk.Weight = *v.Weight
		}
		if v.Alg != nil {
			bk.Alg = *v.Alg
		}
		if v.Hash != nil {
			bk.Hash = *v.Hash
		}
		if v.Items == nil {
			return perr(p+".items", "missing")
		}
		for j, it := range *v.Items {
			ip := index(p+".items", j)
			iid, err := need(it.ID, ip+".id")
			if err != nil {
				return err
			}
			w, err := need(it.Weight, ip+".weight")
			if err != nil {
				return err
			}
			bk.Items = append(bk.Items, CrushItem{ID: iid, Weight: w})
		}
		if base, class, ok := strings.Cut(bk.Name, "~"); ok && base != "" && class != "" {
			bk.Shadow, bk.Class = true, class
		}
		out.Buckets = append(out.Buckets, bk)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out.Buckets, func(a, b CrushBucket) int { return int(b.ID) - int(a.ID) })
	err = eachElem(d.Rules, "rules", func(i int, v *struct {
		RuleID   *int64  `json:"rule_id"`
		RuleName *string `json:"rule_name"`
		Type     *int    `json:"type"`
		Steps    *[]struct {
			Op       *string `json:"op"`
			Opcode   *int    `json:"opcode"`
			Item     *int32  `json:"item"`
			ItemName *string `json:"item_name"`
			Num      *int32  `json:"num"`
			Type     *string `json:"type"`
			Arg1     *int64  `json:"arg1"`
		} `json:"steps"`
	}) error {
		p := index("rules", i)
		r := CrushRule{}
		var err error
		if r.ID, err = need(v.RuleID, p+".rule_id"); err != nil {
			return err
		}
		if r.Name, err = need(v.RuleName, p+".rule_name"); err != nil {
			return err
		}
		if r.Type, err = need(v.Type, p+".type"); err != nil {
			return err
		}
		if v.Steps == nil {
			return perr(p+".steps", "missing")
		}
		for j, s := range *v.Steps {
			sp := index(p+".steps", j)
			st := CrushStep{Item: s.Item, Num: s.Num, Arg1: s.Arg1}
			switch {
			case s.Op != nil:
				st.Op = *s.Op
			case s.Opcode != nil:
				st.Op = "opcode:" + strconv.Itoa(*s.Opcode)
			default:
				return perr(sp, "op and opcode missing")
			}
			if s.ItemName != nil {
				st.ItemName = *s.ItemName
			}
			if s.Type != nil {
				st.Type = *s.Type
			}
			r.Steps = append(r.Steps, st)
		}
		out.Rules = append(out.Rules, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out.Rules, func(a, b CrushRule) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	if t := d.Tunables; t != nil {
		out.Tunables = CrushTunables{ChooseTotalTries: t.ChooseTotalTries, ChooseleafDescendOnce: t.ChooseleafDescendOnce,
			ChooseleafVaryR: t.ChooseleafVaryR, ChooseleafStable: t.ChooseleafStable, StrawCalcVersion: t.StrawCalcVersion,
			MSRDescents: t.MSRDescents, MSRCollisionTries: t.MSRCollisionTries}
		if t.Profile != nil {
			out.Tunables.Profile = *t.Profile
		}
		if t.MinimumRequiredVersion != nil {
			out.Tunables.MinimumRequiredVersion = *t.MinimumRequiredVersion
		}
	}
	for k := range d.ChooseArgs {
		v, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, perr("choose_args", "key is not an integer")
		}
		out.ChooseArgs = append(out.ChooseArgs, v)
	}
	slices.Sort(out.ChooseArgs)
	return out, nil
}

// ---- osd tree -----------------------------------------------------------------------

// OSDTreeReport is the decoded output of `ceph osd tree`.
type OSDTreeReport struct {
	Nodes []TreeNode
	Stray []TreeNode
}

// TreeNode is a bucket (negative id) or device of the tree. Children order
// is as Ceph prints it (reverse of the bucket's item order).
type TreeNode struct {
	ID              int32
	Name            string
	Type            string
	TypeID          int32
	Children        []int32
	DeviceClass     string
	CrushWeight     *float64 // devices: TiB-based CRUSH weight
	Depth           *int
	Exists          *bool
	Status          string // devices: "up", "down", "destroyed"
	Reweight        *float64
	PrimaryAffinity *float64
}

type treeNodeJSON struct {
	ID              *int32    `json:"id"`
	Name            *string   `json:"name"`
	Type            *string   `json:"type"`
	TypeID          *int32    `json:"type_id"`
	Children        []int32   `json:"children"`
	DeviceClass     *string   `json:"device_class"`
	CrushWeight     *float64  `json:"crush_weight"`
	Depth           *int      `json:"depth"`
	Exists          *flexBool `json:"exists"`
	Status          *string   `json:"status"`
	Reweight        *float64  `json:"reweight"`
	PrimaryAffinity *float64  `json:"primary_affinity"`
}

func decodeTreeNodes(raw json.RawMessage, path string) ([]TreeNode, error) {
	var out []TreeNode
	err := eachElem(raw, path, func(i int, n *treeNodeJSON) error {
		p := index(path, i)
		id, err := need(n.ID, p+".id")
		if err != nil {
			return err
		}
		t := TreeNode{ID: id, Children: n.Children, CrushWeight: n.CrushWeight, Depth: n.Depth, Exists: boolp(n.Exists)}
		if t.Name, err = need(n.Name, p+".name"); err != nil {
			return err
		}
		if n.Type != nil {
			t.Type = *n.Type
		}
		if n.TypeID != nil {
			t.TypeID = *n.TypeID
		}
		if n.DeviceClass != nil {
			t.DeviceClass = *n.DeviceClass
		}
		if n.Status != nil {
			t.Status = *n.Status
		}
		if id >= 0 {
			if id >= maxOSDID {
				return perr(p+".id", "OSD id out of range")
			}
			if n.Reweight != nil {
				if _, err := unit(n.Reweight, p+".reweight"); err != nil {
					return err
				}
			}
			if n.PrimaryAffinity != nil {
				if _, err := unit(n.PrimaryAffinity, p+".primary_affinity"); err != nil {
					return err
				}
			}
		}
		if n.CrushWeight != nil {
			if err := finite(*n.CrushWeight, p+".crush_weight"); err != nil {
				return err
			}
		}
		t.Reweight, t.PrimaryAffinity = n.Reweight, n.PrimaryAffinity
		out = append(out, t)
		return nil
	})
	return out, err
}

func decodeOSDTree(b []byte) (*OSDTreeReport, error) {
	var d struct {
		Nodes json.RawMessage `json:"nodes"`
		Stray json.RawMessage `json:"stray"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	if isNull(d.Nodes) {
		return nil, perr("nodes", "missing")
	}
	out := &OSDTreeReport{}
	var err error
	if out.Nodes, err = decodeTreeNodes(d.Nodes, "nodes"); err != nil {
		return nil, err
	}
	if !isNull(d.Stray) {
		if out.Stray, err = decodeTreeNodes(d.Stray, "stray"); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---- osd df tree -----------------------------------------------------------------

// OSDDFReport is the decoded output of `ceph osd df tree`. Sizes are KiB.
type OSDDFReport struct {
	Nodes   []DFNode
	Stray   []DFNode
	Summary DFSummary
}

// DFNode is a bucket or OSD with usage.
type DFNode struct {
	ID          int32
	Name        string
	Type        string
	TypeID      int32
	DeviceClass string
	CrushWeight *float64
	Depth       *int
	Reweight    *float64 // devices only; Ceph prints -1 for buckets (dropped)
	KB          *uint64
	KBUsed      *uint64
	KBUsedData  *uint64
	KBUsedOMAP  *uint64
	KBUsedMeta  *uint64
	KBAvail     *uint64
	Utilization *float64 // percent
	Var         *float64
	PGs         *int
	Status      string
	Children    []int32
}

// DFSummary is the cluster total of `osd df`.
type DFSummary struct {
	TotalKB, TotalKBUsed, TotalKBUsedData, TotalKBUsedOMAP, TotalKBUsedMeta, TotalKBAvail *uint64
	AverageUtilization, MinVar, MaxVar, Dev                                               *float64
}

type dfNodeJSON struct {
	ID          *int32    `json:"id"`
	Name        *string   `json:"name"`
	Type        *string   `json:"type"`
	TypeID      *int32    `json:"type_id"`
	DeviceClass *string   `json:"device_class"`
	CrushWeight *float64  `json:"crush_weight"`
	Depth       *int      `json:"depth"`
	Reweight    *float64  `json:"reweight"`
	KB          *flexUint `json:"kb"`
	KBUsed      *flexUint `json:"kb_used"`
	KBUsedData  *flexUint `json:"kb_used_data"`
	KBUsedOMAP  *flexUint `json:"kb_used_omap"`
	KBUsedMeta  *flexUint `json:"kb_used_meta"`
	KBAvail     *flexUint `json:"kb_avail"`
	Utilization *float64  `json:"utilization"`
	Var         *float64  `json:"var"`
	PGs         *int      `json:"pgs"`
	Status      *string   `json:"status"`
	Children    []int32   `json:"children"`
}

func decodeDFNodes(raw json.RawMessage, path string) ([]DFNode, error) {
	var out []DFNode
	err := eachElem(raw, path, func(i int, n *dfNodeJSON) error {
		p := index(path, i)
		id, err := need(n.ID, p+".id")
		if err != nil {
			return err
		}
		d := DFNode{ID: id, CrushWeight: n.CrushWeight, Depth: n.Depth, KB: u64p(n.KB), KBUsed: u64p(n.KBUsed),
			KBUsedData: u64p(n.KBUsedData), KBUsedOMAP: u64p(n.KBUsedOMAP), KBUsedMeta: u64p(n.KBUsedMeta),
			KBAvail: u64p(n.KBAvail), Utilization: n.Utilization, Var: n.Var, PGs: n.PGs, Children: n.Children}
		if d.Name, err = need(n.Name, p+".name"); err != nil {
			return err
		}
		if n.Type != nil {
			d.Type = *n.Type
		}
		if n.TypeID != nil {
			d.TypeID = *n.TypeID
		}
		if n.DeviceClass != nil {
			d.DeviceClass = *n.DeviceClass
		}
		if n.Status != nil {
			d.Status = *n.Status
		}
		for _, f := range []struct {
			v    *float64
			name string
		}{{n.CrushWeight, "crush_weight"}, {n.Utilization, "utilization"}, {n.Var, "var"}} {
			if f.v != nil {
				if err := finite(*f.v, p+"."+f.name); err != nil {
					return err
				}
				if *f.v < 0 {
					return perr(p+"."+f.name, "negative")
				}
			}
		}
		if id >= 0 {
			if id >= maxOSDID {
				return perr(p+".id", "OSD id out of range")
			}
			if n.Reweight != nil {
				if _, err := unit(n.Reweight, p+".reweight"); err != nil {
					return err
				}
				d.Reweight = n.Reweight
			}
			if n.PGs != nil && *n.PGs < 0 {
				return perr(p+".pgs", "negative")
			}
		}
		out = append(out, d)
		return nil
	})
	return out, err
}

func decodeOSDDF(b []byte) (*OSDDFReport, error) {
	var d struct {
		Nodes   json.RawMessage `json:"nodes"`
		Stray   json.RawMessage `json:"stray"`
		Summary *struct {
			TotalKB            *flexUint `json:"total_kb"`
			TotalKBUsed        *flexUint `json:"total_kb_used"`
			TotalKBUsedData    *flexUint `json:"total_kb_used_data"`
			TotalKBUsedOMAP    *flexUint `json:"total_kb_used_omap"`
			TotalKBUsedMeta    *flexUint `json:"total_kb_used_meta"`
			TotalKBAvail       *flexUint `json:"total_kb_avail"`
			AverageUtilization *float64  `json:"average_utilization"`
			MinVar             *float64  `json:"min_var"`
			MaxVar             *float64  `json:"max_var"`
			Dev                *float64  `json:"dev"`
		} `json:"summary"`
	}
	if err := unmarshal(b, &d, ""); err != nil {
		return nil, err
	}
	if isNull(d.Nodes) {
		return nil, perr("nodes", "missing")
	}
	out := &OSDDFReport{}
	var err error
	if out.Nodes, err = decodeDFNodes(d.Nodes, "nodes"); err != nil {
		return nil, err
	}
	if !isNull(d.Stray) {
		if out.Stray, err = decodeDFNodes(d.Stray, "stray"); err != nil {
			return nil, err
		}
	}
	if s := d.Summary; s != nil {
		for _, f := range []struct {
			v    *float64
			name string
		}{{s.AverageUtilization, "average_utilization"}, {s.MinVar, "min_var"}, {s.MaxVar, "max_var"}, {s.Dev, "dev"}} {
			if f.v != nil {
				if err := finite(*f.v, "summary."+f.name); err != nil {
					return nil, err
				}
			}
		}
		out.Summary = DFSummary{TotalKB: u64p(s.TotalKB), TotalKBUsed: u64p(s.TotalKBUsed), TotalKBUsedData: u64p(s.TotalKBUsedData),
			TotalKBUsedOMAP: u64p(s.TotalKBUsedOMAP), TotalKBUsedMeta: u64p(s.TotalKBUsedMeta), TotalKBAvail: u64p(s.TotalKBAvail),
			AverageUtilization: s.AverageUtilization, MinVar: s.MinVar, MaxVar: s.MaxVar, Dev: s.Dev}
	}
	return out, nil
}
