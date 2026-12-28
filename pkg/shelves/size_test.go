package shelves

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// answerLimit is the plugin's maxActionBytes: the largest answer an action returns.
const answerLimit = 512 << 10

// largeCluster is osds OSDs on hosts of 24 bays, each host with its own shelf, every OSD placed.
func largeCluster(osds int) (Input, map[string]Topology) {
	in := Input{MetadataRead: true}
	topologies := map[string]Topology{}
	for first := 0; first < osds; first += 24 {
		name := "ceph-host-" + pad5(first/24)
		h := newHost(name)
		bays := make([]int, 24)
		for bay := range 24 {
			n := first + bay + 1
			dev := "sd" + string(rune('a'+bay/26)) + string(rune('a'+bay%26))
			h.disk(dev, n).drive(n, dev)
			bays[bay] = n
			if id := int32(n - 1); int(id) < osds {
				in.OSDs = append(in.OSDs, cluster.OSD{ID: id, Name: "osd." + itoa(int(id)), Host: name, Exists: true, Up: true, In: true,
					Class: "hdd", Utilization: new(0.4321987654)})
				in.Metadata = append(in.Metadata, osdSpec{id: id, host: name, data: []string{dev}, ids: map[string]int{dev: n}}.meta())
			}
		}
		h.enclosure(uint64(0x500a0b1c2d000000+first), bays...)
		topologies[name] = h.topology()
	}
	return in, topologies
}

func sizeOf(t *testing.T, v any) int {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return len(data)
}

// 2,000 OSDs fit in the answers of the action.
func TestTheAnswersOf2000OSDsFit(t *testing.T) {
	t.Parallel()
	in, topologies := largeCluster(2000)
	r := Build(in, topologies, Options{Sensitive: true})
	if r.Placed != 2000 {
		t.Fatalf("placed %d", r.Placed)
	}
	if n := sizeOf(t, r.Overview()); n > answerLimit {
		t.Fatalf("the overview has %d bytes", n)
	}
	for _, s := range r.Shelves {
		v, ok := r.ShelfView(s.ID)
		if !ok || len(v.Shelves[0].Slots) != 24 || len(v.Drives) != 24 || len(v.OSDs) != len(s.OSDs) || len(s.OSDs) == 0 {
			t.Fatalf("shelf %s: %+v", s.ID, v)
		}
		if n := sizeOf(t, v); n > answerLimit {
			t.Fatalf("shelf %s has %d bytes", s.ID, n)
		}
	}
	if v, ok := r.OSDView(1999); !ok || sizeOf(t, v) > answerLimit || len(v.Drives) != 1 {
		t.Fatalf("osd.1999 %+v", v)
	}
}

// Half the hosts not read and half the OSDs without device ids: those OSDs may be anywhere, and the overview still
// fits.
func TestTheOverviewOfHalfAClusterNotReadFits(t *testing.T) {
	t.Parallel()
	in, topologies := largeCluster(2000)
	for i, name := range slices.Sorted(maps.Keys(topologies)) {
		if i%2 == 0 {
			topologies[name] = Topology{State: "failed", Reason: "The login was refused."}
		}
	}
	for i := range in.Metadata {
		if i%2 == 0 {
			in.Metadata[i].DeviceIDs = nil
		}
	}
	r := Build(in, topologies, Options{})
	if r.Unplaced < 1000 || len(r.Anywhere) == 0 {
		t.Fatalf("unplaced %d, anywhere %d", r.Unplaced, len(r.Anywhere))
	}
	if n := sizeOf(t, r.Overview()); n > answerLimit {
		t.Fatalf("the overview has %d bytes", n)
	}
	for _, s := range r.Shelves {
		if v, _ := r.ShelfView(s.ID); sizeOf(t, v) > answerLimit {
			t.Fatalf("shelf %s has %d bytes", s.ID, sizeOf(t, v))
		}
	}
}
