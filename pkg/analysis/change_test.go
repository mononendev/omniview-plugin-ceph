package analysis

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// threeOSDs is a cluster of three hosts with one OSD of 1 TiB each and one pool of the given size, 32 PGs of 8 GiB a
// copy. edit changes the OSD map before it is read.
func threeOSDs(t *testing.T, size int, edit func(dump map[string]any)) (*cephcmdtest.Runner, *cluster.Snapshot) {
	t.Helper()
	return threeOSDsOf(t, size, 32, edit)
}

// threeOSDsOf is threeOSDs with pgNum groups.
func threeOSDsOf(t *testing.T, size, pgNum int, edit func(dump map[string]any)) (*cephcmdtest.Runner, *cluster.Snapshot) {
	t.Helper()
	devs := []dev{{0, "a", "hdd"}, {1, "b", "hdd"}, {2, "c", "hdd"}}
	pools := []map[string]any{{"pool": 1, "pool_name": "p", "type": 1, "size": size, "min_size": size - 1, "crush_rule": 0, "pg_num": pgNum}}
	r := buildCluster(t, devs, pools, designRules()[:1])
	const copyBytes = 8 << 30
	r.Set("df_detail.json", mustJSON(map[string]any{"stats": map[string]any{}, "pools": []any{map[string]any{"name": "p", "id": 1,
		"stats": map[string]any{"stored": int64(pgNum) * copyBytes, "bytes_used": int64(size*pgNum) * copyBytes, "max_avail": 1 << 40, "objects": 1000}}}}))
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

// copiesOn counts the copies each OSD holds by the acting sets of the runner's pgs_brief.
func copiesOn(t *testing.T, r *cephcmdtest.Runner) map[int32]int {
	t.Helper()
	var brief struct {
		Stats []struct {
			Acting []int32 `json:"acting"`
		} `json:"pg_stats"`
	}
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	held := map[int32]int{}
	for _, pg := range brief.Stats {
		for _, o := range pg.Acting {
			held[o]++
		}
	}
	return held
}

// setUse gives every OSD a size of kb KiB and the use use(id) in KiB, and the pool p the raw use poolUsed in bytes.
func setUse(t *testing.T, r *cephcmdtest.Runner, kb int64, use func(id int32) int64, poolUsed int64) {
	t.Helper()
	var df map[string]any
	if err := json.Unmarshal(r.File("osd_df_tree.json"), &df); err != nil {
		t.Fatal(err)
	}
	for _, n := range df["nodes"].([]any) {
		node := n.(map[string]any)
		u := use(int32(node["id"].(float64)))
		node["kb"], node["kb_used"], node["kb_used_data"], node["kb_avail"], node["utilization"] = kb, u, u, kb-u, 100*float64(u)/float64(kb)
	}
	r.Set("osd_df_tree.json", mustJSON(df))
	r.Set("df_detail.json", mustJSON(map[string]any{"stats": map[string]any{}, "pools": []any{map[string]any{"name": "p", "id": 1,
		"stats": map[string]any{"stored": poolUsed / 2, "bytes_used": poolUsed, "max_avail": 1 << 40, "objects": 9}}}}))
}

// setRatios sets the full ratios of the OSD map.
func setRatios(t *testing.T, r *cephcmdtest.Runner, near, backfill, full float64) {
	t.Helper()
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	dump["nearfull_ratio"], dump["backfillfull_ratio"], dump["full_ratio"] = near, backfill, full
	r.Set("osd_dump.json", mustJSON(dump))
}

// sandboxOut is the sandbox of the proof: three OSDs of 10 GiB, a pool of size 2 and 25 groups, and osd.2, which holds 21.
// The mean group of the pool says 40.7 MiB for its 21 copies; 64.4 MiB (67568160 bytes) really moved. Its kb_used
// holds those bytes and 4 MiB of BlueStore metadata; the others hold the mean.
func sandboxOut(t *testing.T) (*cephcmdtest.Runner, int32, int64) {
	t.Helper()
	r, _ := threeOSDsOf(t, 2, 25, nil)
	held := copiesOn(t, r)
	out := int32(-1)
	for o, n := range held {
		if n == 21 {
			out = o
		}
	}
	if out < 0 {
		t.Fatalf("no OSD holds 21 groups: %v", held)
	}
	const predicted = 40.7 * (1 << 20)
	each := predicted / 21
	outUse := int64((67568160+1023)/1024 + 4096)
	setUse(t, r, 10<<20, func(id int32) int64 {
		if id == out {
			return outUse
		}
		return int64(each*float64(held[id])/1024) + 4096
	}, int64(each*50))
	// 4 MiB of each OSD's use is BlueFS metadata (block.db): it does not move with the groups.
	var df map[string]any
	if err := json.Unmarshal(r.File("osd_df_tree.json"), &df); err != nil {
		t.Fatal(err)
	}
	for _, n := range df["nodes"].([]any) {
		node := n.(map[string]any)
		node["kb_used_meta"] = 4096
		node["kb_used_data"] = node["kb_used"].(float64) - 4096
	}
	r.Set("osd_df_tree.json", mustJSON(df))
	return r, out, (outUse - 4096) * 1024
}

// The bytes of an out are "about" the mean group of the pool and "at most" the real use of the OSD that goes out,
// without its BlueFS metadata:
// on the sandbox the mean said 40.7 MiB and 64.4 MiB moved.
func TestOutBytesAreAboutTheMeanAndAtMostTheUseOfTheOSD(t *testing.T) {
	r, out, outUse := sandboxOut(t)
	c := previewOSDs(t, snapshotOf(t, r, designFSID), []int32{out}, true)
	if len(c.Blockers) != 0 || c.PGsMove != 21 || c.BytesMove == nil || c.BytesMoveHigh == nil {
		t.Fatalf("%+v", c)
	}
	if got := HumanBytes(*c.BytesMove); got != "40.7 MiB" {
		t.Fatalf("about %s, want 40.7 MiB", got)
	}
	if *c.BytesMoveHigh < 67568160 || *c.BytesMoveHigh != uint64(outUse) {
		t.Fatalf("at most %d, want the data use of osd.%d (%d), not below the 67568160 bytes that moved", *c.BytesMoveHigh, out, outUse)
	}
}

// The upper estimate decides the refusal: an OSD that the mean leaves below backfillfull but the use of the OSD that
// goes out puts above it refuses the out.
func TestTheUpperEstimateDecidesBackfillfull(t *testing.T) {
	r, out, _ := sandboxOut(t)
	setRatios(t, r, 0.0001, 0.9, 0.95)
	c := previewOSDs(t, snapshotOf(t, r, designFSID), []int32{out}, true)
	if len(c.Fills) == 0 || len(c.Blockers) != 0 {
		t.Fatalf("%+v", c)
	}
	f := c.Fills[0]
	// Without deletions on the receivers, what each receives scales with the estimate of a copy.
	low := f.Before + (f.After-f.Before)*float64(*c.BytesMove)/float64(*c.BytesMoveHigh)
	if f.After <= low+0.001 {
		t.Fatalf("the upper fill %.4f %% is not above the mean fill %.4f %%", f.After, low)
	}
	mid := (low + f.After) / 200
	setRatios(t, r, mid/2, mid, 0.95)
	c = previewOSDs(t, snapshotOf(t, r, designFSID), []int32{out}, true)
	if !hasText(c.Blockers, fmt.Sprintf("osd.%d would reach", f.OSD)) || !hasText(c.Blockers, "(backfillfull)") {
		t.Fatalf("backfillfull at %.5f, mean %.5f, upper %.5f: %+v", mid, low/100, f.After/100, c.Blockers)
	}
}

// Uneven groups: an OSD that holds the large groups of a pool moves more than the mean says, and the upper estimate
// is its use; one that holds the small groups never brings the estimate below the mean.
func TestUnevenGroups(t *testing.T) {
	r, _ := threeOSDs(t, 2, nil)
	held := copiesOn(t, r)
	const each = 8 << 20 // KiB, the mean copy
	setUse(t, r, 1<<30, func(id int32) int64 {
		if id == 0 {
			return 3 * each * int64(held[0])
		}
		return each * int64(held[id])
	}, 64*each*1024)
	c := previewOSDs(t, snapshotOf(t, r, designFSID), []int32{0}, true)
	if c.BytesMove == nil || c.BytesMoveHigh == nil || *c.BytesMove != uint64(held[0])*each*1024 || *c.BytesMoveHigh != 3**c.BytesMove {
		t.Fatalf("large groups: %+v", c)
	}
	setUse(t, r, 1<<30, func(id int32) int64 {
		if id == 0 {
			return each * int64(held[0]) / 4
		}
		return each * int64(held[id])
	}, 64*each*1024)
	c = previewOSDs(t, snapshotOf(t, r, designFSID), []int32{0}, true)
	if c.BytesMove == nil || c.BytesMoveHigh == nil || *c.BytesMoveHigh != *c.BytesMove {
		t.Fatalf("small groups: %+v", c)
	}
}

// markDown makes the OSDs of ids down and still in: their groups are undersized on the members left (peered, not
// active, below minSize), and Ceph locates every object there.
func markDown(t *testing.T, r *cephcmdtest.Runner, minSize int, ids ...int32) {
	t.Helper()
	down := func(v any) bool { return slices.Contains(ids, int32(v.(float64))) }
	edit := func(file string, change func(map[string]any)) {
		var doc map[string]any
		if err := json.Unmarshal(r.File(file), &doc); err != nil {
			t.Fatal(err)
		}
		change(doc)
		r.Set(file, mustJSON(doc))
	}
	edit("osd_dump.json", func(d map[string]any) {
		for _, o := range d["osds"].([]any) {
			if m := o.(map[string]any); down(m["osd"]) {
				m["up"], m["state"] = 0, []string{"exists"}
			}
		}
	})
	edit("osd_tree.json", func(d map[string]any) {
		for _, n := range d["nodes"].([]any) {
			if m := n.(map[string]any); m["id"].(float64) >= 0 && down(m["id"]) {
				m["status"] = "down"
			}
		}
	})
	edit("status.json", func(d map[string]any) { d["osdmap"].(map[string]any)["num_up_osds"] = 3 - len(ids) })
	var rows []any
	edit("pg_dump_pgs_brief.json", func(d map[string]any) {
		for _, row := range d["pg_stats"].([]any) {
			pg := row.(map[string]any)
			var left []float64
			var shards []string
			for _, o := range pg["acting"].([]any) {
				if !down(o) {
					left, shards = append(left, o.(float64)), append(shards, strconv.Itoa(int(o.(float64))))
				}
			}
			if len(left) == len(pg["acting"].([]any)) {
				continue
			}
			state := "active+undersized+degraded"
			if len(left) < minSize {
				state = "undersized+degraded+peered"
			}
			pg["state"], pg["up"], pg["acting"], pg["up_primary"], pg["acting_primary"] = state, left, left, left[0], left[0]
			rows = append(rows, map[string]any{"pgid": pg["pgid"], "state": pg["state"], "up": left, "up_primary": left[0], "acting": left, "acting_primary": left[0],
				"stats_invalid": false, "stat_sum": map[string]any{"num_objects": 4, "num_objects_unfound": 0}, "avail_no_missing": shards,
				"object_location_counts": []any{map[string]any{"shards": strings.Join(shards, ","), "objects": 4}}})
		}
	})
	r.Set("pg_ls.json", mustJSON(map[string]any{"pg_ready": true, "pg_stats": rows}))
}

// An out of a down OSD runs exactly where the disk verdict of pull.go says that every group keeps min_size good copies
// without it, and is refused where it does not: the preview and the verdict never disagree.
func TestOutOfADownOSDFollowsThePullVerdict(t *testing.T) {
	allowed := []PullVerdict{PullElsewhere, PullInUse, PullMissing}
	verdictOf := func(snap *cluster.Snapshot, ids []int32) PullVerdict {
		check, err := CheckPlacement(context.Background(), snap)
		if err != nil {
			t.Fatal(err)
		}
		return NewPullJudge(snap, check).Judge(context.Background(), ids, true).Verdict
	}
	// Size 2, min_size 1: the copies of osd.2 live on the two others.
	r, _ := threeOSDs(t, 2, nil)
	markDown(t, r, 1, 2)
	snap := snapshotOf(t, r, designFSID)
	c := previewOSDs(t, snap, []int32{2}, true)
	if v := verdictOf(snap, []int32{2}); !slices.Contains(allowed, v) || c.Pull == nil || c.Pull.Verdict != v {
		t.Fatalf("verdict %s, preview %+v", v, c.Pull)
	}
	if len(c.Blockers) != 0 || !slices.Equal(c.Down, []int32{2}) || c.Reliability != Verified {
		t.Fatalf("allowed by the verdict, refused by the preview: %+v", c)
	}
	// Size 3, min_size 2, and osd.1 is down as well: without osd.2 the groups keep one copy, on osd.0.
	r, _ = threeOSDs(t, 3, nil)
	markDown(t, r, 2, 1, 2)
	snap = snapshotOf(t, r, designFSID)
	c = previewOSDs(t, snap, []int32{2}, true)
	if v := verdictOf(snap, []int32{2}); slices.Contains(allowed, v) || c.Pull == nil || c.Pull.Verdict != v {
		t.Fatalf("verdict %s, preview %+v", v, c.Pull)
	}
	if !hasText(c.Blockers, "Without osd.2 some placement groups do not keep min_size good copies elsewhere") {
		t.Fatalf("refused by the verdict, not by the preview: %+v", c.Blockers)
	}
}

// In stretch mode, or with a stretch pool, I/O follows the sites, which the plugin does not judge: an out is refused.
func TestOutInStretchModeIsRefused(t *testing.T) {
	for name, edit := range map[string]func(map[string]any){
		"mode": func(d map[string]any) { d["stretch_mode"] = map[string]any{"stretch_mode_enabled": true} },
		"pool": func(d map[string]any) { d["pools"].([]any)[0].(map[string]any)["is_stretch_pool"] = true },
	} {
		_, snap := threeOSDs(t, 2, edit)
		if c := previewOSDs(t, snap, []int32{0}, true); !hasText(c.Blockers, "stretch mode") {
			t.Errorf("%s: %+v", name, c.Blockers)
		}
		if c := previewOSDs(t, snap, []int32{0}, false); hasText(c.Blockers, "stretch mode") {
			t.Errorf("%s: an in is refused: %+v", name, c.Blockers)
		}
	}
}

// Ratios out of order (backfillfull at or above full, nearfull above backfillfull) let backfill fill an OSD: an out and
// an in are refused.
func TestRatiosOutOfOrderRefuseOutAndIn(t *testing.T) {
	for name, r := range map[string][3]float64{"backfillfull at full": {0.85, 0.95, 0.95}, "nearfull above backfillfull": {0.92, 0.9, 0.95}} {
		_, snap := threeOSDs(t, 2, func(d map[string]any) {
			d["nearfull_ratio"], d["backfillfull_ratio"], d["full_ratio"] = r[0], r[1], r[2]
		})
		for _, out := range []bool{true, false} {
			if c := previewOSDs(t, snap, []int32{0}, out); !hasText(c.Blockers, "ratios are out of order") {
				t.Errorf("%s, out %v: %+v", name, out, c.Blockers)
			}
		}
	}
}

// A receiving OSD that the upper estimate puts above nearfull: groups larger than average can stop backfill there.
func TestNearfullByTheUpperEstimateWarnsOfLargeGroups(t *testing.T) {
	_, snap := threeOSDs(t, 2, func(d map[string]any) { d["nearfull_ratio"], d["backfillfull_ratio"], d["full_ratio"] = 0.2, 0.9, 0.95 })
	c := previewOSDs(t, snap, []int32{0}, true)
	if !hasText(c.Warnings, "Groups larger than average can stop backfill at backfillfull: the data then stays degraded or misplaced until there is room.") {
		t.Fatalf("%+v", c.Warnings)
	}
	_, snap = threeOSDs(t, 2, nil)
	if c := previewOSDs(t, snap, []int32{0}, true); hasText(c.Warnings, "Groups larger than average") {
		t.Fatalf("below nearfull: %+v", c.Warnings)
	}
}

// Clearing noout with an OSD down: Ceph marks it out, and the fill is judged by the upper estimate as for an out.
func TestReleaseNoOutJudgesTheFillByTheUpperEstimate(t *testing.T) {
	r, _ := threeOSDs(t, 2, nil)
	markDown(t, r, 1, 2)
	held := copiesOn(t, r)
	const each = 8 << 20 // KiB
	setUse(t, r, 1<<30, func(id int32) int64 { return 2 * each * int64(held[id]) }, 64*each*1024)
	setRatios(t, r, 0.0001, 0.0002, 0.95)
	snap := snapshotOf(t, r, designFSID)
	check, err := CheckPlacement(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}
	rel := ReleaseNoOut(context.Background(), snap, check)
	if rel.BytesMove == nil || rel.BytesMoveHigh == nil || *rel.BytesMoveHigh <= *rel.BytesMove || len(rel.Fills) == 0 || !hasText(rel.FillBlockers, "(backfillfull)") {
		t.Fatalf("%+v", rel)
	}
}

// An in of an OSD that is down maps groups to it, but Ceph keeps them on the OSDs that hold them now until it starts:
// I/O does not stop, so the in is not refused for min_size.
func TestInOfADownOSDIsNotRefusedForMinSize(t *testing.T) {
	r, _ := threeOSDs(t, 2, func(d map[string]any) {
		d["pools"].([]any)[0].(map[string]any)["min_size"] = 2
		o := d["osds"].([]any)[2].(map[string]any)
		o["in"], o["weight"], o["up"], o["state"] = 0, 0, 0, []string{"exists"}
	})
	var tree map[string]any
	if err := json.Unmarshal(r.File("osd_tree.json"), &tree); err != nil {
		t.Fatal(err)
	}
	for _, n := range tree["nodes"].([]any) {
		if node := n.(map[string]any); node["id"] == float64(2) {
			node["reweight"], node["status"] = 0, "down"
		}
	}
	r.Set("osd_tree.json", mustJSON(tree))
	c := previewOSDs(t, snapshotOf(t, r, designFSID), []int32{2}, false)
	if hasText(c.Blockers, "min_size") || !hasText(c.Warnings, "keeps them on the OSDs that hold them now") {
		t.Fatalf("%+v %+v", c.Blockers, c.Warnings)
	}
}
