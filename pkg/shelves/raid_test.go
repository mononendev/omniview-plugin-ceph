package shelves

import (
	"slices"
	"strings"
	"testing"

	v1 "github.com/omniviewdev/systems-broker/api/v1"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// The layout of two hosts (hosta and hostb, in lower case as Ceph names them), with invented values. hostb has a RAID controller (megaraid_sas) that presents 15 SSDs one
// by one and an enclosure with no slot behind it, and a host bus adapter with a 24-slot shelf that hosta reaches too.
// hosta has 8 more drives in an enclosure of its own that names no model. Both hosts could not see every device.

const (
	raidPCI    = "0000:77:00.0"
	raidDriver = "megaraid_sas"
	sharedID   = 0x5000000a
	ownID      = 0x6000000b
)

// raidDrive is drive n behind a RAID controller: the kernel's path has the controller's PCI address and driver.
func (h *host) raidDrive(n int, device, pci string) *host {
	d := &v1.PhysicalDrive{Drive: ref(n), Paths: []*v1.DrivePath{{BlockDevice: device, HostDriver: new(raidDriver), ControllerPci: new(pci)}}}
	return h.add("drive/"+d.GetDrive().GetKey(), &v1.Record{Value: &v1.Record_PhysicalDrive{PhysicalDrive: d}})
}

// alsoVia adds a second path of drive n, through another controller.
func (h *host) alsoVia(n int, device, pci string) *host {
	for _, r := range h.recs {
		if d := r.GetPhysicalDrive(); d != nil && d.GetDrive().GetKey() == ref(n).GetKey() {
			d.Paths = append(d.Paths, &v1.DrivePath{BlockDevice: device, HostDriver: new("mpt3sas"), ControllerPci: new(pci)})
		}
	}
	return h
}

// raidEnclosure is an enclosure that lists no slot, behind the RAID controller of pci.
func (h *host) raidEnclosure(record string, pci string) *host {
	return h.add("enclosure/"+record, &v1.Record{Value: &v1.Record_Enclosure{Enclosure: &v1.Enclosure{
		Vendor: new("TESTCO"), Product: new("QUUXBP"), SlotNumberSource: v1.SlotNumberSource_SLOT_NUMBER_SOURCE_UNSPECIFIED,
		Processors: []*v1.EnclosureProcessor{{ScsiAddress: "0:0:32:0", HostDriver: new(raidDriver), ControllerPci: new(pci), BehindRaidController: true}},
	}}})
}

// sesEnclosure is a shelf with one processor that was read as read says, whose slots are numbered by source, and that
// reports slotCount slots: bays hold drive numbers, but only the first len(bays) slot records arrive.
func (h *host) sesEnclosure(id uint64, source v1.SlotNumberSource, read v1.EnclosureRead, slotCount uint32, bays ...int) *host {
	suffix := hexOf(id)
	h.add("enclosure/"+suffix, &v1.Record{Value: &v1.Record_Enclosure{Enclosure: &v1.Enclosure{
		LogicalIdentifier: new(id), Vendor: new("TESTCO"), Product: new("SHELF24"), SlotNumberSource: source, SlotCount: slotCount,
		Processors: []*v1.EnclosureProcessor{{ScsiAddress: "5:0:40:0", Read: read}},
	}}})
	for bay, n := range bays {
		s := &v1.DriveSlot{EnclosureId: "enclosure/" + suffix, SlotNumber: new(uint32(bay)), SlotNumberSource: source,
			Occupancy: v1.SlotOccupancy_SLOT_OCCUPANCY_OCCUPIED, DriveKey: new(ref(n).GetKey()), Join: v1.SlotJoin_SLOT_JOIN_KERNEL_LINK}
		h.add("slot/"+suffix+"/b"+itoa(bay), &v1.Record{Value: &v1.Record_DriveSlot{DriveSlot: s}})
	}
	return h
}

// bareEnclosure is an enclosure of a host bus adapter: no model, no processor, a slot for each bay.
func (h *host) bareEnclosure(id uint64, bays ...int) *host {
	suffix := hexOf(id)
	h.add("enclosure/"+suffix, &v1.Record{Value: &v1.Record_Enclosure{Enclosure: &v1.Enclosure{
		LogicalIdentifier: new(id), SlotNumberSource: v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL_AND_FIRMWARE,
	}}})
	for bay, n := range bays {
		s := &v1.DriveSlot{EnclosureId: "enclosure/" + suffix, SlotNumber: new(uint32(bay)),
			SlotNumberSource: v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL_AND_FIRMWARE, Occupancy: v1.SlotOccupancy_SLOT_OCCUPANCY_OCCUPIED,
			DriveKey: new(ref(n).GetKey()), Join: v1.SlotJoin_SLOT_JOIN_KERNEL_LINK_AND_FIRMWARE_BAY}
		h.add("slot/"+suffix+"/b"+itoa(bay), &v1.Record{Value: &v1.Record_DriveSlot{DriveSlot: s}})
	}
	return h
}

// weaken names drive n by its kernel name only, as a drive without a WWN or serial number is.
func (h *host) weaken(n int) *host {
	for _, r := range h.recs {
		if d := r.GetPhysicalDrive(); d != nil && d.GetDrive().GetKey() == ref(n).GetKey() {
			d.Drive.Strength = v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_KERNEL_NAME
		}
		if d := r.GetDiskDetails(); d != nil && d.GetDrive().GetKey() == ref(n).GetKey() {
			d.Drive.Strength = v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_KERNEL_NAME
		}
	}
	return h
}

// unnameSlot makes the slot of bay of the shared shelf hold a drive that the host does not name: no identity.
func (h *host) unnameSlot(bay int) *host {
	for _, r := range h.recs {
		if s := r.GetDriveSlot(); s != nil && r.GetId() == "slot/"+hexOf(sharedID)+"/b"+itoa(bay) {
			s.DriveKey, s.Occupancy = nil, v1.SlotOccupancy_SLOT_OCCUPANCY_NO_OS_DEVICE
		}
	}
	return h
}

type layout struct {
	a, b *host
	osds []osdSpec
}

const (
	sharedFirst = 101 // drives 101..124 are the shared shelf: bays 0..23
	raidFirst   = 201 // drives 201..215 are behind the RAID controller
	ownFirst    = 301 // drives 301..308 are in hosta's own enclosure
)

func device(n int) string { return "sd" + itoa(n) }

func newLayout() *layout {
	l := &layout{a: newHost("hosta"), b: newHost("hostb")}
	l.a.partial, l.b.partial = true, true
	bays := make([]int, 24)
	for i := range bays {
		bays[i] = sharedFirst + i
		for _, h := range []*host{l.a, l.b} {
			h.disk(device(sharedFirst+i), sharedFirst+i).drive(sharedFirst+i, device(sharedFirst+i))
		}
	}
	for _, h := range []*host{l.a, l.b} {
		h.sesEnclosure(sharedID, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL_AND_FIRMWARE, v1.EnclosureRead_ENCLOSURE_READ_NOT_GRANTED, 24, bays...)
	}
	own := make([]int, 8)
	for i := range own {
		own[i] = ownFirst + i
		l.a.disk(device(ownFirst+i), ownFirst+i).drive(ownFirst+i, device(ownFirst+i))
	}
	l.a.bareEnclosure(ownID, own...)
	for i := range 15 {
		l.b.disk(device(raidFirst+i), raidFirst+i).raidDrive(raidFirst+i, device(raidFirst+i), raidPCI)
	}
	l.b.raidEnclosure("raid32", raidPCI)
	// 22 OSDs on the shared shelf, 11 of each host; bays 22 and 23 hold no OSD.
	for i := range 22 {
		n, name := sharedFirst+i, "hosta"
		if i >= 11 {
			name = "hostb"
		}
		l.osds = append(l.osds, osdSpec{id: int32(i), host: name, data: []string{device(n)}, ids: map[string]int{device(n): n}})
	}
	for i := range 15 {
		n := raidFirst + i
		l.osds = append(l.osds, osdSpec{id: int32(100 + i), host: "hostb", data: []string{device(n)}, ids: map[string]int{device(n): n}})
	}
	return l
}

// plain adds osd.300 on a drive of strong identity that no slot names and no RAID controller holds.
func (l *layout) plain() *layout {
	l.b.disk("sdq", 400).drive(400, "sdq")
	l.osds = append(l.osds, osdSpec{id: 300, host: "hostb", data: []string{"sdq"}, ids: map[string]int{"sdq": 400}})
	return l
}

func (l *layout) build(t *testing.T) *Report {
	t.Helper()
	return build(t, l.osds, nil, l.a, l.b)
}

func shelfNamed(t *testing.T, r *Report, part string) Shelf {
	t.Helper()
	for _, s := range r.Shelves {
		if strings.Contains(s.Name, part) {
			return s
		}
	}
	t.Fatalf("no shelf named like %q in %+v", part, r.Shelves)
	return Shelf{}
}

func mayBeInShelf(r *Report, s Shelf, osd int32) bool {
	return slices.Contains(s.Unplaced, osd) || slices.Contains(r.Anywhere, osd)
}

func noMaybe(t *testing.T, r *Report, s Shelf) {
	t.Helper()
	if len(s.Unplaced) != 0 || len(r.Anywhere) != 0 {
		t.Fatalf("%s: OSDs that may be in the shelf %v (anywhere %v) although every slot holds another drive", s.Name, s.Unplaced, r.Anywhere)
	}
	for _, note := range s.Notes {
		if strings.Contains(note, "could not see every device") {
			t.Fatalf("%s: a note about slots that are not listed: %q", s.Name, note)
		}
	}
}

// The RAID backplane lists the drives behind its controller, with their OSDs and no slot; the shared shelf and the
// enclosure of the host bus adapter are not said to hold any OSD that may be there.
func TestDrivesBehindARAIDControllerAreListedUnderItsOnlyEnclosureWithoutASlot(t *testing.T) {
	t.Parallel()
	r := newLayout().build(t)
	if len(r.Shelves) != 3 {
		t.Fatalf("shelves %+v", r.Shelves)
	}
	raid := shelfNamed(t, r, "QUUXBP")
	c := raid.Controller
	if c == nil || c.Host != "hostb" || c.Driver != raidDriver || c.DriveCount != 15 || len(c.Drives) != 15 || raid.SlotCount != 0 {
		t.Fatalf("controller %+v of %+v", c, raid)
	}
	if !strings.Contains(c.Note, "concluded from the RAID controller") || !strings.Contains(c.Note, "gives no slot") {
		t.Fatalf("the note does not say how membership was concluded: %q", c.Note)
	}
	want := []int32{}
	for i := range int32(15) {
		want = append(want, 100+i)
	}
	if !slices.Equal(raid.OSDs, want) {
		t.Fatalf("OSDs of the backplane %v", raid.OSDs)
	}
	for i, d := range c.Drives {
		if d.Use != UseOSD || len(d.OSDs) != 1 || d.OSDs[0].ID != int32(100+i) || !d.OSDs[0].Up || d.Device != device(raidFirst+i) {
			t.Fatalf("drive %d: %+v", i, d)
		}
		o := osdOf(t, r, int32(100+i))
		if !o.Known || len(o.Devices) != 1 || o.Devices[0].Shelf != raid.ID || o.Devices[0].Slot != "" || !slices.Equal(o.Shelves, []string{raid.ID}) ||
			!strings.Contains(o.Devices[0].Reason, "slot is not known") {
			t.Fatalf("osd.%d %+v", 100+i, o)
		}
	}
	shared, own := shelfNamed(t, r, "SHELF24"), shelfNamed(t, r, "Enclosure in hosta")
	if len(shared.OSDs) != 22 || shared.SlotCount != 24 || shared.Controller != nil {
		t.Fatalf("shared shelf %+v", shared)
	}
	if len(own.OSDs) != 0 || own.SlotCount != 8 || !strings.HasPrefix(own.Name, "Enclosure in hosta, 8 slots") {
		t.Fatalf("own enclosure %+v", own)
	}
	for _, s := range own.Slots {
		if s.State != SlotOccupied || s.Use != UseNone {
			t.Fatalf("a drive of hosta is not free: %+v", s)
		}
	}
	noMaybe(t, r, shared)
	// The enclosure of the host bus adapter lists only the bays that hold a drive a partial host sees: its note is true.
	if len(own.Unplaced) != 0 || !slices.ContainsFunc(own.Notes, func(n string) bool { return strings.Contains(n, "could not see every device") }) {
		t.Fatalf("own enclosure %+v", own)
	}
	// Neither the RAID backplane's drives nor any other is said to be in the shared shelf.
	for _, id := range want {
		if mayBeInShelf(r, shared, id) || mayBeInShelf(r, raid, id) {
			t.Fatalf("osd.%d may be in a shelf that its drive is proven not to be in", id)
		}
	}
}

// The views of a shelf give its drives and what pulling them does; the overview leaves the list out.
func TestTheViewsOfAShelfBehindAControllerListItsDrives(t *testing.T) {
	t.Parallel()
	r := newLayout().build(t)
	id := shelfNamed(t, r, "QUUXBP").ID
	over := r.Overview()
	if c := over.Shelves[slices.IndexFunc(over.Shelves, func(s Shelf) bool { return s.ID == id })].Controller; c == nil || c.DriveCount != 15 || c.Drives != nil {
		t.Fatalf("overview controller %+v", c)
	}
	v, ok := r.ShelfView(id)
	if !ok || v.Shelves[0].Controller == nil || len(v.Shelves[0].Controller.Drives) != 15 || len(v.Drives) != 15 {
		t.Fatalf("shelf view %+v", v)
	}
	osdView, _ := r.OSDView(103)
	if c := osdView.Shelves[0].Controller; len(osdView.Shelves) != 1 || c == nil || len(c.Drives) != 1 || c.Drives[0].OSDs[0].ID != 103 {
		t.Fatalf("osd view %+v", osdView.Shelves)
	}
}

// A host that was not read may have OSDs on any drive: the warning stays where nothing proves otherwise.
func TestAnUnreadHostKeepsTheWarningOfASharedShelf(t *testing.T) {
	t.Parallel()
	l := newLayout()
	l.osds = append(l.osds, osdSpec{id: 200, host: "hostC", data: []string{"sdz"}, ids: map[string]int{"sdz": 999}})
	r := l.build(t)
	if shared := shelfNamed(t, r, "SHELF24"); !mayBeInShelf(r, shared, 200) {
		t.Fatalf("osd.200 on a host not read is not said to be possibly in %+v", shared)
	}
}

// One slot that the enclosure lists without a drive identity, or an empty one, leaves the shelf open: a drive may be
// in a slot that is not known.
func TestAShelfWithAnUnidentifiedOrEmptySlotKeepsTheWarning(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*layout){
		"a slot without drive identity": func(l *layout) { l.a.unnameSlot(23); l.b.unnameSlot(23) },
		"a slot drive of weak identity": func(l *layout) { l.a.weaken(110); l.b.weaken(110) },
		"an OSD drive of weak identity": func(l *layout) { l.b.weaken(400) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLayout().plain()
			change(l)
			r := l.build(t)
			if shared := shelfNamed(t, r, "SHELF24"); !mayBeInShelf(r, shared, 300) {
				t.Fatalf("osd.300 is said not to be in %+v", shared)
			}
		})
	}
	// An empty slot is also not a linked one.
	l := newLayout().plain()
	for _, h := range []*host{l.a, l.b} {
		for _, rec := range h.recs {
			if s := rec.GetDriveSlot(); s != nil && rec.GetId() == "slot/"+hexOf(sharedID)+"/b23" {
				s.DriveKey, s.Join, s.Occupancy = nil, v1.SlotJoin_SLOT_JOIN_UNSPECIFIED, v1.SlotOccupancy_SLOT_OCCUPANCY_EMPTY
			}
		}
	}
	r := l.build(t)
	if shared := shelfNamed(t, r, "SHELF24"); !mayBeInShelf(r, shared, 300) {
		t.Fatalf("osd.300 is said not to be in %+v although a slot is empty", shared)
	}
}

