package shelves

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	v1 "github.com/omniviewdev/systems-broker/api/v1"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// numbered is a shelf of logical id that this host numbers on one scale: the slot of bay i is prefix and first+i.
// bays are drive numbers, 0 for an empty bay; with listed, an empty bay is not listed at all (an enclosure known only
// from the HBA lists only the bays that hold a drive).
func (h *host) numbered(id uint64, source v1.SlotNumberSource, prefix string, first int, listed bool, bays ...int) *host {
	suffix := hexOf(id)
	e := &v1.Enclosure{LogicalIdentifier: new(id), Vendor: new("TESTCO"), Product: new("SHELF24"), SlotNumberSource: source}
	if !listed {
		e.Processors = []*v1.EnclosureProcessor{{}}
	}
	h.add("enclosure/"+suffix, &v1.Record{Value: &v1.Record_Enclosure{Enclosure: e}})
	for bay, n := range bays {
		if n == 0 && listed {
			continue
		}
		s := &v1.DriveSlot{EnclosureId: "enclosure/" + suffix, SlotNumber: new(uint32(first + bay)), SlotNumberSource: source,
			Occupancy: v1.SlotOccupancy_SLOT_OCCUPANCY_EMPTY}
		if n > 0 {
			s.Occupancy, s.DriveKey, s.Join = v1.SlotOccupancy_SLOT_OCCUPANCY_OCCUPIED, new(ref(n).GetKey()), joinOf(source)
		}
		h.add("slot/"+suffix+"/"+prefix+itoa(first+bay), &v1.Record{Value: &v1.Record_DriveSlot{DriveSlot: s}})
	}
	return h
}

func joinOf(source v1.SlotNumberSource) v1.SlotJoin {
	switch source {
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES:
		return v1.SlotJoin_SLOT_JOIN_SAS_ADDRESS
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE:
		return v1.SlotJoin_SLOT_JOIN_FIRMWARE_BAY
	default:
		return v1.SlotJoin_SLOT_JOIN_KERNEL_LINK_AND_FIRMWARE_BAY
	}
}

// sharedPair is two hosts that both present drives 1 to 4 as sda to sdd.
func sharedPair() (*host, *host) {
	a, b := newHost("ceph1"), newHost("ceph2")
	for n := 1; n <= 4; n++ {
		dev := "sd" + string(rune('a'+n-1))
		a.disk(dev, n).drive(n, dev)
		b.disk(dev, n).drive(n, dev)
	}
	return a, b
}

func dataOSD(id int32, host string, n int) osdSpec {
	dev := "sd" + string(rune('a'+n-1))
	return osdSpec{id: id, host: host, data: []string{dev}, ids: map[string]int{dev: n}}
}

// A device has a slot only when the slot holds exactly its drive: when the hosts name different drives in it, or one
// names a drive and the other reports it empty, both the slot and the device are not known.
func TestASlotTheHostsDisagreeOnPlacesNoDevice(t *testing.T) {
	t.Parallel()
	for name, other := range map[string][]int{"another drive": {2, 3}, "empty": {0, 3}} {
		a, b := sharedPair()
		a.enclosure(0x500a0005, 1, 3)
		b.enclosure(0x500a0005, other...)
		r := build(t, []osdSpec{dataOSD(0, "ceph1", 1)}, nil, a, b)
		if s := slotOf(t, r, "enclosure/500a0005/b0"); s.State != SlotUnknown || s.Reason == "" {
			t.Fatalf("%s: slot %+v", name, s)
		}
		if o := osdOf(t, r, 0); o.Known || o.Devices[0].Slot != "" || o.Devices[0].Reason == "" {
			t.Fatalf("%s: osd.0 is placed in a slot the hosts disagree on: %+v", name, o)
		}
	}
}

// One drive in two bays of one numbering is a conflict: neither bay, nor the device, has it.
func TestADriveInTwoBaysOfOneNumberingIsNotKnown(t *testing.T) {
	t.Parallel()
	a, b := sharedPair()
	fw := v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE
	a.numbered(0x500a0006, fw, "b", 0, true, 1, 0, 3)
	b.numbered(0x500a0006, fw, "b", 0, true, 0, 1, 3)
	r := build(t, []osdSpec{dataOSD(0, "ceph1", 1)}, nil, a, b)
	if o := osdOf(t, r, 0); o.Known || o.Devices[0].Slot != "" || !strings.Contains(o.Devices[0].Reason, "b0") {
		t.Fatalf("osd.0 %+v", o)
	}
	for _, id := range []string{"enclosure/500a0006/b0", "enclosure/500a0006/b1"} {
		if s := slotOf(t, r, id); s.State != SlotUnknown || s.Drive != "" || s.Reason == "" {
			t.Fatalf("slot %s %+v", id, s)
		}
	}
	if s := slotOf(t, r, "enclosure/500a0006/b2"); s.State != SlotOccupied {
		t.Fatalf("an agreed slot %+v", s)
	}
}

