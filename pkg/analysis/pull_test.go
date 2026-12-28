package analysis

import (
	"bytes"
	"context"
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
	for state, want := range map[string]PullVerdict{"active+recovering+degraded": PullMissing, "down": PullMaybeLast, "incomplete": PullMaybeLast} {
		r := buildCluster(t, designCase(), designPools(), designRules())
		r.Set("pg_dump_pgs_brief.json", bytes.ReplaceAll(r.File("pg_dump_pgs_brief.json"), []byte("active+clean"), []byte(state)))
		if p := judge(t, r, []int32{0}, true); p.Verdict != want || p.Reason == "" {
			t.Errorf("%s: %+v", state, p)
		}
		// Not knowing which OSDs use a drive is "may be the last copy" when PGs are not active.
		if p := judge(t, r, nil, false); want == PullMaybeLast && p.Verdict != PullMaybeLast {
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

// The truth table: every replicated pool up to size 4 and erasure coding 4+2, every min_size, PG states, and every
// number of usable copies (chunks) on the drive and elsewhere, against copies counted by hand.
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
	for minSize := 4; minSize <= 6; minSize++ {
		pools = append(pools, pool{true, 6, 4, minSize})
	}
	// The model's own reading of each state.
	states := map[string]struct{ active, clean, unfound bool }{
		"active+clean":                     {true, true, false},
		"active+undersized+degraded":       {true, false, false},
		"active+recovering+degraded":       {true, false, false},
		"active+clean+remapped":            {true, false, false},
		"down":                             {false, false, false},
		"incomplete":                       {false, false, false},
		"active+recovery_unfound+degraded": {true, false, true},
	}
	model := func(p pool, st struct{ active, clean, unfound bool }, onDrive, elsewhere int) PullVerdict {
		switch {
		case onDrive == 0:
			return PullElsewhere
		case elsewhere < p.k:
			return PullLastCopy
		case !st.active || st.unfound:
			return PullMaybeLast
		case elsewhere < p.minSize:
			return PullStopsIO
		case !st.clean:
			return PullMissing
		}
		return PullInUse
	}
	cases := 0
	for _, p := range pools {
		for state, st := range states {
			for onDrive := 0; onDrive <= p.size; onDrive++ {
				for elsewhere := 0; onDrive+elsewhere <= p.size; elsewhere++ {
					if st.clean && onDrive+elsewhere != p.size {
						continue // a clean PG has every copy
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
					for i := range p.size {
						id := int32(100 + i)
						drive = append(drive, id)
						j.osds[id] = &cluster.OSD{ID: id, Exists: true, Up: true, In: true}
					}
					j.add(pullPG{pool: 1, state: state, acting: acting, up: acting})
					got := j.Judge(context.Background(), drive, true)
					want := model(p, st, onDrive, elsewhere)
					if got.Verdict != want || got.Reason == "" {
						t.Errorf("%+v %s, %d on the drive, %d elsewhere: %s (%s), want %s", p, state, onDrive, elsewhere, got.Verdict, got.Reason, want)
					}
					cases++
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
