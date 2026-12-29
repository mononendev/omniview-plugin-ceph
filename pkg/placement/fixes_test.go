package placement

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

// synthCluster builds dumps of hosts×perHost OSDs (weight 1.0), one root,
// rule 0 `chooseleaf firstn 0 type host`, and one replicated pool 1 of size
// 3 with pg_num pgs. OSD 2h+i is in host h.
func synthCluster(hosts, perHost int, pgs int) (crush, osd, tree doc) {
	n := hosts * perHost
	var devices, buckets, rootItems, osds, xinfo, nodes []any
	var rootChildren []any
	for h := range hosts {
		var items, children []any
		for i := range perHost {
			o := h*perHost + i
			devices = append(devices, doc{"id": o, "name": "osd." + itoa(int64(o))})
			items = append(items, doc{"id": o, "weight": 65536, "pos": i})
			children = append([]any{o}, children...)
			osds = append(osds, doc{"osd": o, "up": 1, "in": 1, "weight": 1.0, "primary_affinity": 1.0})
			xinfo = append(xinfo, doc{"osd": o, "old_weight": 0})
			nodes = append(nodes, doc{"id": o, "name": "osd." + itoa(int64(o)), "type": "osd", "type_id": 0,
				"crush_weight": 1.0, "exists": 1, "status": "up", "reweight": 1.0, "primary_affinity": 1.0})
		}
		id := -2 - h
		buckets = append(buckets, doc{"id": id, "name": "host" + itoa(int64(h)), "type_id": 1, "alg": "straw2",
			"hash": "rjenkins1", "items": items})
		rootItems = append(rootItems, doc{"id": id, "weight": 65536 * perHost, "pos": h})
		rootChildren = append([]any{id}, rootChildren...)
		nodes = append(nodes, doc{"id": id, "name": "host" + itoa(int64(h)), "type": "host", "type_id": 1, "children": children})
	}
	buckets = append(buckets, doc{"id": -1, "name": "default", "type_id": 2, "alg": "straw2", "hash": "rjenkins1", "items": rootItems})
	nodes = append(nodes, doc{"id": -1, "name": "default", "type": "root", "type_id": 2, "children": rootChildren})
	crush = doc{
		"devices": devices,
		"types":   []any{doc{"type_id": 0, "name": "osd"}, doc{"type_id": 1, "name": "host"}, doc{"type_id": 2, "name": "root"}},
		"buckets": buckets,
		"rules": []any{doc{"rule_id": 0, "rule_name": "rep", "type": 1, "steps": []any{
			doc{"op": "take", "item": -1}, doc{"op": "chooseleaf_firstn", "num": 0, "type": "host"}, doc{"op": "emit"}}}},
		"tunables": doc{"choose_local_tries": 0, "choose_local_fallback_tries": 0, "choose_total_tries": 50,
			"chooseleaf_descend_once": 1, "chooseleaf_vary_r": 1, "chooseleaf_stable": 1},
		"choose_args": doc{},
	}
	osd = doc{
		"fsid": "synthetic", "epoch": 10, "max_osd": n,
		"pools": []any{doc{"pool": 1, "pool_name": "rep", "type": 1, "size": 3, "min_size": 2, "crush_rule": 0,
			"object_hash": 2, "pg_num": pgs, "pg_placement_num": pgs, "flags": 1}},
		"osds": osds, "osd_xinfo": xinfo,
		"pg_upmap": []any{}, "pg_upmap_items": []any{}, "pg_upmap_primaries": []any{}, "pg_temp": []any{}, "primary_temp": []any{},
	}
	tree = doc{"nodes": nodes, "stray": []any{}}
	return roundTripAny(crush), roundTripAny(osd), roundTripAny(tree)
}

