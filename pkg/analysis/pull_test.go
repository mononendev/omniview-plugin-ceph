package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
)

func judge(t *testing.T, r *cephcmdtest.Runner, osds []int32, complete bool) Pull {
	t.Helper()
	snap := snapshotOf(t, r, designFSID)
	check, err := CheckPlacement(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}
	return NewPullJudge(snap, check).Judge(context.Background(), osds, complete)
}

// What pulling a drive does to the data: the two OSDs of a size-2 pool on one drive (a shared DB drive) hold its last
// copies; one OSD of a clean cluster holds one copy of many PGs; a drive no OSD uses holds nothing.
func TestAPullSaysWhatItDoesToTheData(t *testing.T) {
	t.Parallel()
	clean := buildCluster(t, designCase(), designPools(), designRules())
	if p := judge(t, clean, []int32{4, 5}, true); p.Verdict != PullLastCopy || p.PGs != 32 {
		t.Fatalf("both copies of vm-ssd: %+v", p)
	}
	if p := judge(t, clean, []int32{0}, true); p.Verdict != PullInUse || p.PGs == 0 {
		t.Fatalf("one copy: %+v", p)
	}
	if p := judge(t, clean, nil, true); p.Verdict != PullElsewhere {
		t.Fatalf("no OSD: %+v", p)
	}
	// An unknown set of OSDs on a clean cluster: not known.
	if p := judge(t, clean, nil, false); p.Verdict != PullUnknown || p.Reason == "" {
		t.Fatalf("unknown OSDs: %+v", p)
	}
}

// Copies that are missing or PGs that are not active make the verdict "wait" or "may be the last copy", never safe.
func TestAPullOfADegradedClusterIsNeverSafe(t *testing.T) {
	t.Parallel()
	// Size 2: a recovering PG keeps one copy without osd.0, which may be the one still recovering.
	for state, want := range map[string]PullVerdict{"active+recovering+degraded": PullMaybeLast, "active+undersized+degraded": PullMissing, "down": PullMaybeLast, "incomplete": PullMaybeLast} {
		r := buildCluster(t, designCase(), designPools(), designRules())
		r.Set("pg_dump_pgs_brief.json", bytes.ReplaceAll(r.File("pg_dump_pgs_brief.json"), []byte("active+clean"), []byte(state)))
		if p := judge(t, r, []int32{0}, true); p.Verdict != want || p.Reason == "" {
			t.Errorf("%s: %+v", state, p)
		}
		// Not knowing which OSDs use a drive is "may be the last copy" when PGs are not active, and never good news.
		active := strings.HasPrefix(state, "active")
		if p := judge(t, r, nil, false); !active && p.Verdict != PullMaybeLast || active && p.Verdict != PullUnknown || !p.Partial {
			t.Errorf("%s, unknown OSDs: %+v", state, p)
		}
	}
	// Without PG data nothing is known.
	r := buildCluster(t, designCase(), designPools(), designRules())
	r.Set("pg_dump_pgs_brief.json", []byte("{"))
	if p := judge(t, r, []int32{0}, true); p.Verdict != PullUnknown || !strings.Contains(p.Reason, "placement groups") {
		t.Errorf("without PGs: %+v", p)
	}
}

// pgGroup is how Ceph's documentation (pg-states, placement group concepts, peering) reads a PG state for a pull:
// what the members of the reported acting set are known to hold.
type pgGroup int

const (
	gClean      pgGroup = iota // active+clean: every acting member holds a complete copy
	gComplete                  // not clean, but the acting members hold complete copies: a member is missing (undersized) or data moves to up members (backfill, remapped)
	gRecovering                // log recovery is pending: some acting members miss objects, which ones is not known
	gDiffering                 // a scrub found copies that differ: recovery does not fix it, a repair does
	gUnfound                   // objects that no queried OSD holds
	gInactive                  // no I/O: down, incomplete, peering, activating, peered
	gUnreported                // stale or unknown: the acting set shown is not current
	gUnlisted                  // a token the documentation does not list: nothing is assumed
)

