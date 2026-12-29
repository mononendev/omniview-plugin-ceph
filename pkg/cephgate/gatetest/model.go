// Package gatetest is a model cluster for the tests of the change gate: it answers the reads of the gate with JSON
// that it writes itself, records each write as the ceph program would get it, and applies it to the model. Judge is a
// judge of its own, which shares no code with the gate: its own grammar and its own effect computation. It is for
// tests only.
package gatetest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
)

// FSID is the fsid of every model.
const FSID = "5b1f0e6a-1c2d-4e3f-8a9b-0c1d2e3f4a5b"

// OSD is one OSD of the model: on a host, in a rack, with a device class.
type OSD struct {
	ID         int32
	Host, Rack string
	Class      string
	Up, In     bool
	Destroyed  bool
	// Weightless: the CRUSH item weight of the OSD is 0, so it takes no data.
	Weightless bool
}

// Pool is one pool. Rule is one of the rules of the model: RuleHost, RuleRack, RuleOSD, RuleSSD.
type Pool struct {
	ID            int64
	Name          string
	Size, MinSize int
	Rule          int64
}

// The rules of the model.
const (
	RuleHost int64 = 0 // chooseleaf_firstn 0 type host
	RuleRack int64 = 1 // chooseleaf_firstn 0 type rack
	RuleOSD  int64 = 2 // choose_firstn 0 type osd
	RuleSSD  int64 = 3 // take default~ssd, chooseleaf_firstn 0 type host
	RuleEC   int64 = 4 // choose_indep 0 type rack, chooseleaf_indep 2 type host
)

// Model is a cluster.
type Model struct {
	mu        sync.Mutex
	OSDs      []OSD
	Pools     []Pool
	Flags     []string
	Epoch     uint32
	InSince   time.Time
	MaxOSD    int32
	Misplaced uint64
	Degraded  uint64
	Unfound   uint64
	// CrushVersion is the version of the CRUSH map; 0 is 10.
	CrushVersion uint64
	// WeightlessHosts are hosts whose CRUSH item weight in their rack is 0: their OSDs take no data.
	WeightlessHosts []string
	// StatusInLag is added to the count of OSDs that are in in the status: a status behind the OSD map.
	StatusInLag int
	// WeightSets: the CRUSH map has choose_args (weight sets, as the crush-compat balancer writes them).
	WeightSets bool
	// Stretch: the cluster is in stretch mode.
	Stretch bool
	// Inconsistent placement groups: active+clean+inconsistent, with no object degraded or misplaced.
	Inconsistent uint64
	// MinIn is the stored mon_osd_min_in_ratio, "" for none.
	MinIn string
	// Items are the pg_upmap_items entries: pgid to from/to pairs. Upmap and Primaries are the other two tables.
	Items     map[string][][2]int32
	Upmap     map[string][]int32
	Primaries map[string]int32
	// Writes are the argument vectors that reached the ceph program, in order.
	Writes [][]string
	// Reads counts the reads by command name.
	Reads map[cephcmd.Name]int
	// OnRead runs before a read is answered, with the model locked and the count of that read so far: a test changes
	// the cluster there, as somebody else would.
	OnRead func(name cephcmd.Name, count int)
	// Now is the clock of the monitors; nil is time.Now.
	Now func() time.Time
	// DumpLag makes the OSD map answer that many epochs older than the status says.
	DumpLag uint32
	// NoMgr: no manager is active.
	NoMgr bool
	// Fail makes these reads fail as Ceph does without the capability.
	Fail map[cephcmd.Name]bool
	// settled is the state at the last Settle.
	settled Snapshot
}

// Write is the fake ceph program of the change runner: it takes the vector of the ticket, as a runner does, and applies
// it to the model.
func (m *Model) Write(ctx context.Context, t *cephgate.Ticket, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv, err := t.Argv()
	if err != nil {
		return cephcmd.Output{}, err
	}
	return m.Apply(argv), nil
}

// Settled is the state at the last Settle (or at the start).
func (m *Model) Settled() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settled
}

// Hosts makes a model of racks × hosts × osds OSDs, all up and in, of class hdd, with one replicated pool of size 3
// on hosts, settled long ago.
func Hosts(racks, hosts, osds int) *Model {
	m := &Model{Epoch: 100, InSince: time.Now().Add(-time.Hour), Items: map[string][][2]int32{}, Reads: map[cephcmd.Name]int{}}
	id := int32(0)
	for r := range racks {
		for h := range hosts {
			for range osds {
				m.OSDs = append(m.OSDs, OSD{ID: id, Host: fmt.Sprintf("host%d%d", r, h), Rack: fmt.Sprintf("rack%d", r), Class: "hdd", Up: true, In: true})
				id++
			}
		}
	}
	m.MaxOSD = id
	m.Pools = []Pool{{ID: 1, Name: "rbd", Size: 3, MinSize: 2, Rule: RuleHost}}
	m.Settle()
	return m
}

