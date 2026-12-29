package analysis

import (
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

func actionOf(actions []Action, id string) *Action {
	i := slices.IndexFunc(actions, func(a Action) bool { return a.ID == id })
	if i < 0 {
		return nil
	}
	return &actions[i]
}

// TestPauseStopsClientIO: `ceph osd set pause` sets pauserd and pausewr.
// All client I/O stands still: an error action, and the survival and loss
// answers say that no pool serves I/O now.
func TestPauseStopsClientIO(t *testing.T) {
	snap := *snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	snap.Flags = []string{"noout", "pauserd", "pausewr"}
	snap.Health = &cluster.Health{Status: "HEALTH_WARN", Checks: []cluster.HealthCheck{
		{Code: "OSDMAP_FLAGS", Severity: "HEALTH_WARN", Message: "pauserd,pausewr,noout flag(s) set"}}}
	rep, err := Analyze(context.Background(), &snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	paused := actionOf(rep.Actions, "CLIENT_IO_PAUSED")
	if paused == nil || paused.Severity != "error" || !slices.Contains(paused.Commands, "ceph osd unset pause") || rep.Actions[0].ID != "CLIENT_IO_PAUSED" {
		t.Fatalf("actions %+v", rep.Actions)
	}
	flags := actionOf(rep.Actions, "OSDMAP_FLAGS")
	if flags == nil || !slices.Contains(flags.Commands, "ceph osd unset pause") || slices.Contains(flags.Commands, "ceph osd unset pauserd") ||
		!slices.Contains(flags.Evidence, "pauserd is set") || !slices.Contains(flags.Commands, "ceph osd unset noout") {
		t.Errorf("flags action %+v", flags)
	}
	if !strings.Contains(rep.Survival.IOStopped, "no pool serves") {
		t.Errorf("survival says %q", rep.Survival.IOStopped)
	}
	if loss := simulate(t, &snap, LossRequest{Mode: LossOutage, OSDs: []int32{0}}); !strings.Contains(loss.IOStopped, "no pool serves") {
		t.Errorf("loss says %q", loss.IOStopped)
	}
	// Writes only.
	snap.Flags = []string{"pausewr"}
	rep, _ = Analyze(context.Background(), &snap, Options{})
	if a := actionOf(rep.Actions, "CLIENT_IO_PAUSED"); a == nil || !strings.Contains(a.Title, "write") || !strings.Contains(rep.Survival.IOStopped, "write") {
		t.Errorf("writes paused: %+v %q", a, rep.Survival.IOStopped)
	}
	snap.Flags = nil
	if rep, _ = Analyze(context.Background(), &snap, Options{}); actionOf(rep.Actions, "CLIENT_IO_PAUSED") != nil || rep.Survival.IOStopped != "" {
		t.Error("no pause flag, yet paused")
	}
}

// TestPoolWithoutRedundancy: a pool of size 1 always gets an action, also
// when Ceph's own warning is off or muted; a mute of the warning mutes it, as
// it clears the check (CephChecksProof: the Overview still warned after a mute).
func TestPoolWithoutRedundancy(t *testing.T) {
	pools := append(designPools(), map[string]any{"pool": 3, "pool_name": "scratch", "type": 1, "size": 1, "min_size": 1, "crush_rule": 0, "pg_num": 8})
	snap := *snapshotOf(t, buildCluster(t, designCase(), pools, designRules()), designFSID)
	for name, health := range map[string]*cluster.Health{
		"warning off": {Status: "HEALTH_OK"},
		"muted": {Status: "HEALTH_OK", Checks: []cluster.HealthCheck{
			{Code: "POOL_NO_REDUNDANCY", Severity: "HEALTH_WARN", Message: "1 pool(s) have no replicas configured", Muted: true}}},
	} {
		snap.Health = health
		rep, err := Analyze(context.Background(), &snap, Options{})
		if err != nil {
			t.Fatal(err)
		}
		a := actionOf(rep.Actions, "POOL_SIZE_ONE")
		if a == nil || a.Muted != (name == "muted") || !slices.Contains(a.Subjects, "pool:scratch") || len(a.Subjects) != 1 {
			t.Errorf("%s: %+v", name, rep.Actions)
		}
	}
}

// TestCrushWeightAgainstTheDataDevice: the CRUSH weight is compared with the
// data device; a dedicated DB device is not part of it.
func TestCrushWeightAgainstTheDataDevice(t *testing.T) {
	const gib = 1 << 30
	weight := 10.0 / 1024         // 10 GiB in TiB
	kb := uint64(12 * gib / 1024) // osd df counts the DB device too
	bdev := uint64(10 * gib)
	yes := true
	o := cluster.OSD{ID: 0, Exists: true, Up: true, In: true, CrushWeight: &weight, KB: &kb, BdevBytes: &bdev, DedicatedDB: &yes}
	has := func(o cluster.OSD) bool {
		_, found := crushWeightReason(&o)
		return found
	}
	if has(o) {
		t.Error("10 GiB data device with a 2 GiB DB device: weight said not to match")
	}
	o.BdevBytes = nil // no metadata: with a dedicated DB the size is not known
	if has(o) {
		t.Error("size of the data device unknown, yet a mismatch was said")
	}
	big := uint64(20 * gib)
	o.BdevBytes = &big
	if !has(o) {
		t.Error("10 GiB weight for a 20 GiB data device not found")
	}
}

// TestDifferenceBeforeTheSecondRead: a difference found in PGs read once
// since the OSD map changed is not called unreliable: the manager may lag.
func TestDifferenceBeforeTheSecondRead(t *testing.T) {
	r := buildCluster(t, designCase(), designPools(), designRules())
	var brief map[string]any
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	row := brief["pg_stats"].([]any)[5].(map[string]any)
	up := row["up"].([]any)
	up[0], up[1] = up[1], up[0]
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	snap := *snapshotOf(t, r, designFSID)
	snap.PGsUnconfirmed = true
	rep, err := Analyze(context.Background(), &snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Check.Reliability != Unverified || rep.Check.Differ != 1 || !strings.Contains(rep.Check.Reason, "read again") {
		t.Errorf("check %+v", rep.Check)
	}
	if actionOf(rep.Actions, "PLACEMENT_MISMATCH") != nil {
		t.Error("a mismatch action before the second read")
	}
}

// TestMovedShardsOfShortPGsAddUp: a placement group that cannot get all its
// shards back is never clean, so Ceph keeps the shards it moved away from as
// well: the moved bytes add to their target OSDs, and nothing is freed.
func TestMovedShardsOfShortPGsAddUp(t *testing.T) {
	devs := []dev{{0, "hostA", "hdd"}, {1, "hostA", "hdd"}, {2, "hostA", "hdd"}}
	rules := []map[string]any{{"rule_id": 0, "rule_name": "ec_osd", "type": 3, "steps": []map[string]any{
		{"op": "set_chooseleaf_tries", "num": 5}, {"op": "set_choose_tries", "num": 100},
		{"op": "take", "item_name": "default~hdd"}, {"op": "choose_indep", "num": 0, "type": "osd"}, {"op": "emit"}}}}
	pools := []map[string]any{{"pool": 1, "pool_name": "ec21", "type": 3, "size": 3, "min_size": 2, "crush_rule": 0, "pg_num": 32, "erasure_code_profile": "ec21"}}
	r := buildCluster(t, devs, pools, rules)
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	dump["erasure_code_profiles"] = map[string]any{"ec21": map[string]any{"k": "2", "m": "1", "plugin": "jerasure", "technique": "reed_sol_van", "crush-failure-domain": "osd"}}
	r.Set("osd_dump.json", mustJSON(dump))
	snap := snapshotOf(t, r, designFSID)
	a, err := recoverFrom(context.Background(), snap, snap.Placement(), map[int32]bool{2: true})
	if err != nil {
		t.Fatal(err)
	}
	gain := 0.0
	for o, u := range a.used {
		if u < a.before[o] {
			t.Errorf("osd.%d shrinks from %.0f to %.0f although its PGs stay short", o, a.before[o], u)
		}
		gain += u - a.before[o]
	}
	if rp := a.pools[1]; rp.short == 0 || math.Abs(gain-rp.moveBytes) > 1 {
		t.Errorf("%d short PGs, %.0f bytes moved, OSDs gain %.0f", rp.short, rp.moveBytes, gain)
	}
}

// TestDataNamesThePartsUsed: an answer's data lists every part it reads.
func TestDataNamesThePartsUsed(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	rep, err := Analyze(context.Background(), snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []cluster.Part{cluster.PartMons, cluster.PartDevices, cluster.PartHealth} {
		if !slices.Contains(rep.Data.Parts, p) {
			t.Errorf("next actions read %s; data lists %v", p, rep.Data.Parts)
		}
	}
	loss := simulate(t, snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0}})
	if !slices.Contains(loss.Data.Parts, cluster.PartConfig) {
		t.Errorf("the simulator reads the stored configuration (mark out); data lists %v", loss.Data.Parts)
	}
}

// TestMovedBytesAreAnEstimate: pg dump pgs_brief has no sizes, so the bytes
// that recovery moves come from the mean placement group of each pool, and the
// result says so. Which groups get their copies back is exact: an estimate of
// their size does not make that approximate.
func TestMovedBytesAreAnEstimate(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	raw, err := json.Marshal(simulate(t, snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0}}).Recovery)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		BytesMove   uint64   `json:"bytes_move"`
		Approximate bool     `json:"approximate"`
		Notes       []string `json:"notes"`
		Sizes       bool     `json:"sizes_approximate"`
		SizesReason string   `json:"sizes_approximate_reason"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.BytesMove == 0 || !rec.Sizes || !strings.Contains(rec.SizesReason, "mean") {
		t.Errorf("the sizes are not marked as an estimate: %s", raw)
	}
	if rec.Approximate || len(rec.Notes) != 0 {
		t.Errorf("an exact recovery is called approximate: %s", raw)
	}
}
