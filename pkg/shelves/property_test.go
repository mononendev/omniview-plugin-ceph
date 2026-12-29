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
	// before are the bays before a swap, a replaced, removed or inserted drive; nil without one. A host read before it
	// (stale) reports them.
	before []int
}

// baysAt are the bays as a host that read before (stale) or after the change sees them.
func (ws worldShelf) baysAt(stale bool) []int {
	if stale && ws.before != nil {
		return ws.before
	}
	return ws.bays
}

type attach struct {
	shelf     int
	numbering numberingSpec
	fault     string // "", "rotate", "empty", "noos", "conflict", "swap"
}

type worldHost struct {
	name     string
	read     bool
	attached []attach
	internal int            // drive number inside the server, 0 for none
	devices  map[int]string // drive number to its device name on this host, before and after the change
	// stale: the host was read before the change of a shelf.
	stale bool
	// partial: the host could not see everything: it leaves out the first drive of its first shelf, and its slot.
	partial bool
}

// hidden is the drive a partial host leaves out, or 0.
func (w *world) hidden(h *worldHost) int {
	if !h.partial || len(h.attached) == 0 {
		return 0
	}
	for _, n := range w.shelves[h.attached[0].shelf].baysAt(h.stale) {
		if n > 0 {
			return n
		}
	}
	return 0
}

// sees: the host presents drive n in the world it read (stale: before the change), or now.
func (w *world) sees(h *worldHost, n int, stale bool) bool {
	if n == h.internal {
		return true
	}
	for _, a := range h.attached {
		if slices.Contains(w.shelves[a.shelf].baysAt(stale), n) {
			return true
		}
	}
	return false
}

