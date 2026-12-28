package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
	// Without pg ls (the fixture has none), which members are complete is not known: a PG that keeps exactly one copy may
	// lose it.
	// Undersized without pending recovery: never "may be the last copy" for the complete member left; without pg ls,
	// whether a pull loses anything else is not known.
	for state, want := range map[string]PullVerdict{"active+recovering+degraded": PullMaybeLast, "active+undersized+degraded": PullUnknown, "down": PullMaybeLast, "incomplete": PullMaybeLast} {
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
	// model is the verdict by the table as the reviewer judged it, and the row that gives it. unread: the state is one
	// that pg ls lists, and no details were read (D5).
	model := func(p pool, g pgGroup, onDrive, kept int, inUp, unread, undersizedOnly bool) (PullVerdict, string) {
		active := g != gInactive && g != gUnreported && g != gUnlisted
		switch {
		case unread && active && onDrive > 0 && kept < p.k:
			return PullMaybeLast, "D5a too few by the sets shown, and which members are complete was not read"
		// A backfill whose target is in the acting set is recovery pending, whatever the state says of undersized.
		case unread && active && onDrive > 0 && g != gUnfound && g != gDiffering && (g == gRecovering || !undersizedOnly) && kept == p.k:
			return PullMaybeLast, "D5b exactly k by the sets shown, and which members are complete was not read"
		case unread && active && onDrive > 0 && g != gUnfound && g != gDiffering && kept >= p.minSize:
			return PullUnknown, "D5c which members are complete was not read"
		}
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
						// Undersized without pending recovery: the members left are complete (CephReader round 16).
						tokens := strings.Split(state, "+")
						undersizedOnly := slices.Contains(tokens, "undersized") && !slices.ContainsFunc(tokens, func(w string) bool {
							return w == "recovering" || w == "recovery_wait" || w == "recovery_toofull" || w == "forced_recovery"
						})
						want, row := model(p, g, onDrive, elsewhere, layout == upTargetOnDrive, cephcmd.InPGLs(state), undersizedOnly)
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
	for _, row := range []string{"R0", "R1", "R2", "R3", "R4", "R4b", "R5b", "R6", "R7", "R8", "R13", "R17", "D5a", "D5b", "D5c"} {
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

// realJudge judges pulls on a state recorded on the sandbox (tentacle 20.2.5): pgs_brief, pg ls and the pools and OSDs
// of osd dump. detailsAge is how much older the details are than the PG list (negative: newer).
func realJudge(t *testing.T, dir string, detailsAge time.Duration, edit func(*cephcmd.PGBriefReport)) *PullJudge {
	t.Helper()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", "pulls", dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var c struct {
		Pools []struct {
			ID      int64
			Type    string
			MinSize int `json:"min_size"`
			K       int `json:"k"`
		}
		OSDs []struct {
			ID     int32
			Up, In bool
		}
	}
	if err := json.Unmarshal(read("cluster.json"), &c); err != nil {
		t.Fatal(err)
	}
	brief, err := cephcmd.PGDumpBrief().Decode(read("pg_dump_pgs_brief.json"))
	if err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(brief)
	}
	details, err := cephcmd.PGLsNotClean().Decode(read("pg_ls.json"))
	if err != nil {
		t.Fatal(err)
	}
	j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{}, byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
	for _, p := range c.Pools {
		j.pools[p.ID] = pullPool{erasure: p.Type == "erasure", k: p.K, minSize: p.MinSize, known: true}
	}
	for _, o := range c.OSDs {
		j.osds[o.ID] = &cluster.OSD{ID: o.ID, Exists: true, Up: o.Up, In: o.In}
	}
	at := time.Date(2026, 12, 28, 3, 20, 0, 0, time.UTC)
	j.addPGs(brief.PGs, details.PGs, cluster.Status{State: cluster.StateOK, DataAt: at.Add(-detailsAge)}, cluster.Status{State: cluster.StateOK, DataAt: at})
	return j
}

// PullRunner's P1 states, recorded on the sandbox: Ceph's own count of where each object is decides, not the state
// name. The truth of each row was seen there: `ok-to-stop` and the objects that went unfound when the OSD stopped.
func TestAPullFollowsWhereCephLocatesTheObjects(t *testing.T) {
	t.Parallel()
	judge := func(j *PullJudge, osd int32) Pull { return j.Judge(context.Background(), []int32{osd}, true) }
	// Size 2 / min_size 1, osd.2 behind under norecover: osd.1 alone holds 10 objects of 6 PGs, osd.0 4 objects of 2.
	// Before, both said "Wait"; ok-to-stop named exactly these PGs.
	j := realJudge(t, "norecover", -time.Second, nil)
	if p := judge(j, 1); p.Verdict != PullLastCopy || p.PGs != 6 || !strings.Contains(p.Reason, "10 objects") {
		t.Errorf("norecover, osd.1: %+v", p)
	}
	if p := judge(j, 0); p.Verdict != PullLastCopy || p.PGs != 2 || !strings.Contains(p.Reason, "4 objects") {
		t.Errorf("norecover, osd.0: %+v", p)
	}
	// osd.2 is behind and holds nothing alone: wait, never "Do not pull".
	if p := judge(j, 2); p.Verdict != PullMissing {
		t.Errorf("norecover, osd.2: %+v", p)
	}
	// Size 1 with an upmap under norecover: the stray osd.1 holds all 9 objects of 25.0 and 25.3, which name only
	// osd.0 and osd.2. Before, osd.1 said "In use: no data is lost".
	j = realJudge(t, "upmap", -time.Second, nil)
	if p := judge(j, 1); p.Verdict != PullLastCopy || !strings.Contains(p.Reason, "9 objects") {
		t.Errorf("upmap, osd.1: %+v", p)
	}
	// osd.0 is the acting set of 25.0 but holds none of it: only its own PG of the size 1 pool counts.
	if p := judge(j, 0); p.Verdict != PullLastCopy || p.PGs != 1 {
		t.Errorf("upmap, osd.0: %+v", p)
	}
	// Erasure coding 2+1 with osd.2 down: losing osd.0 leaves one chunk of each PG of the pool.
	j = realJudge(t, "ec", -time.Second, nil)
	if p := judge(j, 0); p.Verdict != PullLastCopy || p.PGs < 8 || !strings.Contains(p.Reason, "chunks are left") {
		t.Errorf("ec, osd.0: %+v", p)
	}
	// Details older than the PG list that say otherwise do not count: then which members are complete is not known,
	// and osd.1 keeps exactly one copy of each PG it shares with osd.2.
	j = realJudge(t, "norecover", time.Second, func(b *cephcmd.PGBriefReport) {
		for i := range b.PGs {
			if b.PGs[i].PGID.Pool == 24 && b.PGs[i].State != "active+clean" {
				b.PGs[i].State += "+forced_recovery"
			}
		}
	})
	if p := judge(j, 1); p.Verdict != PullMaybeLast || strings.Contains(p.Reason, "objects") {
		t.Errorf("older details: %+v", p)
	}
	// Older details that agree still count.
	j = realJudge(t, "norecover", time.Second, nil)
	if p := judge(j, 1); p.Verdict != PullLastCopy {
		t.Errorf("older details that agree: %+v", p)
	}
}

// Erasure coding: one OSD can hold two shards; shards are counted, OSDs are matched. Counts that do not add up to
// the objects of the PG are not used.
func TestLocatedShardsAreCountedByShard(t *testing.T) {
	t.Parallel()
	sh := func(osd int32, shard int) cephcmd.PGShard { return cephcmd.PGShard{OSD: osd, Shard: shard} }
	for name, c := range map[string]struct {
		objects int64
		osd     int32
		want    PullVerdict
	}{
		"the OSD of two shards":   {objects: 6, osd: 1, want: PullLastCopy},
		"the OSD of one shard":    {objects: 6, osd: 2, want: PullStopsIO},
		"counts do not add up":    {objects: 7, osd: 2, want: PullStopsIO}, // undersized: the members left are complete
		"counts do not add up, 1": {objects: 7, osd: 1, want: PullMaybeLast},
	} {
		j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{3: {erasure: true, k: 2, minSize: 3, known: true}},
			byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
		d := cephcmd.PGDetail{PGID: cephcmd.PGID{Pool: 3}, State: "active+undersized+degraded", Up: []int32{1, 1, 2}, Acting: []int32{1, 1, 2},
			Located: true, Objects: c.objects, AvailNoMissing: []cephcmd.PGShard{sh(1, 0), sh(1, 1), sh(2, 2)},
			Locations: []cephcmd.PGLocation{{Shards: []cephcmd.PGShard{sh(1, 0), sh(1, 1), sh(2, 2)}, Objects: 6}}}
		at := time.Now()
		j.addPGs([]cephcmd.PGBrief{{PGID: d.PGID, State: d.State, Up: d.Up, Acting: d.Acting}}, []cephcmd.PGDetail{d},
			cluster.Status{State: cluster.StateOK, DataAt: at}, cluster.Status{State: cluster.StateOK, DataAt: at})
		if p := j.Judge(context.Background(), []int32{c.osd}, true); p.Verdict != c.want {
			t.Errorf("%s: %+v", name, p)
		}
	}
	// Statistics that are not valid: the tracked sets are used, and the objects that no member misses are on every
	// acting member. Every pulled OSD is in acting and in no tracked set: may be the last copy, with no object count.
	j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{4: {k: 1, minSize: 1, known: true}},
		byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
	d := cephcmd.PGDetail{PGID: cephcmd.PGID{Pool: 4}, State: "active+recovering+degraded", Up: []int32{5, 6}, Acting: []int32{5, 6},
		Located: true, StatsInvalid: true, Objects: 9, AvailNoMissing: []cephcmd.PGShard{}, Locations: []cephcmd.PGLocation{}}
	at := time.Now()
	j.addPGs([]cephcmd.PGBrief{{PGID: d.PGID, State: d.State, Up: d.Up, Acting: d.Acting}}, []cephcmd.PGDetail{d},
		cluster.Status{State: cluster.StateOK, DataAt: at}, cluster.Status{State: cluster.StateOK, DataAt: at})
	if p := j.Judge(context.Background(), []int32{5, 6}, true); p.Verdict != PullMaybeLast || strings.Contains(p.Reason, "only on it") ||
		strings.Contains(p.Reason, "by Ceph's count:") || !strings.Contains(p.Reason, "no member misses") {
		t.Errorf("invalid count: %+v", p)
	}
}

// The simulator counts what Ceph locates: erasure coding 2+1 with one OSD down, recorded on the sandbox. Losing osd.0
// leaves one chunk of each PG of the pool: data is lost, not uncertain (PullRunner F3).
func TestTheSimulatorCountsTheLossCephLocates(t *testing.T) {
	t.Parallel()
	j := realJudge(t, "ec", -time.Second, nil)
	lost, _, _, judged := j.lossCounts(26, map[int32]bool{0: true})
	n := 0
	for _, pg := range j.pgs {
		if pg.pool == 26 {
			n++
		}
	}
	if len(lost) != n || n < 8 || !judged[cephcmd.PGID{Pool: 26}] {
		t.Fatalf("%d of %d PGs proven lost, judged %v", len(lost), n, judged)
	}
	// osd.2 is down and in no set: it proves nothing lost.
	if lost, _, _, _ := j.lossCounts(26, map[int32]bool{2: true}); len(lost) != 0 {
		t.Fatalf("osd.2: %v", lost)
	}
}

// A stray holder (outside up and acting) keeps the data but serves no I/O: when the acting members that stay are fewer
// than min_size, I/O stops, in the list and in the simulator. PullRunner on the sandbox: CRUSH weight 0 (acting [2], the
// data on osd.3) and an upmap of a size 1 pool (acting [0] holds nothing, the stray osd.1 holds everything).
func TestAStrayHolderDoesNotServeIO(t *testing.T) {
	t.Parallel()
	// CRUSH weight 0, rebuilt from PullRunner's report: size 1, acting [2] misses all 19 objects; osd.3 holds them.
	for _, size := range []int{1, 2} {
		j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: {k: 1, minSize: 1, known: true}}, read: true,
			byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
		acting := []int32{2, 4}[:size]
		j.add(pullPG{id: cephcmd.PGID{Pool: 1}, pool: 1, state: "active+recovering+degraded", acting: acting, up: acting,
			located: &located{avail: []cephcmd.PGShard{{OSD: 3, Shard: -1}}, sets: []cephcmd.PGLocation{{Shards: []cephcmd.PGShard{{OSD: 3, Shard: -1}}, Objects: 19}}, counted: true}})
		if got := j.Judge(context.Background(), acting, true); got.Verdict != PullStopsIO {
			t.Errorf("size %d, the acting members: %+v", size, got)
		}
		if _, stops, _, _ := j.lossCounts(1, map[int32]bool{2: true, 4: true}); len(stops) != 1 {
			t.Errorf("size %d, simulator: %d PGs stop I/O", size, len(stops))
		}
		if got := j.Judge(context.Background(), []int32{3}, true); got.Verdict != PullLastCopy || !strings.Contains(got.Reason, "19 objects") {
			t.Errorf("size %d, the stray: %+v", size, got)
		}
	}
	// The recorded upmap: osd.0 is the acting set of 25.0, osd.2 of 25.3, and the stray osd.1 holds both.
	j := realJudge(t, "upmap", -time.Second, nil)
	for _, osd := range []int32{0, 2} {
		if got := j.Judge(context.Background(), []int32{osd}, true); got.StopsIO == 0 {
			t.Errorf("upmap, osd.%d: %+v", osd, got)
		}
		if _, stops, _, _ := j.lossCounts(25, map[int32]bool{osd: true}); len(stops) == 0 {
			t.Errorf("upmap, simulator, osd.%d: no PG stops I/O", osd)
		}
	}
}