// Two numberings of one shelf are one bay only when they pair up the same way for every drive.
func TestTwoNumberingsAreOneBayOnlyWithProof(t *testing.T) {
	t.Parallel()
	ses, fw := v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE
	// SES counts from 0, the HBA from 1: n0 is b1 and n1 is b2.
	a, b := sharedPair()
	a.numbered(0x500a0007, ses, "n", 0, false, 1, 2)
	b.numbered(0x500a0007, fw, "b", 1, true, 1, 2)
	r := build(t, []osdSpec{dataOSD(0, "ceph1", 1)}, nil, a, b)
	o := osdOf(t, r, 0)
	if !o.Known || o.Devices[0].Slot != "enclosure/500a0007/n0" {
		t.Fatalf("osd.0 %+v", o)
	}
	if s := slotOf(t, r, "enclosure/500a0007/b1"); s.State != SlotOccupied || s.Use != UseOSD {
		t.Fatalf("the same bay in the other numbering %+v", s)
	}
	// The HBA swaps them: n0 would be b2 and n1 b1, so no pair is proven.
	a, b = sharedPair()
	a.numbered(0x500a0007, ses, "n", 0, false, 1, 2)
	b.numbered(0x500a0007, fw, "b", 1, true, 2, 1)
	r = build(t, []osdSpec{dataOSD(0, "ceph1", 1)}, nil, a, b)
	if o := osdOf(t, r, 0); o.Known || o.Devices[0].Slot != "" {
		t.Fatalf("osd.0 with numberings that do not pair up %+v", o)
	}
	for _, id := range []string{"enclosure/500a0007/n0", "enclosure/500a0007/b2"} {
		if s := slotOf(t, r, id); s.State != SlotUnknown {
			t.Fatalf("slot %s %+v", id, s)
		}
	}
}

// Once two numberings are proven to pair up, a bay is one bay in both: a host that names another drive in it, or calls
// it empty, in its own numbering makes it not known. Without proof, an empty slot of one numbering proves nothing.
func TestTwoNumberingsDisagreeingOnOneBayMakeItNotKnown(t *testing.T) {
	t.Parallel()
	ses, fw := v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE
	five := func() (*host, *host) {
		a, b := sharedPair()
		a.disk("sde", 5).drive(5, "sde")
		b.disk("sde", 5).drive(5, "sde")
		return a, b
	}
	// Drives 1 and 2 prove n0 = b1; for the third bay ceph1 names drive 3 and ceph2 drive 5.
	a, b := five()
	a.numbered(0x500a0010, ses, "n", 0, false, 1, 2, 3)
	b.numbered(0x500a0010, fw, "b", 1, true, 1, 2, 5)
	r := build(t, []osdSpec{dataOSD(0, "ceph1", 3), {id: 1, host: "ceph2", data: []string{"sde"}, ids: map[string]int{"sde": 5}}}, nil, a, b)
	for _, id := range []string{"enclosure/500a0010/n2", "enclosure/500a0010/b3"} {
		if s := slotOf(t, r, id); s.State != SlotUnknown || s.Drive != "" {
			t.Fatalf("slot %s %+v", id, s)
		}
	}
	for _, id := range []int32{0, 1} {
		if o := osdOf(t, r, id); o.Known || o.Devices[0].Slot != "" {
			t.Fatalf("osd.%d %+v", id, o)
		}
	}
	// ceph1 calls the bay empty, ceph2 names drive 3 in it.
	a, b = five()
	a.numbered(0x500a0010, ses, "n", 0, false, 1, 2, 0)
	b.numbered(0x500a0010, fw, "b", 1, true, 1, 2, 3)
	r = build(t, []osdSpec{dataOSD(0, "ceph2", 3)}, nil, a, b)
	if s := slotOf(t, r, "enclosure/500a0010/n2"); s.State != SlotUnknown {
		t.Fatalf("an empty slot that the other numbering fills %+v", s)
	}
	if o := osdOf(t, r, 0); o.Known || o.Devices[0].Slot != "" {
		t.Fatalf("osd.0 %+v", o)
	}
	// One drive alone does not prove the pairing: it may have moved between the reads. ceph2 read after drive 1 moved
	// from the first bay to the third.
	a, b = five()
	a.numbered(0x500a0010, ses, "n", 0, false, 1, 0, 0)
	b.numbered(0x500a0010, fw, "b", 1, true, 0, 0, 1)
	r = build(t, []osdSpec{dataOSD(0, "ceph1", 1)}, nil, a, b)
	if o := osdOf(t, r, 0); o.Known || o.Devices[0].Slot != "" {
		t.Fatalf("osd.0 placed by one drive's pairing %+v", o)
	}
	// No drive pairs the numberings: an empty slot of either is not known, and so is a named one.
	a, b = five()
	a.numbered(0x500a0010, ses, "n", 0, false, 0, 0, 3)
	b.numbered(0x500a0010, fw, "b", 1, true, 0, 5, 0)
	r = build(t, []osdSpec{dataOSD(0, "ceph1", 3)}, nil, a, b)
	for _, s := range r.Shelves[0].Slots {
		if s.State != SlotUnknown {
			t.Fatalf("slot %s of numberings that do not pair up %+v", s.ID, s)
		}
	}
}

