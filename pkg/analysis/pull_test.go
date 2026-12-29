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
		case onDrive == 0 && !inUp && g != gClean && (unread || g == gUnlisted):
			return PullUnknown, "U1 a PG not clean and not shown on the drive, whose holders are not known (details not read, or a token not listed): the drive may hold its only copy as a stray"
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
	for _, row := range []string{"R0", "R1", "R2", "R3", "R4", "R4b", "R5b", "R6", "R7", "R8", "R13", "R17", "D5a", "D5b", "D5c", "U1"} {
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
	j.addPGs(brief.PGs, details.PGs, cluster.Status{State: cluster.StateOK, DataAt: at.Add(-detailsAge)}, cluster.Status{State: cluster.StateOK, DataAt: at}, true, nil)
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
			cluster.Status{State: cluster.StateOK, DataAt: at}, cluster.Status{State: cluster.StateOK, DataAt: at}, true, nil)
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
		cluster.Status{State: cluster.StateOK, DataAt: at}, cluster.Status{State: cluster.StateOK, DataAt: at}, true, nil)
	if p := j.Judge(context.Background(), []int32{5, 6}, true); p.Verdict != PullMaybeLast || strings.Contains(p.Reason, "only on it") ||
		strings.Contains(p.Reason, "by Ceph's count:") || !strings.Contains(p.Reason, "no member misses") {
		t.Errorf("invalid count: %+v", p)
	}
}

// everyPG are every PG the judge knows, for lossCounts: as if the engine left each of them uncertain.
func everyPG(j *PullJudge) map[cephcmd.PGID]bool {
	out := map[cephcmd.PGID]bool{}
	for _, pg := range j.pgs {
		out[pg.id] = true
	}
	return out
}

// The simulator counts what Ceph locates: erasure coding 2+1 with one OSD down, recorded on the sandbox. Losing osd.0
// leaves one chunk of each PG of the pool: data is lost, not uncertain (PullRunner F3).
func TestTheSimulatorCountsTheLossCephLocates(t *testing.T) {
	t.Parallel()
	j := realJudge(t, "ec", -time.Second, nil)
	got := j.lossCounts(26, map[int32]bool{0: true}, true, everyPG(j))
	n := 0
	for _, pg := range j.pgs {
		if pg.pool == 26 {
			n++
		}
	}
	if len(got.lost) != n || n < 8 || !got.known[cephcmd.PGID{Pool: 26}] {
		t.Fatalf("%d of %d PGs proven lost, known %v", len(got.lost), n, got.known)
	}
	// osd.2 is down and in no set: it proves nothing lost.
	if got := j.lossCounts(26, map[int32]bool{2: true}, true, everyPG(j)); len(got.lost) != 0 {
		t.Fatalf("osd.2: %v", got.lost)
	}
}

// A stray holder (outside up and acting) keeps the data but serves no I/O and gets no write. When fewer than k acting
// members stay, I/O stops and the objects written since Ceph last counted are only on the drive: "may be the last
// copy", never "stops I/O" (PullRunner F1), in the list and in the simulator. PullRunner on the sandbox: CRUSH weight 0
// (acting [2], the data on osd.3) and an upmap of a size 1 pool (acting [0] holds nothing, the stray osd.1 holds
// everything).
func TestAStrayHolderGetsNoWrites(t *testing.T) {
	t.Parallel()
	// CRUSH weight 0, rebuilt from PullRunner's report: size 1, acting [2] misses all 19 objects; osd.3 holds them.
	for _, size := range []int{1, 2} {
		j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: {k: 1, minSize: 1, known: true}}, read: true,
			byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
		acting := []int32{2, 4}[:size]
		j.add(pullPG{id: cephcmd.PGID{Pool: 1}, pool: 1, state: "active+recovering+degraded", acting: acting, up: acting,
			located: &located{avail: []cephcmd.PGShard{{OSD: 3, Shard: -1}}, sets: []cephcmd.PGLocation{{Shards: []cephcmd.PGShard{{OSD: 3, Shard: -1}}, Objects: 19}}, counted: true}})
		if got := j.Judge(context.Background(), acting, true); got.Verdict != PullMaybeLast || got.StopsIO != 1 || !strings.Contains(got.Reason, "written since Ceph last counted") {
			t.Errorf("size %d, the acting members: %+v", size, got)
		}
		gone := map[int32]bool{2: true, 4: true}
		// Its I/O stops too, in both (PullRunner F1 on 1d65132: the simulator counted no stopped I/O).
		if got := j.lossCounts(1, gone, true, everyPG(j)); got.canLose != 1 || len(got.stops) != 1 || len(got.lost) != 0 {
			t.Errorf("size %d, simulator: %+v", size, got)
		}
		if got := j.Judge(context.Background(), []int32{3}, true); got.Verdict != PullLastCopy || !strings.Contains(got.Reason, "19 objects") {
			t.Errorf("size %d, the stray: %+v", size, got)
		}
	}
	// The recorded upmap: osd.0 is the acting set of 25.0, osd.2 of 25.3, and the stray osd.1 holds both.
	j := realJudge(t, "upmap", -time.Second, nil)
	for _, osd := range []int32{0, 2} {
		if got := j.Judge(context.Background(), []int32{osd}, true); !strings.Contains(got.Reason, "written since Ceph last counted") {
			t.Errorf("upmap, osd.%d: %+v", osd, got)
		}
		if got := j.lossCounts(25, map[int32]bool{osd: true}, true, everyPG(j)); got.canLose == 0 {
			t.Errorf("upmap, simulator, osd.%d: nothing can be lost", osd)
		}
	}
}

// Unfound objects, recorded on the sandbox (PullRunner F5; osd.3 down holds them, `/tmp/pgls-unfound.json`):
//   - 34.0 (size 1, acting [0]) has 2 unfound objects that Ceph counts on osd.0, which misses them;
//   - 34.3 (acting [1]) counts its 6 objects on osd.1, and says that the stray osd.2 misses none of them;
//   - 34.6 (acting [1]) has 4 unfound objects that Ceph counts on osd.1.
//
// No drive holds "N objects only on it"; osd.3 may hold the unfound objects; the stray osd.2 loses nothing of 34.3.
func TestUnfoundObjectsAreNotCountedAsLastCopies(t *testing.T) {
	t.Parallel()
	j := realJudge(t, "unfound", -time.Second, nil)
	judge := func(osd int32) Pull { return j.Judge(context.Background(), []int32{osd}, true) }
	for _, osd := range []int32{0, 1} {
		p := judge(osd)
		if p.Verdict != PullMaybeLast || strings.Contains(p.Reason, "only on it") || !strings.Contains(p.Reason, "written since Ceph last counted") {
			t.Errorf("osd.%d: %+v", osd, p)
		}
		if got := j.lossCounts(34, map[int32]bool{osd: true}, true, everyPG(j)); len(got.lost) != 0 || got.canLose == 0 {
			t.Errorf("simulator, osd.%d: %+v", osd, got)
		}
	}
	// osd.2 holds what osd.1 holds of 34.3 and is not acting there; in sbpool it is one of two acting members left.
	if p := judge(2); p.Verdict != PullStopsIO {
		t.Errorf("osd.2: %+v", p)
	}
	if p := judge(3); p.Verdict != PullMaybeLast || !strings.Contains(p.Reason, "may need osd.3") {
		t.Errorf("osd.3: %+v", p)
	}
	// Unfound objects in a size 3 PG whose acting members stay enough: only a pulled OSD that is down may hold them
	// (Ceph probes the up ones); an up one says "wait".
	for _, up := range []bool{true, false} {
		d := pgCase(caseIDs{100, 200, 700, 99}, false, 3, 1, 2, "active+recovery_unfound+degraded", "unfound")
		j := caseJudge(pullPool{k: 1, minSize: 2, known: true}, d, []int32{100, 202, 201}, false)
		j.osds[100].Up = up
		p := j.Judge(context.Background(), []int32{100}, true)
		if up && p.Verdict != PullMissing || !up && (p.Verdict != PullMaybeLast || !strings.Contains(p.Reason, "unfound objects: it may hold them")) {
			t.Errorf("unfound, osd.100 up %v: %+v", up, p)
		}
	}
}

