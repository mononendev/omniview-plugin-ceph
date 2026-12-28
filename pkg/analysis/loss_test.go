package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/placement"
)

func simulate(t *testing.T, snap *cluster.Snapshot, req LossRequest) *LossReport {
	t.Helper()
	check, err := CheckPlacement(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := SimulateLoss(context.Background(), snap, check, req)
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

func poolLoss(t *testing.T, r *LossReport, name string) PoolLoss {
	t.Helper()
	i := slices.IndexFunc(r.Pools, func(p PoolLoss) bool { return p.Name == name })
	if i < 0 {
		t.Fatalf("no pool %s in %+v", name, r.Pools)
	}
	return r.Pools[i]
}

func largeSnapshot(t *testing.T) *cluster.Snapshot {
	t.Helper()
	r, err := cephcmdtest.NewLargeRunner(filepath.Join("..", "placement", "testdata", "vectors", "osdmaps"))
	if err != nil {
		t.Fatal(err)
	}
	return snapshotOf(t, r, cephcmdtest.LargeFSID)
}

// TestLossAgreesWithSurvivalForEveryHost: the simulator and the survival report answer the same question for the disks
// of one host, so every count is equal, and the recovery is the one of the capacity report.
func TestLossAgreesWithSurvivalForEveryHost(t *testing.T) {
	snaps := map[string]*cluster.Snapshot{
		"design": snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID),
		"large":  largeSnapshot(t),
	}
	for _, rel := range []string{"reef", "squid", "tentacle"} {
		snaps[rel] = fixtureSnapshot(t, rel)
	}
	for name, snap := range snaps {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			rep, err := Analyze(ctx, snap, Options{})
			if err != nil {
				t.Fatal(err)
			}
			hosts := snap.Hosts
			if len(hosts) > 12 {
				hosts = hosts[:12]
			}
			compared := 0
			check, err := CheckPlacement(ctx, snap)
			if err != nil {
				t.Fatal(err)
			}
			judge := NewPullJudge(snap, check)
			for _, h := range hosts {
				loss := simulate(t, snap, LossRequest{Mode: LossPermanent, Buckets: []string{h.Name}})
				if loss.OSDs != len(h.OSDs) {
					t.Fatalf("host %s: %d OSDs lost, want %d", h.Name, loss.OSDs, len(h.OSDs))
				}
				gone := map[int32]bool{}
				for _, id := range h.OSDs {
					gone[id] = true
				}
				for i, p := range snap.Pools {
					got := loss.Pools[i]
					pr, err := snap.Placement().Protects(ctx, p.ID, placement.GroupByBucketType("host"), placement.ProtectOptions{Mode: placement.PermanentLoss, PGStates: pgStates(snap)})
					if err != nil {
						if got.Err == "" {
							t.Errorf("pool %s: survival refuses (%v), the simulator does not", p.Name, err)
						}
						continue
					}
					var want placement.GroupImpact
					for _, g := range pr.Groups {
						if g.Group == h.Name {
							want = g
						}
					}
					// Survival counts the clean PGs and leaves the others uncertain; the simulator also counts those that the
					// judge of a pull decides.
					engine := map[cephcmd.PGID]bool{}
					for _, u := range pr.Uncertain {
						engine[cephcmd.PGID(u.PG)] = true
					}
					judged := judge.lossCounts(p.ID, gone, true, engine)
					if got.PGsAffected != want.PGs+want.UncertainPGs || got.Uncertain != len(pr.Uncertain)-len(judged.decided) ||
						got.PGsLoseData != len(want.Lost)+len(judged.lost) || got.PGsLoseAvailability != len(want.Unavailable)+len(judged.lost)+len(judged.stops) ||
						got.AlreadyUnavailable != len(pr.AlreadyUnavailable) || got.AlreadyNoData != len(pr.AlreadyNoCopyReachable) {
						t.Errorf("host %s pool %s: simulator %+v, survival %d/%d/%d, judged %+v", h.Name, p.Name, got, want.PGs, len(want.Unavailable), len(want.Lost), judged)
					}
					compared++
					// The row of the survival report for its worst host, which does not judge PGs that are not clean.
					for _, ps := range rep.Survival.Pools {
						if ps.Pool != p.ID || len(judged.decided) > 0 {
							continue
						}
						for _, x := range ps.Protections {
							if x.Name == "host" && x.WorstGroup == h.Name && (x.Verdict != got.Verdict || !slices.Equal(x.Examples, got.Examples)) {
								t.Errorf("host %s pool %s: verdict %s %v, survival %s %v", h.Name, p.Name, got.Verdict, got.Examples, x.Verdict, x.Examples)
							}
						}
					}
					c := rep.Capacity.Pools[slices.IndexFunc(rep.Capacity.Pools, func(c PoolCapacity) bool { return c.Pool == p.ID })]
					if c.LostHost == h.Name && c.Missing == "" && (c.CannotRecover != got.Recovery.PGsShort || !slices.Equal(c.RecoveryBlocked, got.Recovery.BlockedOSDs)) {
						t.Errorf("host %s pool %s: recovery %+v, capacity %+v", h.Name, p.Name, got.Recovery, c)
					}
				}
			}
			if compared == 0 {
				t.Fatal("nothing compared")
			}
		})
	}
}

