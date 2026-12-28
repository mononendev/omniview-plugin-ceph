package analysis

import (
	"bytes"
	"context"
	"strings"
	"testing"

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
