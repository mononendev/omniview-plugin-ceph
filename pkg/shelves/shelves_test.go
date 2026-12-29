package shelves

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/omniviewdev/systems-broker/api/v1"
	"github.com/omniviewdev/systems-broker/pkg/client"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// The fixtures name no real hardware: WWNs are naa.5000000000000NNN and serial numbers TESTSNNNNN.

// host builds one host's drive topology record by record.
type host struct {
	name string
	recs []*v1.Record
	// partial: the broker says the host could not see every device.
	partial bool
}

func newHost(name string) *host { return &host{name: name} }

// oddDrives: drives from this number on are of a model whose Ceph ids carry the serial number written otherwise
// ("TESTSN-NNNNN"), as udev may read another serial number than sysfs.
const oddDrives = 40000

func ref(n int) *v1.DriveRef {
	wwn := "naa.5" + strings.Repeat("0", 10) + pad5(n)
	serial := "TESTSN" + pad5(n)
	model := "TEST DISK"
	if n >= oddDrives {
		model = "ODD DISK"
	}
	return &v1.DriveRef{Key: "wwn:" + wwn, Strength: v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_WWN,
		Wwn: &wwn, Serial: &serial, Model: &model, Vendor: new("TESTCO"), Transport: v1.DriveTransport_DRIVE_TRANSPORT_SAS}
}

func pad5(n int) string {
	s := "0000" + itoa(n)
	return s[len(s)-5:]
}

// cephID is the device id Ceph gives drive n.
func cephID(n int) string {
	if n >= oddDrives {
		return "TESTCO_ODD_DISK_TESTSN-" + pad5(n)
	}
	return "TESTCO_TEST_DISK_TESTSN" + pad5(n)
}

func (h *host) add(id string, record *v1.Record) *host {
	record.Id = id
	h.recs = append(h.recs, record)
	return h
}

// disk is a whole disk that presents drive n (0: no drive) with slaves below it.
func (h *host) disk(name string, n int, slaves ...string) *host {
	d := &v1.DiskDetails{Name: name, Slaves: slaves}
	if n > 0 {
		d.Drive = ref(n)
	}
	return h.add(name, &v1.Record{Value: &v1.Record_DiskDetails{DiskDetails: d}})
}

// drive is drive n with its paths: block device names.
func (h *host) drive(n int, devices ...string) *host {
	d := &v1.PhysicalDrive{Drive: ref(n)}
	for _, dev := range devices {
		d.Paths = append(d.Paths, &v1.DrivePath{BlockDevice: dev, ByPath: new("pci-0000:00:10.0-sas-" + h.name + "-" + dev)})
	}
	return h.add("drive/"+d.GetDrive().GetKey(), &v1.Record{Value: &v1.Record_PhysicalDrive{PhysicalDrive: d}})
}

// enclosure is a shelf of logical id with its slots: drive numbers by bay, 0 for an empty bay.
func (h *host) enclosure(id uint64, bays ...int) *host {
	suffix := hexOf(id)
	h.add("enclosure/"+suffix, &v1.Record{Value: &v1.Record_Enclosure{Enclosure: &v1.Enclosure{
		LogicalIdentifier: new(id), Vendor: new("TESTCO"), Product: new("SHELF24"),
		SlotNumberSource: v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL_AND_FIRMWARE, Processors: []*v1.EnclosureProcessor{{}},
	}}})
	for bay, n := range bays {
		s := &v1.DriveSlot{EnclosureId: "enclosure/" + suffix, SlotNumber: new(uint32(bay)),
			SlotNumberSource: v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL_AND_FIRMWARE, Occupancy: v1.SlotOccupancy_SLOT_OCCUPANCY_EMPTY}
		if n > 0 {
			s.Occupancy, s.DriveKey, s.Join = v1.SlotOccupancy_SLOT_OCCUPANCY_OCCUPIED, new(ref(n).GetKey()), v1.SlotJoin_SLOT_JOIN_KERNEL_LINK_AND_FIRMWARE_BAY
		}
		h.add("slot/"+suffix+"/b"+itoa(bay), &v1.Record{Value: &v1.Record_DriveSlot{DriveSlot: s}})
	}
	return h
}

