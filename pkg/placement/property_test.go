package placement

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"
)

func large1000(t testing.TB, opts Options) *Snapshot {
	t.Helper()
	return loadScenario(t, "large1000", "large1000.osd_dump.json", opts)
}

// E-01: two runs and different worker counts give identical results.
func TestDeterminism(t *testing.T) {
	if testing.Short() {
		t.Skip("large map")
	}
	a := large1000(t, Options{Workers: 1})
	b := large1000(t, Options{Workers: 7})
	c := large1000(t, Options{Workers: 16})
	for _, id := range []int64{1, 2, 3} {
		ra, err := a.poolResult(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []*Snapshot{b, c} {
			rb, err := s.poolResult(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(ra.data, rb.data) || !slices.Equal(ra.off, rb.off) ||
				!slices.Equal(ra.prim, rb.prim) || !slices.Equal(ra.flags, rb.flags) {
				t.Fatalf("pool %d differs between worker counts", id)
			}
		}
	}
}

// Concurrent use of one snapshot (run with -race).
func TestConcurrentUse(t *testing.T) {
	s := loadScenario(t, "shelves_overrides", "shelves_overrides.osd_dump.json", Options{Workers: 3})
	ref := map[int64][]string{}
	for _, p := range s.Pools() {
		pm, err := loadScenario(t, "shelves_overrides", "shelves_overrides.osd_dump.json", Options{Workers: 1}).MapPool(context.Background(), p.ID)
		if err != nil {
			t.Fatal(err)
		}
		for ps := range pm.PGCount() {
			m, _ := pm.PG(ps)
			ref[p.ID] = append(ref[p.ID], canonical(m))
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := range 16 {
		wg.Go(func() {
			ctx := context.Background()
			for _, p := range s.Pools() {
				ps := uint32(g) % p.PGNum
				m, err := s.MapPG(ctx, PGID{p.ID, ps})
				if err != nil || canonical(m) != ref[p.ID][ps] {
					errs <- errors.New("MapPG mismatch")
					return
				}
				pm, err := s.MapPool(ctx, p.ID)
				if err != nil {
					errs <- err
					return
				}
				m, _ = pm.PG(ps)
				if canonical(m) != ref[p.ID][ps] {
					errs <- errors.New("MapPool mismatch")
					return
				}
			}
			d, err := s.Derive(context.Background(), MarkOut(int32(g)))
			if err != nil {
				errs <- err
				return
			}
			if _, err := Compare(ctx, s, d, CompareOptions{}); err != nil {
				errs <- err
				return
			}
			if _, err := s.Protects(ctx, 1, GroupByBucketType("host"), ProtectOptions{Mode: Outage}); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// Compare of equal snapshots: nothing moves, shortfalls are not new.
func TestCompareEqual(t *testing.T) {
	for _, sc := range []string{"shelves_states", "shelves_overrides", "shelves_args"} {
		s := loadScenario(t, sc, sc+".osd_dump.json", Options{})
		s2 := loadScenario(t, sc, sc+".osd_dump.json", Options{})
		d, err := s.Derive(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if d.Key() != s.Key() {
			t.Fatalf("empty derive changed key %+v", d.Key())
		}
		for _, other := range []*Snapshot{s, s2, d} {
			c, err := Compare(context.Background(), s, other, CompareOptions{})
			if err != nil {
				t.Fatal(err)
			}
			// Equal snapshots: only the backfill already pending (acting
			// differs from up through pg_temp) moves.
			tot := c.Total
			if tot.ShardsMoved != tot.ShardsPendingBefore || tot.NewlyBelowSize != 0 ||
				tot.NewlyBelowMinSize != 0 || tot.RefusedPools != 0 {
				t.Fatalf("%s: %+v", sc, tot)
			}
			if tot.PGs == 0 {
				t.Fatal("no PGs compared")
			}
			if len(s.osd.pgTemp) == 0 && tot.PGsMoved != 0 {
				t.Fatalf("%s without pg_temp: %+v", sc, tot)
			}
		}
	}
}

// E-02: no two members of a chooseleaf-host PG share a host.
func TestFailureDomain(t *testing.T) {
	if testing.Short() {
		t.Skip("large map")
	}
	s := large1000(t, Options{})
	for _, tc := range []struct {
		pool int64
		typ  string
	}{{1, "host"}, {2, "host"}, {3, "rack"}} {
		pi, _ := s.Pool(tc.pool)
		r := s.crush.rules[pi.CrushRule]
		var ruleType string
		for _, st := range r.steps {
			if st.op == opChooseLeafFirstN || st.op == opChooseLeafIndep {
				ruleType = s.crush.typeName[st.typ]
			}
		}
		if ruleType != tc.typ {
			t.Logf("pool %d rule domain is %q", tc.pool, ruleType)
			tc.typ = ruleType
		}
		opts := cleanOpts(t, s, tc.pool)
		opts.DataShards = 8
		pr, err := s.Protects(context.Background(), tc.pool, GroupByBucketType(tc.typ), opts)
		if err != nil {
			t.Fatal(err)
		}
		pm, _ := s.MapPool(context.Background(), tc.pool)
		for n, count := range pr.DistinctGroups {
			_ = count
			if n == 0 {
				t.Fatalf("pool %d: PG without OSDs", tc.pool)
			}
		}
		// every PG: distinct groups == number of OSDs
		total := 0
		for ps := range pm.PGCount() {
			m, _ := pm.PG(ps)
			total += countReal(m.Up)
		}
		sum := 0
		for n, count := range pr.DistinctGroups {
			sum += n * count
		}
		if sum != total {
			t.Fatalf("pool %d: %d OSD slots but %d distinct group slots", tc.pool, total, sum)
		}
	}
}

// E-03: setting one OSD's reweight to 0 changes only PGs that contained it;
// replicated PGs keep their other members, EC PGs keep the other positions.
func TestMinimalMovement(t *testing.T) {
	if testing.Short() {
		t.Skip("large map")
	}
	s := large1000(t, Options{})
	const victim = 123
	if info, _ := s.OSD(victim); !info.Exists || !info.Up || info.Reweight == 0 {
		t.Skip("victim not in")
	}
	d, err := s.Derive(context.Background(), MarkOut(victim))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, 2, 3} {
		a, _ := s.MapPool(context.Background(), id)
		b, _ := d.MapPool(context.Background(), id)
		pi, _ := s.Pool(id)
		changed := 0
		for ps := range a.PGCount() {
			ma, _ := a.PG(ps)
			mb, _ := b.PG(ps)
			if !slices.Contains(ma.Raw, victim) {
				if canonical(ma) != canonical(mb) {
					t.Fatalf("%s changed without containing osd.%d", ma.PG, victim)
				}
				continue
			}
			changed++
			if slices.Contains(mb.Raw, victim) {
				t.Fatalf("%s still holds out osd", ma.PG)
			}
			if pi.Erasure {
				for i := range ma.Raw {
					if ma.Raw[i] != victim && ma.Raw[i] != mb.Raw[i] {
						t.Fatalf("%s position %d moved", ma.PG, i)
					}
				}
			} else {
				for _, o := range ma.Raw {
					if o != victim && !slices.Contains(mb.Raw, o) {
						t.Fatalf("%s lost member %d", ma.PG, o)
					}
				}
			}
		}
		if changed == 0 {
			t.Fatalf("pool %d: osd.%d in no PG", id, victim)
		}
		c, err := Compare(context.Background(), s, d, CompareOptions{Pools: []int64{id}})
		if err != nil {
			t.Fatal(err)
		}
		if c.Total.PGsMoved > changed {
			t.Fatalf("pool %d: %d moved PGs, %d contained the osd", id, c.Total.PGsMoved, changed)
		}
	}
}

// E-04: proportionality on flat10 with size 1.
func TestProportionality(t *testing.T) {
	m := loadCrushMap(t, "maps/flat10.crush_dump.json")
	root := m.bucket(m.rules[0].steps[0].arg)
	var sum float64
	weights := map[int32]float64{}
	for i, it := range root.items {
		weights[it] = float64(root.weights[i])
		sum += float64(root.weights[i])
	}
	const n = 32768
	counts := map[int32]int{}
	for x := range uint32(n) {
		r, err := m.DoRule(context.Background(), 0, x, 1, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		counts[r.Items[0]]++
	}
	for id, w := range weights {
		p := w / sum
		mean := p * n
		sigma := math.Sqrt(n * p * (1 - p))
		if math.Abs(float64(counts[id])-mean) > 3*sigma+1e-9 {
			t.Errorf("osd.%d: %d PGs, expected %.0f ± %.0f", id, counts[id], mean, 3*sigma)
		}
	}
}

// E-05: zero CRUSH weight devices are never selected unless all siblings
// are zero.
func TestZeroWeightNeverSelected(t *testing.T) {
	m := loadCrushMap(t, "maps/shelves36.crush_dump.json")
	zero := map[int32]bool{}
	for _, b := range m.buckets {
		if b == nil {
			continue
		}
		allZero := true
		for _, w := range b.weights {
			if w != 0 {
				allZero = false
			}
		}
		for i, it := range b.items {
			if it >= 0 && b.weights[i] == 0 && !allZero {
				zero[it] = true
			}
		}
	}
	if len(zero) == 0 {
		t.Fatal("no zero-weight devices in shelves36")
	}
	for _, id := range m.RuleIDs() {
		for x := range uint32(2048) {
			r, err := m.DoRule(context.Background(), id, x, 3, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range r.Items {
				if zero[o] {
					t.Fatalf("rule %d x %d selected zero-weight osd.%d", id, x, o)
				}
			}
		}
	}
}

// Cancellation stops a computation and is not cached.
func TestCancellation(t *testing.T) {
	if testing.Short() {
		t.Skip("large map")
	}
	s := large1000(t, Options{Workers: 2})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.MapPool(ctx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	if _, err := s.MapPool(ctx, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline, got %v", err)
	}
	if _, err := s.MapPool(context.Background(), 1); err != nil {
		t.Fatalf("after cancellation: %v", err)
	}
}

// A rule with an enormous try count stops on cancellation inside one PG.
func TestCancellationInsideRule(t *testing.T) {
	crush, osd, tree := testInputs(t)
	r := extraRule(crush)
	// 3 indep slots on a 2-device bucket with the largest accepted tries
	// count: each PG retries 10,000 rounds.
	r["steps"] = append([]any{doc{"op": "set_choose_tries", "num": float64(maxTries)}}, r["steps"].([]any)...)
	r["steps"].([]any)[2].(doc)["op"] = "choose_indep"
	s := snapshotOf(t, crush, osd, tree)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := s.MapPool(ctx, 200)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("cancellation too slow")
	}
}
