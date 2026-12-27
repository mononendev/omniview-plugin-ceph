package placement

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// holesCluster mirrors the reported Squid cluster: OSD ids 8..11 do not
// exist (purged: placeholder entries in the CRUSH device list, in no bucket,
// not in the osd tree, max_osd 12). Pool 1 (size 3) has pg_upmap_items that
// name existing OSDs; pool 2 (size 2) has pg_upmap entries, two of which name
// a purged OSD, as Ceph keeps them.
func holesCluster(t *testing.T) (crush, osd, tree doc, leftover []PGID, valid PGID) {
	crush, osd, tree = synthCluster(4, 2, 32)
	for id := 8; id < 12; id++ {
		crush["devices"] = append(list(crush, "devices"), doc{"id": float64(id), "name": "device" + itoa(int64(id))})
	}
	osd["max_osd"] = 12.0
	p2 := roundTripAny(list(osd, "pools")[0].(doc))
	p2["pool"], p2["pool_name"], p2["size"], p2["min_size"] = 2.0, "two", 2.0, 1.0
	osd["pools"] = append(list(osd, "pools"), p2)
	s := snapshotOf(t, crush, osd, tree)
	// pool 1: one item per PG 0..3, raw[0] -> an OSD of a host not in raw
	var items []any
	for ps := range uint32(4) {
		m, _ := s.MapPG(context.Background(), PGID{1, ps})
		for to := int32(0); to < 8; to++ {
			if !slices.ContainsFunc(m.Raw, func(o int32) bool { return hostOf(o) == hostOf(to) }) {
				items = append(items, doc{"pgid": "1." + psHex(ps), "mappings": []any{doc{"from": float64(m.Raw[0]), "to": float64(to)}}})
				break
			}
		}
	}
	osd["pg_upmap_items"] = items
	// pool 2: [9, raw[1]] and [10, raw[1]] (purged OSD first, like 14.14
	// [32,11]); one valid list of two OSDs in other hosts.
	var upmaps []any
	for ps := range uint32(2) {
		m, _ := s.MapPG(context.Background(), PGID{2, ps})
		upmaps = append(upmaps, doc{"pgid": "2." + psHex(ps), "osds": []any{float64(9 + ps), float64(m.Raw[1])}})
		leftover = append(leftover, PGID{2, ps})
	}
	m, _ := s.MapPG(context.Background(), PGID{2, 5})
	var other []any
	for to := int32(0); to < 8 && len(other) < 2; to++ {
		if !slices.ContainsFunc(m.Raw, func(o int32) bool { return hostOf(o) == hostOf(to) }) &&
			!slices.ContainsFunc(other, func(x any) bool { return hostOf(int32(x.(float64))) == hostOf(to) }) {
			other = append(other, float64(to))
		}
	}
	upmaps = append(upmaps, doc{"pgid": "2.5", "osds": other})
	osd["pg_upmap"] = upmaps
	return crush, osd, tree, leftover, PGID{2, 5}
}

// Report 1: after a change, only PGs whose result depends on an assumed
// reweight are marked, per PG with OSD and path; pools without such entries
// are not marked, and no pool-level text claims a missing tree.
func TestAssumedReweightOnlyWhereItDecides(t *testing.T) {
	crush, osd, tree, leftover, _ := holesCluster(t)
	s := snapshotOf(t, crush, osd, tree)
	ctx := context.Background()
	for _, ch := range [][]Change{{MarkDown(0), MarkOut(0)}, {MarkDown(3), MarkOut(3)}, {MarkOut(6)}} {
		d, err := s.Derive(context.Background(), ch...)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range d.Approximations() {
			if strings.Contains(a, "assumed") || strings.Contains(a, "osd tree") {
				t.Fatalf("%s: approximation %q", d.Key().Changes, a)
			}
		}
		pm1, _ := d.MapPool(ctx, 1)
		if pm1.AssumedReweightPGs() != 0 || pm1.Approximate() {
			t.Fatalf("%s: pool 1 (no purged OSD named) marked: %d PGs", d.Key().Changes, pm1.AssumedReweightPGs())
		}
		pm2, _ := d.MapPool(ctx, 2)
		for ps := range pm2.PGCount() {
			m, _ := pm2.PG(ps)
			// A leftover list [purged, x] depends on the purged OSD's reweight
			// only while x is not out (an out x makes Ceph skip it anyway).
			want := false
			if um, ok := d.upmap[m.PG]; ok && slices.Contains(leftover, m.PG) {
				want = d.rw[um[1]] != 0
			}
			if m.AssumedReweight != want {
				t.Fatalf("%s: %s assumed %v %v, want %v", d.Key().Changes, m.PG, m.AssumedReweight, m.Assumed, want)
			}
		}
	}
}