func hexOf(v uint64) string {
	const digits = "0123456789abcdef"
	out := ""
	for v > 0 {
		out = string(digits[v%16]) + out
		v /= 16
	}
	return out
}

func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}

func (h *host) topology() Topology {
	t := &client.DriveTopology{Batch: &v1.Batch{Metadata: &v1.Metadata{EnumerationComplete: new(!h.partial)}, Records: h.recs}}
	for _, r := range h.recs {
		switch v := r.GetValue().(type) {
		case *v1.Record_DiskDetails:
			t.Disks = append(t.Disks, v.DiskDetails)
		case *v1.Record_PhysicalDrive:
			t.Drives = append(t.Drives, v.PhysicalDrive)
		case *v1.Record_Enclosure:
			t.Enclosures = append(t.Enclosures, v.Enclosure)
		case *v1.Record_DriveSlot:
			t.Slots = append(t.Slots, v.DriveSlot)
		}
	}
	return Topology{Drives: t, Node: h.name, ReadAt: time.Unix(1_800_000_000, 0)}
}

// osd is the metadata of an OSD on host whose data is on devices (Ceph's names) with drive numbers for its device ids.
type osdSpec struct {
	id     int32
	host   string
	data   []string
	path   string
	db     []string
	ids    map[string]int
	byPath map[string]string
	badID  string // a device id that names another drive
	noIDs  bool
}

func (o osdSpec) meta() cephcmd.OSDMeta {
	m := cephcmd.OSDMeta{ID: o.id, Hostname: o.host + ".lab.test", BdevDevices: o.data, BdevPath: o.path, DevicePaths: map[string]string{}}
	m.Devices = append(slices.Clone(o.data), o.db...)
	if len(o.db) > 0 {
		m.DBDevices, m.DedicatedDB = o.db, new(true)
	}
	if !o.noIDs {
		m.DeviceIDs = map[string]string{}
		for dev, n := range o.ids {
			m.DeviceIDs[dev] = cephID(n)
		}
		if o.badID != "" {
			m.DeviceIDs[o.badID] = cephID(99)
		}
	}
	for dev, p := range o.byPath {
		m.DevicePaths[dev] = "/dev/disk/by-path/" + p
	}
	return m
}

func build(t *testing.T, osds []osdSpec, buckets []cluster.CrushBucket, hosts ...*host) *Report {
	t.Helper()
	return buildWith(t, Options{Sensitive: true}, osds, buckets, hosts...)
}

func buildWith(t *testing.T, opts Options, osds []osdSpec, buckets []cluster.CrushBucket, hosts ...*host) *Report {
	t.Helper()
	in := Input{Buckets: buckets, MetadataRead: true}
	for _, o := range osds {
		in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Name: "osd." + itoa(int(o.id)), Host: o.host, Exists: true, Up: true, In: true, Class: "hdd"})
		in.Metadata = append(in.Metadata, o.meta())
	}
	topologies := map[string]Topology{}
	for _, h := range hosts {
		topologies[h.name] = h.topology()
	}
	return Build(in, topologies, opts)
}

func osdOf(t *testing.T, r *Report, id int32) OSD {
	t.Helper()
	for _, o := range r.OSDs {
		if o.ID == id {
			return o
		}
	}
	t.Fatalf("osd.%d is not in the report", id)
	return OSD{}
}

// driveOf is the drive of a ref.
func driveOf(t *testing.T, r *Report, ref string) Drive {
	t.Helper()
	for _, d := range r.Drives {
		if d.Ref == ref {
			return d
		}
	}
	t.Fatalf("drive %q is not in the report", ref)
	return Drive{}
}

func slotOf(t *testing.T, r *Report, id string) Slot {
	t.Helper()
	for _, s := range r.Shelves {
		for _, slot := range s.Slots {
			if slot.ID == id {
				return slot
			}
		}
	}
	t.Fatalf("slot %s is not in the report", id)
	return Slot{}
}