// pullTable are the states of the truth table with their group by the documentation. A backfill with acting equal to
// up is gRecovering: the backfill target is then an acting member.
var pullTable = map[string]pgGroup{
	"active+clean":                                         gClean,
	"active+clean+scrubbing+deep":                          gClean,
	"active+clean+snaptrim":                                gClean,
	"active+clean+snaptrim_wait":                           gClean,
	"active+clean+snaptrim_error":                          gClean,
	"active+clean+laggy":                                   gClean,
	"active+clean+wait":                                    gClean,
	"active+clean+premerge":                                gClean,
	"active+clean+frobnicated":                             gUnlisted,
	"active+recovering+degraded+zapped":                    gUnlisted,
	"active+remapped+backfilling+forced_backfill":          gComplete,
	"active+undersized+degraded":                           gComplete,
	"active+undersized":                                    gComplete,
	"active+clean+remapped":                                gComplete,
	"active+remapped+backfilling":                          gComplete,
	"active+remapped+backfill_wait":                        gComplete,
	"active+remapped+backfill_toofull":                     gComplete,
	"active+undersized+degraded+remapped+backfilling":      gComplete,
	"active+recovering+degraded":                           gRecovering,
	"active+recovery_wait+degraded":                        gRecovering,
	"active+recovery_toofull+degraded":                     gRecovering,
	"active+recovering+forced_recovery+degraded":           gRecovering,
	"active+degraded":                                      gRecovering,
	"active+recovery_wait+undersized+degraded":             gRecovering,
	"active+clean+inconsistent":                            gDiffering,
	"active+clean+scrubbing+deep+inconsistent+repair":      gDiffering,
	"active+clean+inconsistent+failed_repair":              gDiffering,
	"active+recovery_unfound+degraded":                     gUnfound,
	"active+backfill_unfound+undersized+degraded+remapped": gUnfound,
	"down":                       gInactive,
	"down+remapped":              gInactive,
	"incomplete":                 gInactive,
	"peering":                    gInactive,
	"remapped+peering":           gInactive,
	"activating+undersized":      gInactive,
	"undersized+degraded+peered": gInactive,
	"stale+active+clean":         gUnreported,
	"unknown":                    gUnreported,
}

