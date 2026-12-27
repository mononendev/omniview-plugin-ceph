package placement

import (
	"context"
	"slices"
	"testing"
)

// An erasure-coded acting set can hold one OSD at two positions (pg_temp
// [0,0,1]: shards 0 and 1 on osd.0). Each position is a different chunk:
// with k=2, losing osd.0 leaves 1 chunk (data unreachable), losing osd.1
// leaves 2 chunks (readable). A replicated set [0,0,1] is still two copies.
func TestRepeatedOSDPositions(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 16)
	crush["rules"] = append(list(crush, "rules"), doc{"rule_id": 1.0, "rule_name": "ec", "type": 3.0, "steps": []any{
		doc{"op": "take", "item": -1.0}, doc{"op": "chooseleaf_indep", "num": 0.0, "type": "host"}, doc{"op": "emit"}}})
	osd["pools"] = append(list(osd, "pools"), doc{"pool": 2.0, "pool_name": "ec21", "type": 3.0, "size": 3.0,
		"min_size": 2.0, "crush_rule": 1.0, "object_hash": 2.0, "pg_num": 16.0, "pg_placement_num": 16.0, "flags": 1.0})
	osd["pg_temp"] = []any{doc{"pgid": "2.3", "osds": []any{0.0, 0.0, 1.0}}, doc{"pgid": "1.3", "osds": []any{0.0, 0.0, 1.0}}}
	s := snapshotOf(t, crush, osd, tree)
	ctx := context.Background()
	ec, rep := PGID{2, 3}, PGID{1, 3}
	if m, _ := s.MapPG(ctx, ec); !slices.Equal(m.Acting, []int32{0, 0, 1}) {
		t.Fatalf("acting %v", m.Acting)
	}
	opts := cleanOpts(t, s, 2)
	opts.DataShards = 2
	pr, err := s.Protects(ctx, 2, GroupByBucketType("osd"), opts)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(pr.AlreadyUnavailable, ec) || slices.Contains(pr.AlreadyNoCopyReachable, ec) {
		t.Fatal("3 chunks counted as fewer")
	}
	for _, g := range pr.Groups {
		lost := slices.Contains(g.NoCopyReachable, ec)
		unavailable := slices.Contains(g.Unavailable, ec)
		switch g.Group {
		case "osd.0":
			if !lost || !unavailable {
				t.Fatalf("losing osd.0 (2 chunks) leaves 1 of k=2: %+v", g)
			}
		case "osd.1":
			if lost || unavailable {
				t.Fatalf("losing osd.1 (1 chunk) leaves 2 chunks: %+v", g)
			}
		}
	}
	// Replicated: [0,0,1] is two copies; min_size 2.
	pr, err = s.Protects(ctx, 1, GroupByBucketType("osd"), cleanOpts(t, s, 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range pr.Groups {
		if (g.Group == "osd.0" || g.Group == "osd.1") && !slices.Contains(g.Unavailable, rep) {
			t.Fatalf("replicated: losing %s leaves one copy: %+v", g.Group, g)
		}
	}
	// Compare counts positions for EC: after osd.0 goes down the up set of
	// 2.3 is short, and the acting set before held 3 chunks (Newly).
	d, err := s.Derive(ctx, MarkDown(int32(m3Raw(t, s, ec))))
	if err != nil {
		t.Fatal(err)
	}
	c, err := Compare(ctx, s, d, CompareOptions{Pools: []int64{2}})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range c.Pools[0].BelowSize {
		if b.PG == ec && (b.Before != 3 || !b.Newly) {
			t.Fatalf("compare shortfall %+v", b)
		}
	}
	if got := countHolders([]int32{0, 0, 1}, true); got != 3 {
		t.Fatalf("EC holders %d", got)
	}
	if got := countHolders([]int32{0, 0, 1}, false); got != 2 {
		t.Fatalf("replicated holders %d", got)
	}
}

func m3Raw(t *testing.T, s *Snapshot, pg PGID) int32 {
	m, err := s.MapPG(context.Background(), pg)
	if err != nil {
		t.Fatal(err)
	}
	return m.Up[0]
}