// A backfill target near its end can be in avail_no_missing and in the set of objects that no member misses: it is
// not a copy that stays. Every OSD that is only in the up set is left out of those counts; a stray (in no set) stays.
// Replicas of size 1 to 3 and erasure coding 2+1, the target in the place of each member.
func TestABackfillTargetIsNotACopyThatStays(t *testing.T) {
	t.Parallel()
	for _, p := range []pullPool{{k: 1, minSize: 1}, {k: 1, minSize: 2}, {erasure: true, k: 2, minSize: 2}} {
		p.known = true
		sizes := []int{1, 2, 3}
		if p.erasure {
			sizes = []int{3}
		}
		for _, size := range sizes {
			if p.minSize > size {
				continue
			}
			for target := range size {
				shard := func(o int32, i int) cephcmd.PGShard {
					return cephcmd.PGShard{OSD: o, Shard: map[bool]int{true: i, false: -1}[p.erasure]}
				}
				var acting, up []int32
				var all []cephcmd.PGShard
				for i := range size {
					acting = append(acting, int32(10+i))
					up = append(up, int32(10+i))
				}
				up[target] = 99 // the backfill target in the up set; acting keeps the old member (pg_temp)
				for i, o := range acting {
					all = append(all, shard(o, i))
				}
				all = append(all, shard(99, target))
				j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: p}, read: true, byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
				j.add(pullPG{id: cephcmd.PGID{Pool: 1}, pool: 1, state: "active+remapped+backfilling", acting: acting, up: up,
					located: &located{avail: all, sets: []cephcmd.PGLocation{{Shards: all, Objects: 5}}, counted: true}})
				// Every acting member pulled together: the target alone does not keep the data.
				if got := j.Judge(context.Background(), acting, true); got.Verdict != PullLastCopy {
					t.Errorf("%+v size %d, target for %d, every acting member: %+v", p, size, target, got)
				}
				// The target alone is pulled: nothing is lost, the PG keeps its acting set.
				if got := j.Judge(context.Background(), []int32{99}, true); got.Verdict == PullLastCopy || got.Verdict == PullMaybeLast || got.Verdict == PullStopsIO {
					t.Errorf("%+v size %d, the target alone: %+v", p, size, got)
				}
				// The old member of the target's place is pulled: the others decide, never the target.
				members := size - 1
				want := PullMoving(members, p)
				if got := j.Judge(context.Background(), []int32{acting[target]}, true); got.Verdict != want {
					t.Errorf("%+v size %d, the member the target replaces: %s (%s), want %s", p, size, got.Verdict, got.Reason, want)
				}
			}
		}
	}
}