// One drive named in two shelves is in neither.
func TestADriveInTwoShelvesIsInNeither(t *testing.T) {
	t.Parallel()
	a, b := sharedPair()
	a.enclosure(0x500a0008, 1)
	b.enclosure(0x500a0009, 1)
	r := build(t, []osdSpec{dataOSD(0, "ceph1", 1)}, nil, a, b)
	if o := osdOf(t, r, 0); o.Known || o.Devices[0].Slot != "" {
		t.Fatalf("osd.0 %+v", o)
	}
	for _, id := range []string{"enclosure/500a0008/b0", "enclosure/500a0009/b0"} {
		if s := slotOf(t, r, id); s.State != SlotUnknown {
			t.Fatalf("slot %s %+v", id, s)
		}
	}
}

// A shared shelf of 60 bays, one host refused: the drives its OSDs use are not free, the shelf names its OSDs as
// maybe in it, and says why.
func TestAHostNotReadLeavesNoDriveFree(t *testing.T) {
	t.Parallel()
	a, b := newHost("host0_2"), newHost("host0_3")
	bays := make([]int, 60)
	var osds []osdSpec
	for n := 1; n <= 60; n++ {
		dev := "sd" + itoa(n)
		a.disk(dev, n).drive(n, dev)
		b.disk(dev, n).drive(n, dev)
		bays[n-1] = n
		if n <= 21 {
			osds = append(osds, osdSpec{id: int32(n), host: "host0_3", data: []string{dev}, noIDs: true})
		}
	}
	a.enclosure(0x500a000a, bays...)
	in := Input{MetadataRead: true}
	for _, o := range osds {
		in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: true, In: true})
		in.Metadata = append(in.Metadata, o.meta())
	}
	r := Build(in, map[string]Topology{
		"host0_2": a.topology(),
		"host0_3": {State: "failed", Reason: "The login was refused."},
	}, Options{Sensitive: true})
	shelf := r.Shelves[0]
	for _, s := range shelf.Slots {
		if s.Use == UseNone {
			t.Fatalf("slot %s is free while the OSDs of host0_3 are not placed: %+v", s.ID, s)
		}
	}
	if len(maybeLost(r, shelf)) != 21 || !slices.ContainsFunc(shelf.Notes, func(n string) bool { return strings.Contains(n, "host0_3") }) {
		t.Fatalf("unplaced %v, anywhere %v, notes %v", shelf.Unplaced, r.Anywhere, shelf.Notes)
	}
	// With Ceph's device ids the OSDs of host0_3 are on drives 1 to 21: those are not free, and the others are.
	in.Metadata = nil
	for _, o := range osds {
		o.noIDs, o.ids = false, map[string]int{o.data[0]: int(o.id)}
		in.Metadata = append(in.Metadata, o.meta())
	}
	r = Build(in, map[string]Topology{"host0_2": a.topology(), "host0_3": {State: "failed", Reason: "The login was refused."}}, Options{})
	for i, s := range r.Shelves[0].Slots {
		want := UseNone
		if i < 21 {
			want = UseUnknown
		}
		if s.Use != want || want == UseUnknown && !strings.Contains(s.UseReason, "osd."+itoa(i+1)) {
			t.Fatalf("slot %d: %s %q, want %s", i, s.Use, s.UseReason, want)
		}
	}
	if len(maybeLost(r, r.Shelves[0])) != 21 {
		t.Fatalf("unplaced %v", maybeLost(r, r.Shelves[0]))
	}
}