// content is what bay holds in the world of a host read before (stale) or after the change.
func (w *world) content(shelf, bay int, stale bool) int { return w.shelves[shelf].baysAt(stale)[bay] }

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
		// A change of the shelf that some hosts read before: two drives swapped, one replaced, removed or inserted.
		if rng.IntN(3) == 0 {
			ws.before = slices.Clone(ws.bays)
			var full, free []int
			for bay, n := range ws.bays {
				if n > 0 {
					full = append(full, bay)
				} else {
					free = append(free, bay)
				}
			}
			switch k := rng.IntN(4); {
			case k == 0 && len(full) >= 2:
				x, y := full[0], full[len(full)-1]
				ws.bays[x], ws.bays[y] = ws.bays[y], ws.bays[x]
			case k == 1 && len(full) > 0:
				ws.bays[full[0]] = next()
			case k == 2 && len(full) > 0:
				ws.bays[full[0]] = 0
			case len(free) > 0:
				ws.bays[free[0]] = next()
			}
			for bay, n := range ws.bays {
				if n > 0 {
					w.bayOf[n] = [2]int{s, bay}
				}
			}
		}
		w.shelves = append(w.shelves, ws)
	}
	for i := range 1 + rng.IntN(4) {
		h := &worldHost{name: "h" + strconv.Itoa(i), read: rng.IntN(4) > 0, devices: map[int]string{}, stale: rng.IntN(3) == 0, partial: rng.IntN(6) == 0}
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
	// A fault only where a read host that read at the same time tells the truth about the shelf: in the same numbering
	// any fault, in another numbering only those that the bays of the two numberings show (a lone reader whose numbers
	// are shifted is another numbering, which nothing can tell).
	type reader struct {
		h *worldHost
		a *attach
	}
	for s := range w.shelves {
		var readers []reader
		for _, h := range w.hosts {
			for i := range h.attached {
				if a := &h.attached[i]; h.read && a.shelf == s {
					readers = append(readers, reader{h, a})
				}
			}
		}
		rng.Shuffle(len(readers), func(i, j int) { readers[i], readers[j] = readers[j], readers[i] })
		for _, r := range readers {
			if rng.IntN(3) > 0 {
				continue
			}
			same, other, lists := false, false, false
			for _, peer := range readers {
				if peer.h != r.h && peer.a.fault == "" && peer.h.stale == r.h.stale && !peer.h.partial {
					same = same || peer.a.numbering.prefix == r.a.numbering.prefix
					other = other || peer.a.numbering.prefix != r.a.numbering.prefix
					lists = lists || peer.a.numbering.listsAll
				}
			}
			// A phantom (a drive reported in an empty bay that no host presents) shows only against a host that lists
			// every bay.
			switch {
			case same && lists:
				r.a.fault = []string{"rotate", "empty", "noos", "conflict", "phantom"}[rng.IntN(5)]
			case same:
				r.a.fault = []string{"rotate", "empty", "noos", "conflict"}[rng.IntN(4)]
			case other && lists:
				r.a.fault = []string{"swap", "empty", "noos", "conflict", "phantom"}[rng.IntN(5)]
			case other:
				r.a.fault = []string{"swap", "empty", "noos", "conflict"}[rng.IntN(4)]
			}
		}
	}
	// Device names, in an order of each host's own.
	for _, h := range w.hosts {
		var drives []int
		for _, a := range h.attached {
			for _, n := range slices.Concat(w.shelves[a.shelf].before, w.shelves[a.shelf].bays) {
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
			if n == h.internal || !w.sees(h, n, false) || rng.IntN(10) >= 6 || slices.ContainsFunc(w.osds, func(o worldOSD) bool { return slices.Contains(o.drives, n) }) {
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
						if w.sees(h, other, false) && !slices.Contains(o.drives, other) && !slices.Contains(o.meta.BdevDevices[:i], h.devices[other]) {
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
	hidden := w.hidden(h)
	for _, n := range slices.Sorted(maps.Keys(h.devices)) {
		if w.sees(h, n, h.stale) && n != hidden {
			x.disk(h.devices[n], n).drive(n, h.devices[n])
		}
	}
	for _, a := range h.attached {
		ws := w.shelves[a.shelf]
		suffix := hexOf(ws.id)
		e := &v1.Enclosure{LogicalIdentifier: new(ws.id), Vendor: new("TESTCO"), Product: new("SHELF"), SlotNumberSource: a.numbering.source}
		if a.numbering.listsAll {
			e.Processors = []*v1.EnclosureProcessor{{}}
		}
		x.add("enclosure/"+suffix, &v1.Record{Value: &v1.Record_Enclosure{Enclosure: e}})
		seen := ws.baysAt(h.stale)
		bays := len(seen)
		target := rand.New(rand.NewPCG(ws.id, uint64(len(h.name)))).IntN(bays)
		var occupied []int
		phantom := -1
		for bay, n := range seen {
			if n > 0 {
				occupied = append(occupied, bay)
			} else if phantom < 0 {
				phantom = bay
			}
		}
		for bay, n := range seen {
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
			case n > 0 && n == hidden:
				continue
			case bay == phantom && a.fault == "phantom":
				s.Occupancy = v1.SlotOccupancy_SLOT_OCCUPANCY_NO_OS_DEVICE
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
	t := x.topology()
	if h.partial {
		t.Drives.Batch.Metadata.Partial = true
	}
	return t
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
	var placed, free, empty, shared, unread, stale int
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
			if h.read && h.stale && slices.ContainsFunc(h.attached, func(a attach) bool { return w.shelves[a.shelf].before != nil }) {
				stale++
			}
		}
		r := Build(in, topologies, Options{Sensitive: true})
		fail := func(format string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d: "+format, append([]any{seed}, args...)...)
		}
		// A shown state must hold in the world of every host that reports the slot: when hosts read at different times
		// see different drives in a bay, it is not known.
		byName := map[string]*worldHost{}
		for _, h := range w.hosts {
			byName[h.name] = h
		}
		slotHosts := map[string][]string{}
		for _, shelf := range r.Shelves {
			for _, s := range shelf.Slots {
				slotHosts[s.ID] = s.Hosts
			}
		}
		holds := func(slot string, n int) bool {
			sh, bay, ok := w.bayOfSlot(slot)
			if !ok || len(slotHosts[slot]) == 0 {
				return false
			}
			for _, h := range slotHosts[slot] {
				if w.content(sh, bay, byName[h].stale) != n {
					return false
				}
			}
			return true
		}
		inBay := func(slot string, n int) bool { return n > 0 && holds(slot, n) }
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
				case SlotNoOSDevice:
					sh, bay, ok := w.bayOfSlot(s.ID)
					for _, h := range s.Hosts {
						if !ok || w.content(sh, bay, byName[h].stale) == 0 {
							fail("slot %s is shown holding a drive no host presents, but it is empty", s.ID)
						}
					}
				case SlotEmpty:
					empty++
					if !holds(s.ID, 0) {
						fail("slot %s is shown empty", s.ID)
					}
				}
			}
			// The loss of the shelf names every OSD in it.
			sh, _, _ := w.bayOfSlot(shelf.ID + "/x0")
			for _, o := range w.osds {
				inShelf := slices.ContainsFunc(o.drives, func(n int) bool {
					return slices.ContainsFunc(shelf.Hosts, func(h string) bool { return slices.Contains(w.shelves[sh].baysAt(byName[h].stale), n) })
				})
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
				on := slices.ContainsFunc(o.drives, func(n int) bool { return w.sees(wh, n, wh.stale) })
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
	if placed < 1000 || free < 100 || empty < 500 || shared < 300 || unread < 200 || stale < 200 {
		t.Fatalf("placed %d devices, %d free slots, %d empty slots, %d shared shelves, %d hosts not read, %d read before a change", placed, free, empty, shared, unread, stale)
	}
	t.Logf("placed %d devices, %d free slots, %d empty slots, %d shared shelves, %d hosts not read, %d read before a change", placed, free, empty, shared, unread, stale)
}