// A processor that was not read completely may leave slots out, so the shelf is open.
func TestAShelfWhoseProcessorWasNotReadCompletelyKeepsTheWarning(t *testing.T) {
	t.Parallel()
	l := newLayout().plain()
	for _, h := range []*host{l.a, l.b} {
		for _, rec := range h.recs {
			if e := rec.GetEnclosure(); e != nil && e.GetLogicalIdentifier() == sharedID {
				e.Processors[0].Read = v1.EnclosureRead_ENCLOSURE_READ_TIMEOUT
			}
		}
	}
	r := l.build(t)
	if shared := shelfNamed(t, r, "SHELF24"); !mayBeInShelf(r, shared, 300) {
		t.Fatalf("osd.300 is said not to be in %+v", shared)
	}
}

// Without proof that the drives sit behind one controller alone, none is said to be in the shelf.
func TestMembershipIsRefusedWithoutProofOfTheController(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*layout){
		"two enclosures on one controller": func(l *layout) { l.b.raidEnclosure("raid33", raidPCI) },
		"a RAID volume on the host": func(l *layout) {
			l.b.add("sdv", &v1.Record{Value: &v1.Record_DiskDetails{DiskDetails: &v1.DiskDetails{Name: "sdv", RaidController: new(raidDriver)}}})
		},
		"an enclosure processor without a PCI address": func(l *layout) { l.b.raidEnclosure("raid33", "") },
		"an enclosure that two hosts list": func(l *layout) {
			for _, h := range []*host{l.b, l.a.raidEnclosure("raid32", raidPCI)} {
				for _, rec := range h.recs {
					if e := rec.GetEnclosure(); e != nil && len(e.GetProcessors()) > 0 && e.GetProcessors()[0].GetBehindRaidController() {
						e.LogicalIdentifier = new(uint64(0x77))
					}
				}
			}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLayout()
			change(l)
			r := l.build(t)
			for _, s := range r.Shelves {
				if s.Controller != nil {
					t.Fatalf("%s: membership claimed for %+v", s.Name, s.Controller)
				}
			}
			o := osdOf(t, r, 100)
			if len(o.Shelves) != 0 || o.Devices[0].Shelf != "" || strings.Contains(o.Devices[0].Reason, "same RAID controller") {
				t.Fatalf("osd.100 %+v", o)
			}
		})
	}
}