// The OSDs of a host not read are proven elsewhere only by Ceph's device ids, and only when an id confirmed a drive of
// the same model here: then a drive no id names is free; without ids, or without that proof, its use is not known.
func TestAnOSDOfAHostNotReadIsProvenElsewhereOnlyByItsID(t *testing.T) {
	t.Parallel()
	read := func() *host {
		return newHost("ceph1").disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").enclosure(0x500a000e, 1, 2)
	}
	refused := Topology{State: "failed", Reason: "The login was refused."}
	cases := []struct {
		name  string
		osd1  osdSpec
		osd2  osdSpec
		wants string
	}{
		{"ids", dataOSD(1, "ceph1", 1), osdSpec{id: 2, host: "ceph2", data: []string{"sdx"}, ids: map[string]int{"sdx": 50}}, UseNone},
		{"no id", dataOSD(1, "ceph1", 1), osdSpec{id: 2, host: "ceph2", data: []string{"sdx"}, noIDs: true}, UseUnknown},
		{"no proof of the id format", osdSpec{id: 1, host: "ceph1", data: []string{"sda"}, noIDs: true, byPath: map[string]string{"sda": "pci-0000:00:10.0-sas-ceph1-sda"}},
			osdSpec{id: 2, host: "ceph2", data: []string{"sdx"}, ids: map[string]int{"sdx": 50}}, UseUnknown},
	}
	for _, c := range cases {
		in := Input{MetadataRead: true}
		for _, o := range []osdSpec{c.osd1, c.osd2} {
			in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: true, In: true})
			in.Metadata = append(in.Metadata, o.meta())
		}
		r := Build(in, map[string]Topology{"ceph1": read().topology(), "ceph2": refused}, Options{Sensitive: true})
		if o := osdOf(t, r, 1); !o.Known {
			t.Fatalf("%s: osd.1 %+v", c.name, o)
		}
		if s := slotOf(t, r, "enclosure/500a000e/b1"); s.Use != c.wants {
			t.Fatalf("%s: the free drive is %s: %+v", c.name, s.Use, s)
		}
		if got := slices.Contains(maybeLost(r, r.Shelves[0]), 2); got != (c.wants == UseUnknown) {
			t.Fatalf("%s: shelf unplaced %v", c.name, r.Shelves[0].Unplaced)
		}
	}
}

// A serial number that is only the end of Ceph's device id does not confirm a drive: "1" is not "..._SN_1".
func TestAShortSerialDoesNotConfirmADrive(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("vdb", 0)
	serial := "1"
	d := &v1.PhysicalDrive{Drive: &v1.DriveRef{Key: "serial:1", Strength: v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_SERIAL,
		Serial: &serial, Model: new("TEST DISK"), Vendor: new("TESTCO")}, Paths: []*v1.DrivePath{{BlockDevice: "vdb"}}}
	h.recs[0].GetDiskDetails().Drive = d.GetDrive()
	h.add("drive/serial:1", &v1.Record{Value: &v1.Record_PhysicalDrive{PhysicalDrive: d}})
	m := osdSpec{id: 0, host: "ceph1", data: []string{"vdb"}, noIDs: true}.meta()
	m.DeviceIDs = map[string]string{"vdb": "OTHERCO_OTHER_SN_1"}
	r := Build(Input{MetadataRead: true, Metadata: []cephcmd.OSDMeta{m}, OSDs: []cluster.OSD{{ID: 0, Host: "ceph1", Exists: true}}},
		map[string]Topology{"ceph1": h.topology()}, Options{Sensitive: true})
	if o := osdOf(t, r, 0); o.Known || o.Devices[0].Drive != "" {
		t.Fatalf("osd.0 %+v", o)
	}
}

// Ceph's device id names a drive in the forms Ceph writes, or by a serial number of at least six characters after the
// last separator when vendor and model are written otherwise; an id without the serial number is another drive.
func TestCephDeviceIDsNameDrivesOnlyByTheirWholeSerial(t *testing.T) {
	t.Parallel()
	drive := func(vendor, model, serial string) *v1.DriveRef {
		return &v1.DriveRef{Vendor: &vendor, Model: &model, Serial: &serial}
	}
	for _, c := range []struct {
		id    string
		drive *v1.DriveRef
		want  idMatch
	}{
		{"SEAGATE_ST4000NM0035_TESTZC12", drive("SEAGATE", "ST4000NM0035", "TESTZC12"), idSame},
		{"ST4000NM0035_TESTZC12", drive("ATA", "ST4000NM0035", "TESTZC12"), idSame},       // ATA without the vendor
		{"TESTVIRT1", drive("", "", "TESTVIRT1"), idSame},                                 // virtio: the serial alone
		{"Samsung_SSD_870_TESTS6PX", drive("ATA", "Samsung SSD 870", "TESTS6PX"), idSame}, // spaces as "_"
		{"NETAPP_X412_TESTSN12", drive("SEAGATE", "ST600MM0006", "TESTSN12"), idSame},     // vendor and model written otherwise
		{"OTHERCO_OTHER_SN_1", drive("TESTCO", "TEST DISK", "1"), idUnknown},              // a short serial ends the id by chance
		{"OTHERCO_OTHER_TESTSN12", drive("TESTCO", "TEST DISK", "SN12"), idUnknown},       // not after a separator
		{"SEAGATE_ST4000NM0035_TESTZC99", drive("SEAGATE", "ST4000NM0035", "TESTZC12"), idDifferent},
		{"SEAGATE_ST4000NM0035_TESTZC12", drive("SEAGATE", "ST4000NM0035", ""), idUnknown},
	} {
		if got := compareID(c.id, c.drive); got != c.want {
			t.Errorf("%s against %v: %d, want %d", c.id, c.drive, got, c.want)
		}
	}
}

