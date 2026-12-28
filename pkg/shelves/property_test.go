package shelves

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	v1 "github.com/omniviewdev/systems-broker/api/v1"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// The property: whatever the shelves, hosts, paths and numberings, whatever a host that another host contradicts
// gets wrong, and whichever hosts are not read, a device or drive shown in a slot is in that bay, a slot shown empty
// is empty, a drive shown free has no OSD, and the loss of a shelf or of the disks behind a host names every OSD it
// may lose. A host whose word nobody can check (the only reader of its numbering of a shelf) is trusted, as the
// broker's join rule is: its faults are out of reach of any rule here.

type numberingSpec struct {
	prefix string
	source v1.SlotNumberSource
	// listsAll: the enclosure lists every bay (an enclosure processor); else only the bays that hold a drive.
	listsAll bool
}

var numberings = []numberingSpec{
	{"n", v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES, true},
	{"k", v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL, true},
	{"b", v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE, false},
}

type worldShelf struct {
	id      uint64
	bays    []int          // drive number by bay, 0 for empty
	offsets map[string]int // the number of bay 0 in each numbering
}

type attach struct {
	shelf     int
	numbering numberingSpec
	fault     string // "", "rotate", "empty", "noos", "conflict"
}

type worldHost struct {
	name     string
	read     bool
	attached []attach
	internal int            // drive number inside the server, 0 for none
	devices  map[int]string // drive number to its device name on this host
}

type worldOSD struct {
	id     int32
	host   string
	drives []int // data first, then the DB
	meta   cephcmd.OSDMeta
}

type world struct {
	shelves []worldShelf
	hosts   []*worldHost
	osds    []worldOSD
	bayOf   map[int][2]int // drive number to shelf and bay
}