// A drive that another controller or host also presents is not behind this one alone: it is left out, and the rest stay.
func TestADriveVisibleThroughTwoControllersIsNotAMember(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*layout){
		"two controllers on one host": func(l *layout) { l.b.alsoVia(205, "sdq", "0000:88:00.0") },
		"a path without a controller": func(l *layout) {
			for _, rec := range l.b.recs {
				if d := rec.GetPhysicalDrive(); d != nil && d.GetDrive().GetKey() == ref(205).GetKey() {
					d.Paths[0].ControllerPci = nil
				}
			}
		},
		"another host": func(l *layout) { l.a.disk("sdq", 205).drive(205, "sdq") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLayout()
			change(l)
			r := l.build(t)
			raid := shelfNamed(t, r, "QUUXBP")
			if raid.Controller == nil || raid.Controller.DriveCount != 14 || slices.Contains(raid.OSDs, 104) {
				t.Fatalf("controller %+v, OSDs %v", raid.Controller, raid.OSDs)
			}
			if o := osdOf(t, r, 104); len(o.Shelves) != 0 {
				t.Fatalf("osd.104 %+v", o)
			}
		})
	}
}

// Shelf names without a model tell the host and the bays, so that two enclosures are not both just "Enclosure".
func TestAShelfWithoutAModelIsNamedByItsHostAndSlots(t *testing.T) {
	t.Parallel()
	r := newLayout().build(t)
	own := shelfNamed(t, r, "Enclosure in hosta")
	if !strings.HasPrefix(own.Name, "Enclosure in hosta, 8 slots") || strings.Count(own.Name, "…") != 1 {
		t.Fatalf("name %q", own.Name)
	}
}