// Lock and Unlock guard a change of the model by a test.
func (m *Model) Lock()   { m.mu.Lock() }
func (m *Model) Unlock() { m.mu.Unlock() }

// Settle ends all data movement, as recovery does when it is done.
func (m *Model) Settle() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Misplaced, m.Degraded = 0, 0
	for _, o := range m.OSDs {
		if !o.Up && o.In {
			m.Degraded = 100
		}
	}
	m.InSince = m.now().Add(-time.Hour)
	m.settled = m.take()
}

func (m *Model) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// Run answers the reads of the gate. A change never comes here: the runners take changes only through Write.
func (m *Model) Run(ctx context.Context, vec cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv := vec.Words()
	spec, _, err := cephcmdtest.Resolve(argv)
	if err != nil {
		return cephcmd.Output{}, fmt.Errorf("model: %w: %v", cephcmd.ErrNotAllowed, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Reads[spec.Name]++
	if m.OnRead != nil {
		m.OnRead(spec.Name, m.Reads[spec.Name])
	}
	if m.Fail[spec.Name] {
		return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil
	}
	var v any
	switch spec.Name {
	case cephcmd.CmdStatus:
		v = m.status()
	case cephcmd.CmdOSDDump:
		m.Epoch -= m.DumpLag
		v = m.osdDump()
		m.Epoch += m.DumpLag
	case cephcmd.CmdOSDCrushDump:
		v = m.crushDump()
	case cephcmd.CmdConfigDump:
		v = m.configDump()
	case cephcmd.CmdPGDumpSummary:
		// The managers' clock is the monitors' here: the model has one clock, the cluster's.
		v = map[string]any{"pg_ready": true, "pg_map": map[string]any{"version": m.Epoch, "stamp": m.now().UTC().Format("2006-01-02T15:04:05.000000-0700")}}
	default:
		return cephcmd.Output{ExitCode: 22, Stderr: []byte("Error EINVAL: the model does not answer " + string(spec.Name))}, nil
	}
	raw, _ := json.Marshal(v)
	return cephcmd.Output{Stdout: raw}, nil
}

// Close implements cephcmd.Runner.
func (m *Model) Close() error { return nil }

// Apply records argv as the ceph program gets it and applies it to the model as Ceph would. It applies only what its
// own reading understands; anything else is recorded and changes nothing.
func (m *Model) Apply(argv []string) cephcmd.Output {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Writes = append(m.Writes, slices.Clone(argv))
	m.Epoch++
	c, ok := Read(argv)
	if !ok {
		return cephcmd.Output{ExitCode: 22, Stderr: []byte("Error EINVAL: invalid command")}
	}
	switch c.Verb {
	case "set":
		if !slices.Contains(m.Flags, c.Flag) {
			m.Flags = append(m.Flags, c.Flag)
			slices.Sort(m.Flags)
		}
	case "unset":
		m.Flags = slices.DeleteFunc(m.Flags, func(f string) bool { return f == c.Flag })
	case "out", "in":
		for i := range m.OSDs {
			if slices.Contains(c.IDs, m.OSDs[i].ID) && m.OSDs[i].In != (c.Verb == "in") {
				m.OSDs[i].In = c.Verb == "in"
				m.Misplaced += 1000
				m.InSince = m.now()
			}
		}
	case "rm-pg-upmap":
		delete(m.Upmap, c.PG)
	case "rm-pg-upmap-items":
		delete(m.Items, c.PG)
	case "rm-pg-upmap-primary":
		delete(m.Primaries, c.PG)
	}
	return cephcmd.Output{Stderr: []byte(c.Verb + " done")}
}

func (m *Model) status() any {
	in, up := 0, 0
	for _, o := range m.OSDs {
		if o.In {
			in++
		}
		if o.Up {
			up++
		}
	}
	pgs := uint64(32 * len(m.Pools))
	states := []map[string]any{}
	notClean := uint64(0)
	if m.Misplaced > 0 || m.Degraded > 0 {
		notClean = min(pgs, 8)
		states = append(states, map[string]any{"state_name": "active+remapped+backfill_wait", "count": notClean})
	}
	if bad := min(m.Inconsistent, pgs-notClean); bad > 0 {
		states = append(states, map[string]any{"state_name": "active+clean+inconsistent", "count": bad})
		notClean += bad
	}
	if pgs-notClean > 0 {
		states = append(states, map[string]any{"state_name": "active+clean", "count": pgs - notClean})
	}
	pg := map[string]any{"num_pgs": pgs, "num_pools": len(m.Pools), "pgs_by_state": states}
	if m.Misplaced > 0 {
		pg["misplaced_objects"], pg["misplaced_total"], pg["misplaced_ratio"] = m.Misplaced, 100000, float64(m.Misplaced)/100000
	}
	if m.Degraded > 0 {
		pg["degraded_objects"], pg["degraded_total"], pg["degraded_ratio"] = m.Degraded, 100000, float64(m.Degraded)/100000
	}
	if m.Unfound > 0 {
		pg["unfound_objects"], pg["unfound_total"], pg["unfound_ratio"] = m.Unfound, 100000, float64(m.Unfound)/100000
	}
	return map[string]any{
		"fsid": FSID, "election_epoch": 7, "quorum": []int{0}, "quorum_names": []string{"a"},
		"health":          map[string]any{"status": "HEALTH_OK", "checks": map[string]any{}, "mutes": []any{}},
		"monmap":          map[string]any{"epoch": 1, "num_mons": 1, "min_mon_release_name": "tentacle"},
		"osdmap":          map[string]any{"epoch": m.Epoch, "num_osds": len(m.OSDs), "num_up_osds": up, "num_in_osds": in + m.StatusInLag, "num_remapped_pgs": 0, "osd_in_since": m.InSince.Unix(), "osd_up_since": m.InSince.Unix()},
		"pgmap":           pg,
		"mgrmap":          map[string]any{"available": !m.NoMgr, "num_standbys": 0, "modules": []string{}, "services": map[string]any{}},
		"fsmap":           map[string]any{"epoch": 1, "by_rank": []any{}, "up:standby": 0},
		"progress_events": map[string]any{},
	}
}

func (m *Model) osdDump() any {
	var osds []map[string]any
	for _, o := range m.OSDs {
		state := []string{"exists"}
		if o.Up {
			state = append(state, "up")
		}
		if o.Destroyed {
			state = append(state, "destroyed")
		}
		w := 0.0
		if o.In {
			w = 1
		}
		osds = append(osds, map[string]any{"osd": o.ID, "uuid": fmt.Sprintf("00000000-0000-4000-8000-%012d", o.ID), "up": b2i(o.Up), "in": b2i(o.In),
			"weight": w, "primary_affinity": 1, "state": state, "up_from": 1, "up_thru": 1, "down_at": 0, "lost_at": 0})
	}
	var pools []map[string]any
	for _, p := range m.Pools {
		typ := 1
		if p.Rule == RuleEC {
			typ = 3
		}
		pools = append(pools, map[string]any{"pool": p.ID, "pool_name": p.Name, "type": typ, "size": p.Size, "min_size": p.MinSize, "crush_rule": p.Rule,
			"pg_num": 32, "pg_placement_num": 32, "flags_names": "hashpspool", "erasure_code_profile": "", "is_stretch_pool": false,
			"application_metadata": map[string]any{}, "quota_max_bytes": 0, "quota_max_objects": 0, "pg_autoscale_mode": "on", "options": map[string]any{}})
	}
	var items []map[string]any
	for pg, pairs := range m.Items {
		var ms []map[string]any
		for _, p := range pairs {
			ms = append(ms, map[string]any{"from": p[0], "to": p[1]})
		}
		items = append(items, map[string]any{"pgid": pg, "mappings": ms})
	}
	var upmap, primaries []map[string]any
	for pg, osds := range m.Upmap {
		upmap = append(upmap, map[string]any{"pgid": pg, "osds": osds})
	}
	for pg, p := range m.Primaries {
		primaries = append(primaries, map[string]any{"pgid": pg, "primary_osd": p})
	}
	return map[string]any{"fsid": FSID, "epoch": m.Epoch, "modified": m.InSince.UTC().Format("2006-01-02T15:04:05.000000-0700"),
		"crush_version": max(m.CrushVersion, 10), "flags_set": nonNil(m.Flags), "flags": strings.Join(m.Flags, ","), "full_ratio": 0.95, "backfillfull_ratio": 0.9, "nearfull_ratio": 0.85,
		"require_osd_release": "tentacle", "require_min_compat_client": "luminous", "max_osd": m.MaxOSD, "pool_max": 10,
		"pools": nonNil(pools), "osds": nonNil(osds), "osd_xinfo": []any{}, "pg_upmap": nonNil(upmap), "pg_upmap_items": nonNil(items),
		"pg_upmap_primaries": nonNil(primaries), "pg_temp": []any{}, "primary_temp": []any{}, "erasure_code_profiles": map[string]any{},
		"crush_node_flags": map[string]any{}, "device_class_flags": map[string]any{}, "stretch_mode": map[string]any{"stretch_mode_enabled": m.Stretch}}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func (m *Model) crushDump() any {
	type bucket struct {
		id    int32
		name  string
		typ   string
		items []int32
	}
	var bs []*bucket
	byName := map[string]*bucket{}
	next := int32(-1)
	get := func(name, typ string) *bucket {
		if b := byName[name]; b != nil {
			return b
		}
		b := &bucket{id: next, name: name, typ: typ}
		next--
		byName[name] = b
		bs = append(bs, b)
		return b
	}
	root := get("default", "root")
	for _, o := range m.OSDs {
		rack := get(o.Rack, "rack")
		host := get(o.Host, "host")
		if !slices.Contains(rack.items, host.id) {
			rack.items = append(rack.items, host.id)
		}
		if !slices.Contains(root.items, rack.id) {
			root.items = append(root.items, rack.id)
		}
		host.items = append(host.items, o.ID)
	}
	// The shadow tree of the class ssd: the same buckets with the OSDs of that class only.
	ssdRoot := get("default~ssd", "root")
	for _, o := range m.OSDs {
		if o.Class != "ssd" {
			continue
		}
		rack := get(o.Rack+"~ssd", "rack")
		host := get(o.Host+"~ssd", "host")
		if !slices.Contains(rack.items, host.id) {
			rack.items = append(rack.items, host.id)
		}
		if !slices.Contains(ssdRoot.items, rack.id) {
			ssdRoot.items = append(ssdRoot.items, rack.id)
		}
		host.items = append(host.items, o.ID)
	}
	typeID := map[string]int{"osd": 0, "host": 1, "rack": 3, "root": 10}
	var buckets []map[string]any
	for _, b := range bs {
		var items []map[string]any
		for i, it := range b.items {
			w := 65536
			if it >= 0 && slices.ContainsFunc(m.OSDs, func(o OSD) bool { return o.ID == it && o.Weightless }) {
				w = 0
			}
			if it < 0 && slices.ContainsFunc(bs, func(o *bucket) bool { return o.id == it && slices.Contains(m.WeightlessHosts, o.name) }) {
				w = 0
			}
			items = append(items, map[string]any{"id": it, "weight": w, "pos": i})
		}
		buckets = append(buckets, map[string]any{"id": b.id, "name": b.name, "type_id": typeID[b.typ], "type_name": b.typ, "weight": 65536 * len(b.items),
			"alg": "straw2", "hash": "rjenkins1", "items": nonNil(items)})
	}
	var devices []map[string]any
	for _, o := range m.OSDs {
		devices = append(devices, map[string]any{"id": o.ID, "name": "osd." + strconv.Itoa(int(o.ID)), "class": o.Class})
	}
	take := func(name string) map[string]any {
		return map[string]any{"op": "take", "item": byName[name].id, "item_name": name}
	}
	emit := map[string]any{"op": "emit"}
	rule := func(id int64, name string, typ int, steps ...map[string]any) map[string]any {
		return map[string]any{"rule_id": id, "rule_name": name, "type": typ, "steps": steps}
	}
	rules := []map[string]any{
		rule(RuleHost, "host", 1, take("default"), map[string]any{"op": "chooseleaf_firstn", "num": 0, "type": "host"}, emit),
		rule(RuleRack, "rack", 1, take("default"), map[string]any{"op": "chooseleaf_firstn", "num": 0, "type": "rack"}, emit),
		rule(RuleOSD, "osd", 1, take("default"), map[string]any{"op": "choose_firstn", "num": 0, "type": "osd"}, emit),
		rule(RuleSSD, "ssd", 1, take("default~ssd"), map[string]any{"op": "chooseleaf_firstn", "num": 0, "type": "host"}, emit),
		rule(RuleEC, "ec", 3, map[string]any{"op": "set_chooseleaf_tries", "num": 5}, take("default"),
			map[string]any{"op": "choose_indep", "num": 0, "type": "rack"}, map[string]any{"op": "chooseleaf_indep", "num": 2, "type": "host"}, emit),
	}
	chooseArgs := map[string]any{}
	if m.WeightSets {
		chooseArgs["-1"] = []map[string]any{{"bucket_id": -1, "weight_set": [][]float64{{1}}}}
	}
	return map[string]any{"devices": nonNil(devices), "types": []map[string]any{{"type_id": 0, "name": "osd"}, {"type_id": 1, "name": "host"}, {"type_id": 3, "name": "rack"}, {"type_id": 10, "name": "root"}},
		"buckets": nonNil(buckets), "rules": rules, "tunables": map[string]any{"profile": "jewel"}, "choose_args": chooseArgs}
}

func (m *Model) configDump() any {
	out := []map[string]any{{"section": "global", "name": "mon_warn_on_pool_no_redundancy", "value": "false", "level": "advanced", "mask": "", "can_update_at_runtime": true}}
	if m.MinIn != "" {
		out = append(out, map[string]any{"section": "mon", "name": "mon_osd_min_in_ratio", "value": m.MinIn, "level": "advanced", "mask": "", "can_update_at_runtime": true})
	}
	return out
}