func randomWorld(rng *rand.Rand) *world {
	w := &world{bayOf: map[int][2]int{}}
	drive := 0
	// Some drives are of a model whose Ceph ids do not carry the serial number the broker reads.
	odd := rng.IntN(3) == 0
	next := func() int {
		drive++
		if odd && rng.IntN(2) == 0 {
			return oddDrives + drive
		}
		return drive
	}
	for s := range 1 + rng.IntN(3) {
		ws := worldShelf{id: 0x500b0000 + uint64(s), bays: make([]int, 3+rng.IntN(6)), offsets: map[string]int{}}
		for _, n := range numberings {
			ws.offsets[n.prefix] = rng.IntN(2)
		}
		for bay := range ws.bays {
			if rng.IntN(10) < 7 {
				n := next()
				ws.bays[bay] = n
				w.bayOf[n] = [2]int{s, bay}
			}
		}
		w.shelves = append(w.shelves, ws)
	}
	for i := range 1 + rng.IntN(4) {
		h := &worldHost{name: "h" + strconv.Itoa(i), read: rng.IntN(4) > 0, devices: map[int]string{}}
		for s := range w.shelves {
			if rng.IntN(10) < 6 {
				h.attached = append(h.attached, attach{shelf: s, numbering: numberings[rng.IntN(len(numberings))]})
			}
		}
		if rng.IntN(2) == 0 {
			h.internal = next()
		}
		w.hosts = append(w.hosts, h)
	}
	// A fault only where a read host of the same numbering of the shelf tells the truth.
	for s := range w.shelves {
		for _, n := range numberings {
			var group []*attach
			for _, h := range w.hosts {
				for i := range h.attached {
					if a := &h.attached[i]; h.read && a.shelf == s && a.numbering.prefix == n.prefix {
						group = append(group, a)
					}
				}
			}
			if len(group) >= 2 && rng.IntN(2) == 0 {
				group[rng.IntN(len(group))].fault = []string{"rotate", "empty", "noos", "conflict"}[rng.IntN(4)]
			}
		}
	}
	// Two drives swapped by the only reader of a numbering show when another numbering of the shelf names both: the two
	// numberings no longer pair up the same way.
	for s := range w.shelves {
		if slices.ContainsFunc(w.hosts, func(h *worldHost) bool {
			return slices.ContainsFunc(h.attached, func(a attach) bool { return a.shelf == s && a.fault != "" })
		}) || rng.IntN(2) == 0 {
			continue
		}
		var all []*attach
		for _, h := range w.hosts {
			for i := range h.attached {
				if a := &h.attached[i]; h.read && a.shelf == s {
					all = append(all, a)
				}
			}
		}
		if len(all) < 2 || all[0].numbering.prefix == all[1].numbering.prefix {
			continue
		}
		all[rng.IntN(2)].fault = "swap"
	}
	// Device names, in an order of each host's own.
	for _, h := range w.hosts {
		var drives []int
		for _, a := range h.attached {
			for _, n := range w.shelves[a.shelf].bays {
				if n > 0 && !slices.Contains(drives, n) {
					drives = append(drives, n)
				}
			}
		}
		if h.internal > 0 {
			drives = append(drives, h.internal)
		}
		rng.Shuffle(len(drives), func(i, j int) { drives[i], drives[j] = drives[j], drives[i] })
		for i, n := range drives {
			h.devices[n] = "sd" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		}
	}
	// OSDs: on a drive of a host that presents it, some with the DB inside the server; names may be stale and ids
	// absent.
	id := int32(0)
	for _, h := range w.hosts {
		for _, n := range slices.Sorted(maps.Keys(h.devices)) {
			dev := h.devices[n]
			if n == h.internal || rng.IntN(10) >= 6 || slices.ContainsFunc(w.osds, func(o worldOSD) bool { return slices.Contains(o.drives, n) }) {
				continue
			}
			o := worldOSD{id: id, host: h.name, drives: []int{n}}
			id++
			o.meta = cephcmd.OSDMeta{ID: o.id, Hostname: h.name + ".lab.test", BdevDevices: []string{dev}, DeviceIDs: map[string]string{},
				DevicePaths: map[string]string{}}
			if h.internal > 0 && rng.IntN(3) == 0 {
				o.drives = append(o.drives, h.internal)
				o.meta.DBDevices, o.meta.DedicatedDB = []string{h.devices[h.internal]}, new(true)
			}
			for i, n := range o.drives {
				name := h.devices[n]
				if rng.IntN(8) == 0 {
					// The names changed since the OSD started: Ceph's name is another drive's now. At the start it was
					// this drive's, so no other device of the OSD had it.
					for _, other := range slices.Sorted(maps.Keys(h.devices)) {
						if !slices.Contains(o.drives, other) && !slices.Contains(o.meta.BdevDevices[:i], h.devices[other]) {
							name = h.devices[other]
							break
						}
					}
				}
				if i == 0 {
					o.meta.BdevDevices = []string{name}
				} else {
					o.meta.DBDevices = []string{name}
				}
				if rng.IntN(5) > 0 {
					o.meta.DeviceIDs[name] = cephID(n)
				}
			}
			w.osds = append(w.osds, o)
		}
	}
	return w
}

