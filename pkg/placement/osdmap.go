package placement

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

const (
	maxOSDs       = 1 << 22
	maxTableEntry = 1 << 10 // longest upmap / pg_temp list or item list
	defaultMaxPGs = 1 << 20

	poolTypeReplicated = 1
	poolTypeErasure    = 3

	flagHashPSPool     = 1 << 0
	flagECOptimization = 1 << 19
)

// PGID identifies a placement group: pool id and placement seed (ps).
type PGID struct {
	Pool int64
	PS   uint32
}

// String formats the id as Ceph does: "<pool>.<ps in lowercase hex>".
func (p PGID) String() string {
	return strconv.FormatInt(p.Pool, 10) + "." + strconv.FormatUint(uint64(p.PS), 16)
}

// ParsePGID parses "<pool>.<hex ps>".
func ParsePGID(s string) (PGID, error) {
	dot := strings.IndexByte(s, '.')
	if dot <= 0 || dot == len(s)-1 {
		return PGID{}, fmt.Errorf("placement: invalid pgid %q", s)
	}
	pool, err := strconv.ParseInt(s[:dot], 10, 64)
	if err != nil {
		return PGID{}, fmt.Errorf("placement: invalid pgid %q: %w", s, err)
	}
	ps, err := strconv.ParseUint(s[dot+1:], 16, 32)
	if err != nil {
		return PGID{}, fmt.Errorf("placement: invalid pgid %q: %w", s, err)
	}
	return PGID{Pool: pool, PS: uint32(ps)}, nil
}

type pool struct {
	id         int64
	name       string
	typ        int64
	size       int
	minSize    int
	crushRule  int64
	objectHash int64
	pgNum      uint32
	pgpNum     uint32
	flags      uint64
	ecProfile  string
	err        error // refusal of the whole pool (type, object_hash)
}

func (p *pool) erasure() bool { return p.typ == poolTypeErasure }

// OSDMap is the decoded, validated content of `ceph osd dump -f json` that
// placement needs. It is immutable and safe for concurrent use.
type OSDMap struct {
	fsid     string
	epoch    uint32
	maxOSD   int32
	pools    []*pool // sorted by id
	exists   []bool
	up       []bool
	reweight []uint32
	affinity []uint32

	upmap          map[PGID][]int32
	upmapItems     map[PGID][][2]int32
	upmapPrimaries map[PGID]int32
	pgTemp         map[PGID][]int32
	primaryTemp    map[PGID]int32

	ecProfiles map[string]json.RawMessage
}

type osdDumpJSON struct {
	FSID             *string                    `json:"fsid"`
	Epoch            *uint32                    `json:"epoch"`
	MaxOSD           *int32                     `json:"max_osd"`
	Pools            *[]poolJSON                `json:"pools"`
	OSDs             *[]osdJSON                 `json:"osds"`
	PGUpmap          *[]pgListJSON              `json:"pg_upmap"`
	PGUpmapItems     *[]pgItemsJSON             `json:"pg_upmap_items"`
	PGUpmapPrimaries *[]pgPrimaryJSON           `json:"pg_upmap_primaries"`
	PGTemp           *[]pgListJSON              `json:"pg_temp"`
	PrimaryTemp      json.RawMessage            `json:"primary_temp"`
	ECProfiles       map[string]json.RawMessage `json:"erasure_code_profiles"`
}

type poolJSON struct {
	Pool               *int64  `json:"pool"`
	PoolName           *string `json:"pool_name"`
	Type               *int64  `json:"type"`
	Size               *int64  `json:"size"`
	MinSize            *int64  `json:"min_size"`
	CrushRule          *int64  `json:"crush_rule"`
	ObjectHash         *int64  `json:"object_hash"`
	PGNum              *uint32 `json:"pg_num"`
	PGPNum             *uint32 `json:"pg_placement_num"`
	Flags              *uint64 `json:"flags"`
	ErasureCodeProfile string  `json:"erasure_code_profile"`
}