// A data device under LVM and dm-crypt is followed from Ceph's path to the disk Ceph names, and its drive to its slot.
func TestAnOSDOnLVMAndDMCryptIsInTheSlotOfItsDisk(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sdb", 1).disk("dm-0", 0, "sdb").disk("dm-1", 0, "dm-0").drive(1, "sdb").enclosure(0x500a0001, 1)
	r := build(t, []osdSpec{{id: 0, host: "ceph1", data: []string{"sdb"}, path: "/dev/dm-1", ids: map[string]int{"sdb": 1}}}, nil, h)
	o := osdOf(t, r, 0)
	if !o.Known || len(o.Devices) != 1 || o.Devices[0].Slot != "enclosure/500a0001/b0" || driveOf(t, r, o.Devices[0].Drive).Serial != "TESTSN00001" {
		t.Fatalf("osd.0 %+v", o)
	}
	if s := slotOf(t, r, "enclosure/500a0001/b0"); s.State != SlotOccupied || s.Use != UseOSD || len(s.OSDs) != 1 || s.OSDs[0].Role != RoleData {
		t.Fatalf("slot %+v", s)
	}
	if len(r.Shelves) != 1 || !slices.Equal(r.Shelves[0].OSDs, []int32{0}) {
		t.Fatalf("shelves %+v", r.Shelves)
	}
}

// A device whose Ceph id names another drive than the host presents under its name now is not joined: the names
// changed, and a join by name would be a guess.
func TestADeviceIDOfAnotherDriveIsNotKnown(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sdb", 1).drive(1, "sdb").enclosure(0x500a0001, 1)
	r := build(t, []osdSpec{{id: 0, host: "ceph1", data: []string{"sdb"}, badID: "sdb"}}, nil, h)
	o := osdOf(t, r, 0)
	if o.Known || o.Devices[0].Drive != "" || !strings.Contains(o.Devices[0].Reason, "names another drive") {
		t.Fatalf("osd.0 %+v", o)
	}
	if s := slotOf(t, r, "enclosure/500a0001/b0"); s.Use != UseUnknown || !strings.Contains(s.UseReason, "osd.0") {
		t.Fatalf("a drive that an unplaced OSD may use is said to be free: %+v", s)
	}
	// Without a device id or by-path name nothing confirms the name.
	r = build(t, []osdSpec{{id: 0, host: "ceph1", data: []string{"sdb"}, noIDs: true}}, nil, h)
	if o := osdOf(t, r, 0); o.Known || !strings.Contains(o.Devices[0].Reason, "Nothing confirms") {
		t.Fatalf("osd.0 without ids %+v", o)
	}
	// The by-path name alone confirms it.
	r = build(t, []osdSpec{{id: 0, host: "ceph1", data: []string{"sdb"}, noIDs: true, byPath: map[string]string{"sdb": "pci-0000:00:10.0-sas-ceph1-sdb"}}}, nil, h)
	if o := osdOf(t, r, 0); !o.Known {
		t.Fatalf("osd.0 by path %+v", o)
	}
}

// Ceph names both paths of a multipath drive; the OSD has one device on one drive, in one slot.
func TestAMultipathDriveIsOneDevice(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sdc", 2).disk("sdd", 2).disk("dm-2", 0, "sdc", "sdd").disk("dm-3", 0, "dm-2").
		drive(2, "sdc", "sdd").enclosure(0x500a0001, 0, 2)
	r := build(t, []osdSpec{{id: 1, host: "ceph1", data: []string{"sdc", "sdd"}, path: "/dev/dm-3", ids: map[string]int{"sdc": 2, "sdd": 2}}}, nil, h)
	o := osdOf(t, r, 1)
	if !o.Known || len(o.Devices) != 1 || o.Devices[0].Name != "sdc, sdd" || o.Devices[0].Slot != "enclosure/500a0001/b1" {
		t.Fatalf("osd.1 %+v", o)
	}
	if s := slotOf(t, r, "enclosure/500a0001/b0"); s.State != SlotEmpty {
		t.Fatalf("empty slot %+v", s)
	}
}