// caseIDs are the OSD ids of a built PG: the drive's members (drive+position), the members elsewhere
// (elsewhere+position), strays (stray+position) and a backfill target.
type caseIDs struct{ drive, elsewhere, stray, target int32 }

// locatedModes are the answers of pg ls that the located rows are checked with. A are the acting members, D those on
// the drive, E those elsewhere:
//   - all: every object on A; fresh: no object yet (Ceph has not counted the newest);
//   - behindE: E miss 2 objects that D hold; behindD: D miss 2 objects that E hold; behindOne: the last member of A
//     misses 2 objects that the others hold (one that just joined);
//   - unfound: 2 unfound objects, counted on A, and no member complete; unfoundBehindE: also E miss 2 objects of D;
//   - strayComplete: every object on A, and Ceph says that a stray in position 0 misses none (it disagrees);
//   - disagree: E miss 2 objects of D, and Ceph also says that the first of E misses none;
//   - strayOnly: A miss every object, strays hold them; target: a backfill target in position 0 counted complete.
var locatedModes = []string{"all", "fresh", "behindE", "behindD", "behindOne", "unfound", "unfoundBehindE", "strayComplete", "disagree", "strayOnly", "target"}

// skipMode: the mode needs a member elsewhere, or two acting members.
func skipMode(mode string, onDrive, elsewhere int) bool {
	return (mode == "behindE" || mode == "behindD" || mode == "unfoundBehindE" || mode == "disagree") && elsewhere == 0 || mode == "behindOne" && onDrive+elsewhere < 2
}

// pgCase builds the PG 1.0 of a case: size positions, the first onDrive on the drive, the next elsewhere members
// elsewhere, the rest holes (erasure coding) or left out (replicas); pg ls as the mode says ("state": no locations;
// "invalid": all, with statistics that are not valid).
func pgCase(ids caseIDs, erasure bool, size, onDrive, elsewhere int, state, mode string) cephcmd.PGDetail {
	shard := func(o int32, pos int) cephcmd.PGShard {
		return cephcmd.PGShard{OSD: o, Shard: map[bool]int{true: pos, false: -1}[erasure]}
	}
	var acting []int32
	var d, e, strays []cephcmd.PGShard
	for i := range size {
		switch {
		case i < onDrive:
			acting = append(acting, ids.drive+int32(i))
			d = append(d, shard(ids.drive+int32(i), i))
		case i < onDrive+elsewhere:
			acting = append(acting, ids.elsewhere+int32(i))
			e = append(e, shard(ids.elsewhere+int32(i), i))
		case erasure:
			acting = append(acting, cephcmd.NoOSD)
			continue
		default:
			continue
		}
		strays = append(strays, shard(ids.stray+int32(i), i))
	}
	a := slices.Concat(d, e)
	set := func(s []cephcmd.PGShard, n int64) cephcmd.PGLocation {
		return cephcmd.PGLocation{Shards: s, Objects: n}
	}
	det := cephcmd.PGDetail{PGID: cephcmd.PGID{Pool: 1}, State: state, Up: slices.Clone(acting), Acting: acting, Located: mode != "state", Objects: 4}
	switch mode {
	case "all", "invalid":
		det.AvailNoMissing, det.Locations, det.StatsInvalid = a, []cephcmd.PGLocation{set(a, 4)}, mode == "invalid"
	case "fresh":
		det.AvailNoMissing, det.Locations, det.Objects = a, []cephcmd.PGLocation{}, 0
	case "behindE", "unfoundBehindE":
		det.AvailNoMissing, det.Locations = d, []cephcmd.PGLocation{set(d, 2), set(a, 2)}
	case "disagree":
		det.AvailNoMissing, det.Locations = append(slices.Clone(d), e[0]), []cephcmd.PGLocation{set(d, 2), set(a, 2)}
	case "behindD":
		det.AvailNoMissing, det.Locations = e, []cephcmd.PGLocation{set(e, 2), set(a, 2)}
	case "behindOne":
		rest := a[:len(a)-1]
		det.AvailNoMissing, det.Locations = rest, []cephcmd.PGLocation{set(rest, 2), set(a, 2)}
	case "unfound":
		det.AvailNoMissing, det.Locations = []cephcmd.PGShard{}, []cephcmd.PGLocation{set(a, 4)}
	case "strayComplete":
		det.AvailNoMissing, det.Locations = append(slices.Clone(a), shard(ids.stray, 0)), []cephcmd.PGLocation{set(a, 4)}
	case "strayOnly":
		det.AvailNoMissing, det.Locations = strays, []cephcmd.PGLocation{set(strays, 4)}
	case "target":
		det.Up[0] = ids.target
		all := append(slices.Clone(a), shard(ids.target, 0))
		det.AvailNoMissing, det.Locations = all, []cephcmd.PGLocation{set(all, 4)}
	}
	if strings.HasPrefix(mode, "unfound") {
		det.Unfound = 2
	}
	return det
}

// caseJudge judges the PG of a case: osds are up, and in unless out.
func caseJudge(p pullPool, d cephcmd.PGDetail, osds []int32, out bool) *PullJudge {
	j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: p}, byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
	for _, id := range osds {
		j.osds[id] = &cluster.OSD{ID: id, Exists: true, Up: true, In: !out}
	}
	at := time.Now()
	j.addPGs([]cephcmd.PGBrief{{PGID: d.PGID, State: d.State, Up: d.Up, Acting: d.Acting}}, []cephcmd.PGDetail{d},
		cluster.Status{State: cluster.StateOK, DataAt: at}, cluster.Status{State: cluster.StateOK, DataAt: at}, true, nil)
	return j
}