// topology is what the broker of h reports.
func (w *world) topology(h *worldHost) Topology {
	if !h.read {
		return Topology{State: "failed", Reason: "The login was refused."}
	}
	x := newHost(h.name)
	for _, n := range slices.Sorted(maps.Keys(h.devices)) {
		x.disk(h.devices[n], n).drive(n, h.devices[n])
	}
	for _, a := range h.attached {
		ws := w.shelves[a.shelf]
		suffix := hexOf(ws.id)
		e := &v1.Enclosure{LogicalIdentifier: new(ws.id), Vendor: new("TESTCO"), Product: new("SHELF"), SlotNumberSource: a.numbering.source}
		if a.numbering.listsAll {
			e.Processors = []*v1.EnclosureProcessor{{}}
		}
		x.add("enclosure/"+suffix, &v1.Record{Value: &v1.Record_Enclosure{Enclosure: e}})
		bays := len(ws.bays)
		target := rand.New(rand.NewPCG(ws.id, uint64(len(h.name)))).IntN(bays)
		var occupied []int
		for bay, n := range ws.bays {
			if n > 0 {
				occupied = append(occupied, bay)
			}
		}
		for bay, n := range ws.bays {
			number := bay
			switch {
			case a.fault == "rotate":
				number = (bay + 1) % bays
			case a.fault == "swap" && len(occupied) >= 2 && bay == occupied[0]:
				number = occupied[1]
			case a.fault == "swap" && len(occupied) >= 2 && bay == occupied[1]:
				number = occupied[0]
			}
			s := &v1.DriveSlot{EnclosureId: "enclosure/" + suffix, SlotNumber: new(uint32(number + ws.offsets[a.numbering.prefix])),
				SlotNumberSource: a.numbering.source, Occupancy: v1.SlotOccupancy_SLOT_OCCUPANCY_EMPTY}
			switch {
			case bay == target && n > 0 && a.fault == "empty":
			case bay == target && n > 0 && a.fault == "noos":
				s.Occupancy = v1.SlotOccupancy_SLOT_OCCUPANCY_NO_OS_DEVICE
			case bay == target && n > 0 && a.fault == "conflict":
				s.Occupancy, s.Conflicts = v1.SlotOccupancy_SLOT_OCCUPANCY_UNSPECIFIED, []string{"two candidates"}
			case n > 0:
				s.Occupancy, s.DriveKey, s.Join = v1.SlotOccupancy_SLOT_OCCUPANCY_OCCUPIED, new(ref(n).GetKey()), joinOf(a.numbering.source)
			case !a.numbering.listsAll:
				continue
			}
			x.add("slot/"+suffix+"/"+a.numbering.prefix+itoa(int(*s.SlotNumber)), &v1.Record{Value: &v1.Record_DriveSlot{DriveSlot: s}})
		}
	}
	return x.topology()
}

// bayOfSlot is the shelf and bay of a slot id of the report, by the world's numbering.
func (w *world) bayOfSlot(id string) (int, int, bool) {
	cut := strings.LastIndexByte(id, '/')
	shelf, key := id[:cut], id[cut+1:]
	prefix, number, ok := numbering(key)
	for s, ws := range w.shelves {
		if shelf == "enclosure/"+hexOf(ws.id) && ok {
			bay := number - ws.offsets[prefix]
			return s, bay, bay >= 0 && bay < len(ws.bays)
		}
	}
	return 0, 0, false
}