// Report 2 (baseline, nothing derived): exactly the PGs whose pg_upmap names
// a purged OSD depend on its assumed reweight; the reported PG sets confirm
// the value 0 and the confirmed snapshot (and what is derived from it) has no
// mark left. A contradicting report is not confirmed.
func TestAssumedReweightConfirmedByPGStates(t *testing.T) {
	crush, osd, tree, leftover, valid := holesCluster(t)
	s := snapshotOf(t, crush, osd, tree)
	ctx := context.Background()
	pm, _ := s.MapPool(ctx, 2)
	if pm.AssumedReweightPGs() != len(leftover) || !slices.Equal(pm.AssumedReweightOSDs(), []int32{9, 10}) {
		t.Fatalf("baseline: %d PGs, OSDs %v", pm.AssumedReweightPGs(), pm.AssumedReweightOSDs())
	}
	for _, pg := range leftover {
		m, _ := pm.PG(pg.PS)
		want := []AssumedRead{{OSD: 9 + int32(pg.PS), Path: PathUpmap}}
		if !slices.Equal(m.Assumed, want) {
			t.Fatalf("%s: assumed %v, want %v", pg, m.Assumed, want)
		}
	}
	if pm1, _ := s.MapPool(ctx, 1); pm1.AssumedReweightPGs() != 0 {
		t.Fatal("pool 1 marked")
	}
	observed := map[PGID]PGStatus{}
	for _, p := range s.Pools() {
		pmp, _ := s.MapPool(ctx, p.ID)
		for ps := range pmp.PGCount() {
			m, _ := pmp.PG(ps)
			observed[m.PG] = PGStatus{State: "active+clean", Acting: m.Acting, Up: m.Up}
		}
	}
	c, rep, err := s.ConfirmAssumedReweights(ctx, observed)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(rep.Confirmed, []int32{9, 10}) || len(rep.Contradicted)+len(rep.Unconfirmed) != 0 {
		t.Fatalf("report %+v", rep)
	}
	cp, _ := c.MapPool(ctx, 2)
	if cp.AssumedReweightPGs() != 0 {
		t.Fatal("marks left after confirmation")
	}
	if pm.AssumedReweightPGs() == 0 {
		t.Fatal("receiver changed")
	}
	pr, _ := c.Protects(ctx, 2, GroupByBucketType("host"), cleanOpts(t, c, 2))
	if pr.AssumedReweightPGs != 0 {
		t.Fatal("Protects still marked")
	}
	d, _ := c.Derive(context.Background(), MarkDown(1), MarkOut(1))
	for _, p := range d.Pools() {
		if dp, _ := d.MapPool(ctx, p.ID); dp.AssumedReweightPGs() != 0 {
			t.Fatalf("derived pool %d marked after confirmation", p.ID)
		}
	}
	// A report that differs for a dependent PG contradicts the assumption.
	bad := map[PGID]PGStatus{}
	for k, v := range observed {
		bad[k] = v
	}
	m, _ := pm.PG(leftover[0].PS)
	bad[leftover[0]] = PGStatus{State: "active+clean", Acting: []int32{m.Acting[1]}}
	_, rep, _ = s.ConfirmAssumedReweights(ctx, bad)
	if !slices.Contains(rep.Contradicted, 9) || slices.Contains(rep.Confirmed, 9) || !slices.Contains(rep.Confirmed, 10) {
		t.Fatalf("contradiction: %+v", rep)
	}
	// Without reports nothing is confirmed.
	if _, rep, _ = s.ConfirmAssumedReweights(ctx, nil); !slices.Equal(rep.Unconfirmed, []int32{9, 10}) {
		t.Fatalf("no reports: %+v", rep)
	}
	_ = valid
}

