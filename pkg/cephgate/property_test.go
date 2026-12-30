package cephgate_test

import (
	"encoding/json"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
)

// states are the model clusters every shape is tried on.
func states() map[string]func() *gatetest.Model {
	return map[string]func() *gatetest.Model{
		"clean": func() *gatetest.Model { return gatetest.Hosts(1, 3, 3) },
		"moving": func() *gatetest.Model {
			m := gatetest.Hosts(1, 3, 3)
			m.OSDs[8].In = false
			m.Misplaced = 10
			return m
		},
		"down": func() *gatetest.Model {
			m := gatetest.Hosts(1, 3, 3)
			m.OSDs[4].Up = false
			m.Settle()
			return m
		},
		"racks": func() *gatetest.Model {
			m := gatetest.Hosts(3, 2, 2)
			m.Pools = append(m.Pools, gatetest.Pool{ID: 2, Name: "ec", Size: 4, MinSize: 3, Rule: gatetest.RuleEC}, gatetest.Pool{ID: 3, Name: "r", Size: 3, MinSize: 2, Rule: gatetest.RuleRack})
			return m
		},
	}
}

// Every action with every shape of its parameters, on every state: whatever reaches the cluster, the judge allows.
func TestEveryShapeOnEveryState(t *testing.T) {
	var ids [][]int32
	var walk func(start int32, cur []int32)
	walk = func(start int32, cur []int32) {
		if len(cur) > 0 {
			ids = append(ids, append([]int32(nil), cur...))
		}
		if len(cur) == cephcmd.MaxChangeOSDs {
			return
		}
		for i := start; i < 9; i++ {
			walk(i+1, append(cur, i))
		}
	}
	walk(0, nil)
	for name, make := range states() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			made := 0
			for _, f := range cephcmd.ChangeFlags {
				for _, set := range []bool{true, false} {
					m := make()
					m.Flags = []string{"noout"}
					w := must(t)(cephgate.UnsetFlag(f))
					if set {
						w = must(t)(cephgate.SetFlag(f))
					}
					if send(t, m, w) == nil {
						made++
					}
				}
			}
			for _, s := range ids {
				for _, out := range []bool{true, false} {
					m := make()
					w := must(t)(cephgate.In(s))
					if out {
						w = must(t)(cephgate.Out(s))
					}
					if send(t, m, w) == nil {
						made++
					}
				}
			}
			for _, tb := range []cephgate.UpmapTable{cephgate.TableUpmap, cephgate.TableItems, cephgate.TablePrimaries} {
				for ps := range uint32(3) {
					m := make()
					m.MaxOSD = 20
					m.Items = map[string][][2]int32{"1.0": {{0, 15}}, "1.1": {{0, 1}}}
					m.Upmap = map[string][]int32{"1.0": {0, 15}, "1.2": {0, 1}}
					m.Primaries = map[string]int32{"1.0": 15, "1.1": 0}
					if send(t, m, must(t)(cephgate.RmUpmap(tb, 1, ps))) == nil {
						made++
					}
				}
			}
			if made == 0 {
				t.Fatal("nothing was made: the test proves nothing")
			}
		})
	}
}