// A device whose LVM path now lies on another drive, or whose by-path name is another drive's, is not known, even
// when Ceph's device id agrees: the two disagree, and the join takes no side.
func TestADeviceWhoseStackOrPathDisagreesIsNotKnown(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sdb", 1).drive(1, "sdb").disk("sdc", 2).drive(2, "sdc").disk("dm-0", 0, "sdc").enclosure(0x500a0013, 1, 2)
	stack := osdSpec{id: 0, host: "ceph1", data: []string{"sdb"}, path: "/dev/dm-0", ids: map[string]int{"sdb": 1}}
	path := osdSpec{id: 0, host: "ceph1", data: []string{"sdb"}, ids: map[string]int{"sdb": 1}, byPath: map[string]string{"sdb": "pci-0000:00:10.0-sas-ceph1-sdc"}}
	for name, o := range map[string]osdSpec{"stack": stack, "by-path": path} {
		r := build(t, []osdSpec{o}, nil, h)
		if got := osdOf(t, r, 0); got.Known || got.Devices[0].Drive != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// "Most" counts all OSDs of the bucket: 2 of 12 in one shelf is not most of them.
func TestMostCountsEveryOSDOfTheBucket(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").disk("sdc", 3).drive(3, "sdc").
		enclosure(0x500a000b, 1, 2).enclosure(0x500a000c, 3)
	osds := []osdSpec{dataOSD(1, "ceph1", 1), dataOSD(2, "ceph1", 2), dataOSD(3, "ceph1", 3)}
	children := []int32{1, 2, 3}
	for id := int32(4); id <= 12; id++ {
		osds = append(osds, osdSpec{id: id, host: "ceph9", data: []string{"sdx"}})
		children = append(children, id)
	}
	r := build(t, osds, []cluster.CrushBucket{{ID: -2, Name: "shelf-a", Type: "shelf", Children: children}}, h)
	if r.Crush[0].Shelf != "" || !strings.Contains(r.Crush[0].Reason, "12") || len(r.Actions) != 0 {
		t.Fatalf("crush %+v, actions %+v", r.Crush, r.Actions)
	}
}

// Without sensitive: true no serial number, WWN or enclosure identifier is in the answer.
func TestSerialsAndWWNsNeedSensitive(t *testing.T) {
	t.Parallel()
	a, b := sharedPair()
	a.enclosure(0x500a000d, 1, 2)
	b.enclosure(0x500a000d, 1, 3)
	osds := []osdSpec{dataOSD(0, "ceph1", 1), {id: 1, host: "ceph1", data: []string{"sdb"}, badID: "sdb"},
		{id: 2, host: "ceph1", data: []string{"sdc"}, ids: map[string]int{"sdc": 3}, byPath: map[string]string{"sdc": "pci-0000:00:10.0-sas-ceph1-sdd"}}}
	r := buildWith(t, Options{}, osds, nil, a, b)
	if len(r.Drives) == 0 || len(r.Shelves) != 1 || !strings.HasPrefix(r.Shelves[0].ID, "shelf-") {
		t.Fatalf("drives %+v, shelves %+v", r.Drives, r.Shelves)
	}
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"TESTSN", "naa.", "500a000d", "TESTCO_TEST_DISK", "sas-ceph"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("%q is in the answer without sensitive: true", secret)
		}
	}
}