// The located rows of the truth table (CephReader, PullFinal round), where pg ls says where the objects of an active
// PG are. kept: the acting members (positions) that stay. The holders of a location set: its members and those that
// Ceph says miss no object (avail_no_missing, strays included), less backfill targets. Every replicated pool up to size
// 4, erasure coding 2+2 and 4+2, every min_size, the active states of pullTable that pg ls lists, every split of the
// acting set between the drive and elsewhere, the modes of locatedModes, and a drive that is in or out.
func TestPullTruthTableLocated(t *testing.T) {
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
	movingOff := func(state string) bool {
		return cephcmd.HasState(state, "backfilling") || cephcmd.HasState(state, "backfill_wait")
	}
	model := func(p pool, state, mode string, kept int, out bool) (PullVerdict, string) {
		unfound := strings.HasPrefix(mode, "unfound") || pullTable[state] == gUnfound
		// alone: a set that touches the drive keeps fewer than k of its own members; lost: also with avail.
		var alone, lost bool
		switch mode {
		case "all", "target", "behindD", "unfound":
			alone, lost = kept < p.k, kept < p.k
		case "behindE", "unfoundBehindE":
			alone, lost = true, true
		case "behindOne":
			left := 0 // the members of the set of the others that stay: the last member is elsewhere when one is
			if kept > 0 {
				left = kept - 1
			}
			alone, lost = left < p.k, left < p.k
		case "strayComplete":
			alone, lost = kept < p.k, kept+1 < p.k // the stray holds position 0, which is on the drive
		case "disagree":
			alone, lost = true, 1 < p.k // the first of E stays, by avail
		}
		switch {
		case lost && !unfound:
			return PullLastCopy, "L1 a location set keeps fewer than k holders (its members, and those Ceph says miss no object) without the drive"
		case kept < p.k:
			return PullMaybeLast, "L2 fewer than k acting members stay: I/O stops, and objects written since Ceph last counted have too few copies"
		case alone && unfound:
			return PullMaybeLast, "L3 unfound objects, and Ceph counts objects only on the drive: the unfound ones, or last copies"
		case alone:
			return PullMaybeLast, "L1b Ceph counts objects only on the drive and says another member misses none: which is true is not known"
		case kept < p.minSize:
			return PullStopsIO, "L6 the acting members that stay, behind or not, are fewer than min_size: I/O stops"
		case unfound || cephcmd.HasState(state, "degraded") || cephcmd.HasState(state, "undersized"):
			return PullMissing, "L7 copies are missing or objects unfound: wait"
		case out && !movingOff(state):
			return PullMissing, "O2 the drive is out and nothing moves its data off: Ceph may have nowhere to move it"
		case out:
			return PullInUse, "O1 the drive is out and its data is moving off it; every object stays"
		}
		return PullInUse, "L8 Ceph locates every object on members that stay, and they keep min_size: data is moving"
	}
	ids := caseIDs{100, 200, 700, 99}
	rows := map[string]bool{}
	cases := 0
	for _, p := range pools {
		for state, g := range pullTable {
			if g != gComplete && g != gRecovering && g != gUnfound || !cephcmd.InPGLs(state) {
				continue
			}
			for onDrive := 1; onDrive <= p.size; onDrive++ {
				for elsewhere := 0; onDrive+elsewhere <= p.size; elsewhere++ {
					for _, mode := range locatedModes {
						for _, out := range []bool{false, true} {
							if skipMode(mode, onDrive, elsewhere) {
								continue
							}
							pp := pullPool{erasure: p.erasure, k: p.k, minSize: p.minSize, known: true}
							var drive []int32
							for i := range onDrive {
								drive = append(drive, ids.drive+int32(i))
							}
							d := pgCase(ids, p.erasure, p.size, onDrive, elsewhere, state, mode)
							j := caseJudge(pp, d, drive, out)
							want, row := model(p, state, mode, elsewhere, out)
							rows[row[:strings.Index(row, " ")]] = true
							got := j.Judge(context.Background(), drive, true)
							words := !out || movingOff(state) == strings.Contains(got.Reason, "data is moving off") &&
								(row[:2] != "O2" || strings.Contains(got.Reason, "nowhere to move"))
							if got.Verdict != want || got.Reason == "" || !words {
								t.Errorf("%+v %s %s, %d on the drive, %d elsewhere, out %v: %s (%s), want %s by %s", p, state, mode, onDrive, elsewhere, out, got.Verdict, got.Reason, want, row)
							}
							wantPart := want
							if want == PullInUse {
								wantPart = PullUnknown
							}
							if part := j.Judge(context.Background(), drive, false); part.Verdict != wantPart || !part.Partial {
								t.Errorf("%+v %s %s, %d on the drive, %d elsewhere, out %v, other OSDs may be on it: %s (%s), want %s", p, state, mode, onDrive, elsewhere, out, part.Verdict, part.Reason, wantPart)
							}
							wantStale := PullUnknown
							switch want {
							case PullLastCopy, PullMaybeLast:
								wantStale = PullMaybeLast
							case PullStopsIO:
								wantStale = PullStopsIO
							}
							j.stale = "the placement groups are not current"
							if old := j.Judge(context.Background(), drive, true); old.Verdict != wantStale {
								t.Errorf("%+v %s %s, %d on the drive, %d elsewhere, out %v, old data: %s (%s), want %s", p, state, mode, onDrive, elsewhere, out, old.Verdict, old.Reason, wantStale)
							}
							cases++
						}
					}
				}
			}
		}
	}
	for _, row := range []string{"L1", "L1b", "L2", "L3", "L6", "L7", "L8", "O1", "O2"} {
		if !rows[row] {
			t.Errorf("no case of row %s", row)
		}
	}
	t.Logf("%d cases", cases)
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

// A PG that finishes its backfill between the PG list and the newer pg ls is missing from the details: it then has no
// token that pg ls lists (CephReader round 18). Before, U1 said "not known" for every disk, and the disks that hold
// it "may be the last copy".
//   - Not shown on the drive: it does not make the drive a possible stray holder.
//   - Shown on the drive, and the list said active: it is judged active+clean on the list's up set.
//   - Shown on the drive, and the list said not active: not known, its state changed between two reads.
//   - Details older than the list: not read, as before.
func TestAPGThatFinishedBetweenTwoReads(t *testing.T) {
	t.Parallel()
	at := time.Now()
	judgeAt := func(briefs []cephcmd.PGBrief, details []cephcmd.PGDetail, detailsAge time.Duration, sameEpoch bool) *PullJudge {
		j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: {k: 1, minSize: 2, known: true}},
			byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
		for id := range int32(10) {
			j.osds[id] = &cluster.OSD{ID: id, Exists: true, Up: true, In: true}
		}
		j.addPGs(briefs, details, cluster.Status{State: cluster.StateOK, DataAt: at.Add(-detailsAge)}, cluster.Status{State: cluster.StateOK, DataAt: at}, sameEpoch, nil)
		return j
	}
	judge := func(briefs []cephcmd.PGBrief, detailsAge time.Duration) *PullJudge {
		return judgeAt(briefs, []cephcmd.PGDetail{}, detailsAge, true)
	}
	finished := []cephcmd.PGBrief{
		{PGID: cephcmd.PGID{Pool: 1, PS: 0}, State: "active+remapped+backfilling", Acting: []int32{3, 0, 2}, Up: []int32{3, 0, 1}},
		{PGID: cephcmd.PGID{Pool: 1, PS: 1}, State: "active+remapped+backfill_wait", Acting: []int32{4, 5, 6}, Up: []int32{4, 5, 7}},
	}
	j := judge(finished, -time.Second)
	for osd, want := range map[int32]PullVerdict{0: PullInUse, 1: PullInUse, 3: PullInUse, 2: PullElsewhere, 6: PullElsewhere, 9: PullElsewhere} {
		if p := j.Judge(context.Background(), []int32{osd}, true); p.Verdict != want {
			t.Errorf("finished between the reads, osd.%d: %+v, want %s", osd, p, want)
		}
	}
	// The simulator decides it the same way: unharmed.
	if got := j.lossCounts(1, map[int32]bool{1: true}, true, everyPG(j)); len(got.decided) != 2 || got.canLose != 0 {
		t.Errorf("simulator: %+v", got)
	}
	// The list said not active: not known, with the cause.
	j = judge([]cephcmd.PGBrief{{PGID: cephcmd.PGID{Pool: 1}, State: "undersized+degraded+peered", Acting: []int32{0, 1}, Up: []int32{0, 1}}}, -time.Second)
	if p := j.Judge(context.Background(), []int32{0}, true); p.Verdict != PullUnknown || !strings.Contains(p.Reason, "between two reads") {
		t.Errorf("not active, changed: %+v", p)
	}
	if p := j.Judge(context.Background(), []int32{9}, true); p.Verdict != PullElsewhere {
		t.Errorf("not active, changed, osd.9: %+v", p)
	}
	// Details older than the list do not tell.
	j = judge(finished, time.Second)
	if p := j.Judge(context.Background(), []int32{0}, true); p.Verdict != PullUnknown || !strings.Contains(p.Reason, "read before") {
		t.Errorf("older details: %+v", p)
	}
	// Another OSD map between the reads: by the epochs, or by a PG of both reads whose up set moved. Not judged clean.
	moved := cephcmd.PGDetail{PGID: cephcmd.PGID{Pool: 1, PS: 2}, State: "active+undersized+degraded", Acting: []int32{8, 9}, Up: []int32{8, 9}}
	for name, j := range map[string]*PullJudge{
		"epochs":   judgeAt(finished, nil, -time.Second, false),
		"up moved": judgeAt(append(slices.Clone(finished), cephcmd.PGBrief{PGID: moved.PGID, State: "active+clean", Acting: []int32{8, 9, 7}, Up: []int32{8, 9, 7}}), []cephcmd.PGDetail{moved}, -time.Second, true),
	} {
		if p := j.Judge(context.Background(), []int32{1}, true); p.Verdict != PullUnknown || !strings.Contains(p.Reason, "changed its state between two reads") {
			t.Errorf("%s, osd.1: %+v", name, p)
		}
		if p := j.Judge(context.Background(), []int32{2}, true); p.Verdict != PullUnknown || !strings.Contains(p.Reason, "between two reads") {
			t.Errorf("%s, osd.2: %+v", name, p)
		}
	}
}