type osdJSON struct {
	OSD             *int32   `json:"osd"`
	Up              *int     `json:"up"`
	In              *int     `json:"in"`
	Weight          *float64 `json:"weight"`
	PrimaryAffinity *float64 `json:"primary_affinity"`
}

type pgListJSON struct {
	PGID *string  `json:"pgid"`
	OSDs *[]int32 `json:"osds"`
}

type pgItemsJSON struct {
	PGID     *string `json:"pgid"`
	Mappings *[]struct {
		From *int32 `json:"from"`
		To   *int32 `json:"to"`
	} `json:"mappings"`
}

type pgPrimaryJSON struct {
	PGID       *string `json:"pgid"`
	PrimaryOSD *int32  `json:"primary_osd"`
}

const docOSD = "osd dump"

func osdErr(path, format string, args ...any) error {
	return &DecodeError{Doc: docOSD, Path: path, Msg: fmt.Sprintf(format, args...)}
}

// fixed16 converts a dumped float (float32 of raw/65536, raw <= 65536) to raw.
func fixed16(v float64) (uint32, bool) {
	if math.IsNaN(v) || v < 0 || v > 1 {
		return 0, false
	}
	return uint32(math.Round(v * 65536)), true
}

// ParseOSDMap decodes and validates the JSON of `ceph osd dump -f json`
// (Reef, Squid and Tentacle). Unknown keys are ignored; pg_upmap_primaries
// may be absent; primary_temp is accepted in the flat form
// ["1.0",15,...] and as [{"pgid":..,"osd":..}].
func ParseOSDMap(data []byte) (*OSDMap, error) {
	var d osdDumpJSON
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, &DecodeError{Doc: docOSD, Msg: err.Error()}
	}
	for _, f := range []struct {
		name string
		ok   bool
	}{
		{"fsid", d.FSID != nil}, {"epoch", d.Epoch != nil}, {"max_osd", d.MaxOSD != nil},
		{"pools", d.Pools != nil}, {"osds", d.OSDs != nil}, {"pg_upmap", d.PGUpmap != nil},
		{"pg_upmap_items", d.PGUpmapItems != nil}, {"pg_temp", d.PGTemp != nil},
		{"primary_temp", len(d.PrimaryTemp) > 0 && !bytes.Equal(d.PrimaryTemp, []byte("null"))},
	} {
		if !f.ok {
			return nil, osdErr(f.name, "missing")
		}
	}
	if *d.MaxOSD < 0 || *d.MaxOSD > maxOSDs {
		return nil, osdErr("max_osd", "value %d outside 0..%d", *d.MaxOSD, maxOSDs)
	}
	n := int(*d.MaxOSD)
	m := &OSDMap{
		fsid:           *d.FSID,
		epoch:          *d.Epoch,
		maxOSD:         *d.MaxOSD,
		exists:         make([]bool, n),
		up:             make([]bool, n),
		reweight:       make([]uint32, n),
		affinity:       make([]uint32, n),
		upmap:          map[PGID][]int32{},
		upmapItems:     map[PGID][][2]int32{},
		upmapPrimaries: map[PGID]int32{},
		pgTemp:         map[PGID][]int32{},
		primaryTemp:    map[PGID]int32{},
		ecProfiles:     d.ECProfiles,
	}
	for i := range m.affinity {
		m.affinity[i] = 0x10000
	}
	for i, o := range *d.OSDs {
		p := fmt.Sprintf("osds[%d]", i)
		if o.OSD == nil || o.Up == nil || o.In == nil || o.Weight == nil || o.PrimaryAffinity == nil {
			return nil, osdErr(p, "osd, up, in, weight and primary_affinity are required")
		}
		id := *o.OSD
		if id < 0 || id >= m.maxOSD {
			return nil, osdErr(p, "osd %d outside 0..max_osd-1 (%d)", id, m.maxOSD-1)
		}
		if m.exists[id] {
			return nil, osdErr(p, "duplicate osd %d", id)
		}
		if *o.Up != 0 && *o.Up != 1 {
			return nil, osdErr(p+".up", "value %d is not 0 or 1", *o.Up)
		}
		if *o.In != 0 && *o.In != 1 {
			return nil, osdErr(p+".in", "value %d is not 0 or 1", *o.In)
		}
		rw, ok := fixed16(*o.Weight)
		if !ok {
			return nil, osdErr(p+".weight", "value %v outside 0..1", *o.Weight)
		}
		pa, ok := fixed16(*o.PrimaryAffinity)
		if !ok {
			return nil, osdErr(p+".primary_affinity", "value %v outside 0..1", *o.PrimaryAffinity)
		}
		m.exists[id] = true
		m.up[id] = *o.Up == 1
		m.reweight[id] = rw
		m.affinity[id] = pa
	}
	seenPool := map[int64]bool{}
	for i, pj := range *d.Pools {
		pl, err := decodePool(i, pj)
		if err != nil {
			return nil, err
		}
		if seenPool[pl.id] {
			return nil, osdErr(fmt.Sprintf("pools[%d]", i), "duplicate pool %d", pl.id)
		}
		seenPool[pl.id] = true
		m.pools = append(m.pools, pl)
	}
	sort.Slice(m.pools, func(i, j int) bool { return m.pools[i].id < m.pools[j].id })

	parse := func(path string, s *string) (PGID, error) {
		if s == nil {
			return PGID{}, osdErr(path, "pgid missing")
		}
		pg, err := ParsePGID(*s)
		if err != nil {
			return PGID{}, osdErr(path, "%v", err)
		}
		return pg, nil
	}
	list := func(path string, l *[]int32) ([]int32, error) {
		if l == nil {
			return nil, osdErr(path, "osds missing")
		}
		if len(*l) > maxTableEntry {
			return nil, osdErr(path, "%d entries exceed the limit %d", len(*l), maxTableEntry)
		}
		return append([]int32(nil), *l...), nil
	}
	for i, e := range *d.PGUpmap {
		p := fmt.Sprintf("pg_upmap[%d]", i)
		pg, err := parse(p, e.PGID)
		if err != nil {
			return nil, err
		}
		l, err := list(p, e.OSDs)
		if err != nil {
			return nil, err
		}
		if _, dup := m.upmap[pg]; dup {
			return nil, osdErr(p, "duplicate pgid %s", pg)
		}
		m.upmap[pg] = l
	}
	for i, e := range *d.PGUpmapItems {
		p := fmt.Sprintf("pg_upmap_items[%d]", i)
		pg, err := parse(p, e.PGID)
		if err != nil {
			return nil, err
		}
		if e.Mappings == nil {
			return nil, osdErr(p, "mappings missing")
		}
		if len(*e.Mappings) > maxTableEntry {
			return nil, osdErr(p, "%d mappings exceed the limit", len(*e.Mappings))
		}
		pairs := make([][2]int32, len(*e.Mappings))
		for j, mp := range *e.Mappings {
			if mp.From == nil || mp.To == nil {
				return nil, osdErr(fmt.Sprintf("%s.mappings[%d]", p, j), "from and to are required")
			}
			pairs[j] = [2]int32{*mp.From, *mp.To}
		}
		if _, dup := m.upmapItems[pg]; dup {
			return nil, osdErr(p, "duplicate pgid %s", pg)
		}
		m.upmapItems[pg] = pairs
	}
	if d.PGUpmapPrimaries != nil {
		for i, e := range *d.PGUpmapPrimaries {
			p := fmt.Sprintf("pg_upmap_primaries[%d]", i)
			pg, err := parse(p, e.PGID)
			if err != nil {
				return nil, err
			}
			if e.PrimaryOSD == nil {
				return nil, osdErr(p, "primary_osd missing")
			}
			if _, dup := m.upmapPrimaries[pg]; dup {
				return nil, osdErr(p, "duplicate pgid %s", pg)
			}
			m.upmapPrimaries[pg] = *e.PrimaryOSD
		}
	}
	for i, e := range *d.PGTemp {
		p := fmt.Sprintf("pg_temp[%d]", i)
		pg, err := parse(p, e.PGID)
		if err != nil {
			return nil, err
		}
		l, err := list(p, e.OSDs)
		if err != nil {
			return nil, err
		}
		if _, dup := m.pgTemp[pg]; dup {
			return nil, osdErr(p, "duplicate pgid %s", pg)
		}
		m.pgTemp[pg] = l
	}
	if err := m.decodePrimaryTemp(d.PrimaryTemp); err != nil {
		return nil, err
	}
	return m, nil
}

