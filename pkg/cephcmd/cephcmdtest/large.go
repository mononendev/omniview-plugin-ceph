package cephcmdtest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

// LargeFSID is the fsid of the large synthetic cluster.
const LargeFSID = "5c1a7e40-9b8d-4f21-a3c6-0d9e8f7a6b51"

// NewLargeRunner builds a synthetic cluster from the large1000 vectors of
// pkg/placement (1,000 OSDs): one replicated pool of 32,768 PGs, a pgs_brief
// computed by the placement engine, and usage proportional to PG counts.
// vectors is the path of pkg/placement/testdata/vectors/osdmaps.
func NewLargeRunner(vectors string) (*Runner, error) {
	read := func(n string) ([]byte, error) { return os.ReadFile(filepath.Join(vectors, n)) }
	crush, err := read("large1000.crush_dump.json")
	if err != nil {
		return nil, err
	}
	tree, err := read("large1000.osd_tree.json")
	if err != nil {
		return nil, err
	}
	rawDump, err := read("large1000.osd_dump.json")
	if err != nil {
		return nil, err
	}
	var dump map[string]any
	dec := json.NewDecoder(bytes.NewReader(rawDump))
	dec.UseNumber()
	if err := dec.Decode(&dump); err != nil {
		return nil, err
	}
	var keep []any
	for _, p := range dump["pools"].([]any) {
		if p.(map[string]any)["pool"].(json.Number) == "1" {
			keep = append(keep, p)
		}
	}
	dump["pools"] = keep
	dump["fsid"] = LargeFSID
	dump["epoch"] = 41
	dump["crush_version"] = 7
	dump["full_ratio"], dump["backfillfull_ratio"], dump["nearfull_ratio"] = 0.95, 0.9, 0.85
	osdDump, err := json.Marshal(dump)
	if err != nil {
		return nil, err
	}
	snap, err := placement.Load(crush, osdDump, tree, placement.Options{})
	if err != nil {
		return nil, err
	}
	pm, err := snap.MapPool(context.Background(), 1)
	if err != nil {
		return nil, err
	}
	type row struct {
		PGID          string  `json:"pgid"`
		State         string  `json:"state"`
		Up            []int32 `json:"up"`
		UpPrimary     int32   `json:"up_primary"`
		Acting        []int32 `json:"acting"`
		ActingPrimary int32   `json:"acting_primary"`
	}
	rows := make([]row, 0, pm.PGCount())
	pgs := map[int32]int{}
	for ps := range pm.PGCount() {
		m, err := pm.PG(ps)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row{m.PG.String(), "active+clean", m.Up, m.UpPrimary, m.Acting, m.ActingPrimary})
		for _, o := range m.Acting {
			pgs[o]++
		}
	}
	brief, err := json.Marshal(map[string]any{"pg_ready": true, "pg_stats": rows})
	if err != nil {
		return nil, err
	}
	var t struct {
		Nodes []map[string]any `json:"nodes"`
	}
	if err := json.Unmarshal(tree, &t); err != nil {
		return nil, err
	}
	const pgBytes = 4 << 30 // per replica
	var nodes []map[string]any
	var totalKB, usedKB float64
	var meta []map[string]any
	for _, n := range t.Nodes {
		id := int32(n["id"].(float64))
		if id < 0 {
			nodes = append(nodes, map[string]any{"id": id, "name": n["name"], "type": n["type"], "type_id": n["type_id"], "reweight": -1,
				"children": n["children"], "kb": 0, "kb_used": 0, "kb_avail": 0, "utilization": 0, "var": 0, "pgs": 0, "status": ""})
			continue
		}
		w, _ := n["crush_weight"].(float64)
		kb := (w + 0.5) * (1 << 30)
		used := float64(pgs[id]) * pgBytes / 1024
		totalKB += kb
		usedKB += used
		nodes = append(nodes, map[string]any{"id": id, "name": n["name"], "type": "osd", "type_id": 0, "device_class": n["device_class"],
			"crush_weight": w, "depth": n["depth"], "reweight": n["reweight"], "kb": int64(kb), "kb_used": int64(used),
			"kb_used_data": int64(used), "kb_used_omap": 0, "kb_used_meta": 0, "kb_avail": int64(kb - used),
			"utilization": 100 * used / kb, "var": 1.0, "pgs": pgs[id], "status": n["status"]})
		meta = append(meta, map[string]any{"id": id, "hostname": fmt.Sprintf("node-%d", id/10), "ceph_version_short": "19.2.8",
			"osd_objectstore": "bluestore", "rotational": "1", "devices": "sda", "device_ids": fmt.Sprintf("sda=MODEL_SN%05d", id)})
	}
	files := map[string]any{
		"status.json": map[string]any{"fsid": LargeFSID, "health": map[string]any{"status": "HEALTH_OK", "checks": map[string]any{}, "mutes": []any{}},
			"monmap":          map[string]any{"epoch": 1, "min_mon_release_name": "squid", "num_mons": 3},
			"osdmap":          map[string]any{"epoch": 41, "num_osds": 1000, "num_up_osds": 1000, "num_in_osds": 1000, "num_remapped_pgs": 0},
			"pgmap":           map[string]any{"pgs_by_state": []any{map[string]any{"state_name": "active+clean", "count": len(rows)}}, "num_pgs": len(rows), "bytes_total": int64(totalKB * 1024), "bytes_used": int64(usedKB * 1024), "bytes_avail": int64((totalKB - usedKB) * 1024)},
			"quorum":          []int{0, 1, 2},
			"mgrmap":          map[string]any{"available": true, "num_standbys": 1, "modules": []string{"iostat"}, "services": map[string]string{}},
			"fsmap":           map[string]any{"epoch": 1, "by_rank": []any{}},
			"progress_events": map[string]any{}},
		"health_detail.json":               map[string]any{"status": "HEALTH_OK", "checks": map[string]any{}, "mutes": []any{}},
		"osd_df_tree.json":                 map[string]any{"nodes": nodes, "stray": []any{}, "summary": map[string]any{"total_kb": int64(totalKB)}},
		"df_detail.json":                   map[string]any{"stats": map[string]any{"total_bytes": int64(totalKB * 1024)}, "stats_by_class": map[string]any{}, "pools": []any{map[string]any{"name": "big_rep", "id": 1, "stats": map[string]any{"stored": int64(len(rows)) * pgBytes, "bytes_used": int64(len(rows)) * pgBytes * 3, "max_avail": 1 << 50}}}},
		"osd_pool_stats.json":              []any{map[string]any{"pool_name": "big_rep", "pool_id": 1, "recovery": map[string]any{}, "recovery_rate": map[string]any{}, "client_io_rate": map[string]any{}}},
		"osd_pool_autoscale-status.json":   []any{},
		"balancer_status.json":             map[string]any{"active": true, "mode": "upmap", "plans": []any{}},
		"progress_json.json":               map[string]any{"events": []any{}, "completed": []any{}},
		"config_dump.json":                 []any{},
		"osd_metadata.json":                meta,
		"mon_dump.json":                    map[string]any{"epoch": 1, "fsid": LargeFSID, "mons": []any{map[string]any{"rank": 0, "name": "a"}, map[string]any{"rank": 1, "name": "b"}, map[string]any{"rank": 2, "name": "c"}}},
		"mgr_dump.json":                    map[string]any{"epoch": 1, "active_name": "a", "available": true, "standbys": []any{}, "modules": []string{}},
		"fs_dump.json":                     map[string]any{"epoch": 1, "filesystems": []any{}, "standbys": []any{}},
		"versions.json":                    map[string]any{"overall": map[string]int{"ceph version 19.2.8 (x) squid (stable)": 1006}},
		"device_ls.json":                   []any{},
		"crash_ls.json":                    []any{},
		"log_last.json":                    []any{},
		"osd_erasure-code-profile_ls.json": []any{"default"},
	}
	r := &Runner{files: map[string][]byte{}, exit: map[string]int{}}
	for name, v := range files {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		r.files[name] = b
	}
	r.files["osd_dump.json"] = osdDump
	r.files["osd_crush_dump.json"] = crush
	r.files["osd_tree.json"] = tree
	r.files["pg_dump_pgs_brief.json"] = brief
	return r, nil
}
