package placement

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// doc is a mutable JSON document used to construct inputs by editing dumps.
type doc = map[string]any

func loadDoc(t testing.TB, rel string) doc {
	t.Helper()
	var d doc
	if err := json.Unmarshal(readVector(t, rel), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func marshal(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func list(d doc, key string) []any { return d[key].([]any) }

// testInputs returns the shelves_overrides documents plus an extra bucket
// (id -1000, one device), rule 50 that takes it and pool 200 that uses it,
// so that a refusal can be confined to pool 200.
func testInputs(t testing.TB) (crush, osd, tree doc) {
	crush = loadDoc(t, "osdmaps/shelves_overrides.crush_dump.json")
	osd = loadDoc(t, "osdmaps/shelves_overrides.osd_dump.json")
	tree = loadDoc(t, "osdmaps/shelves_overrides.osd_tree.json")
	crush["buckets"] = append(list(crush, "buckets"), doc{
		"id": -1000, "name": "extra", "type_id": 2, "type_name": "host", "weight": 65536,
		"alg": "straw2", "hash": "rjenkins1",
		"items": []any{doc{"id": 0, "weight": 65536, "pos": 0}, doc{"id": 1, "weight": 65536, "pos": 1}},
	})
	crush["rules"] = append(list(crush, "rules"), doc{
		"rule_id": 50, "rule_name": "extra_rule", "type": 1,
		"steps": []any{
			doc{"op": "take", "item": -1000, "item_name": "extra"},
			doc{"op": "chooseleaf_firstn", "num": 0, "type": "osd"},
			doc{"op": "emit"},
		},
	})
	var p doc
	b, _ := json.Marshal(list(osd, "pools")[0])
	_ = json.Unmarshal(b, &p)
	p["pool"] = 200
	p["pool_name"] = "extra_pool"
	p["crush_rule"] = 50
	osd["pools"] = append(list(osd, "pools"), p)
	// The tree shows the extra bucket and lists osd.0 and osd.1 a second time
	// under it with their weight there.
	nodes := list(tree, "nodes")
	nodes = append(nodes, doc{"id": -1000, "name": "extra", "type": "host", "type_id": 2, "children": []any{1, 0}})
	for _, n := range list(tree, "nodes") {
		if id := n.(doc)["id"].(float64); id == 0 || id == 1 {
			c := doc{}
			for k, v := range n.(doc) {
				c[k] = v
			}
			c["crush_weight"] = 1.0
			nodes = append(nodes, c)
		}
	}
	tree["nodes"] = nodes
	return roundTrip(t, crush), roundTrip(t, osd), roundTrip(t, tree)
}

// roundTrip normalises numbers to float64 as json.Unmarshal produces them.
// cleanOpts returns Outage options with every PG of the pool reported
// active+clean.
func cleanOpts(t testing.TB, s *Snapshot, pool int64) ProtectOptions {
	t.Helper()
	pi, err := s.Pool(pool)
	if err != nil {
		t.Fatal(err)
	}
	st := make(map[PGID]PGStatus, pi.PGNum)
	for ps := range pi.PGNum {
		st[PGID{pool, ps}] = PGStatus{State: "active+clean"}
	}
	return ProtectOptions{Mode: Outage, PGStates: st}
}

func roundTrip(t testing.TB, d doc) doc {
	var out doc
	if err := json.Unmarshal(marshal(t, d), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func findBy(l []any, key string, v float64) doc {
	for _, e := range l {
		if m := e.(doc); m[key] == v {
			return m
		}
	}
	return nil
}

func extraRule(crush doc) doc   { return findBy(list(crush, "rules"), "rule_id", 50) }
func extraBucket(crush doc) doc { return findBy(list(crush, "buckets"), "id", -1000) }
func extraPool(osd doc) doc     { return findBy(list(osd, "pools"), "pool", 200) }

func snapshotOf(t testing.TB, crush, osd, tree doc) *Snapshot {
	t.Helper()
	var tb []byte
	if tree != nil {
		tb = marshal(t, tree)
	}
	s, err := Load(marshal(t, crush), marshal(t, osd), tb, Options{Workers: 2})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return s
}

func wantReason(t *testing.T, err error, r Reason, mention string) {
	t.Helper()
	var ue *UnsupportedError
	if !errors.As(err, &ue) {
		t.Fatalf("want *UnsupportedError %s, got %v", r, err)
	}
	if ue.Reason != r {
		t.Fatalf("want reason %s, got %v", r, err)
	}
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("errors.Is(ErrUnsupported) false for %v", err)
	}
	if mention != "" && !strings.Contains(err.Error(), mention) {
		t.Fatalf("error %q does not mention %q", err, mention)
	}
}

// D-01, D-02: each refusal names its cause; other pools are still computed.
func TestRefusalsConfinedToPool(t *testing.T) {
	cases := []struct {
		name    string
		edit    func(crush, osd doc)
		reason  Reason
		mention string
	}{
		{"R1 straw", func(c, _ doc) { extraBucket(c)["alg"] = "straw" }, ReasonLegacyBucketAlg, `"straw"`},
		{"R1 uniform", func(c, _ doc) { extraBucket(c)["alg"] = "uniform" }, ReasonLegacyBucketAlg, `"uniform"`},
		{"R1 list", func(c, _ doc) { extraBucket(c)["alg"] = "list" }, ReasonLegacyBucketAlg, `"list"`},
		{"R1 tree", func(c, _ doc) { extraBucket(c)["alg"] = "tree" }, ReasonLegacyBucketAlg, `"tree"`},
		{"R1 unknown alg", func(c, _ doc) { extraBucket(c)["alg"] = "straw3" }, ReasonLegacyBucketAlg, `"straw3"`},
		{"R2 step", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"opcode": 11, "arg1": 2, "arg2": 0}}, r["steps"].([]any)...)
		}, ReasonLocalFallback, "extra_rule"},
		{"R3 type 4", func(c, _ doc) { extraRule(c)["type"] = 4 }, ReasonMSR, "extra_rule"},
		{"R3 type 5", func(c, _ doc) { extraRule(c)["type"] = 5 }, ReasonMSR, "extra_rule"},
		{"R3 choosemsr", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"op": "choosemsr", "num": 0, "type": "osd"}}, r["steps"].([]any)...)
		}, ReasonMSR, "choosemsr"},
		{"R3 opcode 14", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"opcode": 14, "arg1": 1, "arg2": 0}}, r["steps"].([]any)...)
		}, ReasonMSR, "opcode 14"},
		{"R4 hash", func(c, _ doc) { extraBucket(c)["hash"] = "rjenkins2" }, ReasonBucketHash, `"rjenkins2"`},
		{"R5 op", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"op": "frobnicate"}}, r["steps"].([]any)...)
		}, ReasonUnknownStep, `"frobnicate"`},
		{"R5 opcode 5", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"opcode": 5, "arg1": 1, "arg2": 0}}, r["steps"].([]any)...)
		}, ReasonUnknownStep, "opcode 5"},
		{"R5 opcode 1 only form", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"opcode": 1, "arg1": -1000, "arg2": 0}}, r["steps"].([]any)...)
		}, ReasonUnknownStep, "opcode 1"},
		{"R6 pool type", func(_, o doc) { extraPool(o)["type"] = 2 }, ReasonInvalidMap, "type 2"},
		{"R6 missing rule", func(_, o doc) { extraPool(o)["crush_rule"] = 99 }, ReasonInvalidMap, "rule 99"},
		{"R6 dangling bucket", func(c, _ doc) {
			b := extraBucket(c)
			b["items"] = append(b["items"].([]any), doc{"id": -2000, "weight": 65536, "pos": 2})
		}, ReasonInvalidMap, "-2000"},
		{"R6 device beyond max_devices", func(c, _ doc) {
			b := extraBucket(c)
			b["items"] = append(b["items"].([]any), doc{"id": 5000, "weight": 65536, "pos": 2})
		}, ReasonInvalidMap, "device 5000"},
		{"R6 take missing bucket", func(c, _ doc) {
			extraRule(c)["steps"].([]any)[0].(doc)["item"] = -3000
		}, ReasonInvalidMap, "-3000"},
		{"R6 take device beyond max_devices", func(c, _ doc) {
			extraRule(c)["steps"].([]any)[0].(doc)["item"] = 9999
		}, ReasonInvalidMap, "device 9999"},
		{"R6 unknown type name", func(c, _ doc) {
			extraRule(c)["steps"].([]any)[1].(doc)["type"] = "galaxy"
		}, ReasonInvalidMap, `"galaxy"`},
		{"R6 cycle", func(c, _ doc) {
			b := extraBucket(c)
			b["items"] = append(b["items"].([]any), doc{"id": -1000, "weight": 65536, "pos": 2})
		}, ReasonInvalidMap, "cycle"},
		{"R6 bucket type 0", func(c, _ doc) { extraBucket(c)["type_id"] = 0 }, ReasonInvalidMap, "type 0"},
		{"unknown rule type", func(c, _ doc) { extraRule(c)["type"] = 2 }, ReasonUnknownRuleType, "type 2"},
		{"object hash", func(_, o doc) { extraPool(o)["object_hash"] = 3 }, ReasonObjectHash, "object_hash 3"},
		{"vary_r range", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"opcode": 12, "arg1": 40, "arg2": 0}}, r["steps"].([]any)...)
		}, ReasonTunableRange, "vary_r"},
		{"tries limit", func(c, _ doc) {
			r := extraRule(c)
			r["steps"] = append([]any{doc{"op": "set_choose_tries", "num": 20000}}, r["steps"].([]any)...)
		}, ReasonTunableRange, "20000 tries"},
		{"pool size limit", func(_, o doc) { extraPool(o)["size"] = 65 }, ReasonLimit, "size 65"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			crush, osd, _ := testInputs(t)
			c.edit(crush, osd)
			// No tree: these edits deliberately break the hierarchy, which
			// the tree cross-check would refuse as a whole.
			s := snapshotOf(t, crush, osd, nil)
			_, err := s.MapPool(context.Background(), 200)
			wantReason(t, err, c.reason, c.mention)
			info, _ := s.Pool(200)
			wantReason(t, info.Err, c.reason, "")
			if _, err := s.MapPG(context.Background(), PGID{200, 0}); err == nil {
				t.Fatal("MapPG of a refused pool succeeded")
			}
			for _, id := range []int64{1, 2, 3} {
				if _, err := s.MapPool(context.Background(), id); err != nil {
					t.Fatalf("pool %d not computed: %v", id, err)
				}
			}
			cmp, err := Compare(context.Background(), s, s, CompareOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if cmp.Total.RefusedPools != 1 {
				t.Fatalf("refused pools %d", cmp.Total.RefusedPools)
			}
		})
	}
}

