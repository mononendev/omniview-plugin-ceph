package analysis

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// threeOSDs is a cluster of three hosts with one OSD of 1 TiB each and one pool of the given size, 32 PGs of 8 GiB a
// copy. edit changes the OSD map before it is read.
func threeOSDs(t *testing.T, size int, edit func(dump map[string]any)) (*cephcmdtest.Runner, *cluster.Snapshot) {
	t.Helper()
	devs := []dev{{0, "a", "hdd"}, {1, "b", "hdd"}, {2, "c", "hdd"}}
	pools := []map[string]any{{"pool": 1, "pool_name": "p", "type": 1, "size": size, "min_size": size - 1, "crush_rule": 0, "pg_num": 32}}
	r := buildCluster(t, devs, pools, designRules()[:1])
	const copyBytes = 8 << 30
	r.Set("df_detail.json", mustJSON(map[string]any{"stats": map[string]any{}, "pools": []any{map[string]any{"name": "p", "id": 1,
		"stats": map[string]any{"stored": 32 * copyBytes, "bytes_used": int64(size) * 32 * copyBytes, "max_avail": 1 << 40, "objects": 1000}}}}))
	if edit != nil {
		var dump map[string]any
		if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
			t.Fatal(err)
		}
		edit(dump)
		r.Set("osd_dump.json", mustJSON(dump))
	}
	return r, snapshotOf(t, r, designFSID)
}

func previewOSDs(t *testing.T, snap *cluster.Snapshot, ids []int32, out bool) *OSDChange {
	t.Helper()
	check, err := CheckPlacement(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}
	c, err := PreviewOSDs(context.Background(), snap, check, ids, out)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func hasText(list []string, part string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.Contains(s, part) })
}

// An out moves what the OSD holds to the others, says how much, and runs when nothing stops.
func TestOutMovesWhatTheOSDHolds(t *testing.T) {
	_, snap := threeOSDs(t, 2, nil)
	onIt := 0
	pgs, _ := snap.PGBriefs()
	for _, pg := range pgs {
		if slices.Contains(pg.Up, 0) {
			onIt++
		}
	}
	c := previewOSDs(t, snap, []int32{0}, true)
	if len(c.Blockers) != 0 || c.Reliability != Verified || c.PGsMove != onIt || c.PGsShort != 0 || c.BytesMove == nil || *c.BytesMove != uint64(onIt)*(8<<30) {
		t.Fatalf("%+v, %d PGs on osd.0", c, onIt)
	}
}

// 3 OSDs and a pool of size 3: nothing can take the copies of the OSD, so the out is refused.
func TestOutThatLeavesNoPlaceIsRefused(t *testing.T) {
	_, snap := threeOSDs(t, 3, nil)
	c := previewOSDs(t, snap, []int32{1}, true)
	if !hasText(c.Blockers, "CRUSH finds no other place for 32 placement groups") || c.PGsShort != 32 {
		t.Fatalf("%+v", c)
	}
}

// Backfillfull afterwards refuses like full: recovery would stop half way. Nearfull only warns.
func TestOutRefusesBackfillfullAndWarnsNearfull(t *testing.T) {
	_, snap := threeOSDs(t, 2, func(d map[string]any) {
		d["nearfull_ratio"], d["backfillfull_ratio"], d["full_ratio"] = 0.2, 0.24, 0.95
	})
	if c := previewOSDs(t, snap, []int32{0}, true); !hasText(c.Blockers, "(backfillfull): backfill stops there") {
		t.Fatalf("%+v", c)
	}
	_, snap = threeOSDs(t, 2, func(d map[string]any) { d["nearfull_ratio"], d["backfillfull_ratio"], d["full_ratio"] = 0.2, 0.9, 0.95 })
	if c := previewOSDs(t, snap, []int32{0}, true); len(c.Blockers) != 0 || !hasText(c.Warnings, "(nearfull)") {
		t.Fatalf("%+v", c)
	}
}

func TestOutAndInOfWhatIsSoAlready(t *testing.T) {
	r, _ := threeOSDs(t, 2, func(d map[string]any) {
		osds := d["osds"].([]any)
		o := osds[2].(map[string]any)
		o["in"], o["weight"] = 0, 0
	})
	var tree map[string]any
	if err := json.Unmarshal(r.File("osd_tree.json"), &tree); err != nil {
		t.Fatal(err)
	}
	for _, n := range tree["nodes"].([]any) {
		if node := n.(map[string]any); node["id"] == float64(2) {
			node["reweight"] = 0
		}
	}
	r.Set("osd_tree.json", mustJSON(tree))
	snap := snapshotOf(t, r, designFSID)
	if c := previewOSDs(t, snap, []int32{2}, true); !hasText(c.Blockers, "osd.2 is out already") {
		t.Fatalf("%+v", c)
	}
	if c := previewOSDs(t, snap, []int32{0}, false); !hasText(c.Blockers, "osd.0 is in already") {
		t.Fatalf("%+v", c)
	}
	if c := previewOSDs(t, snap, []int32{7}, true); !hasText(c.Blockers, "osd.7 does not exist") {
		t.Fatalf("%+v", c)
	}
	in := previewOSDs(t, snap, []int32{2}, false)
	if len(in.Blockers) != 0 || in.PGsMove == 0 || in.Out {
		t.Fatalf("in: %+v", in)
	}
}

// Data that are not current refuse the out: the prediction would be of another cluster.
func TestOutOnStaleDataIsRefused(t *testing.T) {
	_, snap := threeOSDs(t, 2, nil)
	stale := *snap
	stale.Parts = map[cluster.Part]cluster.Status{}
	for p, st := range snap.Parts {
		stale.Parts[p] = st
	}
	st := stale.Parts[cluster.PartUsage]
	st.State = cluster.StateStale
	stale.Parts[cluster.PartUsage] = st
	c, err := PreviewOSDs(context.Background(), &stale, &PlacementCheck{Reliability: Verified}, []int32{0}, true)
	if err != nil || !hasText(c.Blockers, "not current") {
		t.Fatalf("%+v %v", c, err)
	}
	c, err = PreviewOSDs(context.Background(), snap, &PlacementCheck{Reliability: Unverified}, []int32{0}, true)
	if err != nil || !hasText(c.Blockers, "not verified") {
		t.Fatalf("%+v %v", c, err)
	}
}
