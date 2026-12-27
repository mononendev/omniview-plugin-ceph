package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

const designFSID = "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d"

type dev struct {
	id    int
	host  string
	class string
}

// designCase is the design case of the assignment: two hosts, one shelf
// that holds every hard disk of both hosts, all SSDs in one host, and rules
// whose failure domain is osd.
func designCase() []dev {
	return []dev{
		{0, "hostA", "hdd"}, {1, "hostA", "hdd"}, {2, "hostA", "hdd"}, {3, "hostA", "hdd"},
		{4, "hostA", "ssd"}, {5, "hostA", "ssd"},
		{6, "hostB", "hdd"}, {7, "hostB", "hdd"}, {8, "hostB", "hdd"}, {9, "hostB", "hdd"},
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// buildCluster renders the documents of a small cluster: crush dump with
// shadow trees, osd dump, osd tree, pgs_brief computed by the engine, usage
// and status.
func buildCluster(t testing.TB, devs []dev, pools []map[string]any, rules []map[string]any) *cephcmdtest.Runner {
	t.Helper()
	const w = 0x10000
	hosts := []string{}
	byHost := map[string][]dev{}
	classes := []string{}
	for _, d := range devs {
		if _, ok := byHost[d.host]; !ok {
			hosts = append(hosts, d.host)
		}
		byHost[d.host] = append(byHost[d.host], d)
		found := false
		for _, c := range classes {
			found = found || c == d.class
		}
		if !found {
			classes = append(classes, d.class)
		}
	}
	var devices []any
	for _, d := range devs {
		devices = append(devices, map[string]any{"id": d.id, "name": fmt.Sprintf("osd.%d", d.id), "class": d.class})
	}
	var buckets []any
	nextID := -1
	bucket := func(name string, typ int, typName string, items []map[string]any) int {
		id := nextID
		nextID--
		if items == nil {
			items = []map[string]any{}
		}
		total := 0
		for i, it := range items {
			it["pos"] = i
			total += it["weight"].(int)
		}
		buckets = append(buckets, map[string]any{"id": id, "name": name, "type_id": typ, "type_name": typName, "weight": total,
			"alg": "straw2", "hash": "rjenkins1", "items": items})
		return id
	}
	hostIDs := map[string]int{}
	var rootItems []map[string]any
	for _, h := range hosts {
		var items []map[string]any
		for _, d := range byHost[h] {
			items = append(items, map[string]any{"id": d.id, "weight": w})
		}
		hostIDs[h] = bucket(h, 1, "host", items)
		rootItems = append(rootItems, map[string]any{"id": hostIDs[h], "weight": w * len(byHost[h])})
	}
	rootID := bucket("default", 10, "root", rootItems)
	shadowRoot := map[string]int{}
	for _, c := range classes {
		var ritems []map[string]any
		for _, h := range hosts {
			var items []map[string]any
			for _, d := range byHost[h] {
				if d.class == c {
					items = append(items, map[string]any{"id": d.id, "weight": w})
				}
			}
			id := bucket(h+"~"+c, 1, "host", items)
			ritems = append(ritems, map[string]any{"id": id, "weight": w * len(items)})
		}
		shadowRoot[c] = bucket("default~"+c, 10, "root", ritems)
	}
	for _, r := range rules {
		for _, s := range r["steps"].([]map[string]any) {
			if s["op"] == "take" {
				name := s["item_name"].(string)
				if name == "default" {
					s["item"] = rootID
				} else {
					s["item"] = shadowRoot[name[len("default~"):]]
				}
			}
		}
	}
	crush := map[string]any{
		"devices": devices, "types": []any{map[string]any{"type_id": 0, "name": "osd"}, map[string]any{"type_id": 1, "name": "host"}, map[string]any{"type_id": 10, "name": "root"}},
		"buckets": buckets, "rules": rules,
		"tunables": map[string]any{"choose_local_tries": 0, "choose_local_fallback_tries": 0, "choose_total_tries": 50, "chooseleaf_descend_once": 1,
			"chooseleaf_vary_r": 1, "chooseleaf_stable": 1, "straw_calc_version": 1, "allowed_bucket_algs": 54, "profile": "jewel"},
		"choose_args": map[string]any{},
	}
	var osds []any
	for _, d := range devs {
		osds = append(osds, map[string]any{"osd": d.id, "uuid": "00000000-0000-0000-0000-00000000000" + fmt.Sprint(d.id%10), "up": 1, "in": 1,
			"weight": 1, "primary_affinity": 1, "state": []string{"exists", "up"}})
	}
	for _, p := range pools {
		p["object_hash"], p["flags"], p["flags_names"] = 2, 1, "hashpspool"
		p["pg_placement_num"] = p["pg_num"]
		if _, ok := p["erasure_code_profile"]; !ok {
			p["erasure_code_profile"] = ""
		}
		p["application_metadata"] = map[string]any{"rbd": map[string]any{}}
		p["pg_autoscale_mode"] = "on"
	}
	osdDump := map[string]any{"fsid": designFSID, "epoch": 12, "crush_version": 3, "max_osd": len(devs), "flags_set": []string{},
		"full_ratio": 0.95, "backfillfull_ratio": 0.9, "nearfull_ratio": 0.85, "require_osd_release": "squid",
		"pools": pools, "osds": osds, "pg_upmap": []any{}, "pg_upmap_items": []any{}, "pg_upmap_primaries": []any{},
		"pg_temp": []any{}, "primary_temp": []any{}, "erasure_code_profiles": map[string]any{}}
	nodes := []any{map[string]any{"id": rootID, "name": "default", "type": "root", "type_id": 10, "children": func() []int {
		var c []int
		for i := len(hosts) - 1; i >= 0; i-- {
			c = append(c, hostIDs[hosts[i]])
		}
		return c
	}()}}
	for _, h := range hosts {
		var c []int
		for i := len(byHost[h]) - 1; i >= 0; i-- {
			c = append(c, byHost[h][i].id)
		}
		nodes = append(nodes, map[string]any{"id": hostIDs[h], "name": h, "type": "host", "type_id": 1, "children": c})
		for _, d := range byHost[h] {
			nodes = append(nodes, map[string]any{"id": d.id, "name": fmt.Sprintf("osd.%d", d.id), "type": "osd", "type_id": 0, "device_class": d.class,
				"crush_weight": 1, "depth": 2, "exists": 1, "status": "up", "reweight": 1, "primary_affinity": 1})
		}
	}
	tree := map[string]any{"nodes": nodes, "stray": []any{}}

	crushB, dumpB, treeB := mustJSON(crush), mustJSON(osdDump), mustJSON(tree)
	ps, err := placement.Load(crushB, dumpB, treeB, placement.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var rows []any
	pgCount := map[int32]int{}
	for _, p := range ps.Pools() {
		pm, err := ps.MapPool(context.Background(), p.ID)
		if err != nil {
			t.Fatal(err)
		}
		for i := range pm.PGCount() {
			m, _ := pm.PG(i)
			rows = append(rows, map[string]any{"pgid": m.PG.String(), "state": "active+clean", "up": m.Up, "up_primary": m.UpPrimary,
				"acting": m.Acting, "acting_primary": m.ActingPrimary})
			for _, o := range m.Acting {
				pgCount[o]++
			}
		}
	}
	var dfNodes []any
	for _, d := range devs {
		kb := 1 << 30
		used := pgCount[int32(d.id)] * (8 << 20) // 8 GiB per PG replica
		dfNodes = append(dfNodes, map[string]any{"id": d.id, "name": fmt.Sprintf("osd.%d", d.id), "type": "osd", "type_id": 0, "device_class": d.class,
			"crush_weight": 1, "depth": 2, "reweight": 1, "kb": kb, "kb_used": used, "kb_used_data": used, "kb_used_omap": 0, "kb_used_meta": 0,
			"kb_avail": kb - used, "utilization": 100 * float64(used) / float64(kb), "var": 1, "pgs": pgCount[int32(d.id)], "status": "up"})
	}
	var dfPools []any
	for _, p := range pools {
		dfPools = append(dfPools, map[string]any{"name": p["pool_name"], "id": p["pool"], "stats": map[string]any{
			"stored": 100 << 30, "bytes_used": 200 << 30, "max_avail": 1 << 40, "objects": 1000, "percent_used": 0.1}})
	}
	status := map[string]any{"fsid": designFSID,
		"health":          map[string]any{"status": "HEALTH_OK", "checks": map[string]any{}, "mutes": []any{}},
		"monmap":          map[string]any{"epoch": 1, "min_mon_release_name": "squid", "num_mons": 1},
		"osdmap":          map[string]any{"epoch": 12, "num_osds": len(devs), "num_up_osds": len(devs), "num_in_osds": len(devs)},
		"pgmap":           map[string]any{"pgs_by_state": []any{map[string]any{"state_name": "active+clean", "count": len(rows)}}, "num_pgs": len(rows)},
		"quorum":          []int{0},
		"progress_events": map[string]any{}}
	return cephcmdtest.NewMemRunner(map[string][]byte{
		"status.json":            mustJSON(status),
		"health_detail.json":     mustJSON(map[string]any{"status": "HEALTH_OK", "checks": map[string]any{}}),
		"osd_dump.json":          dumpB,
		"osd_crush_dump.json":    crushB,
		"osd_tree.json":          treeB,
		"pg_dump_pgs_brief.json": mustJSON(map[string]any{"pg_ready": true, "pg_stats": rows}),
		"osd_df_tree.json":       mustJSON(map[string]any{"nodes": dfNodes, "stray": []any{}}),
		"df_detail.json":         mustJSON(map[string]any{"stats": map[string]any{}, "pools": dfPools}),
	})
}

func snapshotOf(t testing.TB, r *cephcmdtest.Runner, fsid string) *cluster.Snapshot {
	t.Helper()
	c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: fsid})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func designRules() []map[string]any {
	return []map[string]any{
		{"rule_id": 0, "rule_name": "hdd_osd", "type": 1, "steps": []map[string]any{
			{"op": "take", "item_name": "default~hdd"}, {"op": "choose_firstn", "num": 0, "type": "osd"}, {"op": "emit"}}},
		{"rule_id": 1, "rule_name": "ssd_osd", "type": 1, "steps": []map[string]any{
			{"op": "take", "item_name": "default~ssd"}, {"op": "choose_firstn", "num": 0, "type": "osd"}, {"op": "emit"}}},
	}
}

func designPools() []map[string]any {
	return []map[string]any{
		{"pool": 1, "pool_name": "vm-hdd", "type": 1, "size": 2, "min_size": 1, "crush_rule": 0, "pg_num": 64},
		{"pool": 2, "pool_name": "vm-ssd", "type": 1, "size": 2, "min_size": 1, "crush_rule": 1, "pg_num": 32},
	}
}

func shelfGrouping() Grouping {
	g := Grouping{Name: "shelf", Groups: map[int32]string{}}
	for _, d := range designCase() {
		if d.class == "hdd" {
			g.Groups[int32(d.id)] = "shelf-1"
		} else {
			g.Groups[int32(d.id)] = "hostA-internal"
		}
	}
	return g
}

func protectionOf(t *testing.T, p PoolSurvival, kind, name string) Protection {
	t.Helper()
	for _, pr := range p.Protections {
		if pr.Kind == kind && pr.Name == name {
			if pr.Err != "" {
				t.Fatalf("%s %s %s: %s", p.Name, kind, name, pr.Err)
			}
			return pr
		}
	}
	t.Fatalf("%s: no protection %s %s in %+v", p.Name, kind, name, p.Protections)
	return Protection{}
}

func TestDesignCase(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	rep, err := Analyze(context.Background(), snap, Options{Physical: []Grouping{shelfGrouping()}})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Check.Reliability != Verified || rep.Check.Compared != 96 {
		t.Fatalf("check %+v", rep.Check)
	}
	hdd, ssd := rep.Survival.Pools[0], rep.Survival.Pools[1]
	if hdd.RuleDomain != "osd" || ssd.RuleDomain != "osd" || hdd.Reliability != Verified {
		t.Fatalf("rule domains %q %q", hdd.RuleDomain, ssd.RuleDomain)
	}

	// HDD pool: copies spread over OSDs, not hosts; some PGs keep both
	// copies on one host; the shelf holds every copy.
	h := protectionOf(t, hdd, "crush", "host")
	if h.Groups != 2 || h.MinDistinctGroups != 1 || h.Verdict != DataLost || h.PGsLoseData == 0 || len(h.Examples) == 0 {
		t.Errorf("hdd by host: %+v", h)
	}
	o := protectionOf(t, hdd, "crush", "osd")
	if o.Verdict != Survives || o.MinDistinctGroups != 2 {
		t.Errorf("hdd by osd: %+v", o)
	}
	s := protectionOf(t, hdd, "physical", "shelf")
	if s.Groups != 1 || s.Verdict != DataLost || s.PGsLoseData != 64 || s.WorstGroup != "shelf-1" {
		t.Errorf("hdd by shelf: %+v", s)
	}

	// SSD pool: one host holds every copy.
	sh := protectionOf(t, ssd, "crush", "host")
	if sh.Groups != 1 || sh.Verdict != DataLost || sh.PGsLoseData != 32 || sh.WorstGroup != "hostA" {
		t.Errorf("ssd by host: %+v", sh)
	}
	ss := protectionOf(t, ssd, "physical", "shelf")
	if ss.Groups != 1 || ss.WorstGroup != "hostA-internal" || ss.Verdict != DataLost {
		t.Errorf("ssd by shelf: %+v", ss)
	}

	// Next actions name both single points of failure.
	found := map[string]bool{}
	for _, a := range rep.Actions {
		found[a.ID] = true
		if len(a.Commands) == 0 {
			t.Errorf("action %s without commands", a.ID)
		}
	}
	if !found["POOL_HOST_SINGLE_POINT:vm-hdd"] || !found["POOL_HOST_SINGLE_POINT:vm-ssd"] {
		t.Errorf("actions %v", found)
	}

	// Capacity after the loss of hostA: the SSD pool has nowhere to go.
	for _, p := range rep.Capacity.Pools {
		switch p.Name {
		case "vm-ssd":
			if p.LostHost != "hostA" || p.UsableAfterLoss != nil || p.CannotRecover != 32 {
				t.Errorf("ssd capacity %+v", p)
			}
		case "vm-hdd":
			if p.Usable == nil || p.UsableAfterLoss == nil || *p.UsableAfterLoss >= *p.Usable || p.CannotRecover != 0 || p.BoundingOSD == nil {
				t.Errorf("hdd capacity %+v", p)
			}
		}
	}
	if !found["POOL_HOST_LOSS_RECOVERY:vm-ssd"] {
		t.Errorf("no recovery action for the SSD pool: %v", found)
	}
}

// TestMismatchMarksPredictionsUnreliable changes one PG of pgs_brief.
func TestMismatchMarksPredictionsUnreliable(t *testing.T) {
	r := buildCluster(t, designCase(), designPools(), designRules())
	var brief map[string]any
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	row := brief["pg_stats"].([]any)[5].(map[string]any)
	up := row["up"].([]any)
	up[0], up[1] = up[1], up[0]
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	snap := snapshotOf(t, r, designFSID)
	rep, err := Analyze(context.Background(), snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Check
	if c.Reliability != Unreliable || c.Differ != 1 || len(c.Diffs) != 1 || c.Diffs[0].Set != "up" || c.Diffs[0].PG != row["pgid"] {
		t.Fatalf("check %+v", c)
	}
	for _, p := range rep.Survival.Pools {
		if p.Reliability != Unreliable {
			t.Errorf("pool %s reliability %s", p.Name, p.Reliability)
		}
	}
	for _, p := range rep.Capacity.Pools {
		if p.Reliability != Unreliable {
			t.Errorf("capacity %s reliability %s", p.Name, p.Reliability)
		}
	}
	found := false
	for _, a := range rep.Actions {
		found = found || a.ID == "PLACEMENT_MISMATCH"
	}
	if !found {
		t.Fatal("no action for the mismatch")
	}
}

func TestLocateObject(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	loc, err := LocateObject(context.Background(), snap, nil, "vm-ssd", "", "rbd_data.1a2b.0000000000000001")
	if err != nil {
		t.Fatal(err)
	}
	if len(loc.Up) != 2 || loc.Up[0].Host != "hostA" || loc.ClusterState != "active+clean" || loc.Reliability != Unverified {
		t.Fatalf("%+v", loc)
	}
	b := mustJSON(loc)
	if bytes.Contains(b, []byte("rbd_data")) {
		t.Fatal("object name returned")
	}
	if _, err := LocateObject(context.Background(), snap, nil, "nope", "", "x"); err != ErrNoPool {
		t.Fatalf("unknown pool: %v", err)
	}
}