// A shelf known only from the bays that hold a drive says nothing about a drive that is in no bay of it, when its host
// could not see every device: the bay of that drive may be the one that is missing.
func TestAnAdapterShelfOfAPartialHostKeepsTheWarningForADriveWithoutASlot(t *testing.T) {
	t.Parallel()
	h := newHost("hosta").bareEnclosure(ownID, 1, 2).disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").disk("sdc", 3).drive(3, "sdc")
	h.partial = true
	r := build(t, []osdSpec{{id: 0, host: "hosta", data: []string{"sdc"}, ids: map[string]int{"sdc": 3}}}, nil, h)
	own := shelfNamed(t, r, "Enclosure in hosta")
	if !mayBeInShelf(r, own, 0) || !slices.ContainsFunc(own.Notes, func(n string) bool { return strings.Contains(n, "could not see every device") }) {
		t.Fatalf("shelf %+v", own)
	}
	// With every device seen, nothing is missing from the list.
	h.partial = false
	r = build(t, []osdSpec{{id: 0, host: "hosta", data: []string{"sdc"}, ids: map[string]int{"sdc": 3}}}, nil, h)
	if own = shelfNamed(t, r, "Enclosure in hosta"); mayBeInShelf(r, own, 0) {
		t.Fatalf("shelf %+v", own)
	}
}

