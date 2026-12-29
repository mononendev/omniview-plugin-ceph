package placement

import (
	"context"
	"errors"
	"testing"
	"time"
)

func addSeeds(f *testing.F, rels ...string) {
	for _, r := range rels {
		f.Add(readVector(f, r))
	}
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add([]byte(`[]`))
}

func checkDecodeErr(t *testing.T, err error) {
	if err == nil {
		return
	}
	var de *DecodeError
	if !errors.As(err, &de) {
		t.Fatalf("error of type %T: %v", err, err)
	}
}

// FuzzParseCrushMap: never panics; accepted maps evaluate every rule without
// panicking and within the context deadline.
func FuzzParseCrushMap(f *testing.F) {
	addSeeds(f, "maps/edge.crush_dump.json", "maps/flat6.crush_dump.json",
		"maps/shelves36_args.crush_dump.json", "maps/tun_legacy.crush_dump.json")
	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := ParseCrushMap(data)
		checkDecodeErr(t, err)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		for _, id := range m.RuleIDs() {
			for x := range uint32(4) {
				res, err := m.DoRule(ctx, id, x, 3, nil, 0)
				if err != nil {
					if errors.Is(err, ErrUnsupported) || errors.Is(err, context.DeadlineExceeded) {
						break
					}
					t.Fatalf("rule %d: %v", id, err)
				}
				if len(res.Items) > 3 {
					t.Fatalf("rule %d returned %d items", id, len(res.Items))
				}
				// A rule may emit buckets (for example `take b; emit`).
				for _, o := range res.Items {
					if o != NoOSD && o >= m.MaxDevices() || o < 0 && m.bucket(o) == nil {
						t.Fatalf("rule %d returned item %d", id, o)
					}
				}
			}
		}
	})
}

// FuzzParseOSDMap: never panics; accepted dumps load together with a fixed
// crush map and map their pools.
func FuzzParseOSDMap(f *testing.F) {
	addSeeds(f, "osdmaps/shelves_overrides.osd_dump.json", "osdmaps/shelves_states.osd_dump.reef.json")
	f.Add([]byte(`{"fsid":"f","epoch":3,"max_osd":4,"pools":[{"pool":1,"pool_name":"p","type":1,"size":3,` +
		`"min_size":2,"crush_rule":0,"object_hash":2,"pg_num":8,"pg_placement_num":8,"flags":1},` +
		`{"pool":2,"pool_name":"e","type":3,"size":4,"min_size":3,"crush_rule":3,"object_hash":2,"pg_num":4,` +
		`"pg_placement_num":4,"flags":524289}],"osds":[{"osd":0,"up":1,"in":1,"weight":1,"primary_affinity":0.5},` +
		`{"osd":1,"up":0,"in":1,"weight":0.5,"primary_affinity":1},{"osd":3,"up":1,"in":0,"weight":0,"primary_affinity":0}],` +
		`"pg_upmap":[{"pgid":"1.0","osds":[0,1,3]}],"pg_upmap_items":[{"pgid":"1.1","mappings":[{"from":0,"to":3}]}],` +
		`"pg_upmap_primaries":[{"pgid":"1.2","primary_osd":3}],"pg_temp":[{"pgid":"2.0","osds":[1,2147483647]}],` +
		`"primary_temp":["1.3",0]}`))
	crush, err := ParseCrushMap(readVector(f, "osdmaps/shelves_overrides.crush_dump.json"))
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		om, err := ParseOSDMap(data)
		checkDecodeErr(t, err)
		if err != nil {
			return
		}
		s, err := New(crush, om, nil, Options{Workers: 2, MaxPGsPerPool: 512})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		for _, p := range s.Pools() {
			pm, err := s.MapPool(ctx, p.ID)
			if err != nil {
				if errors.Is(err, ErrUnsupported) || errors.Is(err, context.DeadlineExceeded) {
					continue
				}
				t.Fatalf("pool %d: %v", p.ID, err)
			}
			for ps := range min(pm.PGCount(), 8) {
				if _, err := pm.PG(ps); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
}

// FuzzParseOSDTree: never panics.
func FuzzParseOSDTree(f *testing.F) {
	addSeeds(f, "osdmaps/shelves_states.osd_tree.json")
	f.Add([]byte(`{"nodes":[{"id":-1,"children":[0]},{"id":0,"exists":1,"status":"up","reweight":1,"primary_affinity":1}],"stray":[]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, err := ParseOSDTree(data)
		checkDecodeErr(t, err)
	})
}