func decodePool(i int, pj poolJSON) (*pool, error) {
	p := fmt.Sprintf("pools[%d]", i)
	if pj.Pool == nil || pj.PoolName == nil || pj.Type == nil || pj.Size == nil || pj.MinSize == nil ||
		pj.CrushRule == nil || pj.ObjectHash == nil || pj.PGNum == nil || pj.PGPNum == nil || pj.Flags == nil {
		return nil, osdErr(p, "pool, pool_name, type, size, min_size, crush_rule, object_hash, pg_num, pg_placement_num and flags are required")
	}
	pl := &pool{
		id:         *pj.Pool,
		name:       *pj.PoolName,
		typ:        *pj.Type,
		crushRule:  *pj.CrushRule,
		objectHash: *pj.ObjectHash,
		pgNum:      *pj.PGNum,
		pgpNum:     *pj.PGPNum,
		flags:      *pj.Flags,
		ecProfile:  pj.ErasureCodeProfile,
	}
	if *pj.Size < 0 || *pj.Size > maxResult {
		return nil, osdErr(p+".size", "value %d outside 0..%d", *pj.Size, maxResult)
	}
	if *pj.MinSize < 0 || *pj.MinSize > *pj.Size {
		return nil, osdErr(p+".min_size", "value %d outside 0..size", *pj.MinSize)
	}
	if pl.pgNum == 0 || pl.pgpNum == 0 {
		return nil, osdErr(p, "pg_num and pg_placement_num must be positive")
	}
	pl.size = int(*pj.Size)
	pl.minSize = int(*pj.MinSize)
	refuse := func(r Reason, format string, args ...any) {
		e := unsupported(r, format, args...)
		e.Pool = pl.id
		pl.err = e
	}
	switch {
	case pl.typ != poolTypeReplicated && pl.typ != poolTypeErasure:
		refuse(ReasonInvalidMap, "pool %q has type %d", pl.name, pl.typ)
	case pl.objectHash != 1 && pl.objectHash != 2:
		refuse(ReasonObjectHash, "pool %q has object_hash %d", pl.name, pl.objectHash)
	case pl.size == 0:
		refuse(ReasonInvalidMap, "pool %q has size 0", pl.name)
	}
	return pl, nil
}