// Two OSDs on one NVMe drive are both on it; a drive no slot names is known, with the reason it has no slot.
func TestTwoOSDsOnOneNVMeShareItsDrive(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("nvme0n1", 3).drive(3, "nvme0n1")
	r := build(t, []osdSpec{
		{id: 2, host: "ceph1", data: []string{"nvme0n1"}, path: "/dev/dm-4", ids: map[string]int{"nvme0n1": 3}},
		{id: 3, host: "ceph1", data: []string{"nvme0n1"}, ids: map[string]int{"nvme0n1": 3}},
	}, nil, h.disk("dm-4", 0, "nvme0n1"))
	for _, id := range []int32{2, 3} {
		o := osdOf(t, r, id)
		if !o.Known || driveOf(t, r, o.Devices[0].Drive).WWN != ref(3).GetWwn() || o.Devices[0].Slot != "" ||
			!strings.Contains(o.Devices[0].Reason, "reports no enclosure") {
			t.Fatalf("osd.%d %+v", id, o)
		}
	}
	if len(r.Shelves) != 0 || r.Placed != 2 {
		t.Fatalf("shelves %+v, placed %d", r.Shelves, r.Placed)
	}
	// A host without an enclosure has an empty list of shelves, not none: a page reads its length.
	if data, err := json.Marshal(r); err != nil || strings.Contains(string(data), "null") {
		t.Fatalf("%s %v", data, err)
	}
}

// A DB on another disk is a device of the OSD: losing the shelf of the data or the disk of the DB loses the OSD.
func TestADBOnAnotherDiskIsPartOfTheOSD(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1").disk("sde", 4).disk("nvme0n1", 3).drive(4, "sde").drive(3, "nvme0n1").enclosure(0x500a0001, 0, 4)
	r := build(t, []osdSpec{{id: 4, host: "ceph1", data: []string{"sde"}, db: []string{"nvme0n1"}, ids: map[string]int{"sde": 4, "nvme0n1": 3}}}, nil, h)
	o := osdOf(t, r, 4)
	if !o.Known || len(o.Devices) != 2 || o.Devices[1].Role != RoleDB || driveOf(t, r, o.Devices[1].Drive).WWN != ref(3).GetWwn() {
		t.Fatalf("osd.4 %+v", o)
	}
	if !slices.Equal(r.Hosts[0].Behind, []int32{4}) || !slices.Equal(r.Shelves[0].OSDs, []int32{4}) {
		t.Fatalf("behind %v, shelf %v", r.Hosts[0].Behind, r.Shelves[0].OSDs)
	}
}

// A host without an enclosure has drives but no shelf; a host that was not read leaves its OSDs unknown with its
// reason.
func TestAMissingEnclosureAndAHostNotReadSayWhy(t *testing.T) {
	t.Parallel()
	h := newHost("ceph3").disk("sdb", 5).drive(5, "sdb")
	in := Input{MetadataRead: true}
	for _, o := range []osdSpec{{id: 5, host: "ceph3", data: []string{"sdb"}, ids: map[string]int{"sdb": 5}}, {id: 6, host: "ceph4", data: []string{"sdb"}}} {
		in.OSDs = append(in.OSDs, cluster.OSD{ID: o.id, Host: o.host, Exists: true})
		in.Metadata = append(in.Metadata, o.meta())
	}
	r := Build(in, map[string]Topology{
		"ceph3": h.topology(),
		"ceph4": {State: "off", Reason: "The broker is not enabled for this cluster.", Fix: "Set broker: {enabled: true}."},
	}, Options{Sensitive: true})
	if o := osdOf(t, r, 5); !o.Known || !strings.Contains(o.Devices[0].Reason, "ceph3 reports no enclosure") {
		t.Fatalf("osd.5 %+v", o)
	}
	if o := osdOf(t, r, 6); o.Known || o.Reason != "The broker is not enabled for this cluster." {
		t.Fatalf("osd.6 %+v", o)
	}
	if r.Hosts[1].State != "off" || r.Hosts[1].Fix == "" || r.Unplaced != 1 {
		t.Fatalf("hosts %+v", r.Hosts)
	}
}

