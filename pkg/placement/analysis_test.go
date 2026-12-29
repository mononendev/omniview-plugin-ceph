package placement

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func healthy(t testing.TB) *Snapshot {
	return loadScenario(t, "shelves_healthy", "shelves_healthy.osd_dump.json", Options{})
}

func TestDeriveOSDChanges(t *testing.T) {
	s := healthy(t)
	before, _ := s.MapPool(context.Background(), 1)
	b0, _ := before.PG(0)
	victim := b0.Up[0]
	d, err := s.Derive(context.Background(), MarkDown(victim), MarkOut(victim))
	if err != nil {
		t.Fatal(err)
	}
	if d.Key().Changes != "osd."+itoa(int64(victim))+" down; osd."+itoa(int64(victim))+" out" {
		t.Fatalf("key %+v", d.Key())
	}
	if d.Key().FSID != s.Key().FSID || d.Key().Epoch != s.Key().Epoch {
		t.Fatal("fsid/epoch changed")
	}
	if info, _ := s.OSD(victim); !info.Up || info.Reweight == 0 {
		t.Fatal("parent snapshot modified")
	}
	after, _ := d.MapPool(context.Background(), 1)
	a0, _ := after.PG(0)
	if slices.Contains(a0.Up, victim) || slices.Contains(a0.Raw, victim) {
		t.Fatalf("victim still mapped: %v", a0)
	}
	again, _ := s.MapPool(context.Background(), 1)
	if m, _ := again.PG(0); canonical(m) != canonical(b0) {
		t.Fatal("parent results changed")
	}
	// down only: raw keeps it, up drops it
	dd, _ := s.Derive(context.Background(), MarkDown(victim))
	m, _ := dd.MapPG(context.Background(), PGID{1, 0})
	if !slices.Contains(m.Raw, victim) || slices.Contains(m.Up, victim) {
		t.Fatalf("down: %v", m)
	}
	// errors
	if _, err := s.Derive(context.Background(), MarkOut(9999)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing osd: %v", err)
	}
	if _, err := s.Derive(context.Background(), SetReweight(1, 1.5)); err == nil {
		t.Fatal("reweight 1.5 accepted")
	}
	// chained derive keeps the full description
	d2, _ := d.Derive(context.Background(), SetPrimaryAffinity(3, 0.5))
	if !strings.HasSuffix(d2.Key().Changes, "; osd.3 primary-affinity 0.5") || !strings.HasPrefix(d2.Key().Changes, d.Key().Changes) {
		t.Fatalf("chained key %q", d2.Key().Changes)
	}
}

