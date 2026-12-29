package placement

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type mappingCase struct {
	Rule    int64              `json:"rule"`
	NumRep  int                `json:"num_rep"`
	Weights map[string]float64 `json:"weights"`
	X0      uint32             `json:"x0"`
	N       int                `json:"n"`
	Results [][]int32          `json:"results"`
}

func loadCrushMap(t testing.TB, rel string) *CrushMap {
	t.Helper()
	m, err := ParseCrushMap(readVector(t, rel))
	if err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return m
}

func reweightVector(t testing.TB, m *CrushMap, w map[string]float64) []uint32 {
	rw := make([]uint32, m.MaxDevices())
	for i := range rw {
		rw[i] = 0x10000
	}
	for k, v := range w {
		id, err := strconv.Atoi(k)
		if err != nil {
			t.Fatal(err)
		}
		rw[id] = uint32(math.Round(v * 65536))
	}
	return rw
}

// B-01..B-06: every mapping of vectors/crush (128,256 in total).
func TestCrushMappingVectors(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(vectorDir, "crush", "*.mappings.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no vectors: %v", err)
	}
	total := 0
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".mappings.json")
		t.Run(name, func(t *testing.T) {
			var v struct {
				Cases []mappingCase `json:"cases"`
			}
			loadJSON(t, "crush/"+filepath.Base(f), &v)
			m := loadCrushMap(t, "maps/"+name+".crush_dump.json")
			for ci, c := range v.Cases {
				if name == "tun_legacy" {
					// B-04: refused (R2).
					_, err := m.DoRule(context.Background(), c.Rule, 0, c.NumRep, nil, 0)
					var ue *UnsupportedError
					if !errors.As(err, &ue) || ue.Reason != ReasonLocalFallback {
						t.Fatalf("tun_legacy rule %d: want R2 refusal, got %v", c.Rule, err)
					}
					continue
				}
				rw := reweightVector(t, m, c.Weights)
				if len(c.Results) != c.N {
					t.Fatalf("case %d: %d results for n=%d", ci, len(c.Results), c.N)
				}
				bad := 0
				for i, want := range c.Results {
					x := c.X0 + uint32(i)
					got, err := m.DoRule(context.Background(), c.Rule, x, c.NumRep, rw, 0)
					if err != nil {
						t.Fatalf("case %d rule %d: %v", ci, c.Rule, err)
					}
					total++
					if fmt.Sprint(got.Items) != fmt.Sprint(want) {
						bad++
						if bad <= 5 {
							t.Errorf("case %d rule %d rep %d w=%v x=%d: got %v want %v", ci, c.Rule, c.NumRep, c.Weights, x, got.Items, want)
						}
					}
				}
				if bad > 0 {
					t.Errorf("case %d rule %d rep %d weights %v: %d/%d mismatches", ci, c.Rule, c.NumRep, c.Weights, bad, c.N)
				}
			}
		})
	}
	_ = os.Getenv
	t.Logf("%d mappings compared", total)
}