// A failed shared DB drive is one entry, first, and the data drives of its OSDs point to it; an entry whose pull may
// lose the last copy goes to the top; slots and OSDs of the views say what a pull does.
func TestTheLookListPutsADoNotPullFirstAndAFailedDBDriveOnce(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").disk("sdc", 3).drive(3, "sdc").
		disk("nvme0n1", 9).drive(9, "nvme0n1").enclosure(0x500a0011, 1, 2, 3)
	osds := []osdSpec{
		{id: 0, host: "ceph1", data: []string{"sda"}, db: []string{"nvme0n1"}, ids: map[string]int{"sda": 1, "nvme0n1": 9}},
		{id: 1, host: "ceph1", data: []string{"sdb"}, db: []string{"nvme0n1"}, ids: map[string]int{"sdb": 2, "nvme0n1": 9}},
		dataOSD(2, "ceph1", 3),
	}
	in := Input{MetadataRead: true}
	for _, o := range osds {
		// osd.0 and osd.1 are down (their DB drive failed); osd.2 is up and out.
		in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: o.id == 2, In: o.id != 2})
		in.Metadata = append(in.Metadata, o.meta())
	}
	pull := func(known []int32, complete bool) analysis.Pull {
		if slices.Contains(known, 2) && complete {
			return analysis.Pull{Verdict: analysis.PullLastCopy, OSDs: known, PGs: 7}
		}
		return analysis.Pull{Verdict: analysis.PullMissing, OSDs: known}
	}
	r := Build(in, map[string]Topology{"ceph1": h.topology()}, Options{Sensitive: true, Pull: pull})
	if len(r.Look) != 4 {
		t.Fatalf("look %+v", r.Look)
	}
	if l := r.Look[0]; l.Why != LookOut || l.Pull == nil || l.Pull.Verdict != analysis.PullLastCopy {
		t.Fatalf("the last copy is not first: %+v", r.Look)
	}
	db := r.Look[1]
	if db.Why != LookDBDown || len(db.OSDs) != 2 || db.Pull == nil || !slices.Equal(db.Pull.OSDs, []int32{0, 1}) {
		t.Fatalf("db entry %+v", db)
	}
	for _, l := range r.Look[2:] {
		if l.Why != LookDown || l.Cause != db.ID || l.ID == "" {
			t.Fatalf("data entry %+v does not point to %s", l, db.ID)
		}
	}
	v, _ := r.ShelfView(r.Shelves[0].ID)
	for _, s := range v.Shelves[0].Slots {
		if s.Pull == nil {
			t.Fatalf("slot %s has no pull", s.ID)
		}
	}
	if v, _ := r.OSDView(2); v.OSDs[0].Pull == nil || v.OSDs[0].Pull.Verdict != analysis.PullLastCopy {
		t.Fatalf("osd view %+v", v.OSDs[0])
	}
	if o := r.Overview(); len(o.Look) != 4 || o.Look[0].Pull == nil {
		t.Fatalf("overview look %+v", o.Look)
	}
}

// An OSD that runs but is not placed and holds the last copy is its own entry, first; a drive it may be on says so
// only as assumed, and does not go to the top.
func TestAnUnplacedOSDWithTheLastCopyIsNamedOnceNotOnEveryDrive(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").disk("sdc", 3).drive(3, "sdc").enclosure(0x500a0012, 1, 2, 3)
	in := Input{MetadataRead: true}
	for _, o := range []osdSpec{{id: 0, host: "ceph1", data: []string{"sda"}, ids: map[string]int{"sda": 1}}, {id: 50, host: "ceph9", data: []string{"sdx"}, noIDs: true},
		{id: 1, host: "ceph1", data: []string{"sdb"}, ids: map[string]int{"sdb": 2}}, dataOSD(2, "ceph1", 3)} {
		// osd.1 is down, osd.2 up and out.
		in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: o.id != 1, In: o.id != 2})
		in.Metadata = append(in.Metadata, o.meta())
	}
	pull := func(known []int32, complete bool) analysis.Pull {
		if slices.Contains(known, 50) || slices.Contains(known, 2) {
			return analysis.Pull{Verdict: analysis.PullLastCopy, OSDs: known, PGs: 2, Partial: !complete, Repair: []string{"ceph pg repair 1.0"}}
		}
		return analysis.Pull{Verdict: analysis.PullMissing, OSDs: known, Partial: !complete}
	}
	r := Build(in, map[string]Topology{"ceph1": h.topology()}, Options{Sensitive: true, Pull: pull})
	// The out OSD with its own last copy goes before the down one whose last copy is only assumed.
	if len(r.Look) != 3 || r.Look[0].Why != LookLastCopy || r.Look[0].OSDs[0].ID != 50 || r.Look[1].Why != LookOut || r.Look[2].Why != LookDown {
		t.Fatalf("look %+v", r.Look)
	}
	// That pull rests on OSDs that are not known to be on the drive: it is partial, and keeps the PGs to repair.
	if p := r.Look[2].Pull; p == nil || p.Verdict != analysis.PullMaybeLast || !slices.Equal(p.Assumed, []int32{50}) || !p.Partial ||
		!slices.Equal(p.Repair, []string{"ceph pg repair 1.0"}) {
		t.Fatalf("the pull of osd.1's drive %+v", p)
	}
}

