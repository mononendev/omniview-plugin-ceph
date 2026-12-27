package placement

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// twoBlockCluster: root default with racks A (hosts 0,1) and B (hosts 2,3),
// two OSDs per host (OSD 2h, 2h+1). Rule 0: take rack A, chooseleaf firstn
// 1 type host, emit; take default, chooseleaf firstn -1 type host, emit.
// Pool 1 has size 3, so the second block can pick the OSD of the first again.
func twoBlockCluster() (crush, osd, tree doc) {
	crush, osd, tree = synthCluster(4, 2, 128)
	b := list(crush, "buckets")
	// hosts are -2..-5; racks -6 (A: -2,-3), -7 (B: -4,-5); root -1
	b = b[:4]
	b = append(b,
		doc{"id": -6, "name": "rackA", "type_id": 2, "alg": "straw2", "hash": "rjenkins1",
			"items": []any{doc{"id": -2, "weight": 131072}, doc{"id": -3, "weight": 131072}}},
		doc{"id": -7, "name": "rackB", "type_id": 2, "alg": "straw2", "hash": "rjenkins1",
			"items": []any{doc{"id": -4, "weight": 131072}, doc{"id": -5, "weight": 131072}}},
		doc{"id": -1, "name": "default", "type_id": 3, "alg": "straw2", "hash": "rjenkins1",
			"items": []any{doc{"id": -6, "weight": 262144}, doc{"id": -7, "weight": 262144}}})
	crush["buckets"] = b
	crush["types"] = []any{doc{"type_id": 0, "name": "osd"}, doc{"type_id": 1, "name": "host"},
		doc{"type_id": 2, "name": "rack"}, doc{"type_id": 3, "name": "root"}}
	crush["rules"] = []any{doc{"rule_id": 0, "rule_name": "two", "type": 1, "steps": []any{
		doc{"op": "take", "item": -6}, doc{"op": "chooseleaf_firstn", "num": 1, "type": "host"}, doc{"op": "emit"},
		doc{"op": "take", "item": -1}, doc{"op": "chooseleaf_firstn", "num": -1, "type": "host"}, doc{"op": "emit"}}}}
	var nodes []any
	for _, n := range list(tree, "nodes") {
		if id := n.(doc)["id"].(float64); id >= -5 && id != -1 {
			nodes = append(nodes, n)
		}
	}
	nodes = append(nodes,
		doc{"id": -6, "name": "rackA", "type": "rack", "type_id": 2, "children": []any{-3, -2}},
		doc{"id": -7, "name": "rackB", "type": "rack", "type_id": 2, "children": []any{-5, -4}},
		doc{"id": -1, "name": "default", "type": "root", "type_id": 3, "children": []any{-7, -6}})
	tree["nodes"] = nodes
	return roundTripAny(crush), roundTripAny(osd), roundTripAny(tree)
}

// N1: the structure check groups distinct OSDs per failure domain. A raw
// set [x, x, y] (x picked by both blocks) with item y→z keeps the item; Ceph
// gives up [x, x, z].
func TestCleanupRepeatedOSDIsOneCopy(t *testing.T) {
	crush, osd, tree := twoBlockCluster()
	s := snapshotOf(t, crush, osd, tree)
	ctx := context.Background()
	pm, err := s.MapPool(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	var pg PGID
	var from, to int32 = -1, -1
	for ps := range pm.PGCount() {
		m, _ := pm.PG(ps)
		if len(m.Raw) != 3 || m.Raw[0] != m.Raw[1] || hostOf(m.Raw[2]) == hostOf(m.Raw[0]) {
			continue
		}
		for z := int32(0); z < 8; z++ {
			if hostOf(z) != hostOf(m.Raw[0]) && hostOf(z) != hostOf(m.Raw[2]) {
				pg, from, to = m.PG, m.Raw[2], z
				break
			}
		}
		break
	}
	if from < 0 {
		t.Fatal("no raw set with a repeated OSD")
	}
	osd["pg_upmap_items"] = []any{doc{"pgid": pg.String(), "mappings": []any{doc{"from": float64(from), "to": float64(to)}}}}
	s = snapshotOf(t, crush, osd, tree)
	before, _ := s.MapPG(ctx, pg)
	d, err := s.Derive(ctx, SetPrimaryAffinity(7, 1)) // any change runs the cleanup
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := d.upmapItems[pg]; !ok {
		t.Fatalf("%s: item %d→%d removed (raw %v)", pg, from, to, before.Raw)
	}
	after, _ := d.MapPG(ctx, pg)
	if want := []int32{before.Raw[0], before.Raw[0], to}; !slices.Equal(after.Up, want) {
		t.Fatalf("up %v, want %v", after.Up, want)
	}
	// Two distinct OSDs of one host still fail.
	rc := d.newRuleCheck(d.crush.rules[0])
	if rc.structureOK([]int32{0, 1, 4}, 3) || !rc.structureOK([]int32{0, 0, 4}, 3) {
		t.Fatal("structure check")
	}
}

// N3: a bucket linked under two parents is listed twice in `osd tree` with
// identical entries; that is accepted, different entries are refused.
func TestTreeBucketLinkedTwice(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	crush["buckets"] = append(list(crush, "buckets"), doc{"id": -10.0, "name": "second", "type_id": 2.0,
		"alg": "straw2", "hash": "rjenkins1", "items": []any{doc{"id": -2.0, "weight": 131072.0}}})
	var dup []any
	for _, n := range list(tree, "nodes") {
		if id := n.(doc)["id"].(float64); id == -2 || id == 0 || id == 1 {
			dup = append(dup, roundTripAny(n.(doc)))
		}
	}
	tree["nodes"] = append(append(list(tree, "nodes"),
		doc{"id": -10.0, "name": "second", "type": "root", "type_id": 2.0, "children": []any{-2.0}}), dup...)
	s, err := Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{})
	if err != nil {
		t.Fatalf("identical repeat refused: %v", err)
	}
	if s.Unverified() {
		t.Fatal("unverified")
	}
	for _, n := range dup {
		if n.(doc)["id"] == -2.0 {
			n.(doc)["name"] = "renamed"
		}
	}
	_, err = Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{})
	var de *DecodeError
	if !errors.As(err, &de) || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("different repeat: %v", err)
	}
}