// TestShelfLossIsAPhysicalGroup: a shelf that several hosts share is known only to the caller.
func TestShelfLossIsAPhysicalGroup(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	shelf := LossGroup{Name: "shelf-1", OSDs: []int32{0, 1, 2, 3, 6, 7, 8, 9}}

	lost := simulate(t, snap, LossRequest{Mode: LossPermanent, Groups: []LossGroup{shelf}})
	hdd, ssd := poolLoss(t, lost, "vm-hdd"), poolLoss(t, lost, "vm-ssd")
	if lost.Verdict != DataLost || hdd.Verdict != DataLost || hdd.PGsLoseData != 64 || hdd.PGsContinue != 0 {
		t.Errorf("hdd pool %+v", hdd)
	}
	if ssd.Verdict != Survives || ssd.PGsAffected != 0 || ssd.PGsContinue != 32 || ssd.Recovery.PGsMove != 0 {
		t.Errorf("ssd pool %+v", ssd)
	}
	if want := (LossTarget{Kind: "group", Name: "shelf-1", OSDs: 8}); len(lost.Targets) != 1 || lost.Targets[0] != want {
		t.Errorf("targets %+v", lost.Targets)
	}
	// What is gone is not rebuilt: nothing moves.
	if hdd.Recovery.PGsMove != 0 || *hdd.Recovery.BytesMove != 0 || hdd.Recovery.PGsShort != 64 {
		t.Errorf("recovery of lost data: %+v", hdd.Recovery)
	}

	// The same shelf without power for a while: I/O stops and no data is lost.
	away := simulate(t, snap, LossRequest{Mode: LossOutage, Groups: []LossGroup{shelf}})
	hdd = poolLoss(t, away, "vm-hdd")
	if away.Verdict != IOStops || hdd.Verdict != IOStops || hdd.PGsLoseData != 64 || hdd.PGsLoseAvailability != 64 {
		t.Errorf("outage %+v", hdd)
	}
	if away.Recovery != nil || hdd.Recovery != nil {
		t.Error("an outage has no recovery")
	}

	// A host that fails takes only its own OSDs, and overlapping targets count once.
	both := simulate(t, snap, LossRequest{Mode: LossOutage, OSDs: []int32{0, 0, 4}, Buckets: []string{"hostA"}})
	if both.OSDs != 6 || len(both.Targets) != 3 {
		t.Errorf("distinct OSDs %d, targets %+v", both.OSDs, both.Targets)
	}
}

// TestRecoveryMovesWhatIsMissing: with three OSDs and two copies, the loss of one leaves one possible place for every
// copy, so the state after recovery is known without the engine.
func TestRecoveryMovesWhatIsMissing(t *testing.T) {
	devs := []dev{{0, "a", "hdd"}, {1, "b", "hdd"}, {2, "c", "hdd"}}
	pools := []map[string]any{{"pool": 1, "pool_name": "p", "type": 1, "size": 2, "min_size": 1, "crush_rule": 0, "pg_num": 32}}
	r := buildCluster(t, devs, pools, designRules()[:1])
	// 32 PGs of 2 copies, 8 GiB each, as buildCluster fills the OSDs of 1 TiB.
	const copyBytes = 8 << 30
	r.Set("df_detail.json", mustJSON(map[string]any{"stats": map[string]any{}, "pools": []any{map[string]any{"name": "p", "id": 1,
		"stats": map[string]any{"stored": 32 * copyBytes, "bytes_used": 64 * copyBytes, "max_avail": 1 << 40, "objects": 1000}}}}))
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	// 32 copies of 8 GiB fill 25% of an OSD of 1 TiB.
	dump["nearfull_ratio"], dump["backfillfull_ratio"], dump["full_ratio"] = 0.2, 0.24, 0.95
	r.Set("osd_dump.json", mustJSON(dump))
	snap := snapshotOf(t, r, designFSID)

	onLost := 0
	pgs, _ := snap.PGBriefs()
	for _, pg := range pgs {
		if slices.Contains(pg.Acting, 0) {
			onLost++
		}
	}
	rep := simulate(t, snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0}})
	p := rep.Pools[0]
	if p.Verdict != Survives || p.PGsContinue != 32 || p.PGsAffected != onLost || p.Recovery.PGsMove != onLost || p.Recovery.PGsShort != 0 {
		t.Fatalf("pool %+v recovery %+v, %d PGs on osd.0", p, p.Recovery, onLost)
	}
	if want := uint64(onLost) * copyBytes; *p.Recovery.BytesMove != want || *rep.Recovery.BytesMove != want {
		t.Errorf("bytes %d, want %d", *p.Recovery.BytesMove, want)
	}
	if len(rep.Recovery.OSDs) != 2 || rep.Recovery.BackfillFull != 2 || rep.Recovery.NearFull != 0 || !slices.Equal(p.Recovery.BlockedOSDs, []int32{1, 2}) {
		t.Fatalf("recovery %+v blocked %v", rep.Recovery, p.Recovery.BlockedOSDs)
	}
	for _, f := range rep.Recovery.OSDs {
		if f.After < 24.9 || f.After > 25.1 || f.Level != FindingBackfillFull {
			t.Errorf("osd.%d after recovery %+v, want 25%%", f.OSD, f)
		}
	}

	// Without two of three OSDs every PG has one place left.
	short := simulate(t, snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0, 1}}).Pools[0]
	if short.Recovery.PGsShort != 32 || short.PGsLoseData == 0 || short.PGsLoseData+short.PGsContinue != 32 {
		t.Errorf("two OSDs lost: %+v %+v", short, short.Recovery)
	}
}

