package placement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// expectedPG is [raw, raw_primary, up, up_primary, acting, acting_primary].
type expectedPG [6]json.RawMessage

func loadScenario(t testing.TB, name, osdDump string, opts Options) *Snapshot {
	t.Helper()
	s, err := Load(
		readVector(t, "osdmaps/"+name+".crush_dump.json"),
		readVector(t, "osdmaps/"+osdDump),
		readVector(t, "osdmaps/"+name+".osd_tree.json"),
		opts)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

func canonical(m Mapping) string {
	j := func(l []int32) string {
		if l == nil {
			l = []int32{}
		}
		b, _ := json.Marshal(l)
		return string(b)
	}
	return fmt.Sprintf("[%s,%d,%s,%d,%s,%d]", j(m.Raw), m.RawPrimary, j(m.Up), m.UpPrimary, j(m.Acting), m.ActingPrimary)
}

func expectedCanonical(t testing.TB, e expectedPG) string {
	var parts []string
	for _, r := range e {
		var v any
		if err := json.Unmarshal(r, &v); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(v)
		parts = append(parts, string(b))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// C-01..C-06: every PG, all six fields.
func TestOSDMapScenarios(t *testing.T) {
	cases := []struct{ scenario, dump string }{
		{"shelves_healthy", "shelves_healthy.osd_dump.json"},
		{"shelves_states", "shelves_states.osd_dump.json"},
		{"shelves_states", "shelves_states.osd_dump.reef.json"},
		{"shelves_states", "shelves_states.osd_dump.squid.json"},
		{"shelves_args", "shelves_args.osd_dump.json"},
		{"shelves_overrides", "shelves_overrides.osd_dump.json"},
		{"shelves_balanced", "shelves_balanced.osd_dump.json"},
	}
	for _, c := range cases {
		t.Run(c.dump, func(t *testing.T) {
			var exp struct {
				Pools map[string][]expectedPG `json:"pools"`
			}
			loadJSON(t, "osdmaps/"+c.scenario+".expected.json", &exp)
			s := loadScenario(t, c.scenario, c.dump, Options{Workers: 3})
			if len(exp.Pools) != len(s.Pools()) {
				t.Fatalf("%d expected pools, snapshot has %d", len(exp.Pools), len(s.Pools()))
			}
			pgs := 0
			for ps, list := range exp.Pools {
				id, _ := strconv.ParseInt(ps, 10, 64)
				pm, err := s.MapPool(context.Background(), id)
				if err != nil {
					t.Fatalf("pool %d: %v", id, err)
				}
				if int(pm.PGCount()) != len(list) {
					t.Fatalf("pool %d: pg_num %d, expected %d", id, pm.PGCount(), len(list))
				}
				bad := 0
				for i, e := range list {
					m, err := pm.PG(uint32(i))
					if err != nil {
						t.Fatal(err)
					}
					if m.AssumedReweight {
						t.Errorf("%s read an assumed reweight", m.PG)
					}
					got, want := canonical(m), expectedCanonical(t, e)
					pgs++
					if got != want {
						bad++
						if bad <= 5 {
							t.Errorf("%s: got %s want %s", m.PG, got, want)
						}
					}
					// MapPG must agree with the pool computation.
					one, err := s.MapPG(context.Background(), m.PG)
					if err != nil || canonical(one) != got {
						t.Errorf("%s: MapPG %s err %v", m.PG, canonical(one), err)
					}
				}
				if bad > 0 {
					t.Errorf("pool %d: %d mismatches", id, bad)
				}
			}
			t.Logf("%d PGs compared", pgs)
		})
	}
}

// MapPG on a fresh snapshot (no pool cached) agrees too.
func TestMapPGWithoutCache(t *testing.T) {
	var exp struct {
		Pools map[string][]expectedPG `json:"pools"`
	}
	loadJSON(t, "osdmaps/shelves_overrides.expected.json", &exp)
	s := loadScenario(t, "shelves_overrides", "shelves_overrides.osd_dump.json", Options{})
	for ps, list := range exp.Pools {
		id, _ := strconv.ParseInt(ps, 10, 64)
		for i, e := range list {
			m, err := s.MapPG(context.Background(), PGID{id, uint32(i)})
			if err != nil {
				t.Fatal(err)
			}
			if got, want := canonical(m), expectedCanonical(t, e); got != want {
				t.Errorf("%s: got %s want %s", m.PG, got, want)
			}
		}
	}
}

// C-07: large1000, sha256 of canonical text per pool and samples.
func TestLarge1000(t *testing.T) {
	if testing.Short() {
		t.Skip("large map")
	}
	var exp struct {
		Pools map[string]struct {
			PGNum   int                   `json:"pg_num"`
			SHA     string                `json:"sha256_of_canonical_text"`
			Samples map[string]expectedPG `json:"samples"`
			Short   int                   `json:"pgs_with_short_up_set"`
		} `json:"pools"`
	}
	loadJSON(t, "osdmaps/large1000.expected.json", &exp)
	s := loadScenario(t, "large1000", "large1000.osd_dump.json", Options{})
	for ps, e := range exp.Pools {
		id, _ := strconv.ParseInt(ps, 10, 64)
		pm, err := s.MapPool(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if int(pm.PGCount()) != e.PGNum {
			t.Fatalf("pool %d pg_num %d want %d", id, pm.PGCount(), e.PGNum)
		}
		h := sha256.New()
		short := 0
		for i := range pm.PGCount() {
			m, _ := pm.PG(i)
			if i > 0 {
				h.Write([]byte("\n"))
			}
			h.Write([]byte(m.PG.String() + " " + canonical(m)))
			if len(m.Up) < 3 && !s.pools[s.poolIndex[id]].erasure() {
				short++
			}
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != e.SHA {
			t.Errorf("pool %d sha256 %s want %s", id, got, e.SHA)
		}
		if short != e.Short {
			t.Errorf("pool %d short up sets %d want %d", id, short, e.Short)
		}
		for k, sample := range e.Samples {
			n, _ := strconv.Atoi(k)
			m, _ := pm.PG(uint32(n))
			if got, want := canonical(m), expectedCanonical(t, sample); got != want {
				t.Errorf("%s: got %s want %s", m.PG, got, want)
			}
		}
	}
	_ = os.Getenv
	_ = filepath.Join
}