// Report 3: entries that name OSDs that do not exist are listed, with their
// effect.
func TestLeftoverUpmaps(t *testing.T) {
	crush, osd, tree, leftover, _ := holesCluster(t)
	s := snapshotOf(t, crush, osd, tree)
	m9, _ := s.MapPG(context.Background(), PGID{1, 9})
	osd["pg_upmap_items"] = append(list(osd, "pg_upmap_items"), doc{"pgid": "1.9", "mappings": []any{doc{"from": float64(m9.Raw[0]), "to": 11.0}}})
	s = snapshotOf(t, crush, osd, tree)
	got, err := s.LeftoverUpmaps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []LeftoverUpmap{
		{PG: PGID{1, 9}, Table: "pg_upmap_items", OSDs: []int32{11}, AssumedReweight: true},
		{PG: leftover[0], Table: "pg_upmap", OSDs: []int32{9}, AssumedReweight: true},
		{PG: leftover[1], Table: "pg_upmap", OSDs: []int32{10}, AssumedReweight: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.PG != w.PG || g.Table != w.Table || !slices.Equal(g.OSDs, w.OSDs) || g.Effect != EffectNone || g.AssumedReweight != w.AssumedReweight {
			t.Fatalf("entry %d: got %+v want %+v", i, g, w)
		}
	}
}

// A leftover entry of a pool the engine refuses has an unknown effect, never
// "none": pg_upmap_items 1.0 = [raw0→X, 4→999] really moves a copy.
func TestLeftoverUpmapOfRefusedPool(t *testing.T) {
	crush, osd, tree := synthCluster(4, 2, 32)
	s := snapshotOf(t, crush, osd, tree)
	m, _ := s.MapPG(context.Background(), PGID{1, 0})
	to := int32(-1)
	for o := int32(0); o < 8; o++ {
		if !slices.ContainsFunc(m.Raw, func(r int32) bool { return hostOf(r) == hostOf(o) }) {
			to = o
			break
		}
	}
	osd["pg_upmap_items"] = []any{doc{"pgid": "1.0", "mappings": []any{
		doc{"from": float64(m.Raw[0]), "to": float64(to)}, doc{"from": 4.0, "to": 999.0}}}}
	// Same cluster with a legacy bucket algorithm: pool 1 is refused (R1).
	refused := roundTripAny(crush)
	list(refused, "buckets")[0].(doc)["alg"] = "straw"
	for _, c := range []struct {
		name   string
		crush  doc
		effect Effect
	}{{"mapped", crush, EffectPresent}, {"refused", refused, EffectUnknown}} {
		s := snapshotOf(t, c.crush, osd, tree)
		got, err := s.LeftoverUpmaps(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || !slices.Equal(got[0].OSDs, []int32{999}) {
			t.Fatalf("%s: %+v", c.name, got)
		}
		if got[0].Effect != c.effect {
			t.Fatalf("%s: effect %v, want %v", c.name, got[0].Effect, c.effect)
		}
		var ue *UnsupportedError
		if c.effect == EffectUnknown && (!errors.As(got[0].EffectErr, &ue) || ue.Reason != ReasonLegacyBucketAlg) {
			t.Fatalf("%s: reason %v", c.name, got[0].EffectErr)
		}
		if c.effect != EffectUnknown && got[0].EffectErr != nil {
			t.Fatalf("%s: unexpected reason %v", c.name, got[0].EffectErr)
		}
	}
}