func roundTripAny(d doc) doc {
	b, err := json.Marshal(d)
	if err != nil {
		panic(err)
	}
	var out doc
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func hostOf(o int32) int32 { return o / 2 }

// P1.1: an upmap item that puts two copies in one host after a change is
// removed, as the monitor does; the PG falls back to its raw set. Shape:
// hosts of two OSDs, size 3, raw [a, o0, b], item a→X valid before; after
// `osd out o0` the new raw holds X's host partner, so the item is dropped.
func TestUpmapCleanupDuplicateDomainAfterOut(t *testing.T) {
	crush, osd, tree := synthCluster(5, 2, 256)
	base := snapshotOf(t, crush, osd, tree)
	pm, err := base.MapPool(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	type cand struct {
		ps       uint32
		from, to int32
		out      int32
	}
	var found *cand
search:
	for ps := range pm.PGCount() {
		m, _ := pm.PG(ps)
		if len(m.Raw) != 3 {
			continue
		}
		for _, out := range m.Raw[1:] {
			d, _ := base.Derive(context.Background(), MarkOut(out))
			after, _ := d.MapPG(context.Background(), PGID{1, ps})
			for to := int32(0); to < 10; to++ {
				if slices.ContainsFunc(m.Raw, func(o int32) bool { return hostOf(o) == hostOf(to) }) {
					continue // the item would be invalid already
				}
				from := m.Raw[0]
				if !slices.Contains(after.Raw, from) || slices.Contains(after.Raw, to) {
					continue
				}
				if slices.ContainsFunc(after.Raw, func(o int32) bool { return o != from && hostOf(o) == hostOf(to) }) {
					found = &cand{ps, from, to, out}
					break search
				}
			}
		}
	}
	if found == nil {
		t.Fatal("no PG of the required shape")
	}
	osd["pg_upmap_items"] = []any{doc{"pgid": "1." + psHex(found.ps), "mappings": []any{doc{"from": float64(found.from), "to": float64(found.to)}}}}
	s := snapshotOf(t, crush, osd, tree)
	before, _ := s.MapPG(context.Background(), PGID{1, found.ps})
	if !slices.Contains(before.Up, found.to) {
		t.Fatalf("item not applied before the change: %v", before)
	}
	d, err := s.Derive(context.Background(), MarkOut(found.out))
	if err != nil {
		t.Fatal(err)
	}
	after, _ := d.MapPG(context.Background(), PGID{1, found.ps})
	if !slices.Equal(after.Up, after.Raw) || slices.Contains(after.Up, found.to) {
		t.Fatalf("item %d→%d kept after out osd.%d: raw %v up %v", found.from, found.to, found.out, after.Raw, after.Up)
	}
	if _, ok := d.upmapItems[PGID{1, found.ps}]; ok {
		t.Fatal("entry still in the table")
	}
	pmd, _ := d.MapPool(context.Background(), 1)
	if pmd.Approximate() || len(d.Approximations()) != 0 {
		t.Fatalf("verified cleanup marked approximate: %v", d.Approximations())
	}
	// The parent keeps its table.
	if _, ok := s.upmapItems[PGID{1, found.ps}]; !ok {
		t.Fatal("parent table modified")
	}
	// Down is not examined by the cleanup: the entry stays.
	down, _ := s.Derive(context.Background(), MarkDown(found.out))
	if _, ok := down.upmapItems[PGID{1, found.ps}]; !ok || len(down.Approximations()) != 0 {
		t.Fatal("MarkDown removed the upmap entry")
	}
}

func psHex(v uint32) string { return PGID{0, v}.String()[2:] }

// P1.1 on balancer-generated upmaps: after any change the published tables
// are clean (a second cleanup changes nothing) and no up set holds an out
// OSD through an upmap entry.
func TestUpmapCleanupBalanced(t *testing.T) {
	s := loadScenario(t, "shelves_balanced", "shelves_balanced.osd_dump.json", Options{})
	if len(s.upmapItems) == 0 {
		t.Fatal("no balancer upmaps")
	}
	host := mustBucket(t, s.crush, "host")
	for _, changes := range [][]Change{
		{MarkOut(0)}, {MarkOut(13), MarkOut(22)}, {SetReweight(5, 0)}, {SetCrushWeight(7, 0)},
		{SetPoolSize(1, 2, 0)}, {MoveBucket(host, mustRack(t, s, host))}, {MarkDown(4)},
	} {
		d, err := s.Derive(context.Background(), changes...)
		if err != nil {
			t.Fatal(err)
		}
		again := *d
		changed, err := again.cleanUpmaps(context.Background())
		if err != nil || len(changed) != 0 {
			t.Fatalf("%s: second cleanup changed %v (%v)", d.Key().Changes, changed, err)
		}
		for pg := range d.upmapItems {
			m, err := d.MapPG(context.Background(), pg)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range m.Up {
				if o != NoOSD && d.rw[o] == 0 {
					t.Fatalf("%s: %s up %v holds out osd.%d", d.Key().Changes, pg, m.Up, o)
				}
			}
		}
	}
}

func mustRack(t *testing.T, s *Snapshot, host int32) int32 {
	rackT, _ := s.crush.TypeID("rack")
	for _, b := range s.crush.buckets {
		if b != nil && b.typ == rackT && !isShadow(b) && !inSubtree(s.crush, b.id, host) {
			return b.id
		}
	}
	t.Fatal("no rack")
	return 0
}

// P2.8: `ceph osd in` restores the saved old weight.
func TestMarkInRestoresOldWeight(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	list(osd, "osds")[3].(doc)["weight"] = 0.0
	list(osd, "osds")[3].(doc)["in"] = 0.0
	list(osd, "osd_xinfo")[3].(doc)["old_weight"] = 0.5
	for _, n := range list(tree, "nodes") {
		if n.(doc)["id"] == 3.0 {
			n.(doc)["reweight"] = 0.0
		}
	}
	s := snapshotOf(t, crush, osd, tree)
	d, _ := s.Derive(context.Background(), MarkIn(3))
	if info, _ := d.OSD(3); info.Reweight != 0x8000 {
		t.Fatalf("osd.3 in: reweight %#x, want 0x8000", info.Reweight)
	}
	// without a saved weight: 1.0
	d, _ = s.Derive(context.Background(), MarkIn(3), MarkOut(3), MarkIn(3))
	if info, _ := d.OSD(3); info.Reweight != 0x8000 {
		t.Fatalf("out/in round trip: %#x", info.Reweight)
	}
	d, _ = s.Derive(context.Background(), SetReweight(1, 0.25), MarkOut(1), MarkIn(1))
	if info, _ := d.OSD(1); info.Reweight != 0x4000 {
		t.Fatalf("osd.1 out/in: %#x, want 0x4000", info.Reweight)
	}
	d, _ = s.Derive(context.Background(), MarkOut(2), MarkIn(2))
	if info, _ := d.OSD(2); info.Reweight != 0x10000 {
		t.Fatalf("osd.2: %#x", info.Reweight)
	}
	// raw old_weight form
	list(osd, "osd_xinfo")[3].(doc)["old_weight"] = 16384.0
	s = snapshotOf(t, crush, osd, tree)
	d, _ = s.Derive(context.Background(), MarkIn(3))
	if info, _ := d.OSD(3); info.Reweight != 16384 {
		t.Fatalf("raw old_weight: %#x", info.Reweight)
	}
}

// P3: user inputs are truncated to 16.16 (0.3 → 19660), dumped values are
// rounded (0.8999939 → 58982).
func TestWeightConversion(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	s := snapshotOf(t, crush, osd, tree)
	d, err := s.Derive(context.Background(), SetReweight(1, 0.3), SetPrimaryAffinity(2, 0.3), SetCrushWeight(4, 0.3))
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := d.OSD(1); info.Reweight != 19660 {
		t.Fatalf("reweight 0.3 → %d", info.Reweight)
	}
	if info, _ := d.OSD(2); info.PrimaryAffinity != 19660 {
		t.Fatalf("affinity 0.3 → %d", info.PrimaryAffinity)
	}
	b := d.crush.bucket(-4)
	if b.weights[0] != 19660 {
		t.Fatalf("crush weight 0.3 → %d", b.weights[0])
	}
	if v, _ := fixed16(0.8999939); v != 58982 {
		t.Fatalf("dumped 0.8999939 → %d", v)
	}
}

// P3: primary_temp -1 means no entry.
func TestPrimaryTempMinusOne(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	osd["primary_temp"] = []any{"1.0", -1.0, "1.1", 2.0}
	s := snapshotOf(t, crush, osd, tree)
	m, _ := s.MapPG(context.Background(), PGID{1, 0})
	if m.ActingPrimary != m.UpPrimary || m.ActingPrimary == -1 {
		t.Fatalf("primary_temp -1 applied: %+v", m)
	}
	m, _ = s.MapPG(context.Background(), PGID{1, 1})
	if m.ActingPrimary != 2 {
		t.Fatalf("primary_temp 2 not applied: %+v", m)
	}
	osd["primary_temp"] = []any{doc{"pgid": "1.0", "osd": -1.0}}
	s = snapshotOf(t, crush, osd, tree)
	if m, _ := s.MapPG(context.Background(), PGID{1, 0}); m.ActingPrimary != m.UpPrimary {
		t.Fatalf("object form -1: %+v", m)
	}
}

// P3: a non-existent OSD outside the CRUSH map used as an upmap target reads
// an assumed reweight; the PG is flagged.
func TestAssumedReweightUpmapTarget(t *testing.T) {
	crush, osd, _ := synthCluster(4, 2, 32)
	osd["max_osd"] = 12.0
	s := snapshotOf(t, crush, osd, nil)
	m, _ := s.MapPG(context.Background(), PGID{1, 0})
	osd["pg_upmap_items"] = []any{doc{"pgid": "1.0", "mappings": []any{doc{"from": float64(m.Raw[0]), "to": 10.0}}}}
	s = snapshotOf(t, crush, osd, nil)
	m, _ = s.MapPG(context.Background(), PGID{1, 0})
	if !m.AssumedReweight {
		t.Fatalf("upmap target osd.10 (not existing, not in crush) not flagged: %+v", m)
	}
	if other, _ := s.MapPG(context.Background(), PGID{1, 1}); other.AssumedReweight {
		t.Fatal("unrelated PG flagged")
	}
	if !s.Unverified() {
		t.Fatal("snapshot without tree not unverified")
	}
}

// P3: Protects counts distinct OSDs: a pg_temp naming one OSD twice is one copy.
func TestProtectsDistinctOSDs(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	osd["pg_temp"] = []any{doc{"pgid": "1.3", "osds": []any{5.0, 5.0}}}
	s := snapshotOf(t, crush, osd, tree)
	pr, err := s.Protects(context.Background(), 1, GroupByBucketType("host"), cleanOpts(t, s, 1))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(pr.AlreadyUnavailable, PGID{1, 3}) {
		t.Fatalf("acting [5,5] counted as two copies: %v", pr.AlreadyUnavailable)
	}
	for _, g := range pr.Groups {
		if g.Group == "host2" && !slices.Contains(g.NoCopyReachable, PGID{1, 3}) {
			t.Fatalf("losing host2 leaves no copy of 1.3: %+v", g)
		}
	}
}

// P1.2, P2.4: only clean PGs count as protected; outage vs permanent loss.
func TestProtectsStatesAndModes(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	s := snapshotOf(t, crush, osd, tree)
	ctx := context.Background()
	if _, err := s.Protects(ctx, 1, GroupByBucketType("host"), ProtectOptions{}); err == nil {
		t.Fatal("missing Mode accepted")
	}
	none, err := s.Protects(ctx, 1, GroupByBucketType("host"), ProtectOptions{Mode: Outage})
	if err != nil {
		t.Fatal(err)
	}
	if none.CleanPGs != 0 || len(none.Uncertain) != 32 || none.MinDistinctGroups != 0 {
		t.Fatalf("no states: clean %d uncertain %d", none.CleanPGs, len(none.Uncertain))
	}
	opts := cleanOpts(t, s, 1)
	m0, _ := s.MapPG(ctx, PGID{1, 0})
	opts.PGStates[PGID{1, 0}] = PGStatus{State: "active+undersized+degraded"}
	opts.PGStates[PGID{1, 1}] = PGStatus{State: "active+clean", Acting: []int32{0, 2, 4}}
	delete(opts.PGStates, PGID{1, 2})
	pr, err := s.Protects(ctx, 1, GroupByBucketType("osd"), opts)
	if err != nil {
		t.Fatal(err)
	}
	m1, _ := s.MapPG(ctx, PGID{1, 1})
	wantUncertain := 2
	if !slices.Equal(m1.Acting, []int32{0, 2, 4}) {
		wantUncertain = 3
	}
	if len(pr.Uncertain) != wantUncertain || pr.CleanPGs != 32-wantUncertain {
		t.Fatalf("uncertain %v", pr.Uncertain)
	}
	for _, g := range pr.Groups {
		if g.Group == "osd."+itoa(int64(m0.Acting[0])) && g.UncertainPGs == 0 {
			t.Fatal("non-clean PG not counted per group")
		}
	}
	// size 3 minus one OSD never loses data; permanent mode with min_size
	// 3 shows unavailability but uses Lost, never NoCopyReachable.
	osd2 := roundTripAny(osd)
	list(osd2, "pools")[0].(doc)["min_size"] = 3.0
	s2 := snapshotOf(t, crush, osd2, tree)
	po := cleanOpts(t, s2, 1)
	po.Mode = PermanentLoss
	perm, err := s2.Protects(ctx, 1, GroupByBucketType("host"), po)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := 0
	for _, g := range perm.Groups {
		unavailable += len(g.Unavailable)
		if len(g.NoCopyReachable) != 0 || len(g.Lost) != 0 {
			t.Fatalf("one host lost: %+v", g)
		}
	}
	if unavailable == 0 || perm.Mode != PermanentLoss {
		t.Fatal("min_size 3: no unavailable PG")
	}
	// size 1: one host destroyed loses data (Lost), outage makes it unreachable.
	osd3 := roundTripAny(osd)
	list(osd3, "pools")[0].(doc)["size"] = 1.0
	list(osd3, "pools")[0].(doc)["min_size"] = 1.0
	s3 := snapshotOf(t, crush, osd3, tree)
	o3 := cleanOpts(t, s3, 1)
	out, _ := s3.Protects(ctx, 1, GroupByBucketType("host"), o3)
	o3.Mode = PermanentLoss
	lost, _ := s3.Protects(ctx, 1, GroupByBucketType("host"), o3)
	for i := range out.Groups {
		if len(out.Groups[i].NoCopyReachable) == 0 || len(out.Groups[i].Lost) != 0 ||
			!slices.Equal(out.Groups[i].NoCopyReachable, lost.Groups[i].Lost) || len(lost.Groups[i].NoCopyReachable) != 0 {
			t.Fatalf("modes: outage %+v permanent %+v", out.Groups[i], lost.Groups[i])
		}
	}
}

// P2.5: stretch pools refuse availability answers.
func TestStretchPoolRefusesAvailability(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	list(osd, "pools")[0].(doc)["is_stretch_pool"] = true
	s := snapshotOf(t, crush, osd, tree)
	pr, err := s.Protects(context.Background(), 1, GroupByBucketType("host"), cleanOpts(t, s, 1))
	if err != nil {
		t.Fatal(err)
	}
	var ue *UnsupportedError
	if !errors.As(pr.AvailabilityErr, &ue) || ue.Reason != ReasonStretchPool {
		t.Fatalf("AvailabilityErr %v", pr.AvailabilityErr)
	}
	for _, g := range pr.Groups {
		if g.Unavailable != nil {
			t.Fatal("availability computed for a stretch pool")
		}
	}
	d, _ := s.Derive(context.Background(), MarkDown(0), MarkDown(1))
	c, _ := Compare(context.Background(), s, d, CompareOptions{})
	if !errors.As(c.Pools[0].MinSizeErr, &ue) || c.Pools[0].BelowMinSize != nil || c.Total.BelowSize == 0 {
		t.Fatalf("compare: %+v", c.Pools[0])
	}
	// cluster-wide stretch mode
	crush2, osd2, tree2 := synthCluster(4, 2, 32)
	osd2["stretch_mode"] = doc{"stretch_mode_enabled": true}
	s2 := snapshotOf(t, crush2, osd2, tree2)
	pr, _ = s2.Protects(context.Background(), 1, GroupByBucketType("host"), cleanOpts(t, s2, 1))
	if pr.AvailabilityErr == nil {
		t.Fatal("stretch mode not refused")
	}
}

// P2.6: the three dumps must describe the same map.
func TestCrossCheckDumps(t *testing.T) {
	edits := []struct {
		name string
		f    func(crush, osd, tree doc)
	}{
		{"tree misses a bucket", func(_, _, tr doc) {
			n := list(tr, "nodes")
			for i, x := range n {
				if x.(doc)["id"] == -3.0 {
					tr["nodes"] = append(n[:i:i], n[i+1:]...)
					break
				}
			}
		}},
		{"crush weight differs", func(_, _, tr doc) {
			for _, x := range list(tr, "nodes") {
				if x.(doc)["id"] == 4.0 {
					x.(doc)["crush_weight"] = 2.0
				}
			}
		}},
		{"device moved", func(c, _, _ doc) {
			b := list(c, "buckets")
			h0, h1 := b[0].(doc), b[1].(doc)
			it := h0["items"].([]any)
			h1["items"] = append(h1["items"].([]any), doc{"id": it[1].(doc)["id"], "weight": 65536.0})
			h0["items"] = it[:1]
		}},
		{"bucket renamed", func(c, _, _ doc) { list(c, "buckets")[2].(doc)["name"] = "elsewhere" }},
		{"existing osd missing from tree", func(_, o, _ doc) {
			o["max_osd"] = 9.0
			o["osds"] = append(list(o, "osds"), doc{"osd": 8.0, "up": 1.0, "in": 1.0, "weight": 1.0, "primary_affinity": 1.0})
		}},
		{"stray not existing", func(_, _, tr doc) {
			tr["stray"] = []any{doc{"id": 9.0, "exists": 0.0, "status": "down", "reweight": 0.0, "primary_affinity": 1.0}}
		}},
	}
	for _, e := range edits {
		t.Run(e.name, func(t *testing.T) {
			crush, osd, tree := synthCluster(4, 2, 32)
			e.f(crush, osd, tree)
			_, err := Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{})
			var ue *UnsupportedError
			if !errors.As(err, &ue) || ue.Reason != ReasonInconsistentDumps {
				t.Fatalf("want inconsistent dumps, got %v", err)
			}
		})
	}
	crush, osd, tree := synthCluster(4, 2, 32)
	s := snapshotOf(t, crush, osd, tree)
	if s.Unverified() {
		t.Fatal("verified snapshot unverified")
	}
	u := snapshotOf(t, crush, osd, nil)
	pm, _ := u.MapPool(context.Background(), 1)
	c, _ := Compare(context.Background(), s, u, CompareOptions{})
	pr, _ := u.Protects(context.Background(), 1, GroupByBucketType("host"), cleanOpts(t, u, 1))
	if !u.Unverified() || !pm.Unverified() || !c.Unverified || !c.Pools[0].Unverified || !pr.Unverified {
		t.Fatal("result without tree not marked unverified")
	}
}

// P2.7: work bounds per pool and per snapshot.
func TestShardLimits(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 1024)
	s, err := Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{MaxShardsPerPool: 3000})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.MapPool(context.Background(), 1)
	var ue *UnsupportedError
	if !errors.As(err, &ue) || ue.Reason != ReasonLimit {
		t.Fatalf("per pool: %v", err)
	}
	_, err = Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{MaxShardsPerSnapshot: 3000})
	if !errors.As(err, &ue) || ue.Reason != ReasonLimit {
		t.Fatalf("per snapshot: %v", err)
	}
	s, _ = Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{MaxShardsPerSnapshot: 3100})
	if _, err := s.Derive(context.Background(), SetPoolSize(1, 4, 2)); !errors.As(err, &ue) || ue.Reason != ReasonLimit {
		t.Fatalf("derive past the limit: %v", err)
	}
}