// With nobackfill, norebalance or norecover set, nothing moves off an out OSD, and waiting does not help: the words say
// so. The verdict follows its PGs: the other acting members are complete, so a pull loses nothing (CephReader round
// 18). norecover pauses the recovery queue, which runs backfill too.
func TestNothingMovesOffWhileAFlagIsSet(t *testing.T) {
	t.Parallel()
	d := pgCase(caseIDs{100, 200, 700, 99}, false, 3, 1, 2, "active+remapped+backfill_wait", "all")
	for _, flags := range [][]string{nil, {"noout"}, {"norecover"}, {"nobackfill"}, {"noout", "norebalance"}} {
		j := caseJudge(pullPool{k: 1, minSize: 2, known: true}, d, []int32{100}, true)
		j.flags = flags
		p := j.Judge(context.Background(), []int32{100}, true)
		stopped := slices.ContainsFunc(flags, func(f string) bool { return f == "nobackfill" || f == "norebalance" || f == "norecover" })
		if p.Verdict != PullInUse || stopped == strings.Contains(p.Reason, "data is moving off it") ||
			stopped && !strings.Contains(p.Reason, "osd.100 is out, and Ceph does not move its data off while "+flags[len(flags)-1]+" is set") {
			t.Errorf("flags %v: %+v", flags, p)
		}
	}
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
		cluster.Status{State: cluster.StateOK, DataAt: at}, cluster.Status{State: cluster.StateOK, DataAt: at}, true, nil)
	if p := j.Judge(context.Background(), []int32{0}, true); p.Verdict != PullUnknown || !strings.Contains(p.Reason, "gave no object locations") {
		t.Errorf("without locations: %+v", p)
	}
}

// onePGSnapshot is a cluster of ten OSDs with pool 1 of one PG (size 3), which is not clean: the engine leaves it
// uncertain, and the judge of each case decides it.
func onePGSnapshot(t *testing.T, p pullPool) *cluster.Snapshot {
	t.Helper()
	var devs []dev
	for i := range 10 {
		devs = append(devs, dev{i, "hostA", "hdd"})
	}
	rules := designRules()[:1]
	pool := map[string]any{"pool": 1, "pool_name": "one", "type": 1, "size": 3, "min_size": p.minSize, "crush_rule": 0, "pg_num": 1}
	if p.erasure {
		rules = []map[string]any{{"rule_id": 0, "rule_name": "ec_osd", "type": 3, "steps": []map[string]any{
			{"op": "set_chooseleaf_tries", "num": 5}, {"op": "set_choose_tries", "num": 100},
			{"op": "take", "item_name": "default~hdd"}, {"op": "choose_indep", "num": 0, "type": "osd"}, {"op": "emit"}}}}
		pool["type"], pool["erasure_code_profile"] = 3, "ec21"
	}
	r := buildCluster(t, devs, []map[string]any{pool}, rules)
	if p.erasure {
		var dump map[string]any
		if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
			t.Fatal(err)
		}
		dump["erasure_code_profiles"] = map[string]any{"ec21": map[string]any{"k": "2", "m": "1", "plugin": "jerasure", "technique": "reed_sol_van", "crush-failure-domain": "osd"}}
		r.Set("osd_dump.json", mustJSON(dump))
	}
	r.Set("pg_dump_pgs_brief.json", bytes.ReplaceAll(r.File("pg_dump_pgs_brief.json"), []byte("active+clean"), []byte("active+recovering+degraded")))
	return snapshotOf(t, r, designFSID)
}