// The truth table (Ceph's documentation, not the code): every replicated pool up to size 4, erasure coding 2+2 and
// 4+2, every min_size, the states of pullTable, every number of copies (chunks) on the drive and elsewhere, and up sets
// that differ from the acting set. Each row type says why in tableWhy.
func TestPullTruthTable(t *testing.T) {
	t.Parallel()
	type pool struct {
		erasure          bool
		size, k, minSize int
	}
	var pools []pool
	for size := 1; size <= 4; size++ {
		for minSize := 1; minSize <= size; minSize++ {
			pools = append(pools, pool{false, size, 1, minSize})
		}
	}
	for minSize := 2; minSize <= 4; minSize++ {
		pools = append(pools, pool{true, 4, 2, minSize})
	}
	for minSize := 4; minSize <= 6; minSize++ {
		pools = append(pools, pool{true, 6, 4, minSize})
	}
	// The layouts of the up set: equal to acting; a backfill target on the drive in a hole of acting (the drive only in
	// up); an old member on the drive that acting keeps while up names another OSD (pg_temp).
	const (
		upSame = iota
		upTargetOnDrive
		upOldOnDrive
	)
	backfill := func(state string) bool {
		return strings.Contains(state, "backfilling") || strings.Contains(state, "backfill_wait") || strings.Contains(state, "backfill_toofull")
	}
	// model is the verdict by the table as the reviewer judged it, and the row that gives it.
	model := func(p pool, g pgGroup, onDrive, kept int, inUp bool) (PullVerdict, string) {
		switch {
		case onDrive == 0 && !inUp && g == gUnreported:
			return PullUnknown, "R4b a PG without a current state may have a copy on the drive"
		case onDrive == 0 && !inUp:
			return PullElsewhere, "R0 no copy on the drive"
		case onDrive == 0 && (g == gUnreported || g == gInactive):
			return PullMaybeLast, "R13 not active: an up member may hold what peering needs"
		case onDrive == 0 && g == gUnlisted:
			return PullUnknown, "R17 a state token that is not listed"
		case onDrive == 0:
			return PullMissing, "R13 the drive is only a backfill target: data moves to it"
		case g == gUnreported:
			return PullMaybeLast, "R4 the state is not current"
		case kept < p.k && (g == gInactive || g == gUnlisted):
			return PullMaybeLast, "R5b not active or not understood: the shown set is not the full story"
		case kept < p.k:
			return PullLastCopy, "R1/R5 too few copies or chunks to read the data"
		case g == gUnlisted:
			return PullUnknown, "R17 a state token that is not listed"
		case g == gInactive:
			return PullMaybeLast, "R6 not active: it may hold what they need"
		case g == gUnfound:
			return PullMaybeLast, "R7 objects are unfound"
		case g == gDiffering:
			return PullMaybeLast, "R8 copies differ: this one may be the good one"
		case g == gRecovering && kept == p.k:
			return PullMaybeLast, "R9a recovery is not done and exactly k are left: one may be the member still recovering"
		case kept < p.minSize:
			return PullStopsIO, "R2/R11 below min_size: I/O stops"
		case g == gRecovering:
			return PullMissing, "R9b recovery is not done: wait"
		case g == gComplete:
			return PullMissing, "R12 copies are missing or data moves: wait"
		}
		return PullInUse, "R3 clean, keeps another copy and min_size"
	}
	cases := 0
	rows := map[string]bool{}
	for _, p := range pools {
		for state, group := range pullTable {
			for layout := upSame; layout <= upOldOnDrive; layout++ {
				for onDrive := 0; onDrive <= p.size; onDrive++ {
					for elsewhere := 0; onDrive+elsewhere <= p.size; elsewhere++ {
						holes := p.size - onDrive - elsewhere
						switch {
						case group == gClean && (holes > 0 || layout != upSame):
							continue // a clean PG has every copy, and acting is up
						case layout == upTargetOnDrive && (onDrive > 0 || holes == 0):
							continue
						case layout == upOldOnDrive && onDrive == 0:
							continue
						}
						g := group
						if g == gComplete && backfill(state) && layout == upSame {
							g = gRecovering
						}
						j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: {erasure: p.erasure, k: p.k, minSize: p.minSize, known: true}},
							read: true, byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
						var acting, drive []int32
						for i := range p.size {
							switch {
							case i < onDrive:
								acting = append(acting, int32(100+i))
							case i < onDrive+elsewhere:
								acting = append(acting, int32(200+i))
							case p.erasure:
								acting = append(acting, cephcmd.NoOSD)
							}
						}
						up := slices.Clone(acting)
						switch layout {
						case upTargetOnDrive:
							if p.erasure {
								up[p.size-1] = 100
							} else {
								up = append(up, 100)
							}
						case upOldOnDrive:
							up[0] = 300
						}
						for i := range p.size {
							id := int32(100 + i)
							drive = append(drive, id)
							j.osds[id] = &cluster.OSD{ID: id, Exists: true, Up: true, In: true}
						}
						j.add(pullPG{id: cephcmd.PGID{Pool: 1, PS: 10}, pool: 1, state: state, acting: acting, up: up})
						want, row := model(p, g, onDrive, elsewhere, layout == upTargetOnDrive)
						rows[row] = true
						got := j.Judge(context.Background(), drive, true)
						if got.Verdict != want || got.Reason == "" || got.Partial {
							t.Errorf("%+v %s, up layout %d, %d on the drive, %d elsewhere: %s (%s), want %s by %s", p, state, layout, onDrive, elsewhere, got.Verdict, got.Reason, want, row)
						}
						if wantRepair := g == gDiffering && want == PullMaybeLast; wantRepair != slices.Equal(got.Repair, []string{"ceph pg repair 1.a"}) {
							t.Errorf("%+v %s, %d on the drive, %d elsewhere: repair %q", p, state, onDrive, elsewhere, got.Repair)
						}
						// The same drive when other OSDs may also be on it: never a good word, always partial; a PG that
						// is not active and has no copy on the known OSDs may need one of the others (R15).
						wantPart := want
						switch {
						case onDrive == 0 && layout != upTargetOnDrive && (g == gUnreported || g == gInactive || g == gUnfound):
							wantPart = PullMaybeLast
						case want == PullInUse || want == PullElsewhere:
							wantPart = PullUnknown
						}
						if part := j.Judge(context.Background(), drive, false); !part.Partial || part.Verdict != wantPart || part.Reason == "" {
							t.Errorf("%+v %s, %d on the drive, %d elsewhere, other OSDs may be on it: %s (%s), want %s", p, state, onDrive, elsewhere, part.Verdict, part.Reason, wantPart)
						}
						// Data that is not current: a last copy is only maybe one, I/O that stops is told with the
						// age, and everything better is not known.
						wantStale := PullUnknown
						switch want {
						case PullLastCopy, PullMaybeLast:
							wantStale = PullMaybeLast
						case PullStopsIO:
							wantStale = PullStopsIO
						}
						j.stale = "the placement groups are not current"
						if old := j.Judge(context.Background(), drive, true); old.Verdict != wantStale || !strings.Contains(old.Reason, "not current") {
							t.Errorf("%+v %s, %d on the drive, %d elsewhere, old data: %s (%s), want %s", p, state, onDrive, elsewhere, old.Verdict, old.Reason, wantStale)
						}
						cases++
					}
				}
			}
		}
	}
	for _, row := range []string{"R0", "R1", "R2", "R3", "R4", "R4b", "R5", "R5b", "R6", "R7", "R8", "R9a", "R9b", "R11", "R12", "R13", "R17"} {
		if !slices.ContainsFunc(slices.Collect(maps.Keys(rows)), func(r string) bool {
			return strings.HasPrefix(r, row+" ") || strings.HasPrefix(r, row+"/") || strings.Contains(r, "/"+row+" ")
		}) {
			t.Errorf("no case of row %s", row)
		}
	}
	t.Logf("%d cases", cases)
}