// Two hosts on one shelf see one shelf with two paths: its slots join by enclosure id and drive WWN, the OSDs of both
// hosts are in it, and a slot the hosts disagree on is unknown with both sides.
func TestTwoHostsOnOneShelfSeeOneShelf(t *testing.T) {
	t.Parallel()
	a := newHost("ceph1").disk("sda", 10).disk("sdb", 11).disk("sdc", 12).disk("sdd", 13).
		drive(10, "sda").drive(11, "sdb").drive(12, "sdc").drive(13, "sdd").enclosure(0x500a0002, 10, 11, 12, 13)
	b := newHost("ceph2").disk("sdk", 10).disk("sdl", 11).disk("sdm", 12).disk("sdn", 14).
		drive(10, "sdk").drive(11, "sdl").drive(12, "sdm").drive(14, "sdn").enclosure(0x500a0002, 10, 11, 12, 14)
	r := build(t, []osdSpec{
		{id: 10, host: "ceph1", data: []string{"sda"}, ids: map[string]int{"sda": 10}},
		{id: 11, host: "ceph2", data: []string{"sdm"}, ids: map[string]int{"sdm": 12}},
	}, nil, a, b)
	if len(r.Shelves) != 1 || !slices.Equal(r.Shelves[0].Hosts, []string{"ceph1", "ceph2"}) || !slices.Equal(r.Shelves[0].OSDs, []int32{10, 11}) {
		t.Fatalf("shelves %+v", r.Shelves)
	}
	if s := slotOf(t, r, "enclosure/500a0002/b0"); s.OSDs[0].ID != 10 || len(driveOf(t, r, s.Drive).Paths) != 2 || !slices.Equal(s.Hosts, []string{"ceph1", "ceph2"}) {
		t.Fatalf("slot 0 %+v", s)
	}
	if s := slotOf(t, r, "enclosure/500a0002/b1"); s.State != SlotOccupied || s.Use != UseNone {
		t.Fatalf("slot 1 %+v", s)
	}
	if s := slotOf(t, r, "enclosure/500a0002/b3"); s.State != SlotUnknown || !strings.Contains(s.Reason, "different drives") {
		t.Fatalf("slot 3 %+v", s)
	}
	// Losing the disks behind ceph1 loses the OSD of ceph2 on a drive that ceph1 also reaches.
	if !slices.Equal(r.Hosts[0].Behind, []int32{10, 11}) {
		t.Fatalf("behind ceph1 %v", r.Hosts[0].Behind)
	}
}

// An OSD whose disk is in another shelf than its CRUSH shelf bucket is an action that names both.
func TestAWrongCrushShelfIsAnAction(t *testing.T) {
	t.Parallel()
	h := newHost("ceph1")
	for n := 20; n <= 24; n++ {
		h.disk("sd"+string(rune('a'+n-20)), n).drive(n, "sd"+string(rune('a'+n-20)))
	}
	h.enclosure(0x500a0003, 20, 21).enclosure(0x500a0004, 22, 23, 24)
	var osds []osdSpec
	for n := 20; n <= 24; n++ {
		dev := "sd" + string(rune('a'+n-20))
		osds = append(osds, osdSpec{id: int32(n), host: "ceph1", data: []string{dev}, ids: map[string]int{dev: n}})
	}
	buckets := []cluster.CrushBucket{
		{ID: -10, Name: "shelf-a", Type: "shelf", Children: []int32{20, 21, 22}},
		{ID: -11, Name: "shelf-b", Type: "shelf", Children: []int32{23, 24}},
	}
	r := build(t, osds, buckets, h)
	if len(r.Actions) != 1 || r.Actions[0].Subjects[0] != "osd.22" ||
		!strings.Contains(r.Actions[0].Reason, "CRUSH says shelf shelf-a for osd.22, the disk is in shelf TESTCO SHELF24 …0a0004") {
		t.Fatalf("actions %+v", r.Actions)
	}
	if r.Crush[0].Shelf != "enclosure/500a0003" || r.Crush[1].Shelf != "enclosure/500a0004" {
		t.Fatalf("crush %+v", r.Crush)
	}
}