// The list and the simulator judge each PG with the same function. Over every state of the truth table that is not
// clean (the engine counts clean PGs), with no locations, locations whose statistics are not valid and every mode of
// the located rows, for one OSD and for sets of them, in both directions:
//   - last_copy in the list ⇔ the simulator loses data;
//   - maybe_last ⇔ the simulator can lose data (uncertain_all_lost) and proves no loss;
//   - maybe_last ⇔ the verdict may_lose_data, which is the verdict of the report too;
//   - stops_io ⇔ the verdict io_stops with nothing that can lose data;
//   - I/O stops in the list (stops_io, last_copy, or stops_io counted with maybe_last) ⇔ pgs_lose_availability > 0;
//   - in_use ⇔ the simulator is certain that the pool survives.
func TestTheListAndTheSimulatorAgree(t *testing.T) {
	t.Parallel()
	ids := caseIDs{0, 3, 6, 9}
	var osds []int32
	for id := range int32(10) {
		osds = append(osds, id)
	}
	check := &PlacementCheck{Reliability: Verified}
	cases := 0
	for _, p := range []pullPool{{k: 1, minSize: 1}, {k: 1, minSize: 2}, {erasure: true, k: 2, minSize: 2}, {erasure: true, k: 2, minSize: 3}} {
		p.known = true
		snap := onePGSnapshot(t, p)
		for state, g := range pullTable {
			if g == gClean {
				continue
			}
			for onDrive := 1; onDrive <= 3; onDrive++ {
				for elsewhere := 0; onDrive+elsewhere <= 3; elsewhere++ {
					for _, mode := range append([]string{"state", "invalid"}, locatedModes...) {
						if skipMode(mode, onDrive, elsewhere) {
							continue
						}
						d := pgCase(ids, p.erasure, 3, onDrive, elsewhere, state, mode)
						j := caseJudge(p, d, osds, false)
						drive := osds[:onDrive]
						list := j.Judge(context.Background(), drive, true)
						rep, err := simulateLoss(context.Background(), snap, check, LossRequest{Mode: LossPermanent, OSDs: drive}, j)
						if err != nil {
							t.Fatal(err)
						}
						row := rep.Pools[0]
						if (list.Verdict == PullLastCopy) != (row.PGsLoseData > 0) ||
							(list.Verdict == PullMaybeLast) != (row.PGsLoseData == 0 && row.UncertainAllLost > 0) ||
							(list.Verdict == PullMaybeLast) != (row.Verdict == MayLoseData) || rep.Verdict != row.Verdict ||
							(list.Verdict == PullStopsIO) != (row.Verdict == IOStops && row.UncertainAllLost == 0) ||
							(list.Verdict == PullLastCopy || list.Verdict == PullStopsIO || list.StopsIO > 0) != (row.PGsLoseAvailability > 0) ||
							(list.Verdict == PullInUse) != (row.Verdict == Survives) {
							t.Errorf("%+v %s %s, %d on the drive, %d elsewhere: list %s (%s); simulator %s, lose data %d, lose availability %d, can lose %d, uncertain %d",
								p, state, mode, onDrive, elsewhere, list.Verdict, list.Reason, row.Verdict, row.PGsLoseData, row.PGsLoseAvailability, row.UncertainAllLost, row.Uncertain)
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
// of another PG do not say that every PG is clean. Without pg ls, which OSDs hold that PG's objects is not known, so
// osd.0 may hold them as a stray: not known, with the cause (U1).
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
	if p := judge(t, r, []int32{0}, true); p.Verdict != PullUnknown || strings.Contains(p.Reason, "every placement group is clean") ||
		strings.Contains(p.Reason, "Every placement group is clean") || !strings.Contains(p.Reason, "were not read") || !strings.Contains(p.Reason, "only copy") {
		t.Fatalf("with unfound objects elsewhere: %+v", p)
	}
}

// settleCase is a snapshot whose OSD map and PG list status reports as changed since their read, during a rebalance:
// nothing failed, so the data read are settled.
func settleCase() settleFacts {
	at := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
	n := func(v int) *int { return &v }
	s := func(v int64) *int64 { return &v }
	mark := func(epoch uint32, states ...cluster.StateCount) *cluster.StatusMark {
		return &cluster.StatusMark{At: at.Add(-20 * time.Second), Epoch: epoch, OSDs: n(4), Up: n(4), In: n(4), UpSince: s(1798440000), InSince: s(1798440100),
			Checks: []string{"OSDMAP_FLAGS"}, PGStates: states}
	}
	changed := cluster.Status{State: cluster.StateStale, Cause: cluster.CauseChanged, DataAt: at.Add(-20 * time.Second)}
	states := []cluster.StateCount{{State: "active+clean", Count: 40}, {State: "active+remapped+backfilling", Count: 2}}
	return settleFacts{at: at, conn: true, status: cluster.Status{State: cluster.StateOK, DataAt: at.Add(-time.Second)},
		parts: []cluster.Status{changed, changed}, now: mark(130, states...), atMap: mark(120), atPGs: mark(120, states...),
		atDetails: mark(120, states...), mapEpoch: 125, up: 4, in: 4, osds: 4}
}

// Data that status reports as changed since their read still give a verdict, with their age, when nothing failed in
// between (Main and CephReader round 19): only a newer version, status current, the same OSDs up and in with no up or
// in change since the OSD map read, no new failure check, no new count of a bad PG state, and at most a minute old.
func TestSettledDataStillGiveAVerdict(t *testing.T) {
	t.Parallel()
	if ago, ok := settleCase().settled(); !ok || ago != 20*time.Second {
		t.Fatalf("a rebalance: %v %v", ago, ok)
	}
	for name, edit := range map[string]func(*settleFacts){
		"connection lost":    func(f *settleFacts) { f.conn = false },
		"status not current": func(f *settleFacts) { f.status.State = cluster.StateStale },
		"PG list failed": func(f *settleFacts) {
			f.parts[1] = cluster.Status{State: cluster.StateFailed, DataAt: f.parts[1].DataAt}
		},
		"OSD map interrupted":    func(f *settleFacts) { f.parts[0].Cause = cluster.CauseInterrupted },
		"an OSD down":            func(f *settleFacts) { *f.now.Up = 3 },
		"an OSD out":             func(f *settleFacts) { *f.now.In = 3 },
		"the map shows fewer up": func(f *settleFacts) { f.up = 3 },
		"one down and one up":    func(f *settleFacts) { *f.now.UpSince += 31 },
		"one out and one in":     func(f *settleFacts) { *f.now.InSince += 5 },
		// A second OSD goes down after the PG list read and before the OSD map read (CephReader round 20): the map and
		// status agree, but the PG list is from before; OSD_DOWN was there already.
		"down between the PG list and the map": func(f *settleFacts) {
			for _, m := range []*cluster.StatusMark{f.now, f.atMap, f.atPGs, f.atDetails} {
				m.Checks = append(m.Checks, "OSD_DOWN")
			}
			*f.now.Up, *f.atMap.Up, f.up = 3, 3, 3
			*f.now.UpSince, *f.atMap.UpSince = 1798440500, 1798440500
		},
		"down before the details":   func(f *settleFacts) { *f.atDetails.UpSince -= 40 },
		"status older than the map": func(f *settleFacts) { f.now.Epoch = 124 },
		"up_since not reported":     func(f *settleFacts) { f.now.UpSince = nil },
		"no mark of the map read":   func(f *settleFacts) { f.atMap = nil },
		"OSD_DOWN now":              func(f *settleFacts) { f.now.Checks = append(f.now.Checks, "OSD_DOWN") },
		"OSD_RACK_DOWN now":         func(f *settleFacts) { f.now.Checks = append(f.now.Checks, "OSD_RACK_DOWN") },
		"PG_AVAILABILITY now":       func(f *settleFacts) { f.now.Checks = append(f.now.Checks, "PG_AVAILABILITY") },
		"OBJECT_UNFOUND now":        func(f *settleFacts) { f.now.Checks = append(f.now.Checks, "OBJECT_UNFOUND") },
		"a degraded PG now": func(f *settleFacts) {
			f.now.PGStates = append(f.now.PGStates, cluster.StateCount{State: "active+undersized+degraded", Count: 1})
		},
		"a down PG now": func(f *settleFacts) {
			f.now.PGStates = append(f.now.PGStates, cluster.StateCount{State: "down", Count: 1})
		},
		"OSD_TOO_MANY_REPAIRS now": func(f *settleFacts) { f.now.Checks = append(f.now.Checks, "OSD_TOO_MANY_REPAIRS") },
		"a rising count": func(f *settleFacts) {
			f.now.PGStates = append(f.now.PGStates, cluster.StateCount{State: "active+recovery_wait+degraded", Count: 6})
			f.atPGs.PGStates = append(f.atPGs.PGStates, cluster.StateCount{State: "active+recovery_wait+degraded", Count: 5})
		},
		"an inconsistent PG now": func(f *settleFacts) {
			f.now.PGStates = append(f.now.PGStates, cluster.StateCount{State: "active+clean+inconsistent", Count: 1})
		},
		"a PG not active now": func(f *settleFacts) {
			f.now.PGStates = append(f.now.PGStates, cluster.StateCount{State: "undersized+degraded+peered", Count: 1})
		},
		"read 61 s ago":  func(f *settleFacts) { f.parts[0].DataAt = f.at.Add(-61 * time.Second) },
		"no status mark": func(f *settleFacts) { f.now = nil },
	} {
		f := settleCase()
		edit(&f)
		if ago, ok := f.settled(); ok {
			t.Errorf("%s: settled, %v", name, ago)
		}
	}
	// A failure that was there before the PG list read is not new; a bad count that did not grow neither (a swap within
	// it is the residual risk). A PG that peers after its backfill is not a failure.
	for name, edit := range map[string]func(*settleFacts){
		"the same failure and count": func(f *settleFacts) {
			for _, m := range []*cluster.StatusMark{f.now, f.atMap, f.atPGs, f.atDetails} {
				m.Checks = append(m.Checks, "OSD_DOWN")
				m.PGStates = append(m.PGStates, cluster.StateCount{State: "active+undersized+degraded", Count: 3})
			}
		},
		"a falling count": func(f *settleFacts) {
			f.now.PGStates = append(f.now.PGStates, cluster.StateCount{State: "active+recovery_wait+degraded", Count: 2})
			for _, m := range []*cluster.StatusMark{f.atMap, f.atPGs, f.atDetails} {
				m.PGStates = append(m.PGStates, cluster.StateCount{State: "active+recovery_wait+degraded", Count: 5})
			}
		},
		"details never read": func(f *settleFacts) { f.atDetails = nil },
		"a peering PG": func(f *settleFacts) {
			f.now.PGStates = append(f.now.PGStates, cluster.StateCount{State: "peering", Count: 1})
		},
		// The OSD map read 90 s ago and still current does not age the data; the PG list behind status does.
		"a current OSD map read long ago": func(f *settleFacts) {
			f.parts[0] = cluster.Status{State: cluster.StateOK, DataAt: f.at.Add(-90 * time.Second)}
		},
	} {
		f := settleCase()
		edit(&f)
		if _, ok := f.settled(); !ok {
			t.Errorf("%s: not settled", name)
		}
	}
	// Data that are current need no settling.
	f := settleCase()
	f.parts = []cluster.Status{{State: cluster.StateOK, DataAt: f.at}, {State: cluster.StateOK, DataAt: f.at}}
	if ago, ok := f.settled(); !ok || ago != 0 {
		t.Errorf("current: %v %v", ago, ok)
	}
}

// The verdict of settled data stands as computed, never better than the data read, and names the age; data that are
// not settled keep the rule for data that are not current.
func TestASettledVerdictNamesItsAge(t *testing.T) {
	t.Parallel()
	d := pgCase(caseIDs{100, 200, 700, 99}, false, 3, 1, 2, "active+remapped+backfilling", "all")
	for _, ago := range []time.Duration{0, 20 * time.Second} {
		j := caseJudge(pullPool{k: 1, minSize: 2, known: true}, d, []int32{100}, false)
		j.stale, j.readAgo = "the OSD map or the placement groups are not current", ago
		p := j.Judge(context.Background(), []int32{100}, true)
		switch {
		case ago == 0 && p.Verdict != PullUnknown:
			t.Errorf("not settled: %+v", p)
		case ago > 0 && (p.Verdict != PullInUse || p.ReadAgo != 20 || !strings.Contains(p.Reason, "read 20 s ago")):
			t.Errorf("settled: %+v", p)
		}
	}
	// A bad verdict stays as computed.
	d = pgCase(caseIDs{100, 200, 700, 99}, false, 3, 2, 1, "active+remapped+backfilling", "all")
	j := caseJudge(pullPool{k: 1, minSize: 2, known: true}, d, []int32{100, 101}, false)
	j.stale, j.readAgo = "the OSD map or the placement groups are not current", 20*time.Second
	if p := j.Judge(context.Background(), []int32{100, 101}, true); p.Verdict != PullStopsIO || p.ReadAgo != 20 {
		t.Errorf("settled, stops I/O: %+v", p)
	}
}

// A PG that peers for some seconds (R6) gives "may be the last copy" to the drives in its sets and to those Ceph's last
// pg ls located its objects on, at the same up set; to no other drive. Never located: not known for the others (U1).
func TestAPeeringPGNamesItsLastKnownHolders(t *testing.T) {
	t.Parallel()
	brief := cephcmd.PGBrief{PGID: cephcmd.PGID{Pool: 1}, State: "remapped+peering", Up: []int32{0, 1, 2}, Acting: []int32{0, 1, 3}}
	sh := func(o int32) cephcmd.PGShard { return cephcmd.PGShard{OSD: o, Shard: -1} }
	last := cephcmd.PGDetail{PGID: brief.PGID, State: "active+remapped+backfilling", Up: brief.Up, Acting: brief.Acting, Located: true, Objects: 5,
		AvailNoMissing: []cephcmd.PGShard{sh(0), sh(1), sh(3), sh(7)}, Locations: []cephcmd.PGLocation{{Shards: []cephcmd.PGShard{sh(0), sh(1), sh(3), sh(7)}, Objects: 5}}}
	now := cephcmd.PGDetail{PGID: brief.PGID, State: brief.State, Up: brief.Up, Acting: brief.Acting}
	at := time.Now()
	judge := func(known map[cephcmd.PGID]cephcmd.PGDetail) *PullJudge {
		j := &PullJudge{check: &PlacementCheck{Reliability: Verified}, pools: map[int64]pullPool{1: {k: 1, minSize: 2, known: true}},
			byOSD: map[int32][]int{}, osds: map[int32]*cluster.OSD{}}
		for id := range int32(10) {
			j.osds[id] = &cluster.OSD{ID: id, Exists: true, Up: true, In: true}
		}
		j.addPGs([]cephcmd.PGBrief{brief}, []cephcmd.PGDetail{now}, cluster.Status{State: cluster.StateOK, DataAt: at},
			cluster.Status{State: cluster.StateOK, DataAt: at}, true, known)
		return j
	}
	j := judge(map[cephcmd.PGID]cephcmd.PGDetail{brief.PGID: last})
	for osd, want := range map[int32]PullVerdict{0: PullMaybeLast, 2: PullMaybeLast, 3: PullMaybeLast, 7: PullMaybeLast, 9: PullElsewhere} {
		if p := j.Judge(context.Background(), []int32{osd}, true); p.Verdict != want {
			t.Errorf("known holders, osd.%d: %+v, want %s", osd, p, want)
		}
	}
	if got := j.lossCounts(1, map[int32]bool{9: true}, true, everyPG(j)); len(got.decided) != 1 {
		t.Errorf("simulator, osd.9: %+v", got)
	}
	// Holders known at another up set, or never: not known for the others.
	moved := last
	moved.Up = []int32{0, 1, 4}
	for name, known := range map[string]map[cephcmd.PGID]cephcmd.PGDetail{"never": nil, "another up set": {brief.PGID: moved}} {
		if p := judge(known).Judge(context.Background(), []int32{9}, true); p.Verdict != PullUnknown {
			t.Errorf("%s, osd.9: %+v", name, p)
		}
	}
}

// The last full comparison of engine and cluster is remembered for one connection (Main, CephReader round 19): a pull
// of settled data passes a check that is unverified only because the data are not current, when the last full
// comparison was verified. It ends with a new connection (a new memory), another fsid, another CRUSH version (its rules
// are in it), and any full comparison that is not verified.
func TestThePlacementMemory(t *testing.T) {
	t.Parallel()
	version := func(v uint64) *uint64 { return &v }
	snap := func(seq uint64, fsid string, crush uint64) *cluster.Snapshot {
		return &cluster.Snapshot{FSID: fsid, Seq: seq, CrushVersion: version(crush)}
	}
	verified := &PlacementCheck{Reliability: Verified, Compared: 10}
	notCurrent := &PlacementCheck{Reliability: Unverified, notCurrent: true}
	var m PlacementMemory
	if m.Verified(snap(1, "a", 3)) {
		t.Fatal("a new connection remembers")
	}
	m.Note(snap(1, "a", 3), verified)
	m.Note(snap(2, "a", 3), notCurrent)
	if !m.Verified(snap(2, "a", 3)) {
		t.Fatal("verified, then not current: forgotten")
	}
	for name, s := range map[string]*cluster.Snapshot{"another fsid": snap(3, "b", 3), "another CRUSH version": snap(3, "a", 4)} {
		if m.Verified(s) {
			t.Errorf("%s: remembered", name)
		}
	}
	// An older snapshot's check comes late: it does not overwrite a newer one.
	m.Note(snap(1, "a", 3), &PlacementCheck{Reliability: Unreliable, Compared: 10})
	if !m.Verified(snap(2, "a", 3)) {
		t.Fatal("an older check overwrote")
	}
	for name, c := range map[string]*PlacementCheck{
		"unreliable":                   {Reliability: Unreliable, Compared: 10, Differ: 1},
		"unverified, compared":         {Reliability: Unverified, Compared: 10},
		"unverified, nothing compared": {Reliability: Unverified},
	} {
		var m PlacementMemory
		m.Note(snap(1, "a", 3), verified)
		m.Note(snap(2, "a", 3), c)
		m.Note(snap(3, "a", 3), notCurrent)
		if m.Verified(snap(3, "a", 3)) {
			t.Errorf("%s, then not current: remembered", name)
		}
	}
	// Without a CRUSH version a change of the map cannot be seen: nothing is remembered.
	var n PlacementMemory
	n.Note(&cluster.Snapshot{FSID: "a", Seq: 1}, verified)
	if n.Verified(&cluster.Snapshot{FSID: "a", Seq: 2}) {
		t.Error("remembered without a CRUSH version")
	}
	// The pull of settled data with a check that is not current: in use only when the last full check was verified.
	d := pgCase(caseIDs{100, 200, 700, 99}, false, 3, 1, 2, "active+remapped+backfilling", "all")
	for _, last := range []bool{false, true} {
		j := caseJudge(pullPool{k: 1, minSize: 2, known: true}, d, []int32{100}, false)
		j.check, j.stale, j.readAgo = notCurrent, "the OSD map or the placement groups are not current", 20*time.Second
		j.LastCheck(last)
		if p := j.Judge(context.Background(), []int32{100}, true); (p.Verdict == PullInUse) != last {
			t.Errorf("last full check verified %v: %+v", last, p)
		}
	}
}

// The simulator's verdict is the worst a pull of the same OSDs says (PullRunner P2-a, P2-b): PGs that can lose their
// data make the pool and the report "may lose data", above I/O that stops in the same pool; data that are not current
// prove nothing good, and a loss only maybe.
func TestTheSimulatorSaysWhatAPullSays(t *testing.T) {
	t.Parallel()
	pools := designPools()
	for _, p := range pools {
		p["min_size"] = 2
	}
	r := buildCluster(t, designCase(), pools, designRules())
	var brief map[string]any
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	// One PG of vm-hdd with a copy on osd.0 lost its other member; Ceph has counted no object in it yet (F1).
	var row map[string]any
	for _, raw := range brief["pg_stats"].([]any) {
		pg := raw.(map[string]any)
		if strings.HasPrefix(pg["pgid"].(string), "1.") && pg["acting"].([]any)[0].(float64) == 0 {
			pg["state"], pg["acting"] = "active+undersized+degraded", []any{float64(0)}
			row = map[string]any{"pgid": pg["pgid"], "state": pg["state"], "up": pg["up"], "up_primary": pg["up_primary"], "acting": pg["acting"],
				"acting_primary": 0, "stats_invalid": false, "stat_sum": map[string]any{"num_objects": 0, "num_objects_unfound": 0},
				"avail_no_missing": []any{"0"}, "object_location_counts": []any{}}
			break
		}
	}
	if row == nil {
		t.Fatal("no PG of vm-hdd led by osd.0")
	}
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	r.Set("pg_ls.json", mustJSON(map[string]any{"pg_ready": true, "pg_stats": []any{row}}))
	snap := snapshotOf(t, r, designFSID)
	if p := judge(t, r, []int32{0}, true); p.Verdict != PullMaybeLast || p.StopsIO == 0 {
		t.Fatalf("list: %+v", p)
	}
	rep := simulate(t, snap, LossRequest{Mode: LossPermanent, OSDs: []int32{0}})
	if hdd := poolLoss(t, rep, "vm-hdd"); hdd.Verdict != MayLoseData || hdd.PGsLoseAvailability == 0 || hdd.UncertainAllLost != 1 || rep.Verdict != MayLoseData {
		t.Fatalf("simulator: %s, %+v", rep.Verdict, hdd)
	}
	// While the disks are only away, nothing is lost: I/O stops.
	if hdd := poolLoss(t, simulate(t, snap, LossRequest{Mode: LossOutage, OSDs: []int32{0}}), "vm-hdd"); hdd.Verdict != IOStops {
		t.Fatalf("outage: %+v", hdd)
	}
	// Data that are not current: a healthy pull is not known, a lost one only maybe; the simulator says the same.
	healthy := snapshotOf(t, buildCluster(t, designCase(), designPools(), designRules()), designFSID)
	check, err := CheckPlacement(context.Background(), healthy)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		osds []int32
		list PullVerdict
		sim  Verdict
	}{{[]int32{0}, PullUnknown, Uncertain}, {[]int32{4, 5}, PullMaybeLast, MayLoseData}} {
		j := NewPullJudge(healthy, check)
		j.stale = "the OSD map or the placement groups are not current"
		if p := j.Judge(context.Background(), c.osds, true); p.Verdict != c.list {
			t.Errorf("old data, list %v: %+v", c.osds, p)
		}
		rep, err := simulateLoss(context.Background(), healthy, check, LossRequest{Mode: LossPermanent, OSDs: c.osds}, j)
		if err != nil {
			t.Fatal(err)
		}
		if rep.Verdict != c.sim || slices.ContainsFunc(rep.Pools, func(p PoolLoss) bool { return p.Verdict == Survives || p.Verdict == DataLost }) {
			t.Errorf("old data, simulator %v: %s %+v", c.osds, rep.Verdict, rep.Pools)
		}
	}
}

// Every verdict says how old its data are, also data that count as current: Ceph reports a change only at its next
// status read (PullRunner P2-c). Settled data say also that Ceph reports changes since.
func TestEveryVerdictSaysHowOldItsDataAre(t *testing.T) {
	t.Parallel()
	d := pgCase(caseIDs{100, 200, 700, 99}, false, 3, 1, 2, "active+remapped+backfilling", "all")
	now := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	for _, settled := range []bool{false, true} {
		j := caseJudge(pullPool{k: 1, minSize: 2, known: true}, d, []int32{100}, false)
		j.dataAt, j.now = now.Add(-7*time.Second), func() time.Time { return now }
		if settled {
			j.stale, j.readAgo = "the OSD map or the placement groups are not current", 5*time.Second
		}
		p := j.Judge(context.Background(), []int32{100}, true)
		if p.Verdict != PullInUse || p.ReadAgo != 7 || p.ChangedSinceRead != settled || strings.Contains(p.Reason, "reports changes since") != settled {
			t.Errorf("settled %v: %+v", settled, p)
		}
	}
}

// A lost OSD that is down: Ceph has not rebuilt everything without it yet. The list says "wait", and the simulator is
// not sure either, never "survives" (PullRunner P3).
func TestADownOSDIsOneAnswer(t *testing.T) {
	t.Parallel()
	p := pullPool{k: 1, minSize: 1, known: true}
	snap := onePGSnapshot(t, p)
	var osds []int32
	for id := range int32(10) {
		osds = append(osds, id)
	}
	// The PG lost osd.9, which is down; its two members left are complete.
	d := pgCase(caseIDs{0, 3, 6, 9}, false, 3, 0, 2, "active+undersized+degraded", "all")
	j := caseJudge(p, d, osds, false)
	j.osds[9].Up = false
	if got := j.Judge(context.Background(), []int32{9}, true); got.Verdict != PullMissing {
		t.Fatalf("list: %+v", got)
	}
	rep, err := simulateLoss(context.Background(), snap, &PlacementCheck{Reliability: Verified}, LossRequest{Mode: LossPermanent, OSDs: []int32{9}}, j)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Verdict != Uncertain {
		t.Fatalf("simulator: %s %+v", rep.Verdict, rep.Pools)
	}
}

// A group whose rule cannot place every copy with the OSDs that are left does not get it back by waiting; one whose
// copies Ceph rebuilds does. It is decided for the drive's own groups (CephReader): pool A (hdd, size 3 on 3 OSDs, osd.2
// down and out) cannot place; pool B (ssd, size 3 on 4 OSDs, osd.6 down and in) recovers once osd.6 is marked out.
func TestAPullSaysWhenWaitingDoesNotHelp(t *testing.T) {
	t.Parallel()
	devs := []dev{{0, "hostA", "hdd"}, {1, "hostA", "hdd"}, {2, "hostA", "hdd"}, {3, "hostA", "ssd"}, {4, "hostA", "ssd"}, {5, "hostA", "ssd"}, {6, "hostA", "ssd"}}
	pools := []map[string]any{
		{"pool": 1, "pool_name": "a", "type": 1, "size": 3, "min_size": 1, "crush_rule": 0, "pg_num": 8},
		{"pool": 2, "pool_name": "b", "type": 1, "size": 3, "min_size": 1, "crush_rule": 1, "pg_num": 8},
	}
	r := buildCluster(t, devs, pools, designRules())
	var dump, brief map[string]any
	if err := json.Unmarshal(r.File("osd_dump.json"), &dump); err != nil {
		t.Fatal(err)
	}
	for _, o := range dump["osds"].([]any) {
		switch m := o.(map[string]any); m["osd"].(float64) {
		case 2:
			m["up"], m["in"], m["weight"] = 0, 0, 0
		case 6:
			m["up"] = 0
		}
	}
	r.Set("osd_dump.json", mustJSON(dump))
	var tree map[string]any
	if err := json.Unmarshal(r.File("osd_tree.json"), &tree); err != nil {
		t.Fatal(err)
	}
	for _, n := range tree["nodes"].([]any) {
		switch m := n.(map[string]any); m["id"].(float64) {
		case 2:
			m["status"], m["reweight"] = "down", 0
		case 6:
			m["status"] = "down"
		}
	}
	r.Set("osd_tree.json", mustJSON(tree))
	if err := json.Unmarshal(r.File("pg_dump_pgs_brief.json"), &brief); err != nil {
		t.Fatal(err)
	}
	var rows []any
	for _, row := range brief["pg_stats"].([]any) {
		pg := row.(map[string]any)
		var left []float64
		for _, o := range pg["acting"].([]any) {
			if id := o.(float64); id != 2 && id != 6 {
				left = append(left, id)
			}
		}
		if len(left) < len(pg["acting"].([]any)) || strings.HasPrefix(pg["pgid"].(string), "1.") {
			pg["state"], pg["up"], pg["acting"], pg["up_primary"], pg["acting_primary"] = "active+undersized+degraded", left, left, left[0], left[0]
			// Ceph locates every object on the members left.
			var shards []string
			for _, o := range left {
				shards = append(shards, strconv.Itoa(int(o)))
			}
			rows = append(rows, map[string]any{"pgid": pg["pgid"], "state": pg["state"], "up": left, "up_primary": left[0], "acting": left, "acting_primary": left[0],
				"stats_invalid": false, "stat_sum": map[string]any{"num_objects": 4, "num_objects_unfound": 0}, "avail_no_missing": shards,
				"object_location_counts": []any{map[string]any{"shards": strings.Join(shards, ","), "objects": 4}}})
		}
	}
	r.Set("pg_dump_pgs_brief.json", mustJSON(brief))
	r.Set("pg_ls.json", mustJSON(map[string]any{"pg_ready": true, "pg_stats": rows}))
	// A drive of pool A: none of its groups gets its copies back by waiting; osd.2 is the OSD of the cause, osd.6 is not.
	if p := judge(t, r, []int32{0}, true); p.Verdict != PullMissing || p.CannotPlace == nil || p.CannotPlace.PGs != 8 || !slices.Equal(p.CannotPlace.Down, []int32{2}) {
		t.Fatalf("pool A: %+v %+v", p, p.CannotPlace)
	}
	if p := judge(t, r, []int32{0}, true); strings.Contains(p.Reason, "yet") {
		t.Errorf("waiting is promised to pool A: %s", p.Reason)
	}
	// A drive of pool B alone: its groups recover once osd.6 is out, although pool A cannot place.
	p := judge(t, r, []int32{3}, true)
	if p.Verdict != PullMissing || p.CannotPlace != nil {
		t.Fatalf("pool B: %+v %+v", p, p.CannotPlace)
	}
}

// liveWithDown is the one-host sandbox (tentacle-live: size 3 on osd.0-2, rule sb-osd over OSDs, osd.2 alone in shelf2)
// with osd.2 down and still in, its groups undersized on the two OSDs left, and the config entries added. Sensitive, so
// that the mark-out model reads the stored configuration.
func liveWithDown(t *testing.T, config ...map[string]any) *cluster.Snapshot {
	t.Helper()
	r, err := cephcmdtest.NewRunner(filepath.Join("..", "cephcmd", "testdata", "fixtures", "tentacle-live"))
	if err != nil {
		t.Fatal(err)
	}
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
			if m := o.(map[string]any); m["osd"].(float64) == 2 {
				m["up"] = 0
			}
		}
	})
	edit("osd_tree.json", func(d map[string]any) {
		for _, n := range d["nodes"].([]any) {
			if m := n.(map[string]any); m["id"].(float64) == 2 {
				m["status"] = "down"
			}
		}
	})
	edit("status.json", func(d map[string]any) { d["osdmap"].(map[string]any)["num_up_osds"] = 2 })
	var rows []any
	edit("pg_dump_pgs_brief.json", func(d map[string]any) {
		for _, row := range d["pg_stats"].([]any) {
			pg := row.(map[string]any)
			var left []float64
			var shards []string
			for _, o := range pg["acting"].([]any) {
				if id := o.(float64); id != 2 {
					left, shards = append(left, id), append(shards, strconv.Itoa(int(id)))
				}
			}
			pg["state"], pg["up"], pg["acting"], pg["up_primary"], pg["acting_primary"] = "active+undersized+degraded", left, left, left[0], left[0]
			rows = append(rows, map[string]any{"pgid": pg["pgid"], "state": pg["state"], "up": left, "up_primary": left[0], "acting": left, "acting_primary": left[0],
				"stats_invalid": false, "stat_sum": map[string]any{"num_objects": 4, "num_objects_unfound": 0}, "avail_no_missing": shards,
				"object_location_counts": []any{map[string]any{"shards": strings.Join(shards, ","), "objects": 4}}})
		}
	})
	r.Set("pg_ls.json", mustJSON(map[string]any{"pg_ready": true, "pg_stats": rows}))
	var stored []any
	if err := json.Unmarshal(r.File("config_dump.json"), &stored); err != nil {
		t.Fatal(err)
	}
	for _, c := range config {
		stored = append(stored, c)
	}
	r.Set("config_dump.json", mustJSON(stored))
	c, err := cluster.Open(context.Background(), r, cluster.Options{ExpectedFSID: fixtureFSID, Sensitive: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func judgeSnap(t *testing.T, snap *cluster.Snapshot, osds []int32) Pull {
	t.Helper()
	check, err := CheckPlacement(context.Background(), snap)
	if err != nil {
		t.Fatal(err)
	}
	return NewPullJudge(snap, check).Judge(context.Background(), osds, true)
}

// A down OSD that is still in stays in the CRUSH result, so its groups look as if waiting helps. It does not when Ceph
// never marks it out (here: shelf2, all of it down, at mon_osd_down_out_subtree_limit shelf), nor when Ceph marks it out
// and the rule still has no room (size 3 on 3 OSDs: the sandbox as it is). CephReader on a28c38d.
func TestADownOSDThatIsInIsNotWaitedForInVain(t *testing.T) {
	t.Parallel()
	limit := map[string]any{"name": "mon_osd_down_out_subtree_limit", "section": "mon", "value": "shelf", "mask": "", "level": "advanced", "can_update_at_runtime": true}
	for name, tc := range map[string]struct {
		snap    *cluster.Snapshot
		staysIn string
	}{
		"marked out, no room": {liveWithDown(t), ""},
		"never marked out":    {liveWithDown(t, limit), "mon_osd_down_out_subtree_limit"},
	} {
		p := judgeSnap(t, tc.snap, []int32{2})
		c := p.CannotPlace
		if p.Verdict != PullMissing || c == nil || c.PGs == 0 || !slices.Equal(c.Down, []int32{2}) || c.Room {
			t.Fatalf("%s: %+v %+v", name, p, c)
		}
		if (tc.staysIn == "") != (c.StaysIn == "") || !strings.Contains(c.StaysIn, tc.staysIn) {
			t.Errorf("%s: stays in %q", name, c.StaysIn)
		}
	}
}

// Where Ceph marks the down OSD out and the rule has room without it, waiting helps: no cannot_place.
func TestADownOSDThatIsInIsWaitedForWhereAMarkOutHelps(t *testing.T) {
	t.Parallel()
	r := buildCluster(t, designCase(), designPools(), designRules())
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
			if m := o.(map[string]any); m["osd"].(float64) == 9 {
				m["up"] = 0
			}
		}
	})
	edit("osd_tree.json", func(d map[string]any) {
		for _, n := range d["nodes"].([]any) {
			if m := n.(map[string]any); m["id"].(float64) == 9 {
				m["status"] = "down"
			}
		}
	})
	var rows []any
	edit("pg_dump_pgs_brief.json", func(d map[string]any) {
		for _, row := range d["pg_stats"].([]any) {
			pg := row.(map[string]any)
			var left []float64
			var shards []string
			for _, o := range pg["acting"].([]any) {
				if id := o.(float64); id != 9 {
					left, shards = append(left, id), append(shards, strconv.Itoa(int(id)))
				}
			}
			if len(left) == len(pg["acting"].([]any)) {
				continue
			}
			pg["state"], pg["up"], pg["acting"], pg["up_primary"], pg["acting_primary"] = "active+undersized+degraded", left, left, left[0], left[0]
			rows = append(rows, map[string]any{"pgid": pg["pgid"], "state": pg["state"], "up": left, "up_primary": left[0], "acting": left, "acting_primary": left[0],
				"stats_invalid": false, "stat_sum": map[string]any{"num_objects": 4, "num_objects_unfound": 0}, "avail_no_missing": shards,
				"object_location_counts": []any{map[string]any{"shards": strings.Join(shards, ","), "objects": 4}}})
		}
	})
	r.Set("pg_ls.json", mustJSON(map[string]any{"pg_ready": true, "pg_stats": rows}))
	if p := judge(t, r, []int32{9}, true); p.Verdict != PullMissing || p.CannotPlace != nil {
		t.Fatalf("%+v %+v", p, p.CannotPlace)
	}
}