// Two hosts reach a shelf under different SCSI addresses: it is one shelf by its logical id. If one host reports a slot
// of it without a drive, that slot is not known, and a drive in no slot may be in it.
func TestASharedShelfWithOneSlotNotKnownKeepsTheWarning(t *testing.T) {
	t.Parallel()
	l := newLayout()
	l.a.partial, l.b.partial = false, false
	for i, h := range []*host{l.a, l.b} {
		for _, rec := range h.recs {
			if e := rec.GetEnclosure(); e != nil && e.GetLogicalIdentifier() == sharedID {
				e.Processors[0].ScsiAddress = "5:0:" + itoa(40+i) + ":0"
			}
		}
	}
	l.plain()
	r := l.build(t)
	shared := shelfNamed(t, r, "SHELF24")
	if shared.SlotCount != 24 || shared.Hosts == nil || len(shared.Hosts) != 2 || mayBeInShelf(r, shared, 300) {
		t.Fatalf("a shelf that every host lists completely, with every slot linked: %+v", shared)
	}
	l.a.unnameSlot(23)
	r = l.build(t)
	shared = shelfNamed(t, r, "SHELF24")
	if len(shared.Hosts) != 2 || !mayBeInShelf(r, shared, 300) {
		t.Fatalf("one slot not known, and the warning is gone: %+v", shared)
	}
}