func (m *OSDMap) decodePrimaryTemp(raw json.RawMessage) error {
	var flat []json.RawMessage
	if err := json.Unmarshal(raw, &flat); err != nil {
		return osdErr("primary_temp", "not an array: %v", err)
	}
	add := func(path, pgs string, osd int32) error {
		pg, err := ParsePGID(pgs)
		if err != nil {
			return osdErr(path, "%v", err)
		}
		if _, dup := m.primaryTemp[pg]; dup {
			return osdErr(path, "duplicate pgid %s", pg)
		}
		m.primaryTemp[pg] = osd
		return nil
	}
	if len(flat) == 0 {
		return nil
	}
	if bytes.HasPrefix(bytes.TrimSpace(flat[0]), []byte("{")) {
		for i, e := range flat {
			var o struct {
				PGID *string `json:"pgid"`
				OSD  *int32  `json:"osd"`
			}
			p := fmt.Sprintf("primary_temp[%d]", i)
			if err := json.Unmarshal(e, &o); err != nil || o.PGID == nil || o.OSD == nil {
				return osdErr(p, "want {pgid, osd}")
			}
			if err := add(p, *o.PGID, *o.OSD); err != nil {
				return err
			}
		}
		return nil
	}
	if len(flat)%2 != 0 {
		return osdErr("primary_temp", "flat form has an odd number of entries")
	}
	for i := 0; i < len(flat); i += 2 {
		p := fmt.Sprintf("primary_temp[%d]", i)
		var pgs string
		var osd int32
		if err := json.Unmarshal(flat[i], &pgs); err != nil {
			return osdErr(p, "want pgid string")
		}
		if err := json.Unmarshal(flat[i+1], &osd); err != nil {
			return osdErr(fmt.Sprintf("primary_temp[%d]", i+1), "want osd integer")
		}
		if err := add(p, pgs, osd); err != nil {
			return err
		}
	}
	return nil
}