// R2 through the tunable refuses every rule.
func TestRefusalLocalFallbackTunable(t *testing.T) {
	crush, osd, tree := testInputs(t)
	crush["tunables"].(doc)["choose_local_fallback_tries"] = 5
	s := snapshotOf(t, crush, osd, tree)
	for _, id := range []int64{1, 2, 3, 200} {
		_, err := s.MapPool(context.Background(), id)
		wantReason(t, err, ReasonLocalFallback, "choose_local_fallback_tries")
	}
}

// R7: acting refused per PG, raw and up still exact.
func TestRefusalECOptimizedTemp(t *testing.T) {
	crush, osd, tree := testInputs(t)
	p2 := findBy(list(osd, "pools"), "pool", 2)
	p2["flags"] = p2["flags"].(float64) + flagECOptimization
	s := snapshotOf(t, crush, osd, tree)
	base := loadScenario(t, "shelves_overrides", "shelves_overrides.osd_dump.json", Options{})
	pm, err := s.MapPool(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	bm, _ := base.MapPool(context.Background(), 2)
	refused := 0
	for ps := range pm.PGCount() {
		m, _ := pm.PG(ps)
		b, _ := bm.PG(ps)
		if canonical(Mapping{Raw: m.Raw, RawPrimary: m.RawPrimary, Up: m.Up, UpPrimary: m.UpPrimary}) !=
			canonical(Mapping{Raw: b.Raw, RawPrimary: b.RawPrimary, Up: b.Up, UpPrimary: b.UpPrimary}) {
			t.Fatalf("%s raw/up changed", m.PG)
		}
		_, hasTemp := s.osd.pgTemp[m.PG]
		if hasTemp {
			refused++
			wantReason(t, m.ActingErr, ReasonECOptimizedTemp, m.PG.String())
			if m.Acting != nil || m.ActingPrimary != -1 {
				t.Fatalf("%s acting not cleared", m.PG)
			}
		} else if m.ActingErr != nil || canonical(m) != canonical(b) {
			t.Fatalf("%s: unexpected change %v", m.PG, m.ActingErr)
		}
	}
	if refused == 0 {
		t.Fatal("no PG with pg_temp in pool 2")
	}
	_, err = s.Protects(context.Background(), 2, GroupByBucketType("rack"), ProtectOptions{Mode: Outage, DataShards: 4})
	wantReason(t, err, ReasonECOptimizedTemp, "")
	cmp, err := Compare(context.Background(), s, s, CompareOptions{Pools: []int64{2}})
	if err != nil {
		t.Fatal(err)
	}
	wantReason(t, cmp.Pools[0].Err, ReasonECOptimizedTemp, "")
	one, err := s.MapPG(context.Background(), PGID{2, 0x1e})
	if err != nil {
		t.Fatal(err)
	}
	wantReason(t, one.ActingErr, ReasonECOptimizedTemp, "")
}

// D-01 via CrushMap.DoRule.
func TestDoRuleRefusals(t *testing.T) {
	crush, _, _ := testInputs(t)
	extraBucket(crush)["alg"] = "list"
	m, err := ParseCrushMap(marshal(t, crush))
	if err != nil {
		t.Fatal(err)
	}
	_, err = m.DoRule(context.Background(), 50, 1, 3, nil, 0)
	wantReason(t, err, ReasonLegacyBucketAlg, "rule 50")
	if _, err := m.DoRule(context.Background(), 0, 1, 3, nil, 0); err != nil {
		t.Fatal(err)
	}
	_, err = m.DoRule(context.Background(), 77, 1, 3, nil, 0)
	wantReason(t, err, ReasonInvalidMap, "rule 77")
	_, err = m.DoRule(context.Background(), 0, 1, maxResult+1, nil, 0)
	wantReason(t, err, ReasonLimit, "")
	if m.RuleError(50) == nil || m.RuleError(0) != nil || !errors.Is(m.RuleError(77), ErrNotFound) {
		t.Fatal("RuleError")
	}
}

// Pool too large for the configured limit.
func TestRefusalPGLimit(t *testing.T) {
	crush, osd, tree := testInputs(t)
	s, err := Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{MaxPGsPerPool: 64})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.MapPool(context.Background(), 1)
	wantReason(t, err, ReasonLimit, "pg_num 128")
}

