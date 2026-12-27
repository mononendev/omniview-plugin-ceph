package placement

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type cleanupState struct {
	OSDDump json.RawMessage `json:"osd_dump"`
	OSDTree json.RawMessage `json:"osd_tree"`
	Pools   map[string]struct {
		PGNum int    `json:"pg_num"`
		SHA   string `json:"sha256"`
	} `json:"pools"`
}

type cleanupCase struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	Description string          `json:"description"`
	CrushBefore json.RawMessage `json:"crush_dump_before"`
	CrushAfter  json.RawMessage `json:"crush_dump_after_change"`
	States      struct {
		Before       cleanupState `json:"before"`
		AfterChange  cleanupState `json:"after_change"`
		AfterCleanup struct {
			cleanupState
			PGUpmap          json.RawMessage `json:"pg_upmap"`
			PGUpmapItems     json.RawMessage `json:"pg_upmap_items"`
			PGUpmapPrimaries json.RawMessage `json:"pg_upmap_primaries"`
		} `json:"after_cleanup"`
	} `json:"states"`
}

func loadCleanupCases(t *testing.T) []cleanupCase {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(vectorDir, "upmap_cleanup", "*", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	hand, _ := filepath.Glob(filepath.Join(vectorDir, "upmap_cleanup", "hand", "*.json"))
	files = append(files, hand...)
	var index struct {
		Cases []struct {
			ID string `json:"id"`
		} `json:"cases"`
	}
	loadJSON(t, "upmap_cleanup/index.json", &index)
	if len(files) != len(index.Cases) || len(files) < 86 {
		t.Fatalf("%d cleanup vectors, index lists %d", len(files), len(index.Cases))
	}
	var out []cleanupCase
	for _, f := range files {
		rel, _ := filepath.Rel(vectorDir, f)
		var c cleanupCase
		loadJSON(t, rel, &c)
		out = append(out, c)
	}
	return out
}

func (c *cleanupCase) crushAfter() json.RawMessage {
	if isRef(c.CrushAfter) {
		return c.CrushBefore
	}
	return c.CrushAfter
}

func isRef(r json.RawMessage) bool { return bytes.HasPrefix(bytes.TrimSpace(r), []byte(`"`)) }

// treeAfter is the after_change osd tree ("same_as_before" resolved).
func (c *cleanupCase) treeAfter() json.RawMessage {
	if isRef(c.States.AfterChange.OSDTree) {
		return c.States.Before.OSDTree
	}
	return c.States.AfterChange.OSDTree
}

// cleanedDump is the after_change osd dump with the after_cleanup tables.
func (c *cleanupCase) cleanedDump(t *testing.T) []byte {
	var d map[string]json.RawMessage
	if err := json.Unmarshal(c.States.AfterChange.OSDDump, &d); err != nil {
		t.Fatal(err)
	}
	ac := c.States.AfterCleanup
	d["pg_upmap"], d["pg_upmap_items"], d["pg_upmap_primaries"] = ac.PGUpmap, ac.PGUpmapItems, ac.PGUpmapPrimaries
	b, _ := json.Marshal(d)
	return b
}

func poolSHA(t *testing.T, s *Snapshot, id int64) string {
	t.Helper()
	pm, err := s.MapPool(context.Background(), id)
	if err != nil {
		return "refused: " + err.Error()
	}
	h := sha256.New()
	for ps := range pm.PGCount() {
		m, _ := pm.PG(ps)
		if ps > 0 {
			h.Write([]byte("\n"))
		}
		h.Write([]byte(m.PG.String() + " " + canonical(m)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func checkPoolHashes(t *testing.T, what string, s *Snapshot, st cleanupState) {
	t.Helper()
	for k, p := range st.Pools {
		id, _ := strconv.ParseInt(k, 10, 64)
		if _, err := s.Pool(id); err != nil {
			continue
		}
		if got := poolSHA(t, s, id); got != p.SHA {
			if _, err := s.MapPool(context.Background(), id); err != nil && strings.Contains(err.Error(), "does not exist") {
				continue // pool without rule (hand_19): refused (R6)
			}
			t.Errorf("%s pool %d: sha256 %s want %s", what, id, got, p.SHA)
		}
	}
}

func sameTables(t *testing.T, what string, got, want *Snapshot) {
	t.Helper()
	norm := func(m map[PGID][][2]int32) map[PGID][][2]int32 {
		if len(m) == 0 {
			return nil
		}
		return m
	}
	if len(got.upmap) != len(want.upmap) || (len(got.upmap) > 0 && !reflect.DeepEqual(got.upmap, want.upmap)) {
		t.Errorf("%s: pg_upmap\n got %v\nwant %v", what, got.upmap, want.upmap)
	}
	if !reflect.DeepEqual(norm(got.upmapItems), norm(want.upmapItems)) {
		for pg, v := range want.upmapItems {
			if g, ok := got.upmapItems[pg]; !ok || !reflect.DeepEqual(g, v) {
				t.Errorf("%s: pg_upmap_items %s got %v want %v", what, pg, g, v)
			}
		}
		for pg, g := range got.upmapItems {
			if _, ok := want.upmapItems[pg]; !ok {
				t.Errorf("%s: pg_upmap_items %s kept %v, removed by Ceph", what, pg, g)
			}
		}
	}
	if len(got.upmapPrimaries) != len(want.upmapPrimaries) || (len(got.upmapPrimaries) > 0 && !reflect.DeepEqual(got.upmapPrimaries, want.upmapPrimaries)) {
		t.Errorf("%s: pg_upmap_primaries\n got %v\nwant %v", what, got.upmapPrimaries, want.upmapPrimaries)
	}
}

// SPEC.md 18.3: the cleanup turns every after_change table into the
// after_cleanup table exactly (79 official cases; Squid/Tentacle semantics),
// and the cleaned maps give the official mappings.
func TestUpmapCleanupVectors(t *testing.T) {
	for _, c := range loadCleanupCases(t) {
		t.Run(c.ID, func(t *testing.T) {
			s, err := Load(c.crushAfter(), c.States.AfterChange.OSDDump, c.treeAfter(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			checkPoolHashes(t, "after_change", s, c.States.AfterChange)
			want, err := Load(c.crushAfter(), c.cleanedDump(t), c.treeAfter(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			checkPoolHashes(t, "after_cleanup (official tables)", want, c.States.AfterCleanup.cleanupState)
			n := *s
			if _, err := n.cleanUpmaps(context.Background()); err != nil {
				t.Fatal(err)
			}
			sameTables(t, "cleanup", &n, want)
			again := n
			if _, err := again.cleanUpmaps(context.Background()); err != nil {
				t.Fatal(err)
			}
			sameTables(t, "second pass", &again, &n)
		})
	}
}

// The same cases end to end: the change is applied with Derive on the
// `before` snapshot; tables, CRUSH buckets and all PG mappings must equal the
// official result, and the result is not marked approximate.
func TestUpmapCleanupDeriveVectors(t *testing.T) {
	ran := map[string]int{}
	for _, c := range loadCleanupCases(t) {
		if c.Kind == "hand" {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			s, err := Load(c.CrushBefore, c.States.Before.OSDDump, c.States.Before.OSDTree, Options{})
			if err != nil {
				t.Fatal(err)
			}
			after, err := Load(c.crushAfter(), c.States.AfterChange.OSDDump, c.treeAfter(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			changes := changesBetween(t, c.Kind, s, after)
			d, err := s.Derive(context.Background(), changes...)
			if err != nil {
				t.Fatalf("%s: %v", c.Description, err)
			}
			ran[c.Kind]++
			want, err := Load(c.crushAfter(), c.cleanedDump(t), c.treeAfter(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if c.Kind == "crush_weight" || c.Kind == "bucket_move" || c.Kind == "dup" {
				sameBuckets(t, d.crush, want.crush)
			}
			for _, p := range want.Pools() {
				dp, _ := d.Pool(p.ID)
				if dp.Size != p.Size || dp.MinSize != p.MinSize || dp.CrushRule != p.CrushRule {
					t.Errorf("pool %d: derived %+v want %+v", p.ID, dp, p)
				}
			}
			for i := range d.rw {
				if d.rw[i] != want.rw[i] {
					t.Errorf("osd.%d reweight %d want %d", i, d.rw[i], want.rw[i])
				}
			}
			sameTables(t, c.Description, d, want)
			checkPoolHashes(t, "derived", d, c.States.AfterCleanup.cleanupState)
			if a := d.Approximations(); len(a) != 0 {
				t.Errorf("exact case marked approximate: %v", a)
			}
		})
	}
	t.Logf("derived cases per kind: %v", ran)
}

// changesBetween derives the Change list that turns snapshot a into b for
// one vector kind.
func changesBetween(t *testing.T, kind string, a, b *Snapshot) []Change {
	t.Helper()
	var out []Change
	if kind == "dup" { // osd out or crush weight change on the repeated-OSD rule
		if !slices.Equal(a.rw, b.rw) {
			kind = "out"
		} else {
			kind = "crush_weight"
		}
	}
	switch kind {
	case "out", "in":
		for o := range a.rw {
			if a.rw[o] == b.rw[o] {
				continue
			}
			switch {
			case b.rw[o] == 0:
				out = append(out, MarkOut(int32(o)))
			case b.rw[o] == 0x10000 && a.rw[o] == 0:
				out = append(out, MarkIn(int32(o)))
			default:
				out = append(out, SetReweight(int32(o), float64(b.rw[o])/65536))
			}
		}
	case "crush_replace":
		out = append(out, ReplaceCrushMap(b.crush))
	case "pool_rule", "pool_size":
		for _, pa := range a.Pools() {
			pb, _ := b.Pool(pa.ID)
			if pa.CrushRule != pb.CrushRule {
				out = append(out, SetPoolRule(pa.ID, pb.CrushRule))
			}
			if pa.Size != pb.Size {
				out = append(out, SetPoolSize(pa.ID, pb.Size, 0))
			}
		}
	case "crush_weight":
		for _, bb := range b.crush.buckets {
			if bb == nil || isShadow(bb) {
				continue
			}
			ab := a.crush.bucket(bb.id)
			for i, it := range bb.items {
				if it >= 0 && ab.weights[i] != bb.weights[i] {
					out = append(out, SetCrushWeight(it, float64(bb.weights[i])/65536))
				}
			}
		}
	case "bucket_move":
		parentOf := func(m *CrushMap, id int32) int32 {
			for _, x := range m.buckets {
				if x != nil && !isShadow(x) && contains(x.items, id) {
					return x.id
				}
			}
			return 0
		}
		for _, bb := range b.crush.buckets {
			if bb == nil || isShadow(bb) {
				continue
			}
			if pa, pb := parentOf(a.crush, bb.id), parentOf(b.crush, bb.id); pa != pb && pb != 0 {
				out = append(out, MoveBucket(bb.id, pb))
			}
		}
	default:
		t.Fatalf("kind %q", kind)
	}
	if len(out) == 0 {
		t.Fatal("no change found")
	}
	return out
}

func sameBuckets(t *testing.T, got, want *CrushMap) {
	t.Helper()
	if len(got.buckets) != len(want.buckets) {
		t.Fatalf("%d buckets, want %d", len(got.buckets), len(want.buckets))
	}
	for i, w := range want.buckets {
		g := got.buckets[i]
		if (g == nil) != (w == nil) {
			t.Fatalf("bucket index %d presence differs", i)
		}
		if w == nil {
			continue
		}
		if !slices.Equal(g.items, w.items) || !slices.Equal(g.weights, w.weights) {
			t.Errorf("bucket %s: items %v weights %v, want %v %v", w.name, g.items, g.weights, w.items, w.weights)
		}
	}
}