func driveNumber(t *testing.T, r *Report, ref string) int {
	t.Helper()
	n, err := strconv.Atoi(strings.TrimPrefix(driveOf(t, r, ref).Serial, "TESTSN"))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestNoShownSlotOrFreeDriveIsWrong(t *testing.T) {
	t.Parallel()
	var placed, free, empty, shared, unread int
	for seed := range uint64(1500) {
		rng := rand.New(rand.NewPCG(seed, 7))
		w := randomWorld(rng)
		in := Input{MetadataRead: true}
		users := map[int][]int32{}
		for _, o := range w.osds {
			in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: rng.IntN(5) > 0, In: true})
			in.Metadata = append(in.Metadata, o.meta)
			for _, n := range o.drives {
				users[n] = append(users[n], o.id)
			}
		}
		topologies := map[string]Topology{}
		for _, h := range w.hosts {
			topologies[h.name] = w.topology(h)
			if !h.read {
				unread++
			}
		}
		r := Build(in, topologies, Options{Sensitive: true})
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d: "+format, append([]any{seed}, args...)...)
		}
		inBay := func(slot string, n int) bool {
			s, bay, ok := w.bayOfSlot(slot)
			return ok && w.shelves[s].bays[bay] == n && n > 0
		}
		for _, shelf := range r.Shelves {
			if len(shelf.Hosts) > 1 {
				shared++
			}
			for _, s := range shelf.Slots {
				switch s.State {
				case SlotOccupied:
					n := driveNumber(t, r, s.Drive)
					if !inBay(s.ID, n) {
						fail("slot %s shows drive %d, which is not in that bay", s.ID, n)
					}
					for _, u := range s.OSDs {
						if !slices.Contains(users[n], u.ID) {
							fail("slot %s says osd.%d uses drive %d", s.ID, u.ID, n)
						}
					}
					if s.Use == UseNone {
						free++
						if len(users[n]) > 0 {
							fail("slot %s shows drive %d free, but %v use it", s.ID, n, users[n])
						}
					}
				case SlotEmpty:
					empty++
					if sh, bay, ok := w.bayOfSlot(s.ID); !ok || w.shelves[sh].bays[bay] != 0 {
						fail("slot %s is shown empty", s.ID)
					}
				}
			}
			// The loss of the shelf names every OSD in it.
			sh, _, _ := w.bayOfSlot(shelf.ID + "/x0")
			for _, o := range w.osds {
				inShelf := slices.ContainsFunc(o.drives, func(n int) bool { b, ok := w.bayOf[n]; return ok && b[0] == sh })
				if inShelf && !slices.Contains(shelf.OSDs, o.id) && !slices.Contains(shelf.Unplaced, o.id) && !slices.Contains(r.Anywhere, o.id) {
					fail("osd.%d is in shelf %s, which names it neither lost nor maybe lost", o.id, shelf.ID)
				}
				if !inShelf && slices.Contains(shelf.OSDs, o.id) {
					fail("shelf %s says it holds osd.%d", shelf.ID, o.id)
				}
			}
		}
		for _, o := range r.OSDs {
			wo := w.osds[slices.IndexFunc(w.osds, func(x worldOSD) bool { return x.id == o.ID })]
			for i, d := range o.Devices {
				if d.Drive == "" {
					continue
				}
				n := driveNumber(t, r, d.Drive)
				if !slices.Contains(wo.drives, n) {
					fail("osd.%d device %d is said to be drive %d, not one of %v", o.ID, i, n, wo.drives)
				}
				if d.Slot != "" {
					placed++
					if !inBay(d.Slot, n) {
						fail("osd.%d is shown in slot %s, which does not hold drive %d", o.ID, d.Slot, n)
					}
				}
			}
		}
		for _, h := range r.Hosts {
			wh := w.hosts[slices.IndexFunc(w.hosts, func(x *worldHost) bool { return x.name == h.Name })]
			if h.State != HostRead {
				continue
			}
			for _, o := range w.osds {
				on := slices.ContainsFunc(o.drives, func(n int) bool { _, ok := wh.devices[n]; return ok })
				if on && !slices.Contains(h.Behind, o.id) && !slices.Contains(h.BehindUnplaced, o.id) && !slices.Contains(r.Anywhere, o.id) {
					fail("osd.%d is behind %s, which names it neither lost nor maybe lost", o.id, h.Name)
				}
				if !on && slices.Contains(h.Behind, o.id) {
					fail("%s says osd.%d is behind it", h.Name, o.id)
				}
			}
		}
		for _, l := range r.Look {
			if l.Slot == "" {
				continue
			}
			for _, u := range l.OSDs {
				wo := w.osds[slices.IndexFunc(w.osds, func(x worldOSD) bool { return x.id == u.ID })]
				if !slices.ContainsFunc(wo.drives, func(n int) bool { return inBay(l.Slot, n) }) {
					fail("look names slot %s for osd.%d", l.Slot, u.ID)
				}
			}
		}
	}
	// The rule must still place: a rule that says "not known" to everything would pass the rest.
	if placed < 1000 || free < 100 || empty < 500 || shared < 300 || unread < 200 {
		t.Fatalf("placed %d devices, %d free slots, %d empty slots, %d shared shelves, %d hosts not read", placed, free, empty, shared, unread)
	}
	t.Logf("placed %d devices, %d free slots, %d empty slots, %d shared shelves, %d hosts not read", placed, free, empty, shared, unread)
}
