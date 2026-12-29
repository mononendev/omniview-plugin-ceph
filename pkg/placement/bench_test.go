package placement

import (
	"context"
	"testing"
)

// F-01, F-02: map whole pools of large1000 (no cache: a fresh snapshot per
// iteration shares only the decoded documents).
func BenchmarkLarge1000(b *testing.B) {
	crush, err := ParseCrushMap(readVector(b, "osdmaps/large1000.crush_dump.json"))
	if err != nil {
		b.Fatal(err)
	}
	om, err := ParseOSDMap(readVector(b, "osdmaps/large1000.osd_dump.json"))
	if err != nil {
		b.Fatal(err)
	}
	tree, err := ParseOSDTree(readVector(b, "osdmaps/large1000.osd_tree.json"))
	if err != nil {
		b.Fatal(err)
	}
	for _, bc := range []struct {
		name    string
		pools   []int64
		workers int
	}{
		{"pool1_rep3_32768pg_1worker", []int64{1}, 1},
		{"pool1_rep3_32768pg_8workers", []int64{1}, 8},
		{"pool2_ec8+3_4096pg_1worker", []int64{2}, 1},
		{"all_pools_1worker", []int64{1, 2, 3}, 1},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s, err := New(crush, om, tree, Options{Workers: bc.workers})
				if err != nil {
					b.Fatal(err)
				}
				for _, id := range bc.pools {
					if _, err := s.MapPool(context.Background(), id); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// F-03: decode the three documents and build the snapshot.
func BenchmarkLoadLarge1000(b *testing.B) {
	c := readVector(b, "osdmaps/large1000.crush_dump.json")
	o := readVector(b, "osdmaps/large1000.osd_dump.json")
	t := readVector(b, "osdmaps/large1000.osd_tree.json")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Load(c, o, t, Options{}); err != nil {
			b.Fatal(err)
		}
	}
}

// F-04: recompute a pool after one reweight change without decoding.
func BenchmarkDeriveReweight(b *testing.B) {
	s := large1000(b, Options{Workers: 1})
	if _, err := s.MapPool(context.Background(), 1); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		d, err := s.Derive(context.Background(), SetReweight(123, 0.5))
		if err != nil {
			b.Fatal(err)
		}
		if _, err := d.MapPool(context.Background(), 1); err != nil {
			b.Fatal(err)
		}
	}
}

// F-05: straw2 draws per second (no allocation in the inner loop).
func BenchmarkStraw2Draw(b *testing.B) {
	ln, err := lnTablesOnce()
	if err != nil {
		b.Fatal(err)
	}
	const items = 16
	bk := &bucket{id: -1, items: make([]int32, items), weights: make([]uint32, items)}
	for i := range items {
		bk.items[i] = int32(i)
		bk.weights[i] = uint32(0x10000 + i*1000)
	}
	w := newWork(&CrushMap{maxDevices: items}, &ln.all)
	b.ReportAllocs()
	x := uint32(0)
	for b.Loop() {
		w.straw2(bk, x, 0, 0)
		x++
	}
	b.ReportMetric(float64(items)*float64(b.N)/b.Elapsed().Seconds()/1e6, "Mdraws/s")
}

// F-04: one OSD down, full Compare on all pools of large1000.
func BenchmarkCompareLarge1000(b *testing.B) {
	s := large1000(b, Options{Workers: 1})
	b.ReportAllocs()
	for b.Loop() {
		d, _ := s.Derive(context.Background(), MarkOut(123))
		if _, err := Compare(context.Background(), s, d, CompareOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}