// TestLossWithoutUsage: what was not read is absent, never zero.
func TestLossWithoutUsage(t *testing.T) {
	r := buildCluster(t, designCase(), designPools(), designRules())
	r.Set("osd_df_tree.json", []byte("{"))
	r.Set("df_detail.json", []byte("{"))
	rep := simulate(t, snapshotOf(t, r, designFSID), LossRequest{Mode: LossPermanent, OSDs: []int32{0}})
	if rep.Recovery.Missing == "" || rep.Recovery.BytesMove != nil || poolLoss(t, rep, "vm-hdd").Recovery.BytesMove != nil {
		t.Errorf("recovery %+v", rep.Recovery)
	}
	if rep.Recovery.PGsMove == 0 {
		t.Error("the PGs that move are known without the usage")
	}
}

// TestLossWithTheUsageOfSomeOSDs: an OSD that does not report its use may be full, so an estimate that leaves it out is
// approximate and says why. An OSD that is down gets no data and needs no word.
func TestLossWithTheUsageOfSomeOSDs(t *testing.T) {
	const why = "do not report their use"
	unread := func(change func(*cluster.OSD)) *LossRecovery {
		snap := *snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
		snap.OSDs = slices.Clone(snap.OSDs)
		change(&snap.OSDs[len(snap.OSDs)-1])
		return simulate(t, &snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0}}).Recovery
	}
	if rec := unread(func(*cluster.OSD) {}); strings.Contains(strings.Join(rec.Notes, " "), why) {
		t.Fatalf("every OSD reports its use: %v", rec.Notes)
	}
	if rec := unread(func(o *cluster.OSD) { o.KB, o.KBUsed = nil, nil }); !rec.Approximate || !strings.Contains(strings.Join(rec.Notes, " "), why) {
		t.Errorf("an OSD without its use is left out in silence: %+v", rec)
	}
	if rec := unread(func(o *cluster.OSD) { o.KB, o.KBUsed, o.Up = nil, nil, false }); strings.Contains(strings.Join(rec.Notes, " "), why) {
		t.Errorf("an OSD that is down gets no data: %v", rec.Notes)
	}
}

// TestChunksOfAnErasureCodedPoolArePositions: a chunk is not a copy; it is rebuilt when its position changes OSD.
func TestChunksArePositions(t *testing.T) {
	if !holds([]int32{3, 1}, 0, 1, false) || holds([]int32{3, 1}, 0, 1, true) || !holds([]int32{3, 1}, 1, 1, true) || holds([]int32{3}, 1, 3, true) {
		t.Error("holds")
	}
}