// A down OSD whose only DB drive failed: the DB drive is listed, and the data entry says that either may have failed;
// a DB drive that no host presents any more is named in the data entry (PullRunner F4: the healthy data drive was
// the only entry).
func TestADownOSDWithItsOwnDBDriveNamesBothDrives(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sda", 1).drive(1, "sda").disk("nvme0n1", 9).drive(9, "nvme0n1").enclosure(0x500a0016, 1)
	o := osdSpec{id: 0, host: "ceph1", data: []string{"sda"}, db: []string{"nvme0n1"}, ids: map[string]int{"sda": 1, "nvme0n1": 9}}
	in := Input{MetadataRead: true, OSDs: []cluster.OSD{{ID: 0, Host: "ceph1", Exists: true, In: true}}, Metadata: []cephcmd.OSDMeta{o.meta()}}
	r := Build(in, map[string]Topology{"ceph1": h.topology()}, Options{Sensitive: true})
	if len(r.Look) != 2 || r.Look[0].Why != LookDBDown || r.Look[1].Cause != r.Look[0].ID || !strings.Contains(r.Look[1].Reason, "instead of this data drive") {
		t.Fatalf("look %+v", r.Look)
	}
	// The DB drive is gone from the host.
	h = newHost("ceph1").disk("sda", 1).drive(1, "sda").enclosure(0x500a0016, 1)
	r = Build(in, map[string]Topology{"ceph1": h.topology()}, Options{Sensitive: true})
	if len(r.Look) != 1 || r.Look[0].Why != LookDown || !strings.Contains(r.Look[0].Reason, "DB device nvme0n1") {
		t.Fatalf("look without the DB drive %+v", r.Look)
	}
}

// Down PGs and OSDs that are not placed: only a drive with a known down OSD says "may be the last copy" on its own;
// every other drive and every running OSD that is not placed says it only as assumed, naming who may be on it.
func TestDownPGsMarkOnlyTheDrivesOfKnownDownOSDs(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").disk("sdc", 3).drive(3, "sdc").enclosure(0x500a0015, 1, 2, 3)
	in := Input{MetadataRead: true}
	// osd.1 is down and placed; osd.50 is down, osd.51 up and in, both on a host that was not read.
	for _, o := range []osdSpec{dataOSD(0, "ceph1", 1), dataOSD(1, "ceph1", 2), dataOSD(2, "ceph1", 3),
		{id: 50, host: "ceph9", data: []string{"sdx"}, noIDs: true}, {id: 51, host: "ceph9", data: []string{"sdy"}, noIDs: true}} {
		in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: o.id != 1 && o.id != 50, In: true})
		in.Metadata = append(in.Metadata, o.meta())
	}
	// The judge of a cluster with down PGs: they may need a down OSD, or any OSD when the set is not complete.
	pull := func(known []int32, complete bool) analysis.Pull {
		if !complete || slices.Contains(known, 1) || slices.Contains(known, 50) {
			return analysis.Pull{Verdict: analysis.PullMaybeLast, OSDs: known, PGs: 3, Partial: !complete}
		}
		return analysis.Pull{Verdict: analysis.PullInUse, OSDs: known, PGs: 9}
	}
	r := Build(in, map[string]Topology{"ceph1": h.topology()}, Options{Sensitive: true, Pull: pull})
	if len(r.Shelves) != 1 {
		t.Fatalf("shelves %+v", r.Shelves)
	}
	view, _ := r.ShelfView(r.Shelves[0].ID)
	var alone []int32
	for _, s := range view.Shelves[0].Slots {
		if p := s.Pull; p == nil || lastRank(p) < 3 {
			alone = append(alone, s.OSDs[0].ID)
		} else if p.Verdict == analysis.PullMaybeLast && (!p.Partial || !slices.Equal(p.Assumed, []int32{50, 51})) {
			t.Errorf("slot %s: %+v", s.ID, p)
		}
	}
	if !slices.Equal(alone, []int32{1}) {
		t.Fatalf("drives that may hold the last copy without assumed OSDs: %v", alone)
	}
	// osd.51 runs and is not placed: its pull rests on OSDs not known, so it is no "last copy" entry of its own.
	for _, l := range r.Look {
		if l.Why == LookLastCopy {
			t.Fatalf("look %+v", l)
		}
	}
	if o, ok := r.OSDView(51); !ok || o.OSDs[0].Pull == nil || len(o.OSDs[0].Pull.Assumed) == 0 || !o.OSDs[0].Pull.Partial {
		t.Fatalf("osd.51: %+v", o.OSDs)
	}
}