// D-02 and strict decoding: malformed documents are errors, never panics.
func TestDecodeErrors(t *testing.T) {
	type edit struct {
		name string
		doc  string // crush, osd, tree
		f    func(d doc)
		path string
	}
	edits := []edit{
		{"no buckets", "crush", func(d doc) { delete(d, "buckets") }, "buckets"},
		{"no choose_args", "crush", func(d doc) { delete(d, "choose_args") }, "choose_args"},
		{"no tunable", "crush", func(d doc) { delete(d["tunables"].(doc), "chooseleaf_stable") }, "tunables.chooseleaf_stable"},
		{"bucket id positive", "crush", func(d doc) { list(d, "buckets")[0].(doc)["id"] = 3 }, "buckets[0]"},
		{"duplicate bucket", "crush", func(d doc) { d["buckets"] = append(list(d, "buckets"), list(d, "buckets")[0]) }, "duplicate bucket"},
		{"item weight negative", "crush", func(d doc) {
			list(d, "buckets")[0].(doc)["items"].([]any)[0].(doc)["weight"] = -1
		}, "buckets"},
		{"pos mismatch", "crush", func(d doc) {
			list(d, "buckets")[0].(doc)["items"].([]any)[0].(doc)["pos"] = 7
		}, "pos 7"},
		{"sparse devices", "crush", func(d doc) { list(d, "devices")[0].(doc)["id"] = 500 }, "devices[0]"},
		{"weight_set length", "crush", func(d doc) {
			d["choose_args"] = doc{"-1": []any{doc{"bucket_id": -1, "weight_set": []any{[]any{1.0}}}}}
		}, "weight_set"},
		{"choose_args bad bucket", "crush", func(d doc) {
			d["choose_args"] = doc{"-1": []any{doc{"bucket_id": -4000}}}
		}, "-4000"},
		{"choose_args key", "crush", func(d doc) { d["choose_args"] = doc{"x": []any{}} }, "not an integer"},
		{"step without op", "crush", func(d doc) {
			list(d, "rules")[0].(doc)["steps"] = []any{doc{"num": 1}}
		}, "neither op nor opcode"},
		{"no fsid", "osd", func(d doc) { delete(d, "fsid") }, "fsid"},
		{"no pg_temp", "osd", func(d doc) { delete(d, "pg_temp") }, "pg_temp"},
		{"reweight > 1", "osd", func(d doc) { list(d, "osds")[0].(doc)["weight"] = 1.5 }, "weight"},
		{"osd beyond max_osd", "osd", func(d doc) { list(d, "osds")[0].(doc)["osd"] = 99 }, "max_osd"},
		{"duplicate osd", "osd", func(d doc) { d["osds"] = append(list(d, "osds"), list(d, "osds")[0]) }, "duplicate osd"},
		{"bad pgid", "osd", func(d doc) { list(d, "pg_temp")[0].(doc)["pgid"] = "1.zz" }, "pgid"},
		{"duplicate pgid", "osd", func(d doc) { d["pg_temp"] = append(list(d, "pg_temp"), list(d, "pg_temp")[0]) }, "duplicate pgid"},
		{"primary_temp odd", "osd", func(d doc) { d["primary_temp"] = []any{"1.0"} }, "odd"},
		{"primary_temp object bad", "osd", func(d doc) { d["primary_temp"] = []any{doc{"pgid": "1.0"}} }, "primary_temp[0]"},
		{"min_size > size", "osd", func(d doc) { list(d, "pools")[0].(doc)["min_size"] = 9 }, "min_size"},
		{"pg_num 0", "osd", func(d doc) { list(d, "pools")[0].(doc)["pg_num"] = 0 }, "pg_num"},
		{"tree reweight differs", "tree", func(d doc) {
			for _, n := range list(d, "nodes") {
				if n.(doc)["id"] == 10.0 {
					n.(doc)["reweight"] = 0.125
				}
			}
		}, "osd.10 differs"},
		{"tree no nodes", "tree", func(d doc) { delete(d, "nodes") }, "nodes"},
	}
	for _, e := range edits {
		t.Run(e.name, func(t *testing.T) {
			crush, osd, tree := testInputs(t)
			e.f(map[string]doc{"crush": crush, "osd": osd, "tree": tree}[e.doc])
			_, err := Load(marshal(t, crush), marshal(t, osd), marshal(t, tree), Options{})
			var de *DecodeError
			if !errors.As(err, &de) {
				t.Fatalf("want *DecodeError, got %v", err)
			}
			if !strings.Contains(err.Error(), e.path) {
				t.Fatalf("error %q does not mention %q", err, e.path)
			}
		})
	}
}