// PullMoving is the verdict of a moving PG that keeps members complete members: too few for k is a last copy, too
// few for min_size stops I/O, else in use.
func PullMoving(members int, p pullPool) PullVerdict {
	switch {
	case members < p.k:
		return PullLastCopy
	case members < p.minSize:
		return PullStopsIO
	}
	return PullInUse
}

// locateAll gives every PG of the runner the state, and a pg ls in which Ceph locates its objects on its acting set.
func locateAll(t *testing.T, r *cephcmdtest.Runner, state string, statsInvalid bool, located bool) {
	t.Helper()
	var brief map[string]any
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	var rows []any
	for _, raw := range brief["pg_stats"].([]any) {
		pg := raw.(map[string]any)
		pg["state"] = state
		var shards []string
		for _, o := range pg["acting"].([]any) {
			shards = append(shards, strconv.Itoa(int(o.(float64))))
		}
		row := map[string]any{"pgid": pg["pgid"], "state": state, "up": pg["up"], "up_primary": pg["up_primary"], "acting": pg["acting"],
			"acting_primary": pg["acting_primary"], "stats_invalid": statsInvalid, "stat_sum": map[string]any{"num_objects": 4, "num_objects_unfound": 0}}
		if located {
			row["avail_no_missing"] = shards
			row["object_location_counts"] = []any{map[string]any{"shards": strings.Join(shards, ","), "objects": 4}}
		}
		rows = append(rows, row)
	}
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	r.Set("pg_ls.json", mustJSON(map[string]any{"pg_ready": true, "pg_stats": rows}))
}