// P2.3: data moves from the old acting set.
func TestCompareSourceIsActing(t *testing.T) {
	s := loadScenario(t, "shelves_overrides", "shelves_overrides.osd_dump.json", Options{})
	c, err := Compare(context.Background(), s, s, CompareOptions{Pools: []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	pc := c.Pools[0]
	if pc.ShardsMoved == 0 || pc.ShardsMoved != pc.ShardsPendingBefore {
		t.Fatalf("pending backfill: moved %d pending %d", pc.ShardsMoved, pc.ShardsPendingBefore)
	}
	for _, mv := range pc.Moved {
		m, _ := s.MapPG(context.Background(), mv.PG)
		if !slices.Equal(mv.Source, m.Acting) || !slices.Equal(mv.Target, m.Up) {
			t.Fatalf("%s: source %v target %v, acting %v up %v", mv.PG, mv.Source, mv.Target, m.Acting, m.Up)
		}
		if _, ok := s.osd.pgTemp[mv.PG]; !ok {
			t.Fatalf("%s moves without pg_temp", mv.PG)
		}
	}
}

// What stays approximate after Derive: pg_temp/primary_temp cleaning (not
// specified) and, on a cluster whose monitors may be Reef, the primary
// cleanup.
func TestDeriveRemainingApproximations(t *testing.T) {
	s := loadScenario(t, "shelves_overrides", "shelves_overrides.osd_dump.json", Options{})
	d, err := s.Derive(context.Background(), MarkDown(30))
	if err != nil {
		t.Fatal(err)
	}
	temp := map[int64]bool{}
	for pg := range s.osd.pgTemp {
		temp[pg.Pool] = true
	}
	for _, p := range d.Pools() {
		pm, _ := d.MapPool(context.Background(), p.ID)
		if pm.Approximate() != temp[p.ID] {
			t.Fatalf("pool %d approximate %v, has pg_temp %v: %v", p.ID, pm.Approximate(), temp[p.ID], d.Approximations())
		}
	}

	crush, osd, tree := synthCluster(4, 2, 32)
	base := snapshotOf(t, crush, osd, tree)
	m, _ := base.MapPG(context.Background(), PGID{1, 0})
	osd["pg_upmap_primaries"] = []any{doc{"pgid": "1.0", "primary_osd": float64(m.Raw[1])}}
	for _, rel := range []string{"squid", "reef"} {
		osd["require_osd_release"] = rel
		s := snapshotOf(t, crush, osd, tree)
		d, err := s.Derive(context.Background(), MarkDown(m.Raw[2]))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(d.Approximations()) != 0; got != (rel == "reef") {
			t.Fatalf("%s: approximations %v", rel, d.Approximations())
		}
		if _, ok := d.upmapPrimaries[PGID{1, 0}]; !ok {
			t.Fatalf("%s: valid primary removed", rel)
		}
	}
}