// D-03 primary_temp in object form; D-04 unknown and ignored keys.
func TestDecodeVariants(t *testing.T) {
	crush, osd, tree := testInputs(t)
	base := snapshotOf(t, crush, osd, tree)

	flat := list(osd, "primary_temp")
	var objs []any
	for i := 0; i < len(flat); i += 2 {
		objs = append(objs, doc{"pgid": flat[i], "osd": flat[i+1]})
	}
	osd["primary_temp"] = objs
	osd["some_future_key"] = doc{"x": 1}
	crush["another_future_key"] = []any{1, 2}
	for _, p := range list(osd, "pools") {
		p.(doc)["pg_num_target"] = 4
		p.(doc)["pg_placement_num_target"] = 8
		p.(doc)["pg_num_pending"] = 2
		p.(doc)["unknown_pool_key"] = "x"
	}
	delete(osd, "pg_upmap_primaries") // older point releases
	alt := snapshotOf(t, crush, osd, tree)
	for _, id := range []int64{1, 3} {
		a, err := base.MapPool(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		b, err := alt.MapPool(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for ps := range a.PGCount() {
			ma, _ := a.PG(ps)
			mb, _ := b.PG(ps)
			_, prim := base.osd.upmapPrimaries[ma.PG]
			if !prim && canonical(ma) != canonical(mb) {
				t.Fatalf("%s differs: %s vs %s", ma.PG, canonical(ma), canonical(mb))
			}
		}
	}
}

// D-05: weight_set entries >= 256.0 mark results approximate.
func TestApproximateWeightSet(t *testing.T) {
	d := loadDoc(t, "osdmaps/shelves_args.crush_dump.json")
	osd := loadDoc(t, "osdmaps/shelves_args.osd_dump.json")
	tree := loadDoc(t, "osdmaps/shelves_args.osd_tree.json")
	s := snapshotOf(t, d, osd, tree)
	pm, _ := s.MapPool(context.Background(), 1)
	if pm.Approximate() {
		t.Fatal("small weights marked approximate")
	}
	entry := d["choose_args"].(doc)["1"].([]any)[0].(doc)
	ws := entry["weight_set"].([]any)[0].([]any)
	ws[0] = 300.5
	s = snapshotOf(t, d, osd, tree)
	pm, _ = s.MapPool(context.Background(), 1)
	if !pm.Approximate() {
		t.Fatal("weight 300.5 not marked approximate")
	}
	other, _ := s.MapPool(context.Background(), 3)
	if other.Approximate() {
		t.Fatal("pool using set -1 marked approximate")
	}
	m := s.CrushMap()
	r, err := m.DoRule(context.Background(), 0, 1, 3, nil, 1)
	if err != nil || !r.Approximate {
		t.Fatalf("DoRule approximate %v %v", r.Approximate, err)
	}
}

// Without osd tree the reweight of OSD 20 (in CRUSH, not existing) is
// assumed 0; exactly the PGs that depend on it are flagged. OSD 20 gets a
// CRUSH weight so that CRUSH reaches it.
func TestMissingTreeFlagsUncertain(t *testing.T) {
	crush := loadDoc(t, "osdmaps/shelves_states.crush_dump.json")
	for _, b := range list(crush, "buckets") {
		for _, it := range b.(doc)["items"].([]any) {
			if it.(doc)["id"] == 20.0 {
				it.(doc)["weight"] = 65536.0
			}
		}
	}
	osd := loadDoc(t, "osdmaps/shelves_states.osd_dump.json")
	tree := loadDoc(t, "osdmaps/shelves_states.osd_tree.json")
	for _, n := range list(tree, "nodes") {
		if n.(doc)["id"] == 20.0 {
			n.(doc)["crush_weight"] = 1.0
		}
	}
	exact := snapshotOf(t, crush, osd, tree)
	s := snapshotOf(t, crush, osd, nil)
	info, _ := s.OSD(20)
	if !info.ReweightUnknown || info.Exists {
		t.Fatalf("osd.20 %+v", info)
	}
	if info, _ := exact.OSD(20); info.ReweightUnknown || info.Reweight != 0x10000 {
		t.Fatalf("osd.20 with tree %+v", info)
	}
	uncertain, wrong := 0, 0
	for _, p := range s.Pools() {
		pm, err := s.MapPool(context.Background(), p.ID)
		if err != nil {
			t.Fatal(err)
		}
		em, _ := exact.MapPool(context.Background(), p.ID)
		if em.AssumedReweightPGs() != 0 {
			t.Fatal("uncertain PGs with osd tree")
		}
		for ps := range pm.PGCount() {
			m, _ := pm.PG(ps)
			e, _ := em.PG(ps)
			same := canonical(m) == canonical(e)
			if m.AssumedReweight {
				uncertain++
				if !same {
					wrong++
				}
				continue
			}
			if !same {
				t.Fatalf("%s not flagged but differs", m.PG)
			}
		}
	}
	if uncertain == 0 || wrong == 0 {
		t.Fatalf("uncertain %d wrong %d", uncertain, wrong)
	}
	t.Logf("%d uncertain PGs, %d of them differ from the exact result", uncertain, wrong)
}

func itoa(v int64) string { b, _ := json.Marshal(v); return string(b) }