func TestLossRequestErrors(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	for name, c := range map[string]struct {
		req     LossRequest
		field   string
		missing bool
	}{
		"no mode":        {LossRequest{OSDs: []int32{1}}, "mode", false},
		"nothing":        {LossRequest{Mode: LossOutage}, "osds", false},
		"empty group":    {LossRequest{Mode: LossOutage, Groups: []LossGroup{{Name: "s"}}}, "osds", false},
		"unknown osd":    {LossRequest{Mode: LossOutage, OSDs: []int32{99}}, "osds", true},
		"negative osd":   {LossRequest{Mode: LossOutage, OSDs: []int32{-1}}, "osds", true},
		"unknown bucket": {LossRequest{Mode: LossOutage, Buckets: []string{"nope"}}, "buckets", true},
		"shadow bucket":  {LossRequest{Mode: LossOutage, Buckets: []string{"hostA~ssd"}}, "buckets", true},
		"unknown member": {LossRequest{Mode: LossOutage, Groups: []LossGroup{{Name: "s", OSDs: []int32{0, 77}}}}, "groups", true},
		"many osds":      {LossRequest{Mode: LossOutage, OSDs: make([]int32, MaxLossOSDs+1)}, "osds", false},
		"many buckets":   {LossRequest{Mode: LossOutage, Buckets: make([]string, MaxLossBuckets+1)}, "buckets", false},
		"many groups":    {LossRequest{Mode: LossOutage, Groups: make([]LossGroup, MaxLossGroups+1)}, "groups", false},
	} {
		_, err := SimulateLoss(context.Background(), snap, nil, c.req)
		var input *LossInputError
		if !errors.As(err, &input) || input.Field != c.field || input.Missing != c.missing {
			t.Errorf("%s: %v", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SimulateLoss(ctx, snap, nil, LossRequest{Mode: LossPermanent, OSDs: []int32{0}}); !errors.Is(err, context.Canceled) {
		t.Errorf("a call that ended: %v", err)
	}
}

func TestLocatePGGivesTheObjectsPG(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	ctx := context.Background()
	object, err := LocateObject(ctx, snap, nil, "vm-hdd", "", "x")
	if err != nil {
		t.Fatal(err)
	}
	pg, err := LocatePG(ctx, snap, nil, object.PG)
	if err != nil {
		t.Fatal(err)
	}
	if string(mustJSON(pg)) != string(mustJSON(object)) || len(pg.Crush) != 2 {
		t.Errorf("pg %+v, object %+v", pg, object)
	}
	for _, id := range []string{"1.40", "9.0", "x", "", "1.zz"} {
		if _, err := LocatePG(ctx, snap, nil, id); !errors.Is(err, ErrNoPG) {
			t.Errorf("%q: %v", id, err)
		}
	}
}

func TestPlacePoolCountsTheClustersPGs(t *testing.T) {
	r := buildCluster(t, designCase(), designPools(), designRules())
	snap := snapshotOf(t, r, designFSID)
	reported, err := PlacePool(context.Background(), snap, nil, "vm-ssd", -1)
	if err != nil {
		t.Fatal(err)
	}
	if reported.Source != "cluster" || reported.PGs != 32 || len(reported.OSDs) != 2 {
		t.Fatalf("%+v", reported)
	}
	primaries := 0
	for _, o := range reported.OSDs {
		primaries += o.Primary
		if o.PGs != 32 {
			t.Errorf("osd.%d holds %d of 32 PGs", o.OSD, o.PGs)
		}
	}
	if primaries != 32 {
		t.Errorf("%d primaries", primaries)
	}
	r.Set("pg_dump_pgs_brief.json", []byte("{"))
	computed, err := PlacePool(context.Background(), snapshotOf(t, r, designFSID), nil, "vm-ssd", -1)
	if err != nil || computed.Source != "computed" || !slices.Equal(computed.OSDs, reported.OSDs) {
		t.Errorf("without PG data: %+v %v", computed, err)
	}
}

func TestStoredConfigOfAnOSD(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	copied := *snap
	copied.Config = []cluster.ConfigOption{
		{Section: "global", Name: "a"},
		{Section: "osd", Name: "a"},
		{Section: "osd", Name: "a", Mask: "class:ssd"},
		{Section: "osd", Name: "b", Mask: "host:hostB"},
		{Section: "osd", Name: "c", Mask: "class:ssd"},
		{Section: "osd", Name: "c", Mask: "host:hostA"},
		{Section: "osd.4", Name: "d"},
		{Section: "osd.40", Name: "d"},
		{Section: "mon", Name: "e"},
		{Section: "osd", Name: "f", Mask: "rack:r1"},
	}
	ex, err := ExplainOSD(context.Background(), &copied, nil, 4) // ssd on hostA
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		name, section, mask string
		overridden, unclear bool
	}
	var got []row
	for _, o := range ex.Config.Options {
		got = append(got, row{o.Name, o.Section, o.Mask, o.Overridden, o.Unclear})
	}
	want := []row{
		{"a", "osd", "class:ssd", false, false}, {"a", "osd", "", true, false}, {"a", "global", "", true, false},
		{"c", "osd", "class:ssd", false, true}, {"c", "osd", "host:hostA", false, true},
		{"d", "osd.4", "", false, false},
	}
	if !slices.Equal(got, want) {
		t.Errorf("options\n%v\nwant\n%v", got, want)
	}
}

func TestWhyAnOSDIsDown(t *testing.T) {
	snap := fixtureSnapshot(t, "squid")
	ex, err := ExplainOSD(context.Background(), snap, nil, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(ex.Why) == 0 || ex.Why[0].Code != "down" || !slices.Contains(ex.Why[0].Evidence, "noout is set: it is not marked out, so its data is not rebuilt on other OSDs") {
		t.Errorf("why %+v", ex.Why)
	}
	healthy, err := ExplainOSD(context.Background(), snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID), nil, 0)
	if err != nil || len(healthy.Why) != 0 {
		t.Errorf("a healthy OSD has no reasons: %+v %v", healthy.Why, err)
	}
}

// TestLossScale bounds a simulation on 1,000 OSDs and 32,768 PGs.
func TestLossScale(t *testing.T) {
	if testing.Short() {
		t.Skip("scale test")
	}
	snap := largeSnapshot(t)
	rep := simulate(t, snap, LossRequest{Mode: LossPermanent, Buckets: []string{snap.Hosts[0].Name, snap.Hosts[1].Name, snap.Hosts[2].Name}})
	if raw := mustJSON(rep); len(raw) > 128<<10 {
		t.Errorf("answer of %d bytes", len(raw))
	}
	if rep.Recovery.PGsMove == 0 || rep.Pools[0].PGs != 32768 {
		t.Errorf("%+v", rep.Recovery)
	}
}

// TestUncertainIsNeverSafe: a pool with a PG that is not clean, or whose state was not read, is never told to survive.
func TestUncertainIsNeverSafe(t *testing.T) {
	ctx := context.Background()
	r, err := cephcmdtest.NewRunner(filepath.Join("..", "cephcmd", "testdata", "fixtures", "squid"))
	if err != nil {
		t.Fatal(err)
	}
	r.Set("pg_dump_pgs_brief.json", []byte("{"))
	for name, tc := range map[string]struct {
		snap    *cluster.Snapshot
		unknown bool
	}{
		"degraded":   {fixtureSnapshot(t, "squid"), false},
		"not a read": {snapshotOf(t, r, fixtureFSID), true},
	} {
		rep, err := Survival(ctx, tc.snap, Options{})
		if err != nil {
			t.Fatal(err)
		}
		vague := 0
		for _, p := range rep.Pools {
			for _, pr := range p.Protections {
				if pr.Err != "" {
					continue
				}
				if pr.Uncertain > 0 {
					vague++
				}
				if pr.Uncertain > 0 && (pr.Verdict == Survives || pr.UncertainReason == "") {
					t.Errorf("%s: pool %s, level %s: %+v", name, p.Name, pr.Name, pr)
				}
				if tc.unknown && (pr.Uncertain != pr.PGs || pr.Verdict != Uncertain) {
					t.Errorf("%s: pool %s, level %s: %+v", name, p.Name, pr.Name, pr)
				}
			}
		}
		if vague == 0 {
			t.Errorf("%s: no pool is uncertain", name)
		}
		for _, mode := range []LossMode{LossOutage, LossPermanent} {
			loss := simulate(t, tc.snap, LossRequest{Mode: mode, OSDs: []int32{0}})
			for _, p := range loss.Pools {
				if p.Err == "" && p.Uncertain > 0 && (p.Verdict == Survives || p.PGsContinue > p.PGs-p.Uncertain) {
					t.Errorf("%s: %s of osd.0: %+v", name, mode, p)
				}
			}
			if loss.Verdict == Survives {
				t.Errorf("%s: %s of osd.0 is told to be safe", name, mode)
			}
			if mode == LossPermanent && (!loss.Recovery.Approximate || len(loss.Recovery.Notes) == 0) {
				t.Errorf("%s: recovery %+v", name, loss.Recovery)
			}
		}
	}
}

// TestPoolPlacementPages: a pool on more OSDs than one answer holds is given
// in pages, with the total and where the next page starts.
func TestPoolPlacementPages(t *testing.T) {
	saved := maxPoolPlacementOSDs
	maxPoolPlacementOSDs = 3
	defer func() { maxPoolPlacementOSDs = saved }()
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	var all []OSDShare
	after := int32(-1)
	for range 10 {
		page, err := PlacePool(context.Background(), snap, nil, "vm-hdd", after)
		if err != nil {
			t.Fatal(err)
		}
		if page.TotalOSDs != 8 || len(page.OSDs) > 3 {
			t.Fatalf("page %+v", page)
		}
		all = append(all, page.OSDs...)
		if page.NextAfter == nil {
			if page.Truncated {
				t.Fatal("last page truncated")
			}
			break
		}
		if !page.Truncated {
			t.Fatal("a page with a next page is not marked truncated")
		}
		after = *page.NextAfter
	}
	if len(all) != 8 || all[0].OSD != 0 || all[7].OSD != 9 {
		t.Fatalf("pages %+v", all)
	}
}

// TestRefusedPoolIsNeverSafe: a pool that the engine refuses ranks at least
// as uncertain, in the simulator and in the survival report.
func TestRefusedPoolIsNeverSafe(t *testing.T) {
	pools := append(designPools(), map[string]any{"pool": 3, "pool_name": "ec", "type": 3, "size": 6, "min_size": 4, "crush_rule": 0,
		"pg_num": 8, "erasure_code_profile": "missing"})
	snap := snapshotOf(t, buildCluster(t, designCase(), pools, designRules()), designFSID)
	for _, mode := range []LossMode{LossOutage, LossPermanent} {
		loss := simulate(t, snap, LossRequest{Mode: mode, OSDs: []int32{0}})
		ec := poolLoss(t, loss, "ec")
		if ec.Err == "" || ec.Verdict != Uncertain {
			t.Errorf("%s: refused pool %+v", mode, ec)
		}
		if verdictRank[loss.Verdict] < verdictRank[Uncertain] {
			t.Errorf("%s: report verdict %s with a refused pool", mode, loss.Verdict)
		}
	}
	rep, err := Survival(context.Background(), snap, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rep.Pools {
		if p.Name != "ec" {
			continue
		}
		if len(p.Protections) == 0 {
			t.Fatalf("refused pool has no levels: %+v", p)
		}
		for _, pr := range p.Protections {
			if pr.Err == "" || pr.Verdict != Uncertain {
				t.Errorf("level %s of a refused pool: %+v", pr.Name, pr)
			}
		}
	}
}

// TestUncertainPGsThatLoseEverything: PGs that are not known clean count as able to lose their data when the pull
// verdict of the same OSDs says "may be the last copy": every acting member lost, or (without pg ls) exactly k left,
// one of which may still be recovering.
func TestUncertainPGsThatLoseEverything(t *testing.T) {
	r := buildCluster(t, designCase(), designPools(), designRules())
	var brief struct {
		Stats []struct {
			PGID   string  `json:"pgid"`
			Acting []int32 `json:"acting"`
		} `json:"pg_stats"`
	}
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	hostB := map[int32]bool{6: true, 7: true, 8: true, 9: true}
	want, alone := 0, 0
	for _, pg := range brief.Stats {
		if pg.PGID[:2] == "1." && slices.ContainsFunc(pg.Acting, func(o int32) bool { return hostB[o] }) {
			want++
			if !slices.ContainsFunc(pg.Acting, func(o int32) bool { return !hostB[o] }) {
				alone++
			}
		}
	}
	if alone == 0 || alone == want {
		t.Fatalf("the case needs PGs on hostB alone and with one copy elsewhere: %d of %d", alone, want)
	}
	r.Set("pg_dump_pgs_brief.json", bytes.ReplaceAll(r.File("pg_dump_pgs_brief.json"), []byte("active+clean"), []byte("active+recovering")))
	snap := snapshotOf(t, r, designFSID)
	for _, mode := range []LossMode{LossOutage, LossPermanent} {
		hdd := poolLoss(t, simulate(t, snap, LossRequest{Mode: mode, Buckets: []string{"hostB"}}), "vm-hdd")
		// Lost for good, they may lose their data; away for a while, they are uncertain.
		if hdd.Verdict != map[LossMode]Verdict{LossOutage: Uncertain, LossPermanent: MayLoseData}[mode] || hdd.UncertainAllLost != want {
			t.Errorf("%s: %d uncertain PGs lose every acting member, want %d (%+v)", mode, hdd.UncertainAllLost, want, hdd)
		}
	}
}

// TestCephMarksOutByItself: the permanent mode says when Ceph does not mark
// the lost OSDs out by itself, so that nothing is rebuilt until someone does.
func TestCephMarksOutByItself(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	markOut := func(s *cluster.Snapshot, req LossRequest) MarkOut {
		t.Helper()
		req.Mode = LossPermanent
		return simulate(t, s, req).Recovery.MarkOut
	}
	has := func(m MarkOut, words string) bool {
		return slices.ContainsFunc(m.Reasons, func(r string) bool { return strings.Contains(r, words) })
	}
	if m := markOut(snap, LossRequest{OSDs: []int32{0}}); m.In != 1 || m.Automatic != 1 || len(m.Reasons) != 0 || len(m.Assumed) == 0 {
		t.Errorf("one OSD: %+v", m)
	}
	// Two hosts: the loss of one leaves fewer than 75 % in after three marks.
	if m := markOut(snap, LossRequest{Buckets: []string{"hostB"}}); m.In != 4 || m.Automatic != 3 || !has(m, "mon_osd_min_in_ratio") {
		t.Errorf("one host of two: %+v", m)
	}
	noout := *snap
	noout.Flags = []string{"noout"}
	if m := markOut(&noout, LossRequest{OSDs: []int32{0}}); m.Automatic != 0 || !has(m, "noout") {
		t.Errorf("noout: %+v", m)
	}
	one := *snap
	one.OSDs = slices.Clone(snap.OSDs)
	one.OSDs[0].NoOut = true
	if m := markOut(&one, LossRequest{OSDs: []int32{0, 1}}); m.Automatic != 1 || !has(m, "osd.0") {
		t.Errorf("noout on osd.0: %+v", m)
	}
	// With the configuration shown, its values count.
	configured := func(name, value string) *cluster.Snapshot {
		c := *snap
		c.Sensitive = true
		c.Parts = maps.Clone(snap.Parts)
		c.Parts[cluster.PartConfig] = cluster.Status{State: cluster.StateOK, DataAt: snap.Time}
		c.Config = []cluster.ConfigOption{{Section: "mon", Name: name, Value: value}}
		return &c
	}
	if m := markOut(configured("mon_osd_min_in_ratio", "0.3"), LossRequest{Buckets: []string{"hostB"}}); m.Automatic != 4 || len(m.Reasons) != 0 || len(m.Assumed) != 0 {
		t.Errorf("ratio 0.3: %+v", m)
	}
	if m := markOut(configured("mon_osd_down_out_subtree_limit", "host"), LossRequest{Buckets: []string{"hostB"}}); m.Automatic != 0 || !has(m, "hostB") {
		t.Errorf("subtree limit host: %+v", m)
	}
	if m := markOut(configured("mon_osd_down_out_subtree_limit", "host"), LossRequest{OSDs: []int32{6}}); m.Automatic != 1 {
		t.Errorf("one OSD of a host: %+v", m)
	}
	if m := markOut(configured("mon_osd_down_out_interval", "0"), LossRequest{OSDs: []int32{0}}); m.Automatic != 0 || !has(m, "mon_osd_down_out_interval") {
		t.Errorf("interval 0: %+v", m)
	}
}

// TestMarkOutOptionValues: values in the forms Ceph stores are read; one that
// cannot be read takes the default and says so with the stored text.
func TestMarkOutOptionValues(t *testing.T) {
	snap := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	with := func(name, value string) *cluster.Snapshot {
		c := *snap
		c.Sensitive = true
		c.Parts = maps.Clone(snap.Parts)
		c.Parts[cluster.PartConfig] = cluster.Status{State: cluster.StateOK, DataAt: snap.Time}
		c.Config = []cluster.ConfigOption{{Section: "global", Name: name, Value: value}}
		return &c
	}
	for _, tc := range []struct {
		name, value string
		osds        []int32
		automatic   int
		assumed     string
	}{
		{"mon_osd_down_out_interval", "1K", []int32{0}, 1, ""},
		{"mon_osd_down_out_interval", "0", []int32{0}, 0, ""},
		{"mon_osd_down_out_interval", "10m", []int32{0}, 1, `"10m"`},
		{"mon_osd_min_in_ratio", "7.5e-1", []int32{6, 7, 8, 9}, 3, ""},
		{"mon_osd_min_in_ratio", "75%", []int32{6, 7, 8, 9}, 3, `"75%"`},
		{"mon_osd_min_in_ratio", "nan", []int32{6, 7, 8, 9}, 3, `"nan"`},
	} {
		m := simulate(t, with(tc.name, tc.value), LossRequest{Mode: LossPermanent, OSDs: tc.osds}).Recovery.MarkOut
		named := slices.ContainsFunc(m.Assumed, func(a string) bool { return strings.Contains(a, tc.name) })
		quoted := tc.assumed != "" && slices.ContainsFunc(m.Assumed, func(a string) bool { return strings.Contains(a, tc.assumed) })
		if m.Automatic != tc.automatic || named != (tc.assumed != "") || (tc.assumed != "" && !quoted) {
			t.Errorf("%s = %s: %+v", tc.name, tc.value, m)
		}
	}
}

// TestMarkOutCountsDownOSDs: OSDs that are down already and still in are
// marked out first and use up the ratio.
func TestMarkOutCountsDownOSDs(t *testing.T) {
	snap := *snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	snap.OSDs = slices.Clone(snap.OSDs)
	snap.OSDs[0].Up, snap.OSDs[1].Up = false, false // down, in
	// 10 OSDs: osd.0 and osd.1 go out first (10/10, 9/10), then osd.6 (8/10); 7/10 < 0.75 stops osd.7.
	m := simulate(t, &snap, LossRequest{Mode: LossPermanent, OSDs: []int32{6, 7}}).Recovery.MarkOut
	if m.In != 2 || m.Automatic != 1 || !slices.ContainsFunc(m.Reasons, func(r string) bool { return strings.Contains(r, "osd.7") }) {
		t.Errorf("%+v", m)
	}
}

const noOSD = 2147483647

// TestErasureCodingLosesDataBelowKChunks: a PG of erasure coding that is not clean loses its data when fewer than k
// chunks are left, not only when every acting member is gone.
func TestErasureCodingLosesDataBelowKChunks(t *testing.T) {
	var devs []dev
	for i := range 8 {
		devs = append(devs, dev{i, "hostA", "hdd"})
	}
	rules := []map[string]any{{"rule_id": 0, "rule_name": "ec_osd", "type": 3, "steps": []map[string]any{
		{"op": "set_chooseleaf_tries", "num": 5}, {"op": "set_choose_tries", "num": 100},
		{"op": "take", "item_name": "default~hdd"}, {"op": "choose_indep", "num": 0, "type": "osd"}, {"op": "emit"}}}}
	pools := []map[string]any{{"pool": 1, "pool_name": "ec22", "type": 3, "size": 4, "min_size": 2, "crush_rule": 0, "pg_num": 32, "erasure_code_profile": "ec22"}}
	r := buildCluster(t, devs, pools, rules)
	var dump map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	dump["erasure_code_profiles"] = map[string]any{"ec22": map[string]any{"k": "2", "m": "2", "plugin": "jerasure", "technique": "reed_sol_van", "crush-failure-domain": "osd"}}
	r.Set("osd_dump.json", mustJSON(dump))
	// Every PG has lost its last two chunks: two are left, k = 2.
	var brief map[string]any
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, raw := range brief["pg_stats"].([]any) {
		pg := raw.(map[string]any)
		acting := pg["acting"].([]any)
		acting[2], acting[3] = float64(noOSD), float64(noOSD)
		pg["state"] = "active+undersized+degraded"
		if acting[0].(float64) == 0 || acting[1].(float64) == 0 {
			want++
		}
	}
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	if want == 0 {
		t.Fatal("no PG keeps a chunk on osd.0")
	}
	snap := snapshotOf(t, r, designFSID)
	ec := poolLoss(t, simulate(t, snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0}}), "ec22")
	if ec.UncertainAllLost != want {
		t.Fatalf("%d PGs keep fewer than k chunks, want %d (%+v)", ec.UncertainAllLost, want, ec)
	}
	// With pg ls, Ceph locates each chunk on the two members left: the loss is proven, data is lost (PullRunner F3).
	var rows []any
	for _, raw := range brief["pg_stats"].([]any) {
		pg := raw.(map[string]any)
		var shards []string
		for i, o := range pg["acting"].([]any) {
			if o.(float64) != noOSD {
				shards = append(shards, fmt.Sprintf("%d(%d)", int(o.(float64)), i))
			}
		}
		rows = append(rows, map[string]any{"pgid": pg["pgid"], "state": pg["state"], "up": pg["up"], "up_primary": pg["up_primary"], "acting": pg["acting"],
			"acting_primary": pg["acting_primary"], "stats_invalid": false, "stat_sum": map[string]any{"num_objects": 3, "num_objects_unfound": 0},
			"avail_no_missing": shards, "object_location_counts": []any{map[string]any{"shards": strings.Join(shards, ","), "objects": 3}}})
	}
	r.Set("pg_ls.json", mustJSON(map[string]any{"pg_ready": true, "pg_stats": rows}))
	snap = snapshotOf(t, r, designFSID)
	for _, mode := range []LossMode{LossPermanent, LossOutage} {
		rep := simulate(t, snap, LossRequest{Mode: mode, OSDs: []int32{0}})
		ec = poolLoss(t, rep, "ec22")
		wantVerdict := map[LossMode]Verdict{LossPermanent: DataLost, LossOutage: IOStops}[mode]
		if ec.PGsLoseData != want || ec.UncertainAllLost != 0 || ec.Verdict != wantVerdict || !slices.Contains(rep.Data.Parts, cluster.PartPGDetails) {
			t.Fatalf("%s with pg ls: %+v", mode, ec)
		}
	}
}