// The PGs whose copies differ are named for `ceph pg repair`, at most MaxRepairs of them.
func TestAPullNamesThePGsToRepair(t *testing.T) {
	t.Parallel()
	j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{2: {k: 1, minSize: 1, known: true}},
		read: true, byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{0: {ID: 0, Exists: true, Up: true, In: true}}}
	for ps := range uint32(15) {
		j.add(pullPG{id: cephcmd.PGID{Pool: 2, PS: 14 - ps}, pool: 2, state: "active+clean+inconsistent", acting: []int32{0, 1, 2}, up: []int32{0, 1, 2}})
	}
	p := j.Judge(context.Background(), []int32{0}, true)
	if p.Verdict != PullMaybeLast || len(p.Repair) != MaxRepairs || p.Repair[0] != "ceph pg repair 2.0" || p.Repair[9] != "ceph pg repair 2.9" ||
		!strings.Contains(p.Reason, "5 more") || !strings.Contains(p.Reason, "differ") {
		t.Fatalf("%+v", p)
	}
}

// One rule for the list and for the simulator: PGs that are down while a chosen OSD is down, or while other OSDs may be
// on the chosen disks, may need that OSD. "No harm" only when everything needed was known.
func TestDownPGsMayNeedADownOSDInTheListAndTheSimulator(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	var brief map[string]any
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	// osd.0 is down: its PGs went down and no longer name it.
	without0 := func(set []any) []any {
		return slices.DeleteFunc(set, func(o any) bool { return o.(float64) == 0 })
	}
	// without1: the down PGs that do not show osd.1.
	down, without1 := 0, 0
	for _, raw := range brief["pg_stats"].([]any) {
		pg := raw.(map[string]any)
		if slices.Contains(pg["acting"].([]any), any(float64(0))) {
			pg["acting"], pg["up"], pg["state"] = without0(pg["acting"].([]any)), without0(pg["up"].([]any)), "down"
			down++
			if !slices.Contains(pg["acting"].([]any), any(float64(1))) && !slices.Contains(pg["up"].([]any), any(float64(1))) {
				without1++
			}
		}
	}
	if without1 == 0 || without1 == down {
		t.Fatalf("%d down PGs, %d without osd.1", down, without1)
	}
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	snap := *snapshotOf(t, r, designFSID)
	snap.OSDs = slices.Clone(snap.OSDs)
	snap.OSDs[0].Up = false
	check, err := CheckPlacement(context.Background(), &snap)
	if err != nil {
		t.Fatal(err)
	}
	judge := NewPullJudge(&snap, check)
	if p := judge.Judge(context.Background(), []int32{0}, true); p.Verdict != PullMaybeLast || p.PGs != down || !strings.Contains(p.Reason, "osd.0") {
		t.Fatalf("list, osd.0: %+v (want %d PGs)", p, down)
	}
	need := func(rep *LossReport) (int, []int32) {
		n, osds := 0, []int32{}
		for _, p := range rep.Pools {
			if p.DownMayNeed != nil {
				n += p.DownMayNeed.PGs
				osds = p.DownMayNeed.OSDs
			}
		}
		return n, osds
	}
	lost0 := simulate(t, &snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0}})
	if n, osds := need(lost0); n != down || !slices.Equal(osds, []int32{0}) {
		t.Fatalf("simulator, osd.0: %d %v, want %d", n, osds, down)
	}
	// The down PGs keep their count in uncertain, not in uncertain_all_lost: the loss takes no member they show.
	for _, p := range lost0.Pools {
		if p.UncertainAllLost != 0 || p.DownMayNeed != nil && (p.Uncertain < p.DownMayNeed.PGs || p.Verdict == Survives) {
			t.Fatalf("%s: %+v", p.Name, p)
		}
	}
	// An outage returns osd.0: nothing is said.
	if n, _ := need(simulate(t, &snap, LossRequest{Mode: LossOutage, OSDs: []int32{0}})); n != 0 {
		t.Fatalf("outage: %d", n)
	}
	// osd.1 is up and the set is complete: the down PGs do not wait for it.
	if p := judge.Judge(context.Background(), []int32{1}, true); p.Verdict == PullMaybeLast && strings.Contains(p.Reason, "may need") {
		t.Fatalf("list, osd.1: %+v", p)
	}
	if n, _ := need(simulate(t, &snap, LossRequest{Mode: LossPermanent, OSDs: []int32{1}})); n != 0 {
		t.Fatalf("simulator, osd.1: %d", n)
	}
	// Other OSDs may be on the disk of osd.1: the down PGs may need one of them.
	if p := judge.Judge(context.Background(), []int32{1}, false); p.Verdict != PullMaybeLast || !p.Partial {
		t.Fatalf("list, osd.1 and maybe others: %+v", p)
	}
	rep := simulate(t, &snap, LossRequest{Mode: LossPermanent, OSDs: []int32{1}, OtherOSDsMayBeOnTheDisks: true})
	if n, osds := need(rep); n != without1 || len(osds) != 0 || !rep.OtherOSDsMayBeOnTheDisks {
		t.Fatalf("simulator, osd.1 and maybe others: %d %v %+v", n, osds, rep)
	}
}