// partialHostWith builds hosta, partial, with an enclosure as given: bays 1 and 2 hold drives 1 and 2, and osd.0 is on
// drive 3, which no slot names.
func partialHostWith(enclosure func(h *host)) (*host, []osdSpec) {
	h := newHost("hosta").disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").disk("sdc", 3).drive(3, "sdc")
	enclosure(h)
	h.partial = true
	return h, []osdSpec{{id: 0, host: "hosta", data: []string{"sdc"}, ids: map[string]int{"sdc": 3}}}
}

// A processor does not prove that the slots listed are all there are: with no SES read (UNSPECIFIED) and firmware
// bays, or with fewer slot records than the enclosure counts, a bay of a drive the host did not see may be missing.
func TestAProcessorDoesNotProveACompleteSlotList(t *testing.T) {
	t.Parallel()
	cases := map[string]func(h *host){
		"firmware bays, read UNSPECIFIED": func(h *host) {
			h.sesEnclosure(sharedID, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE, v1.EnclosureRead_ENCLOSURE_READ_UNSPECIFIED, 2, 1, 2)
		},
		"firmware bays, read COMPLETE": func(h *host) {
			h.sesEnclosure(sharedID, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE, v1.EnclosureRead_ENCLOSURE_READ_COMPLETE, 2, 1, 2)
		},
		"SES bays, read UNSPECIFIED": func(h *host) {
			h.sesEnclosure(sharedID, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES, v1.EnclosureRead_ENCLOSURE_READ_UNSPECIFIED, 2, 1, 2)
		},
		"SES bays, read COMPLETE, slot records cut off": func(h *host) {
			h.sesEnclosure(sharedID, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES, v1.EnclosureRead_ENCLOSURE_READ_COMPLETE, 4, 1, 2)
		},
	}
	for name, enclosure := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, osds := partialHostWith(enclosure)
			r := build(t, osds, nil, h)
			s := shelfNamed(t, r, "SHELF24")
			if !mayBeInShelf(r, s, 0) || !slices.ContainsFunc(s.Notes, func(n string) bool { return strings.Contains(n, "could not see every device") }) {
				t.Fatalf("shelf %+v", s)
			}
		})
	}
	// The same shelf read in full, with its count, is proof.
	h, osds := partialHostWith(func(h *host) {
		h.sesEnclosure(sharedID, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES, v1.EnclosureRead_ENCLOSURE_READ_COMPLETE, 2, 1, 2)
	})
	if r := build(t, osds, nil, h); mayBeInShelf(r, shelfNamed(t, r, "SHELF24"), 0) {
		t.Fatal("a complete SES list does not disprove")
	}
	// KERNEL numbering needs no SES read.
	h, osds = partialHostWith(func(h *host) {
		h.sesEnclosure(sharedID, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL, v1.EnclosureRead_ENCLOSURE_READ_UNSPECIFIED, 2, 1, 2)
	})
	if r := build(t, osds, nil, h); mayBeInShelf(r, shelfNamed(t, r, "SHELF24"), 0) {
		t.Fatal("a kernel list of the full count does not disprove")
	}
}