// FSID returns the cluster identity.
func (m *OSDMap) FSID() string { return m.fsid }

// Epoch returns the OSD map epoch.
func (m *OSDMap) Epoch() uint32 { return m.epoch }

// OSDTree holds the per-device fields of `ceph osd tree -f json` that the
// engine uses: the reweight of OSDs that are still in CRUSH but no longer
// exist, and a cross-check of the other OSDs.
type OSDTree struct {
	devices map[int32]treeDevice
}

type treeDevice struct {
	exists   bool
	up       bool
	reweight uint32
	affinity uint32
}

type treeNodeJSON struct {
	ID              *int32   `json:"id"`
	Exists          *int     `json:"exists"`
	Status          *string  `json:"status"`
	Reweight        *float64 `json:"reweight"`
	PrimaryAffinity *float64 `json:"primary_affinity"`
}

const docTree = "osd tree"

// ParseOSDTree decodes `ceph osd tree -f json`. Bucket nodes are ignored
// (their children order is reversed and must not be used).
func ParseOSDTree(data []byte) (*OSDTree, error) {
	var d struct {
		Nodes *[]treeNodeJSON `json:"nodes"`
		Stray *[]treeNodeJSON `json:"stray"`
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, &DecodeError{Doc: docTree, Msg: err.Error()}
	}
	if d.Nodes == nil {
		return nil, &DecodeError{Doc: docTree, Path: "nodes", Msg: "missing"}
	}
	t := &OSDTree{devices: map[int32]treeDevice{}}
	add := func(list []treeNodeJSON, name string) error {
		for i, n := range list {
			p := fmt.Sprintf("%s[%d]", name, i)
			if n.ID == nil {
				return &DecodeError{Doc: docTree, Path: p, Msg: "id missing"}
			}
			if *n.ID < 0 {
				continue
			}
			if n.Exists == nil || n.Status == nil || n.Reweight == nil || n.PrimaryAffinity == nil {
				return &DecodeError{Doc: docTree, Path: p, Msg: "exists, status, reweight and primary_affinity are required for devices"}
			}
			rw, ok := fixed16(*n.Reweight)
			if !ok {
				return &DecodeError{Doc: docTree, Path: p + ".reweight", Msg: fmt.Sprintf("value %v outside 0..1", *n.Reweight)}
			}
			pa, ok := fixed16(*n.PrimaryAffinity)
			if !ok {
				return &DecodeError{Doc: docTree, Path: p + ".primary_affinity", Msg: fmt.Sprintf("value %v outside 0..1", *n.PrimaryAffinity)}
			}
			dev := treeDevice{exists: *n.Exists == 1, up: *n.Status == "up", reweight: rw, affinity: pa}
			if old, dup := t.devices[*n.ID]; dup && old != dev {
				return &DecodeError{Doc: docTree, Path: p, Msg: fmt.Sprintf("osd %d listed twice with different values", *n.ID)}
			}
			t.devices[*n.ID] = dev
		}
		return nil
	}
	if err := add(*d.Nodes, "nodes"); err != nil {
		return nil, err
	}
	if d.Stray != nil {
		if err := add(*d.Stray, "stray"); err != nil {
			return nil, err
		}
	}
	return t, nil
}