// No sequence of accepted writes takes more than the limit out before the cluster is clean again, or makes a pool of
// the model unavailable, whatever happens in between.
func TestSequencesStayWithinTheLimits(t *testing.T) {
	const sequences, k = 80, 12
	outs := 0
	for seed := range uint64(sequences) {
		rng := rand.New(rand.NewPCG(seed, 7))
		m := gatetest.Hosts(1+rng.IntN(3), 2+rng.IntN(3), 1+rng.IntN(4))
		if rng.IntN(2) == 0 {
			m.Pools = append(m.Pools, gatetest.Pool{ID: 2, Name: "r", Size: 2, MinSize: 1, Rule: gatetest.RuleRack})
		}
		m.Settle()
		n := int32(len(m.OSDs))
		for range k {
			switch rng.IntN(8) {
			case 0:
				m.Settle()
			case 1:
				// Time passes, data still moves.
				m.Lock()
				m.InSince = time.Now().Add(-time.Hour)
				m.Unlock()
			case 2:
				m.Lock()
				i := rng.IntN(len(m.OSDs))
				m.OSDs[i].Up = !m.OSDs[i].Up
				m.Degraded += 10
				m.Unlock()
			case 3:
				f := cephcmd.ChangeFlags[rng.IntN(len(cephcmd.ChangeFlags))]
				w := must(t)(cephgate.SetFlag(f))
				if rng.IntN(2) == 0 {
					w = must(t)(cephgate.UnsetFlag(f))
				}
				_ = send(t, m, w)
			default:
				var ids []int32
				for range 1 + rng.IntN(cephcmd.MaxChangeOSDs) {
					ids = append(ids, rng.Int32N(n))
				}
				w, err := cephgate.Out(ids)
				if rng.IntN(4) == 0 {
					w, err = cephgate.In(ids)
				}
				if err != nil {
					continue
				}
				if send(t, m, w) == nil && w.Verb() == cephgate.VerbOut {
					outs++
				}
			}
		}
	}
	if outs < 15 {
		t.Fatalf("only %d outs were made: the sequences prove little", outs)
	}
}

// hostRequest is what the host sends as the input of an action, extended by the upmap fields.
type hostRequest struct {
	Action string  `json:"action"`
	Flag   string  `json:"flag"`
	OSDs   []int64 `json:"osds"`
	Table  string  `json:"table"`
	Pool   int64   `json:"pool"`
	PS     uint32  `json:"ps"`
	// State picks the model.
	State uint8 `json:"state"`
}

func FuzzSendFromHostJSON(f *testing.F) {
	for _, seed := range []string{
		`{"action":"out","osds":[0,1,2]}`, `{"action":"out","osds":[0,4]}`, `{"action":"in","osds":[8],"state":1}`,
		`{"action":"set","flag":"noout"}`, `{"action":"set","flag":"pause"}`, `{"action":"unset","flag":"norecover","state":2}`,
		`{"action":"rm","table":"pg_upmap_items","pool":1,"ps":0}`, `{"action":"out","osds":[-1]}`, `{"action":"out","osds":[1,1]}`,
		`{"action":"out","osds":[0,1,2,3,4,5,6,7,8]}`, `{"action":"out","osds":[4294967296]}`, `{"action":"out","osds":[]}`,
	} {
		f.Add([]byte(seed))
	}
	names := []string{"clean", "moving", "down", "racks"}
	f.Fuzz(func(t *testing.T, data []byte) {
		var r hostRequest
		if json.Unmarshal(data, &r) != nil {
			return
		}
		ids := make([]int32, 0, len(r.OSDs))
		for _, id := range r.OSDs {
			if id != int64(int32(id)) {
				return
			}
			ids = append(ids, int32(id))
		}
		var w cephgate.Write
		var err error
		switch r.Action {
		case "set":
			w, err = cephgate.SetFlag(cephcmd.Flag(r.Flag))
		case "unset":
			w, err = cephgate.UnsetFlag(cephcmd.Flag(r.Flag))
		case "out":
			w, err = cephgate.Out(ids)
		case "in":
			w, err = cephgate.In(ids)
		case "rm":
			w, err = cephgate.RmUpmap(cephgate.UpmapTable(r.Table), r.Pool, r.PS)
		}
		m := states()[names[int(r.State)%len(names)]]()
		m.MaxOSD = 20
		m.Items = map[string][][2]int32{"1.0": {{0, 15}}, "1.1": {{0, 1}}}
		m.Upmap = map[string][]int32{"1.0": {0, 15}, "1.2": {0, 1}}
		m.Primaries = map[string]int32{"1.0": 15, "1.1": 0}
		if err != nil {
			w = cephgate.Write{}
		}
		_ = send(t, m, w)
	})
}