// ecTrap: 3 hosts, an erasure-coded pool of size 64 with 9999 tries (the
// largest accepted), and upmap entries: each PG needs millions of draws.
func ecTrap(t *testing.T) (crush, osd, tree doc) {
	crush, osd, tree = synthCluster(3, 2, 8)
	crush["rules"] = append(list(crush, "rules"), doc{"rule_id": 1.0, "rule_name": "ec", "type": 3.0, "steps": []any{
		doc{"op": "set_choose_tries", "num": 9999.0}, doc{"op": "take", "item": -1.0},
		doc{"op": "chooseleaf_indep", "num": 0.0, "type": "host"}, doc{"op": "emit"}}})
	osd["pools"] = append(list(osd, "pools"), doc{"pool": 2.0, "pool_name": "ec64", "type": 3.0, "size": 64.0,
		"min_size": 33.0, "crush_rule": 1.0, "object_hash": 2.0, "pg_num": 8.0, "pg_placement_num": 8.0, "flags": 1.0})
	var items []any
	for ps := range 5 {
		items = append(items, doc{"pgid": "2." + itoa(int64(ps)), "mappings": []any{doc{"from": 0.0, "to": 1.0}}})
	}
	osd["pg_upmap_items"] = items
	return crush, osd, tree
}

// N4: the work is bounded and refused with a clear reason; Derive is
// cancellable.
func TestWorkLimits(t *testing.T) {
	crush, osd, tree := ecTrap(t)
	s := snapshotOf(t, crush, osd, tree)
	ctx := context.Background()
	start := time.Now()
	_, err := s.MapPool(ctx, 2)
	var ue *UnsupportedError
	if !errors.As(err, &ue) || ue.Reason != ReasonLimit || ue.Pool != 2 || ue.PG == "" {
		t.Fatalf("MapPool: %v", err)
	}
	if _, err2 := s.MapPool(ctx, 2); err2 == nil || err2.Error() != err.Error() {
		t.Fatalf("refusal not cached: %v", err2)
	}
	if _, err := s.MapPool(ctx, 1); err != nil {
		t.Fatalf("other pool: %v", err)
	}
	_, err = s.Derive(ctx, MarkOut(0))
	if !errors.As(err, &ue) || ue.Reason != ReasonLimit {
		t.Fatalf("Derive: %v", err)
	}
	if el := time.Since(start); el > 20*time.Second {
		t.Fatalf("limits took %v", el)
	}
	// Cancellation of Derive.
	big, _ := Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{MaxDrawsPerPG: 1 << 40, MaxDrawsPerCall: 1 << 50})
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := big.Derive(cctx, MarkOut(0)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Derive cancel: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("cancellation too slow")
	}
	// Per-call limit on an ordinary map.
	h, _ := Load(readVector(t, "osdmaps/shelves_healthy.crush_dump.json"), readVector(t, "osdmaps/shelves_healthy.osd_dump.json"),
		readVector(t, "osdmaps/shelves_healthy.osd_tree.json"), Options{MaxDrawsPerCall: 500})
	_, err = h.MapPool(ctx, 1)
	if !errors.As(err, &ue) || ue.Reason != ReasonLimit || !strings.Contains(err.Error(), "MaxDrawsPerCall") {
		t.Fatalf("per call: %v", err)
	}
	// DoRule bounds one evaluation.
	m, _ := ParseCrushMap(marshal(t, crush))
	if _, err := m.DoRule(ctx, 1, 0, 64, nil, 0); !errors.As(err, &ue) || ue.Reason != ReasonLimit {
		t.Fatalf("DoRule: %v", err)
	}
}