// A normal rebalance: every PG moves to new OSDs, and Ceph locates every object on the complete acting set. Nothing is
// lost or missing: every disk is "in use", with words that data moves, not "wait". Degraded PGs still wait.
func TestARebalanceIsInUseNotWait(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
	locateAll(t, r, "active+remapped+backfilling", false, true)
	snap := snapshotOf(t, r, designFSID)
	check, err := CheckPlacement(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}
	j := NewPullJudge(snap, check)
	for _, d := range designCase() {
		if p := j.Judge(context.Background(), []int32{int32(d.id)}, true); p.Verdict != PullInUse || !strings.Contains(p.Reason, "moving") {
			t.Errorf("osd.%d: %+v", d.id, p)
		}
	}
	for _, state := range []string{"active+undersized+degraded+remapped+backfilling", "active+recovering+degraded"} {
		r := buildCluster(t, designCase(), designPools(), designRules())
		locateAll(t, r, state, false, true)
		if p := NewPullJudge(snapshotOf(t, r, designFSID), check).Judge(context.Background(), []int32{0}, true); p.Verdict != PullMissing {
			t.Errorf("%s: %+v", state, p)
		}
	}
	// A Ceph that gives no object locations: not known, and the reason says so (size 3: two copies stay).
	j = &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: {k: 1, minSize: 2, known: true}}, byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
	d := cephcmd.PGDetail{PGID: cephcmd.PGID{Pool: 1}, State: "active+recovering+degraded", Up: []int32{0, 1, 2}, Acting: []int32{0, 1, 2}, Objects: 4}
	at := time.Now()
	j.addPGs([]cephcmd.PGBrief{{PGID: d.PGID, State: d.State, Up: d.Up, Acting: d.Acting}}, []cephcmd.PGDetail{d},
		cluster.Status{State: cluster.StateOK, DataAt: at}, cluster.Status{State: cluster.StateOK, DataAt: at})
	if p := j.Judge(context.Background(), []int32{0}, true); p.Verdict != PullUnknown || !strings.Contains(p.Reason, "gave no object locations") {
		t.Errorf("without locations: %+v", p)
	}
}