// The reviewer's two cases on a real snapshot: size 2 with min_size 2 stops I/O; and words that name unfound objects
// of another PG do not say that every PG is clean.
func TestAPullThatStopsIOAndTheWordsOfOtherPGs(t *testing.T) {
	t.Parallel()
	pools := designPools()
	for _, p := range pools {
		p["min_size"] = 2
	}
	r := buildCluster(t, designCase(), pools, designRules())
	if p := judge(t, r, []int32{0}, true); p.Verdict != PullStopsIO || p.PGs == 0 {
		t.Fatalf("size 2, min_size 2: %+v", p)
	}
	r = buildCluster(t, designCase(), designPools(), designRules())
	brief := r.File("pg_dump_pgs_brief.json")
	// One PG of the SSD pool, which osd.0 does not hold, has unfound objects.
	i := bytes.Index(brief, []byte(`"2.0"`))
	j := i + bytes.Index(brief[i:], []byte("active+clean"))
	r.Set("pg_dump_pgs_brief.json", slices.Concat(brief[:j], []byte("active+recovery_unfound+degraded"), brief[j+len("active+clean"):]))
	if p := judge(t, r, []int32{0}, true); p.Verdict != PullInUse || strings.Contains(p.Reason, "every placement group is clean") || strings.Contains(p.Reason, "Every placement group is clean") {
		t.Fatalf("with unfound objects elsewhere: %+v", p)
	}
}