// A drive without a known OSD, whose pull rests on OSDs that may be on it, says so with an empty list of OSDs, never
// null, and the reason it quotes reads on after "If osd.N also uses this drive:".
func TestAPullWithoutKnownOSDsHasAnEmptyList(t *testing.T) {
	t.Parallel()
	pull := func(known []int32, complete bool) analysis.Pull {
		if !complete || slices.Contains(known, 50) {
			return analysis.Pull{Verdict: analysis.PullMaybeLast, OSDs: known, Reason: "Data may be lost: 3 placement groups are down and may need osd.50."}
		}
		return analysis.Pull{Verdict: analysis.PullElsewhere, OSDs: known}
	}
	b := &builder{opts: Options{Pull: pull}, osds: map[int32]*cluster.OSD{50: {ID: 50, Exists: true}},
		devs: map[int32][]devRef{50: {{role: RoleData, name: "sdx"}}}}
	for name, p := range map[string]*analysis.Pull{"not presented": b.pullOf(nil, nil, false), "maybe": b.pullOf(nil, []int32{50}, true)} {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"osds":[]`) || !slices.Equal(p.Assumed, []int32{50}) || strings.Contains(p.Reason, ": Data") {
			t.Errorf("%s: %s", name, raw)
		}
	}
	// An OSD's own pull counts it once among the users of its drive, sorted, for one safe-to-destroy command.
	if p := b.pullOf([]int32{22, 5, 22}, nil, false); !slices.Equal(p.OSDs, []int32{5, 22}) {
		t.Errorf("osds %v", p.OSDs)
	}
}

// maybeLost are the OSDs that losing the shelf may lose besides its own.
func maybeLost(r *Report, s Shelf) []int32 {
	out := slices.Concat(s.Unplaced, r.Anywhere)
	slices.Sort(out)
	return slices.Compact(out)
}

// The drives to keep come first: a last copy, then maybe the last copy, then I/O that stops.
func TestTheDrivesToKeepAreOrderedByHarm(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sda", 1).drive(1, "sda").disk("sdb", 2).drive(2, "sdb").disk("sdc", 3).drive(3, "sdc").disk("sdd", 4).drive(4, "sdd").
		enclosure(0x500a0014, 1, 2, 3, 4)
	in := Input{MetadataRead: true}
	for n := 1; n <= 4; n++ {
		o := dataOSD(int32(n), "ceph1", n)
		in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: true, In: false})
		in.Metadata = append(in.Metadata, o.meta())
	}
	verdicts := map[int32]analysis.PullVerdict{1: analysis.PullMissing, 2: analysis.PullStopsIO, 3: analysis.PullMaybeLast, 4: analysis.PullLastCopy}
	pull := func(known []int32, _ bool) analysis.Pull {
		return analysis.Pull{Verdict: verdicts[known[0]], OSDs: known}
	}
	r := Build(in, map[string]Topology{"ceph1": h.topology()}, Options{Sensitive: true, Pull: pull})
	var got []int32
	for _, l := range r.Look {
		got = append(got, l.OSDs[0].ID)
	}
	if !slices.Equal(got, []int32{4, 3, 2, 1}) {
		t.Fatalf("order %v", got)
	}
}

// A host whose broker is on its way is shown as reading, with how far the upload is, and its OSDs say the same instead of
// a plain "not read": a page and an OSD view show the progress from the same words.
func TestAHostThatUploadsItsBrokerIsShownWithItsProgress(t *testing.T) {
	t.Parallel()
	in := Input{MetadataRead: true}
	o := dataOSD(1, "ceph2", 1)
	in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true, Up: true, In: true})
	in.Metadata = append(in.Metadata, o.meta())
	words := "Uploading the broker: 2.4 of 6.2 MB, about 40 s left"
	up := &Upload{Phase: "uploading", Sent: 2_400_000, Total: 6_200_000, SecondsLeft: 40}
	r := Build(in, map[string]Topology{"ceph2": {Node: "ceph2", State: HostReading, Reason: words, Upload: up}}, Options{})
	if len(r.Hosts) != 1 || r.Hosts[0].State != HostReading || r.Hosts[0].Upload == nil || *r.Hosts[0].Upload != *up {
		t.Fatalf("host %+v", r.Hosts)
	}
	if got := osdOf(t, r, 1); got.Known || got.Reason != words {
		t.Fatalf("osd %+v", got)
	}
}