func TestDerivePoolChangesShareCache(t *testing.T) {
	s := healthy(t)
	for _, p := range s.Pools() {
		if _, err := s.MapPool(context.Background(), p.ID); err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.Derive(context.Background(), SetPoolRule(1, 2), SetPoolSize(3, 2, 1))
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range d.pools {
		shared := d.slots[i] == s.slots[i]
		if (p.id == 1 || p.id == 3) == shared {
			t.Fatalf("pool %d shared=%v", p.id, shared)
		}
	}
	pi, _ := d.Pool(1)
	if pi.CrushRule != 2 {
		t.Fatal("rule not changed")
	}
	if pi, _ := s.Pool(1); pi.CrushRule != 0 {
		t.Fatal("parent pool changed")
	}
	pm, _ := d.MapPool(context.Background(), 3)
	for ps := range pm.PGCount() {
		m, _ := pm.PG(ps)
		if len(m.Up) > 2 {
			t.Fatalf("size 2 pool has %v", m.Up)
		}
	}
	c, err := Compare(context.Background(), s, d, CompareOptions{Pools: []int64{3}})
	if err != nil {
		t.Fatal(err)
	}
	if c.Total.ShardsMoved != 0 {
		t.Fatalf("shrinking size moved %d shards", c.Total.ShardsMoved)
	}
	if _, err := s.Derive(context.Background(), SetPoolRule(1, 999)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing rule: %v", err)
	}
	if _, err := s.Derive(context.Background(), SetPoolSize(1, 2, 3)); err == nil {
		t.Fatal("min_size > size accepted")
	}
	// growing size moves shards and nothing is below size afterwards (enough hosts)
	g, _ := s.Derive(context.Background(), SetPoolSize(1, 4, 2))
	c, _ = Compare(context.Background(), s, g, CompareOptions{Pools: []int64{1}})
	if c.Total.ShardsMoved < int(c.Total.PGs) {
		t.Fatalf("size 3->4 moved %d shards for %d PGs", c.Total.ShardsMoved, c.Total.PGs)
	}
}

func TestDeriveCrushEdits(t *testing.T) {
	s := healthy(t)
	// SetCrushWeight 0: device never selected, ancestors updated, exact
	// (proven by the upmap_cleanup crush_weight vectors).
	d, err := s.Derive(context.Background(), SetCrushWeight(5, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Approximations()) != 0 {
		t.Fatalf("approximations %v", d.Approximations())
	}
	for _, p := range d.Pools() {
		pm, err := d.MapPool(context.Background(), p.ID)
		if err != nil {
			t.Fatal(err)
		}
		for ps := range pm.PGCount() {
			m, _ := pm.PG(ps)
			if slices.Contains(m.Raw, 5) {
				t.Fatalf("%s uses zero-weight osd.5", m.PG)
			}
		}
	}
	for _, b := range d.crush.buckets {
		if b == nil {
			continue
		}
		for i, it := range b.items {
			if c := d.crush.bucket(it); c != nil {
				var sum uint32
				for _, w := range c.weights {
					sum += w
				}
				orig := s.crush.bucket(it)
				var osum uint32
				for _, w := range orig.weights {
					osum += w
				}
				if orig.weights != nil && osum == s.crush.buckets[-1-int(b.id)].weights[i] && sum != b.weights[i] {
					t.Fatalf("bucket %s entry for %s not recomputed", b.name, c.name)
				}
			}
		}
	}
	// Original map untouched.
	if s.crush.buckets[0] == d.crush.buckets[0] && slices.Contains(s.crush.buckets[0].items, 5) {
		t.Fatal("edited bucket shared")
	}

	// MoveBucket: move a host to another rack; shadows follow.
	host, rack := findMove(t, s.crush)
	mv, err := s.Derive(context.Background(), MoveBucket(host, rack))
	if err != nil {
		t.Fatal(err)
	}
	if !contains(mv.crush.bucket(rack).items, host) {
		t.Fatal("host not in new rack")
	}
	hb := s.crush.bucket(host)
	for _, b := range mv.crush.buckets {
		if b != nil && strings.HasPrefix(b.name, hb.name+"~") {
			class := strings.TrimPrefix(b.name, hb.name+"~")
			id, _ := mv.crush.BucketID(mv.crush.bucket(rack).name + "~" + class)
			if !contains(mv.crush.bucket(id).items, b.id) {
				t.Fatalf("shadow %s not moved", b.name)
			}
		}
	}
	pr, err := mv.Protects(context.Background(), 1, GroupByBucketType("rack"), cleanOpts(t, mv, 1))
	if err != nil {
		t.Fatal(err)
	}
	if pr.Approximate {
		t.Fatal("verified move marked approximate")
	}
	for _, r := range s.crush.buckets {
		if r != nil && !isShadow(r) && r.id != host && inSubtree(s.crush, r.id, host) {
			if _, err := s.Derive(context.Background(), MoveBucket(r.id, host)); err == nil {
				t.Fatalf("moving %s into its own descendant accepted", r.name)
			}
		}
	}

	// ReplaceCrushMap with the same map: nothing moves, exact.
	same, err := s.Derive(context.Background(), ReplaceCrushMap(loadCrushMap(t, "osdmaps/shelves_healthy.crush_dump.json")))
	if err != nil {
		t.Fatal(err)
	}
	c, _ := Compare(context.Background(), s, same, CompareOptions{})
	if c.Total.PGsMoved != 0 || c.Approximate {
		t.Fatalf("replace with same map: %+v", c.Total)
	}

	// choose_args maps refuse CRUSH edits.
	args := loadScenario(t, "shelves_args", "shelves_args.osd_dump.json", Options{})
	_, err = args.Derive(context.Background(), SetCrushWeight(1, 2))
	var ue *UnsupportedError
	if !errors.As(err, &ue) || ue.Reason != ReasonUnverifiedEdit {
		t.Fatalf("choose_args edit: %v", err)
	}
}

// findMove returns a host and a rack that is not its parent.
func findMove(t *testing.T, m *CrushMap) (int32, int32) {
	hostT, _ := m.TypeID("host")
	rackT, _ := m.TypeID("rack")
	for _, r := range m.buckets {
		if r == nil || r.typ != rackT || isShadow(r) {
			continue
		}
		for _, h := range m.buckets {
			if h != nil && h.typ == hostT && !isShadow(h) && !inSubtree(m, r.id, h.id) {
				return h.id, r.id
			}
		}
	}
	t.Fatal("no host/rack pair")
	return 0, 0
}

func TestCompareMovesAndBytes(t *testing.T) {
	s := healthy(t)
	osds, err := s.OSDsUnder(mustBucket(t, s.crush, "host"))
	if err != nil || len(osds) == 0 {
		t.Fatalf("OSDsUnder: %v %v", osds, err)
	}
	var changes []Change
	for _, o := range osds {
		changes = append(changes, MarkDown(o))
	}
	down, _ := s.Derive(context.Background(), changes...)
	sizes := map[PGID]uint64{}
	for ps := range uint32(128) {
		sizes[PGID{1, ps}] = 1000
	}
	c, err := Compare(context.Background(), s, down, CompareOptions{ShardBytes: sizes, Pools: []int64{1, 2}})
	if err != nil {
		t.Fatal(err)
	}
	p1 := c.Pools[0]
	// a downed host only removes OSDs from up: nothing to receive, PGs below size
	if p1.ShardsMoved != 0 || len(p1.BelowSize) == 0 {
		t.Fatalf("down host: moved %d below %d", p1.ShardsMoved, len(p1.BelowSize))
	}
	for _, b := range p1.BelowSize {
		if !b.Newly || b.After != 2 {
			t.Fatalf("shortfall %+v", b)
		}
	}
	if len(c.Pools[1].BelowSize) == 0 {
		t.Fatal("EC pool without holes after host down")
	}
	// out as well: data moves to new OSDs, bytes estimated
	for _, o := range osds {
		changes = append(changes, MarkOut(o))
	}
	out, _ := s.Derive(context.Background(), changes...)
	c, err = Compare(context.Background(), s, out, CompareOptions{ShardBytes: sizes, Pools: []int64{1}})
	if err != nil {
		t.Fatal(err)
	}
	p1 = c.Pools[0]
	if p1.PGsMoved == 0 || p1.BytesMoved != uint64(p1.ShardsMoved)*1000 || p1.PGsWithoutSize != 0 {
		t.Fatalf("out host: %+v", c.Total)
	}
	for _, mv := range p1.Moved {
		n := 0
		for _, o := range mv.Target {
			if !slices.Contains(mv.Source, o) {
				n++
			}
		}
		if n != mv.ShardsMoved || !mv.SizeKnown {
			t.Fatalf("move %+v", mv)
		}
	}
	// different clusters are refused
	other, _ := s.Derive(context.Background())
	other.key.FSID = "other"
	if _, err := Compare(context.Background(), s, other, CompareOptions{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("different fsid: %v", err)
	}
}

func mustBucket(t *testing.T, m *CrushMap, typ string) int32 {
	tid, _ := m.TypeID(typ)
	for _, b := range m.buckets {
		if b != nil && b.typ == tid && !isShadow(b) && len(b.items) > 0 {
			return b.id
		}
	}
	t.Fatalf("no %s", typ)
	return 0
}

// Protects from actual placements, including a physical shelf shared by the
// disks of two hosts (a grouping CRUSH does not know).
func TestProtectsSharedShelf(t *testing.T) {
	s := healthy(t)
	ctx := context.Background()
	byHost, err := s.Protects(ctx, 1, GroupByBucketType("host"), cleanOpts(t, s, 1))
	if err != nil {
		t.Fatal(err)
	}
	if byHost.MinDistinctGroups != 3 {
		t.Fatalf("rep_host pool: min distinct hosts %d", byHost.MinDistinctGroups)
	}
	for _, g := range byHost.Groups {
		if len(g.Unavailable) != 0 || len(g.NoCopyReachable) != 0 || len(g.Lost) != 0 {
			t.Fatalf("one host loss hurts %s: %+v", g.Group, g)
		}
	}
	// Two hosts whose disks sit in one physical shelf.
	hostT, _ := s.crush.TypeID("host")
	var hosts []*bucket
	for _, b := range s.crush.buckets {
		if b != nil && b.typ == hostT && !isShadow(b) && len(b.items) > 0 {
			hosts = append(hosts, b)
		}
	}
	groups := map[int32]string{}
	for i, h := range hosts {
		osds, _ := s.OSDsUnder(h.id)
		name := h.name
		if i < 2 {
			name = "physical-shelf-A"
		}
		for _, o := range osds {
			groups[o] = name
		}
	}
	pr, err := s.Protects(ctx, 1, GroupByOSD(groups), cleanOpts(t, s, 1))
	if err != nil {
		t.Fatal(err)
	}
	// brute force
	pm, _ := s.MapPool(ctx, 1)
	var want []PGID
	minDistinct := 99
	for ps := range pm.PGCount() {
		m, _ := pm.PG(ps)
		inShelf, distinct := 0, map[string]bool{}
		for _, o := range m.Acting {
			distinct[groups[o]] = true
			if groups[o] == "physical-shelf-A" {
				inShelf++
			}
		}
		minDistinct = min(minDistinct, len(distinct))
		if len(m.Acting) >= 2 && len(m.Acting)-inShelf < 2 {
			want = append(want, m.PG)
		}
	}
	if len(want) == 0 {
		t.Fatal("no PG has two copies in the shared shelf; test map too small")
	}
	if pr.MinDistinctGroups != minDistinct || minDistinct != 2 {
		t.Fatalf("min distinct %d (brute force %d)", pr.MinDistinctGroups, minDistinct)
	}
	var got []PGID
	for _, g := range pr.Groups {
		if g.Group == "physical-shelf-A" {
			got = g.Unavailable
			if len(g.NoCopyReachable) != 0 {
				t.Fatal("replicated size 3 loses data with one shelf")
			}
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("lose availability %v, brute force %v", got, want)
	}
	// unassigned OSD
	delete(groups, pm.r.set(2, 0)[0])
	if _, err := s.Protects(ctx, 1, GroupByOSD(groups), cleanOpts(t, s, 1)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unassigned osd: %v", err)
	}
}

func TestProtectsErasure(t *testing.T) {
	s := loadScenario(t, "shelves_overrides", "shelves_overrides.osd_dump.json", Options{})
	ctx := context.Background()
	// profile name is empty in the fixture: refuse unless DataShards is given
	_, err := s.Protects(ctx, 2, GroupByBucketType("host"), cleanOpts(t, s, 2))
	var ue *UnsupportedError
	if !errors.As(err, &ue) || ue.Reason != ReasonDataShards {
		t.Fatalf("want data shards refusal, got %v", err)
	}
	opts := cleanOpts(t, s, 2)
	opts.DataShards = 4
	pr, err := s.Protects(ctx, 2, GroupByBucketType("osd"), opts)
	if err != nil {
		t.Fatal(err)
	}
	pm, _ := s.MapPool(ctx, 2)
	for _, g := range pr.Groups {
		for _, pg := range g.NoCopyReachable {
			m, _ := pm.PG(pg.PS)
			if countReal(m.Acting) != 4 {
				t.Fatalf("%s loses data with %d shards", pg, countReal(m.Acting))
			}
		}
		for _, pg := range g.Unavailable {
			m, _ := pm.PG(pg.PS)
			if countReal(m.Acting) != pr.MinSize {
				t.Fatalf("%s loses availability with %d shards", pg, countReal(m.Acting))
			}
		}
	}
	// profile from the dump
	crush, osd, tree := testInputs(t)
	findBy(list(osd, "pools"), "pool", 2)["erasure_code_profile"] = "default"
	findBy(list(osd, "pools"), "pool", 2)["size"] = 4.0
	findBy(list(osd, "pools"), "pool", 2)["min_size"] = 3.0
	s2 := snapshotOf(t, crush, osd, tree)
	pr, err = s2.Protects(ctx, 2, GroupByBucketType("rack"), cleanOpts(t, s2, 2))
	if err != nil || pr.DataShards != 2 {
		t.Fatalf("profile k: %v %v", pr, err)
	}
	osd["erasure_code_profiles"].(doc)["default"].(doc)["plugin"] = "lrc"
	s3 := snapshotOf(t, crush, osd, tree)
	if _, err := s3.Protects(ctx, 2, GroupByBucketType("rack"), cleanOpts(t, s3, 2)); !errors.As(err, &ue) || ue.Reason != ReasonDataShards {
		t.Fatalf("lrc: %v", err)
	}
}

// Behaviour confirmed by the specification author (questions.md Q5) but not
// covered by a reference vector: chooseleaf indep to type 0 keeps a rejected
// (out) device in its leaf slot when no later round fills the slot, while
// choose indep leaves a hole.
func TestIndepLeafKeepsRejectedDevice(t *testing.T) {
	build := func(op string) *CrushMap {
		d := doc{
			"devices": []any{doc{"id": 0, "name": "osd.0"}, doc{"id": 1, "name": "osd.1"}},
			"types":   []any{doc{"type_id": 0, "name": "osd"}, doc{"type_id": 1, "name": "host"}},
			"buckets": []any{doc{"id": -1, "name": "h", "type_id": 1, "alg": "straw2", "hash": "rjenkins1",
				"items": []any{doc{"id": 0, "weight": 65536}, doc{"id": 1, "weight": 65536}}}},
			"rules": []any{doc{"rule_id": 0, "type": 3, "steps": []any{
				doc{"op": "take", "item": -1}, doc{"op": op, "num": 0, "type": "osd"}, doc{"op": "emit"}}}},
			"tunables": doc{"choose_local_tries": 0, "choose_local_fallback_tries": 0, "choose_total_tries": 50,
				"chooseleaf_descend_once": 1, "chooseleaf_vary_r": 1, "chooseleaf_stable": 1},
			"choose_args": doc{},
		}
		m, err := ParseCrushMap(marshal(t, d))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	rw := []uint32{0, 0x10000}
	leaf, plain := build("chooseleaf_indep"), build("choose_indep")
	for x := range uint32(64) {
		l, err := leaf.DoRule(context.Background(), 0, x, 2, rw, 0)
		if err != nil {
			t.Fatal(err)
		}
		p, _ := plain.DoRule(context.Background(), 0, x, 2, rw, 0)
		if !slices.Contains(p.Items, NoOSD) || !slices.Contains(p.Items, 1) {
			t.Fatalf("choose indep x=%d: %v", x, p.Items)
		}
		if !slices.Contains(l.Items, 0) || !slices.Contains(l.Items, 1) {
			t.Fatalf("chooseleaf indep x=%d: %v", x, l.Items)
		}
	}
}

// Q4: an erasure pg_temp whose members are all down gives an all-hole acting
// set (it is not "empty").
func TestECTempAllDown(t *testing.T) {
	crush, osd, tree := testInputs(t)
	osd["pg_temp"] = append(list(osd, "pg_temp"), doc{"pgid": "2.30", "osds": []any{3.0, NoOSD}})
	osd["pg_temp"] = append(list(osd, "pg_temp"), doc{"pgid": "1.30", "osds": []any{3.0}})
	s := snapshotOf(t, crush, osd, tree)
	m, err := s.MapPG(context.Background(), PGID{2, 0x30})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Acting) != 2 || m.Acting[0] != NoOSD || m.Acting[1] != NoOSD || m.ActingPrimary != -1 {
		t.Fatalf("EC all-down temp: %v", m)
	}
	r, _ := s.MapPG(context.Background(), PGID{1, 0x30})
	if !slices.Equal(r.Acting, r.Up) || r.ActingPrimary != r.UpPrimary {
		t.Fatalf("replicated all-down temp: %v", r)
	}
}

func TestObjectPG(t *testing.T) {
	var v struct {
		Pools []struct {
			ID         int64  `json:"id"`
			PGNum      uint32 `json:"pg_num"`
			ObjectHash string `json:"object_hash"`
		} `json:"pools"`
		Objects []struct {
			Name string            `json:"name"`
			PGs  map[string][2]any `json:"pgs"`
		} `json:"objects"`
	}
	loadJSON(t, "intermediate/object_to_pg.json", &v)
	// Build pools with the listed pg_num and hash on top of shelves_healthy.
	crush := loadDoc(t, "osdmaps/shelves_healthy.crush_dump.json")
	osd := loadDoc(t, "osdmaps/shelves_healthy.osd_dump.json")
	tmpl := list(osd, "pools")[0].(doc)
	var pools []any
	for _, p := range v.Pools {
		np := doc{}
		for k, val := range tmpl {
			np[k] = val
		}
		np["pool"] = float64(p.ID)
		np["pg_num"] = float64(p.PGNum)
		np["pg_placement_num"] = float64(p.PGNum)
		np["object_hash"] = map[string]float64{"rjenkins": 2, "linux": 1}[p.ObjectHash]
		pools = append(pools, np)
	}
	osd["pools"] = pools
	s := snapshotOf(t, crush, osd, nil)
	n := 0
	for _, o := range v.Objects {
		for pid, want := range o.PGs {
			id := int64(0)
			for _, c := range pid {
				id = id*10 + int64(c-'0')
			}
			pg, err := s.ObjectPG(id, ObjectLocator{Name: o.Name})
			if err != nil {
				t.Fatal(err)
			}
			if float64(pg.PS) != want[0].(float64) {
				t.Errorf("%q pool %d: pg %d want %v", o.Name, id, pg.PS, want[0])
			}
			n++
		}
	}
	if n != 444 {
		t.Fatalf("%d cases, want 444", n)
	}
	if pgMask(1) != 0 || pgMask(2) != 1 || pgMask(3) != 3 || pgMask(100) != 127 || pgMask(1024) != 1023 || pgMask(1025) != 2047 {
		t.Fatal("mask")
	}
}

// A-06: seed formula.
func TestPlacementSeed(t *testing.T) {
	p := &pool{id: 7, pgNum: 100, pgpNum: 96, flags: flagHashPSPool}
	for ps := range uint32(100) {
		if got, want := placementSeed(p, ps), hash2(stableMod(ps, 96, 127), 7); got != want {
			t.Fatalf("ps %d", ps)
		}
	}
	p.flags = 0
	if placementSeed(p, 5) != 12 || placementSeed(p, 97) != stableMod(97, 96, 127)+7 {
		t.Fatal("legacy seed")
	}
}

// A-05: straw2 two-item decisions.
func TestStraw2Decisions(t *testing.T) {
	var v struct {
		Cases [][4]uint64 `json:"cases"`
	}
	loadJSON(t, "intermediate/straw2_two_item_decisions.json", &v)
	if len(v.Cases) != 520 {
		t.Fatalf("%d cases", len(v.Cases))
	}
	ln, _ := lnTablesOnce()
	m := &CrushMap{maxDevices: 2}
	w := newWork(m, &ln.all)
	for _, c := range v.Cases {
		b := &bucket{id: -1, items: []int32{0, 1}, weights: []uint32{uint32(c[1]), uint32(c[2])}}
		if got := w.straw2(b, uint32(c[0]), 0, 0); uint64(got) != c[3] {
			t.Errorf("x=%d w=%d,%d: got %d want %d", c[0], c[1], c[2], got, c[3])
		}
	}
}

// A rule that emits a bucket id: CRUSH returns it, the OSD map stage removes
// it as a non-existent OSD (SPEC 14.1).
func TestRuleEmittingBucket(t *testing.T) {
	crush, osd, tree := testInputs(t)
	extraRule(crush)["steps"] = []any{doc{"op": "take", "item": -1000.0}, doc{"op": "emit"}}
	s := snapshotOf(t, crush, osd, tree)
	r, err := s.CrushMap().DoRule(context.Background(), 50, 1, 3, nil, 0)
	if err != nil || !slices.Equal(r.Items, []int32{-1000}) {
		t.Fatalf("DoRule %v %v", r.Items, err)
	}
	m, err := s.MapPG(context.Background(), PGID{200, 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Raw) != 0 || len(m.Up) != 0 || m.RawPrimary != -1 || m.UpPrimary != -1 {
		t.Fatalf("bucket leaked into sets: %+v", m)
	}
}