// With no partial host the RAID shelf lists no slot, which is not a complete list: a drive on its controller that is
// not a member may be in it, and the simulator is told.
func TestADriveOfTheControllerThatIsNotAMemberMayBeInTheShelf(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*layout){
		"another path on another controller": func(l *layout) { l.b.alsoVia(205, "sdq", "0000:88:00.0") },
		"a path without a controller": func(l *layout) {
			for _, rec := range l.b.recs {
				if d := rec.GetPhysicalDrive(); d != nil && d.GetDrive().GetKey() == ref(205).GetKey() {
					d.Paths[0].ControllerPci = nil
				}
			}
		},
		"an identity conflict": func(l *layout) {
			for _, rec := range l.b.recs {
				if d := rec.GetPhysicalDrive(); d != nil && d.GetDrive().GetKey() == ref(205).GetKey() {
					d.IdentityConflicts = []string{"two serial numbers"}
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l := newLayout()
			l.a.partial, l.b.partial = false, false
			change(l)
			r := l.build(t)
			raid := shelfNamed(t, r, "QUUXBP")
			if !mayBeInShelf(r, raid, 104) {
				t.Fatalf("osd.104 may be in the shelf and is not said to: %+v", raid)
			}
		})
	}
	l := newLayout()
	l.a.partial, l.b.partial = false, false
	if r := l.build(t); len(shelfNamed(t, r, "QUUXBP").Unplaced) != 0 {
		t.Fatal("every drive of the controller is a member here")
	}
}

// A concluded membership is not a place for CRUSH: it must not produce an action that moves an OSD.
func TestAConcludedShelfIsNoCrushMismatch(t *testing.T) {
	t.Parallel()
	l := newLayout()
	bucket := cluster.CrushBucket{ID: -2, Name: "shelfA", Type: "shelf"}
	for i := range int32(22) {
		bucket.Children = append(bucket.Children, i)
	}
	bucket.Children = append(bucket.Children, 100)
	buckets := []cluster.CrushBucket{bucket}
	r := build(t, l.osds, buckets, l.a, l.b)
	for _, a := range r.Actions {
		if strings.Contains(a.ID, "CRUSH_SHELF_MISMATCH") {
			t.Fatalf("action %+v", a)
		}
	}
}

// The entry of a down OSD whose drive is concluded to be behind the controller belongs to that shelf, with its reason.
func TestADownOSDBehindAControllerIsListedWithItsShelf(t *testing.T) {
	t.Parallel()
	l := newLayout()
	in := Input{MetadataRead: true}
	for _, o := range l.osds {
		x := cluster.OSD{ID: o.id, Name: "osd." + itoa(int(o.id)), Host: o.host, Exists: true, Up: o.id != 103, In: true}
		in.OSDs = append(in.OSDs, x)
		in.Metadata = append(in.Metadata, o.meta())
	}
	r := Build(in, map[string]Topology{"hosta": l.a.topology(), "hostb": l.b.topology()}, Options{Sensitive: true})
	raid := shelfNamed(t, r, "QUUXBP")
	for _, e := range r.Look {
		if e.Why == LookDown && e.OSDs[0].ID == 103 {
			if e.Shelf != raid.ID || e.ShelfName != raid.Name || e.Slot != "" || !strings.Contains(e.Reason, "same RAID controller") {
				t.Fatalf("look %+v", e)
			}
			return
		}
	}
	t.Fatal("no entry for osd.103")
}