// The list and the simulator agree: a drive the list says not to pull (a last copy, or maybe one) loses data or can
// lose data in the simulator's counts for the same OSDs, and a loss the simulator proves is a last copy in the list.
// Over every row of the truth table, with and without Ceph's locations (valid or not) and unfound objects.
func TestTheListAndTheSimulatorAgree(t *testing.T) {
	t.Parallel()
	cases := 0
	for _, p := range []pullPool{{k: 1, minSize: 1}, {k: 1, minSize: 2}, {erasure: true, k: 2, minSize: 2}, {erasure: true, k: 2, minSize: 3}} {
		p.known = true
		size := 3
		for state := range pullTable {
			for onDrive := 1; onDrive <= size; onDrive++ {
				for elsewhere := 0; onDrive+elsewhere <= size; elsewhere++ {
					for _, mode := range []string{"state", "located", "invalid", "unfound", "target", "stray"} {
						if pullTable[state] == gClean && onDrive+elsewhere != size {
							continue
						}
						j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: p}, read: true, byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
						var acting, drive []int32
						var shards []cephcmd.PGShard
						for i := range size {
							switch {
							case i < onDrive:
								acting = append(acting, int32(100+i))
							case i < onDrive+elsewhere:
								acting = append(acting, int32(200+i))
							default:
								acting = append(acting, cephcmd.NoOSD)
								continue
							}
							shards = append(shards, cephcmd.PGShard{OSD: acting[i], Shard: map[bool]int{true: i, false: -1}[p.erasure]})
						}
						if !p.erasure {
							acting = slices.DeleteFunc(acting, func(o int32) bool { return o == cephcmd.NoOSD })
						}
						for i := range onDrive {
							drive = append(drive, int32(100+i))
						}
						pg := pullPG{id: cephcmd.PGID{Pool: 1, PS: 3}, pool: 1, state: state, acting: acting, up: acting}
						if mode == "target" {
							// A backfill target that Ceph counts as missing nothing, in the place of the first member.
							pg.up = slices.Clone(acting)
							pg.up[0] = 99
							shards = append(slices.Clone(shards), cephcmd.PGShard{OSD: 99, Shard: map[bool]int{true: 0, false: -1}[p.erasure]})
						}
						if mode != "state" {
							pg.located = &located{avail: shards, sets: []cephcmd.PGLocation{{Shards: shards, Objects: 4}}, counted: mode != "invalid", unfound: mode == "unfound"}
						}
						if mode == "stray" {
							// The acting members miss every object; a stray outside the sets holds them all.
							var stray []cephcmd.PGShard
							for _, m := range shards {
								stray = append(stray, cephcmd.PGShard{OSD: m.OSD + 500, Shard: m.Shard})
							}
							pg.located = &located{avail: stray, sets: []cephcmd.PGLocation{{Shards: stray, Objects: 4}}, counted: true}
						}
						j.add(pg)
						got := j.Judge(context.Background(), drive, true)
						gone := map[int32]bool{}
						for _, o := range drive {
							gone[o] = true
						}
						lost, stops, canLose, _ := j.lossCounts(1, gone)
						keep := got.Verdict == PullLastCopy || got.Verdict == PullMaybeLast
						if pullTable[state] == gClean {
							continue // the engine counts clean PGs; the table's clean rows are checked against it elsewhere
						}
						if keep != (len(lost)+canLose > 0) || (len(lost) > 0) != (got.Verdict == PullLastCopy) ||
							!keep && (got.Verdict == PullStopsIO) != (len(stops) > 0) {
							t.Errorf("%+v %s %s, %d on the drive, %d elsewhere: list %s (%s), simulator lost %d, can lose %d",
								p, state, mode, onDrive, elsewhere, got.Verdict, got.Reason, len(lost), canLose)
						}
						cases++
					}
				}
			}
		}
	}
	t.Logf("%d cases", cases)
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
