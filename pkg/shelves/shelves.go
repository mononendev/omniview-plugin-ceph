// Package shelves places the OSDs of a cluster in the shelves and slots of their drives. The drives, shelves and slots
// come from the broker's host.drive-topology of each host, read passively; the OSDs' devices come from `osd metadata`.
//
// An OSD is joined to a drive only through the devices that Ceph names for it (bluestore_bdev_devices, the DB and WAL
// devices), followed through partitions, LVM, dm-crypt and multipath on the host that runs it, and only when Ceph's
// device id or by-path name of that device agrees with the drive the host presents under the name now. Anything else is
// not known, with the reason. Hosts that share a shelf report the same enclosure id and the same drive WWNs: such a
// shelf is one shelf with a path from each host.
package shelves

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "github.com/omniviewdev/systems-broker/api/v1"
	"github.com/omniviewdev/systems-broker/pkg/client"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// Roles of a device of an OSD.
const (
	RoleData = "data"
	RoleDB   = "db"
	RoleWAL  = "wal"
)

// Slot states. Unknown always has a reason.
const (
	SlotOccupied   = "occupied"
	SlotEmpty      = "empty"
	SlotNoOSDevice = "no_os_device" // the enclosure reports a drive that no host here presents
	SlotHidden     = "hidden"       // behind a RAID controller that shows only logical volumes
	SlotUnknown    = "unknown"
)

// Uses of the drive in a slot.
const (
	UseOSD     = "osd"     // OSDs use it: Slot.OSDs
	UseNone    = "none"    // every OSD of every host that presents it is placed elsewhere
	UseUnknown = "unknown" // an OSD of a host that presents it could not be placed: UseReason
)

// Host states.
const (
	HostRead    = "read"
	HostNotRead = "not_read"
)

// maxStack bounds how deep a device is followed through device-mapper and partitions.
const maxStack = 8

// Topology is what one host's broker reported, or why there is nothing.
type Topology struct {
	// Drives is the snapshot; nil when it was not read.
	Drives *client.DriveTopology
	// ReadAt is when it was read.
	ReadAt time.Time
	// Node is the SSH node it was read on.
	Node string
	// State says why Drives is nil, as a stable word ("off", "not_bundled", "no_ssh", "failed", ...).
	State string
	// Reason and Fix say it in words.
	Reason string
	Fix    string
	// NeedsRetry: the failure would only repeat; only a person's retry starts the broker again. RetryAt is when a
	// view may start it again by itself.
	NeedsRetry bool
	RetryAt    *time.Time
}

// Report is where the OSDs are.
type Report struct {
	Hosts   []Host   `json:"hosts"`
	Shelves []Shelf  `json:"shelves"`
	OSDs    []OSD    `json:"osds"`
	Crush   []Bucket `json:"crush"`
	// Actions are the OSDs that CRUSH puts in another shelf than the one their disk is in.
	Actions []analysis.Action `json:"actions"`
	// Placed and Unplaced count the OSDs whose devices are all known, and the others.
	Placed   int `json:"placed"`
	Unplaced int `json:"unplaced"`
}

// Host is one host that runs OSDs.
type Host struct {
	Name   string     `json:"name"`
	Node   string     `json:"node,omitempty"`
	State  string     `json:"state"`
	Reason string     `json:"reason,omitempty"`
	Fix    string     `json:"fix,omitempty"`
	ReadAt *time.Time `json:"read_at,omitempty"`
	// NeedsRetry and RetryAt say when the broker starts again after a failure.
	NeedsRetry bool       `json:"needs_retry,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
	// Partial: the host could not see everything; what is absent is unknown, not empty.
	Partial bool    `json:"partial,omitempty"`
	OSDs    []int32 `json:"osds"`
	// Shelves are the shelves the host reaches.
	Shelves []string `json:"shelves"`
	// Drives is the number of physical drives the host presents.
	Drives int `json:"drives"`
	// Behind are the OSDs, of any host, with a device on a drive that this host presents: in its own bays or in a
	// shelf it reaches. Losing the disks behind the host loses them.
	Behind []int32 `json:"behind"`
	// BehindUnplaced are OSDs of this host and of the hosts that share a shelf with it whose devices are not all
	// known: they may be behind it.
	BehindUnplaced []int32 `json:"behind_unplaced"`
}

// Shelf is one enclosure: a disk shelf or the backplane of a server.
type Shelf struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Vendor    string `json:"vendor,omitempty"`
	Product   string `json:"product,omitempty"`
	LogicalID string `json:"logical_id,omitempty"`
	// Hosts reach the shelf; more than one is a shared shelf, with a path from each.
	Hosts []string `json:"hosts"`
	// Scale is how the slots are numbered: "ses", "kernel", "firmware" or "kernel_and_firmware".
	Scale string `json:"scale"`
	Slots []Slot `json:"slots"`
	// OSDs have a device in the shelf: losing it loses them.
	OSDs []int32 `json:"osds"`
	// Unplaced are OSDs of the hosts that reach the shelf whose devices are not all known: they may be in it.
	Unplaced []int32  `json:"unplaced"`
	Notes    []string `json:"notes"`
}

// Slot is one slot of a shelf.
type Slot struct {
	ID     string  `json:"id"`
	Key    string  `json:"key"`
	Number *uint32 `json:"number,omitempty"`
	Label  string  `json:"label,omitempty"`
	State  string  `json:"state"`
	Reason string  `json:"reason,omitempty"`
	// Evidence says how the slot names its drive: "enclosure", "two-readers-agree" or "one-reader".
	Evidence  string    `json:"evidence,omitempty"`
	Drive     *Drive    `json:"drive,omitempty"`
	Use       string    `json:"use,omitempty"`
	UseReason string    `json:"use_reason,omitempty"`
	OSDs      []SlotOSD `json:"osds"`
	Hosts     []string  `json:"hosts"`
}

// SlotOSD is an OSD that uses the drive of a slot.
type SlotOSD struct {
	ID          int32    `json:"id"`
	Role        string   `json:"role"`
	Up          bool     `json:"up"`
	In          bool     `json:"in"`
	Class       string   `json:"class,omitempty"`
	Utilization *float64 `json:"utilization,omitempty"`
}

// Drive is one physical drive. Serial numbers and WWNs identify hardware.
type Drive struct {
	Key       string      `json:"key"`
	WWN       string      `json:"wwn,omitempty"`
	Serial    string      `json:"serial,omitempty"`
	Model     string      `json:"model,omitempty"`
	Transport string      `json:"transport,omitempty"`
	Paths     []DrivePath `json:"paths"`
}

// DrivePath is one host's device of a drive.
type DrivePath struct {
	Host   string `json:"host"`
	Device string `json:"device"`
}

// OSD is where one OSD's devices are.
type OSD struct {
	ID        int32  `json:"id"`
	Host      string `json:"host,omitempty"`
	CrushHost string `json:"crush_host,omitempty"`
	// Known: every device of the OSD is joined to its drive.
	Known   bool     `json:"known"`
	Reason  string   `json:"reason,omitempty"`
	Devices []Device `json:"devices"`
	// Shelves have a device of the OSD.
	Shelves []string `json:"shelves"`
}

// Device is one device that Ceph names for an OSD.
type Device struct {
	Role string `json:"role"`
	// Name is Ceph's kernel name of the device.
	Name  string `json:"name"`
	Drive *Drive `json:"drive,omitempty"`
	Shelf string `json:"shelf,omitempty"`
	Slot  string `json:"slot,omitempty"`
	// Reason says why the drive or its slot is not known.
	Reason string `json:"reason,omitempty"`
}

// Bucket is a CRUSH bucket that stands for a shelf, and the physical shelf it matches.
type Bucket struct {
	Name  string  `json:"name"`
	Type  string  `json:"type"`
	OSDs  []int32 `json:"osds"`
	Shelf string  `json:"shelf,omitempty"`
	// Reason says why no physical shelf matches.
	Reason string `json:"reason,omitempty"`
}

// ShelfTypes are the CRUSH bucket types that stand for a shelf.
func ShelfTypes() []string { return []string{"shelf", "enclosure", "jbod", "jbof"} }

// PhysicalHost is the host an OSD runs on, as the first label of the hostname of its metadata, in lower case.
func PhysicalHost(hostname string) string {
	label, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(hostname)), ".")
	return label
}

// Input is what Ceph says about the OSDs.
type Input struct {
	OSDs     []cluster.OSD
	Metadata []cephcmd.OSDMeta
	Buckets  []cluster.CrushBucket
	// MetadataRead: the OSD metadata part has data.
	MetadataRead bool
}

// InputOf is the input of a snapshot.
func InputOf(snap *cluster.Snapshot) Input {
	return Input{OSDs: snap.OSDs, Metadata: snap.OSDMetadata(), Buckets: snap.CrushBuckets,
		MetadataRead: snap.Part(cluster.PartMetadata).State == cluster.StateOK}
}

// HostsOf are the hosts that run OSDs, by their metadata, sorted.
func HostsOf(in Input) []string {
	seen := map[string]bool{}
	for i := range in.Metadata {
		if h := PhysicalHost(in.Metadata[i].Hostname); h != "" {
			seen[h] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// Build places the OSDs of in with the topologies of their hosts, by host name.
func Build(in Input, topologies map[string]Topology) *Report {
	b := newBuilder(in, topologies)
	b.readHosts()
	b.placeOSDs()
	b.useSlots()
	return b.report()
}

type builder struct {
	in      Input
	topo    map[string]Topology
	hosts   map[string]*hostIndex
	osds    map[int32]*cluster.OSD
	meta    []cephcmd.OSDMeta
	drives  map[string]*driveAcc
	slots   map[string]*slotAcc
	shelves map[string]*shelfAcc
	placed  map[int32]*OSD
	// byDrive lists the slots that name a drive, by qualified drive key.
	byDrive map[string][]string
	// osdDrives are the qualified keys of the drives of each OSD.
	osdDrives map[int32][]string
}

type hostIndex struct {
	name    string
	disks   map[string]*v1.DiskDetails
	parent  map[string]string // partition name to its disk
	drives  map[string]*v1.PhysicalDrive
	partial bool
	shelves map[string]bool
}

type driveAcc struct {
	ref       *v1.DriveRef
	key       string
	paths     []DrivePath
	conflicts []string
	hosts     map[string]bool
}

type observation struct {
	host      string
	occupancy v1.SlotOccupancy
	drive     string // qualified key
	reason    string
	evidence  client.SlotEvidence
	conflicts []string
}

type slotAcc struct {
	id, key, shelf string
	number         *uint32
	label          string
	seen           []observation
	slot           *Slot
}

type shelfAcc struct {
	shelf Shelf
	hosts map[string]bool
	osds  map[int32]bool
	slots []string
}

func newBuilder(in Input, topologies map[string]Topology) *builder {
	b := &builder{
		in: in, topo: topologies, hosts: map[string]*hostIndex{}, osds: map[int32]*cluster.OSD{}, meta: in.Metadata,
		drives: map[string]*driveAcc{}, slots: map[string]*slotAcc{}, shelves: map[string]*shelfAcc{}, placed: map[int32]*OSD{},
		byDrive: map[string][]string{}, osdDrives: map[int32][]string{},
	}
	for i := range in.OSDs {
		b.osds[in.OSDs[i].ID] = &in.OSDs[i]
	}
	return b
}

// qualify is a drive key that names one drive across hosts: a WWN or a serial number, else the host's own key.
func qualify(host string, ref *v1.DriveRef) string {
	switch ref.GetStrength() {
	case v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_WWN, v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_SERIAL:
		return ref.GetKey()
	default:
		return host + "|" + ref.GetKey()
	}
}

// readHosts indexes each host's topology and merges its drives, shelves and slots with the other hosts'.
func (b *builder) readHosts() {
	for _, name := range slices.Sorted(maps.Keys(b.topo)) {
		t := b.topo[name].Drives
		if t == nil {
			continue
		}
		h := &hostIndex{name: name, disks: map[string]*v1.DiskDetails{}, parent: map[string]string{},
			drives: map[string]*v1.PhysicalDrive{}, partial: t.Partial(), shelves: map[string]bool{}}
		b.hosts[name] = h
		for _, d := range t.Disks {
			h.disks[d.GetName()] = d
			for _, p := range d.GetPartitions() {
				h.parent[p.GetName()] = d.GetName()
			}
		}
		for _, d := range t.Drives {
			h.drives[d.GetDrive().GetKey()] = d
			key := qualify(name, d.GetDrive())
			acc := b.drives[key]
			if acc == nil {
				acc = &driveAcc{ref: d.GetDrive(), key: key, hosts: map[string]bool{}}
				b.drives[key] = acc
			}
			acc.hosts[name] = true
			for _, p := range d.GetPaths() {
				acc.paths = append(acc.paths, DrivePath{Host: name, Device: p.GetBlockDevice()})
			}
			acc.conflicts = append(acc.conflicts, d.GetIdentityConflicts()...)
		}
		b.readEnclosures(h, t.Batch)
	}
}

// readEnclosures merges the enclosures and slots of one host. An enclosure without a logical identifier, or one whose
// id the broker had to make unique on this host, is the host's own: another host's enclosure of the same id is
// another one.
func (b *builder) readEnclosures(h *hostIndex, batch *v1.Batch) {
	local := map[string]string{} // record id to shelf id
	for _, r := range batch.GetRecords() {
		e := r.GetEnclosure()
		if e == nil {
			continue
		}
		id := r.GetId()
		shelf := id
		if e.LogicalIdentifier == nil || strings.Contains(id, "@") {
			shelf = h.name + ":" + id
		}
		local[id] = shelf
		h.shelves[shelf] = true
		acc := b.shelves[shelf]
		if acc == nil {
			acc = &shelfAcc{hosts: map[string]bool{}, osds: map[int32]bool{}, shelf: Shelf{
				ID: shelf, Vendor: e.GetVendor(), Product: e.GetProduct(), Scale: scaleWord(e.GetSlotNumberSource()),
			}}
			if e.LogicalIdentifier != nil {
				acc.shelf.LogicalID = strconv.FormatUint(e.GetLogicalIdentifier(), 16)
			}
			b.shelves[shelf] = acc
		}
		acc.hosts[h.name] = true
		if s := scaleWord(e.GetSlotNumberSource()); s != acc.shelf.Scale {
			acc.shelf.Notes = appendOnce(acc.shelf.Notes, "The hosts number the slots of this shelf differently ("+acc.shelf.Scale+" and "+s+"); slots of each numbering are listed.")
		}
		for _, c := range e.GetConflicts() {
			acc.shelf.Notes = appendOnce(acc.shelf.Notes, h.name+": "+c)
		}
	}
	for _, r := range batch.GetRecords() {
		s := r.GetDriveSlot()
		if s == nil {
			continue
		}
		shelf, ok := local[s.GetEnclosureId()]
		if !ok {
			continue
		}
		id := r.GetId()
		if shelf != s.GetEnclosureId() {
			id = h.name + ":" + id
		}
		acc := b.slots[id]
		if acc == nil {
			key := id[strings.LastIndexByte(id, '/')+1:]
			acc = &slotAcc{id: id, key: key, shelf: shelf, number: s.SlotNumber, label: s.GetLabel()}
			b.slots[id] = acc
			b.shelves[shelf].slots = append(b.shelves[shelf].slots, id)
		}
		o := observation{host: h.name, occupancy: s.GetOccupancy(), reason: s.GetOccupancyReason(),
			evidence: client.DriveSlotEvidence(s), conflicts: s.GetConflicts()}
		if k := s.GetDriveKey(); k != "" {
			if d := h.drives[k]; d != nil {
				o.drive = qualify(h.name, d.GetDrive())
				b.byDrive[o.drive] = appendOnce(b.byDrive[o.drive], id)
			}
		}
		acc.seen = append(acc.seen, o)
	}
}

func scaleWord(s v1.SlotNumberSource) string {
	switch s {
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES:
		return "ses"
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL:
		return "kernel"
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_FIRMWARE:
		return "firmware"
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL_AND_FIRMWARE:
		return "kernel_and_firmware"
	default:
		return "unknown"
	}
}

func appendOnce[T comparable](list []T, v T) []T {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

// slotOf merges what the hosts say about a slot. It is computed once.
func (b *builder) slotOf(id string) *Slot {
	acc := b.slots[id]
	if acc.slot != nil {
		return acc.slot
	}
	s := &Slot{ID: id, Key: acc.key, Number: acc.number, Label: acc.label, OSDs: []SlotOSD{}, Hosts: []string{}}
	acc.slot = s
	drives := map[string][]string{} // drive key to the hosts that name it
	var empty, noDevice, hidden, unknown []string
	var reasons []string
	for _, o := range acc.seen {
		s.Hosts = appendOnce(s.Hosts, o.host)
		switch {
		case o.drive != "":
			drives[o.drive] = append(drives[o.drive], o.host)
			if s.Evidence == "" || o.evidence == client.SlotEvidenceEnclosure {
				s.Evidence = string(o.evidence)
			}
		case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_EMPTY:
			empty = append(empty, o.host)
		case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_NO_OS_DEVICE:
			noDevice = append(noDevice, o.host)
		case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_HIDDEN_BY_CONTROLLER:
			hidden = append(hidden, o.host)
		default:
			unknown = append(unknown, o.host)
			why := o.reason
			if why == "" && len(o.conflicts) != 0 {
				why = "the evidence conflicts: " + strings.Join(o.conflicts, "; ")
			}
			if why == "" {
				why = "nothing shows whether it holds a drive"
			}
			reasons = appendOnce(reasons, o.host+": "+why)
		}
	}
	keys := slices.Sorted(maps.Keys(drives))
	switch {
	case len(keys) > 1:
		s.State = SlotUnknown
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = strings.Join(drives[k], " and ") + " name " + b.driveName(k)
		}
		s.Reason = "The hosts name different drives in this slot: " + strings.Join(parts, "; ") + "."
		s.Evidence = ""
	case len(keys) == 1 && len(empty) > 0:
		s.State = SlotUnknown
		s.Reason = strings.Join(drives[keys[0]], " and ") + " name a drive in this slot; " + strings.Join(empty, " and ") + " report it empty."
		s.Evidence = ""
	case len(keys) == 1:
		s.State = SlotOccupied
		s.Drive = b.driveOf(keys[0])
	case len(hidden) > 0:
		s.State = SlotHidden
		s.Reason = "A RAID controller shows only logical volumes, so the drive in this slot is not visible."
	case len(noDevice) > 0:
		s.State = SlotNoOSDevice
		s.Reason = "The enclosure reports a drive in this slot that " + strings.Join(noDevice, " and ") + " does not present: a failed drive the kernel removed, or one that only another host reaches."
	case len(empty) > 0 && len(unknown) == 0:
		s.State = SlotEmpty
	default:
		s.State = SlotUnknown
		s.Reason = strings.Join(reasons, "; ")
		if s.Reason == "" {
			s.Reason = "No host says whether this slot holds a drive."
		}
	}
	return s
}

func (b *builder) driveName(key string) string {
	if d := b.drives[key]; d != nil && d.ref.GetModel() != "" {
		return d.ref.GetModel() + " " + shortKey(d.ref)
	}
	return key
}

// shortKey is a drive's WWN or serial number, or its key.
func shortKey(ref *v1.DriveRef) string {
	switch {
	case ref.GetWwn() != "":
		return ref.GetWwn()
	case ref.GetSerial() != "":
		return ref.GetSerial()
	default:
		return ref.GetKey()
	}
}

func (b *builder) driveOf(key string) *Drive {
	acc := b.drives[key]
	if acc == nil {
		return &Drive{Key: key, Paths: []DrivePath{}}
	}
	d := &Drive{Key: acc.ref.GetKey(), WWN: acc.ref.GetWwn(), Serial: acc.ref.GetSerial(), Model: acc.ref.GetModel(),
		Transport: transportWord(acc.ref.GetTransport()), Paths: slices.Clone(acc.paths)}
	slices.SortFunc(d.Paths, func(x, y DrivePath) int { return cmp.Or(cmp.Compare(x.Host, y.Host), cmp.Compare(x.Device, y.Device)) })
	return d
}

func transportWord(t v1.DriveTransport) string {
	if t == v1.DriveTransport_DRIVE_TRANSPORT_UNSPECIFIED {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(t.String(), "DRIVE_TRANSPORT_"))
}

// placeOSDs joins each OSD's devices to drives and slots.
func (b *builder) placeOSDs() {
	for i := range b.meta {
		m := &b.meta[i]
		o := &OSD{ID: m.ID, Host: PhysicalHost(m.Hostname), Devices: []Device{}, Shelves: []string{}}
		if x := b.osds[m.ID]; x != nil {
			o.CrushHost = x.Host
		}
		b.placed[m.ID] = o
		b.place(o, m)
	}
	for id, x := range b.osds {
		if _, ok := b.placed[id]; ok || !x.Exists {
			continue
		}
		reason := "Ceph has no metadata for this OSD, so its devices are not known."
		if !b.in.MetadataRead {
			reason = "The OSD metadata (osd metadata) was not read, so the devices are not known."
		}
		b.placed[id] = &OSD{ID: id, CrushHost: x.Host, Reason: reason, Devices: []Device{}, Shelves: []string{}}
	}
}

func (b *builder) place(o *OSD, m *cephcmd.OSDMeta) {
	if o.Host == "" {
		o.Reason = "Ceph reports no host name for this OSD."
		return
	}
	t, read := b.topo[o.Host]
	h := b.hosts[o.Host]
	if !read || h == nil {
		o.Reason = "The drives of " + o.Host + " were not read."
		if read && t.Reason != "" {
			o.Reason = t.Reason
		}
		return
	}
	roles := []struct {
		role  string
		names []string
		path  string
		used  bool
	}{
		{RoleData, m.BdevDevices, m.BdevPath, true},
		{RoleDB, m.DBDevices, m.DBPath, m.DedicatedDB != nil && *m.DedicatedDB},
		{RoleWAL, m.WALDevices, m.WALPath, m.DedicatedWAL != nil && *m.DedicatedWAL},
	}
	if len(m.BdevDevices) == 0 && len(m.Devices) > 0 && (m.DedicatedDB == nil || !*m.DedicatedDB) && (m.DedicatedWAL == nil || !*m.DedicatedWAL) {
		// Older releases name only "devices": with no other device, they are the data devices.
		roles[0].names = m.Devices
	}
	known := true
	for _, r := range roles {
		if !r.used {
			continue
		}
		if len(r.names) == 0 {
			known = false
			o.Devices = append(o.Devices, Device{Role: r.role, Reason: "Ceph names no device for the " + roleWord(r.role) + " of this OSD."})
			continue
		}
		stack, stackReason := b.stack(h, r.path)
		for _, name := range r.names {
			d := b.join(h, m, r.role, name, stack, stackReason)
			known = known && d.Drive != nil && (d.Slot != "" || d.Reason == noSlot)
			if d.Reason == noSlot {
				d.Reason = b.noSlotReason(h)
			}
			if d.Drive != nil {
				// The paths of a multipath drive are one device of the OSD.
				if i := slices.IndexFunc(o.Devices, func(x Device) bool {
					return x.Role == d.Role && x.Drive != nil && x.Drive.Key == d.Drive.Key
				}); i >= 0 {
					o.Devices[i].Name += ", " + d.Name
					continue
				}
			}
			o.Devices = append(o.Devices, d)
			if d.Shelf != "" {
				o.Shelves = appendOnce(o.Shelves, d.Shelf)
				b.shelves[d.Shelf].osds[o.ID] = true
			}
		}
	}
	o.Known = known
	slices.Sort(o.Shelves)
}

func roleWord(role string) string {
	switch role {
	case RoleDB:
		return "DB"
	case RoleWAL:
		return "WAL"
	default:
		return "data"
	}
}

// noSlot marks a drive that no slot names, until the reason is worded for its host.
const noSlot = "\x00no slot"

func (b *builder) noSlotReason(h *hostIndex) string {
	if len(h.shelves) == 0 {
		return "No slot names this drive: " + h.name + " reports no enclosure, so it is inside the server or its shelf is not visible (the ses kernel module, or an HBA that reports bays, makes it visible)."
	}
	return "No slot names this drive: it is inside the server, or the enclosure does not say which slot holds it."
}

// stack follows the device a role is on (Ceph's partition path) down to the drives below it.
func (b *builder) stack(h *hostIndex, path string) (map[string]bool, string) {
	if path == "" {
		return nil, ""
	}
	name := strings.TrimPrefix(path, "/dev/")
	if strings.Contains(name, "/") {
		// /dev/mapper/... or /dev/<vg>/<lv>: a name of udev, not the kernel's; it is not followed.
		return nil, ""
	}
	keys, reason := b.below(h, name, 0)
	return keys, reason
}

// below are the drives that name on h lies on, through partitions and device-mapper layers.
func (b *builder) below(h *hostIndex, name string, depth int) (map[string]bool, string) {
	if depth > maxStack {
		return nil, "the device stack below " + name + " is deeper than " + strconv.Itoa(maxStack) + " layers"
	}
	d := h.disks[name]
	if d == nil {
		if parent, ok := h.parent[name]; ok {
			return b.below(h, parent, depth+1)
		}
		return nil, h.name + " has no block device " + name + " now"
	}
	if ref := d.GetDrive(); ref.GetKey() != "" && h.drives[ref.GetKey()] != nil {
		return map[string]bool{qualify(h.name, ref): true}, ""
	}
	if c := d.GetRaidController(); c != "" {
		return nil, name + " is a logical volume of a RAID controller (" + c + "), which hides its drives"
	}
	if len(d.GetSlaves()) == 0 {
		if d.GetVirtualDevice() {
			return nil, name + " is a virtual disk"
		}
		return nil, h.name + " names no physical drive for " + name
	}
	keys := map[string]bool{}
	for _, slave := range d.GetSlaves() {
		sub, reason := b.below(h, slave, depth+1)
		if reason != "" {
			return nil, reason
		}
		maps.Copy(keys, sub)
	}
	return keys, ""
}

// join finds the drive of one device that Ceph names, and its slot.
func (b *builder) join(h *hostIndex, m *cephcmd.OSDMeta, role, name string, stack map[string]bool, stackReason string) Device {
	d := Device{Role: role, Name: name}
	keys, reason := b.below(h, name, 0)
	if reason != "" {
		d.Reason = "Ceph names " + name + " for the " + roleWord(role) + ", but " + reason + "."
		return d
	}
	if len(keys) != 1 {
		d.Reason = "Ceph names " + name + " for the " + roleWord(role) + ", which lies on " + strconv.Itoa(len(keys)) + " drives; it is not one drive."
		return d
	}
	key := slices.Collect(maps.Keys(keys))[0]
	drive := b.drives[key]
	if len(drive.conflicts) != 0 {
		d.Reason = "The paths of the drive under " + name + " report different identities: " + strings.Join(drive.conflicts, "; ") + "."
		return d
	}
	if stack != nil && !stack[key] {
		d.Reason = "Ceph names " + name + " for the " + roleWord(role) + ", but the device it is on lies on another drive on " + h.name + " now."
		return d
	}
	confirmed, conflict := confirm(h, drive, m, name)
	switch {
	case conflict != "":
		d.Reason = conflict
		return d
	case !confirmed:
		d.Reason = "Nothing confirms that " + name + " on " + h.name + " is still the device Ceph named when the OSD started: Ceph gives no device id or by-path name that the drive has."
		if stackReason != "" {
			d.Reason += " The device it is on cannot be followed: " + stackReason + "."
		}
		return d
	}
	d.Drive = b.driveOf(key)
	b.osdDrives[m.ID] = appendOnce(b.osdDrives[m.ID], key)
	slots := b.byDrive[key]
	switch len(slots) {
	case 0:
		d.Reason = noSlot
	case 1:
		d.Slot = slots[0]
		d.Shelf = b.slots[slots[0]].shelf
	default:
		// The same drive in slots of two numberings of one shelf is one place; in two shelves it is a conflict.
		shelves := map[string]bool{}
		for _, id := range slots {
			shelves[b.slots[id].shelf] = true
		}
		if len(shelves) == 1 {
			d.Slot, d.Shelf = slots[0], b.slots[slots[0]].shelf
		} else {
			d.Reason = "Different shelves name this drive: " + strings.Join(slices.Sorted(maps.Keys(shelves)), " and ") + "."
		}
	}
	return d
}

// confirm checks Ceph's device id and by-path name of name against the drive that h presents under it. A value that
// disagrees is a conflict; one that agrees confirms.
func confirm(h *hostIndex, drive *driveAcc, m *cephcmd.OSDMeta, name string) (bool, string) {
	confirmed := false
	if id := m.DeviceIDs[name]; id != "" && drive.ref.GetSerial() != "" {
		serial := strings.ReplaceAll(strings.TrimSpace(drive.ref.GetSerial()), " ", "_")
		if id != serial && !strings.HasSuffix(id, "_"+serial) {
			return false, "Ceph's device id of " + name + " (" + id + ") names another drive than " + name + " on " + h.name + " now (serial " + drive.ref.GetSerial() + "): the device names changed since the OSD started."
		}
		confirmed = true
	}
	if p := m.DevicePaths[name]; p != "" {
		want := strings.TrimPrefix(p, "/dev/disk/by-path/")
		var have []string
		for _, path := range h.drives[drive.ref.GetKey()].GetPaths() {
			if bp := path.GetByPath(); bp != "" {
				have = append(have, strings.TrimPrefix(bp, "/dev/disk/by-path/"))
			}
		}
		switch {
		case slices.Contains(have, want):
			confirmed = true
		case len(have) > 0:
			return false, "Ceph's by-path name of " + name + " (" + want + ") is not a path of the drive that " + h.name + " presents as " + name + " now: the device names changed since the OSD started."
		}
	}
	return confirmed, ""
}

// useSlots says which OSDs use the drive of each occupied slot.
func (b *builder) useSlots() {
	users := map[string][]SlotOSD{}
	for _, id := range slices.Sorted(maps.Keys(b.placed)) {
		o := b.placed[id]
		for _, d := range o.Devices {
			if d.Slot == "" {
				continue
			}
			u := SlotOSD{ID: o.ID, Role: d.Role}
			if x := b.osds[o.ID]; x != nil {
				u.Up, u.In, u.Class, u.Utilization = x.Up, x.In, x.Class, x.Utilization
			}
			if !slices.ContainsFunc(users[d.Slot], func(s SlotOSD) bool { return s.ID == u.ID && s.Role == u.Role }) {
				users[d.Slot] = append(users[d.Slot], u)
			}
		}
	}
	unplaced := b.unplacedByHost()
	for id := range b.slots {
		s := b.slotOf(id)
		if s.State != SlotOccupied {
			continue
		}
		s.OSDs = append(s.OSDs, users[id]...)
		if len(s.OSDs) > 0 {
			s.Use = UseOSD
			continue
		}
		var open []string
		for _, p := range s.Drive.Paths {
			for _, osd := range unplaced[p.Host] {
				open = appendOnce(open, "osd."+strconv.Itoa(int(osd)))
			}
		}
		if len(open) == 0 {
			s.Use = UseNone
			continue
		}
		s.Use = UseUnknown
		s.UseReason = "No OSD is known to use this drive, but the devices of " + strings.Join(open, ", ") + " on the hosts that present it are not all known."
	}
}

// unplacedByHost are the OSDs whose devices are not all known, by host.
func (b *builder) unplacedByHost() map[string][]int32 {
	out := map[string][]int32{}
	for _, id := range slices.Sorted(maps.Keys(b.placed)) {
		if o := b.placed[id]; !o.Known {
			out[o.Host] = append(out[o.Host], id)
		}
	}
	return out
}

func (b *builder) report() *Report {
	r := &Report{Hosts: []Host{}, Shelves: []Shelf{}, OSDs: []OSD{}, Crush: []Bucket{}, Actions: []analysis.Action{}}
	unplaced := b.unplacedByHost()
	byHost := map[string][]int32{}
	for _, id := range slices.Sorted(maps.Keys(b.placed)) {
		o := b.placed[id]
		r.OSDs = append(r.OSDs, *o)
		if o.Known {
			r.Placed++
		} else {
			r.Unplaced++
		}
		if o.Host != "" {
			byHost[o.Host] = append(byHost[o.Host], id)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(byHost)) {
		h := Host{Name: name, OSDs: byHost[name], Shelves: []string{}, State: HostNotRead}
		if t, ok := b.topo[name]; ok {
			h.Node, h.Reason, h.Fix, h.NeedsRetry, h.RetryAt = t.Node, t.Reason, t.Fix, t.NeedsRetry, t.RetryAt
			if t.Drives != nil {
				h.State, h.Partial, h.Drives = HostRead, t.Drives.Partial(), len(t.Drives.Drives)
				at := t.ReadAt
				h.ReadAt = &at
			} else if t.State != "" {
				h.State = t.State
			}
		} else {
			h.Reason = "The drives of " + name + " were not read."
		}
		if x := b.hosts[name]; x != nil {
			h.Shelves = append(h.Shelves, slices.Sorted(maps.Keys(x.shelves))...)
		}
		h.Behind, h.BehindUnplaced = b.behind(name, h.Shelves, unplaced)
		r.Hosts = append(r.Hosts, h)
	}
	for _, id := range slices.Sorted(maps.Keys(b.shelves)) {
		acc := b.shelves[id]
		s := acc.shelf
		s.Hosts = slices.Sorted(maps.Keys(acc.hosts))
		s.Name = shelfName(&s)
		s.OSDs = slices.Sorted(maps.Keys(acc.osds))
		s.Unplaced = []int32{}
		for _, host := range s.Hosts {
			for _, osd := range unplaced[host] {
				if !acc.osds[osd] {
					s.Unplaced = append(s.Unplaced, osd)
				}
			}
		}
		slices.Sort(s.Unplaced)
		s.Slots = make([]Slot, 0, len(acc.slots))
		for _, slot := range acc.slots {
			s.Slots = append(s.Slots, *b.slotOf(slot))
		}
		slices.SortFunc(s.Slots, compareSlots)
		if s.Notes == nil {
			s.Notes = []string{}
		}
		for _, host := range s.Hosts {
			if b.hosts[host].partial {
				s.Notes = appendOnce(s.Notes, host+" could not see every device: a slot it does not list is not known to be empty.")
			}
		}
		r.Shelves = append(r.Shelves, s)
	}
	r.Crush, r.Actions = b.compareCrush(r.Shelves)
	return r
}

// behind are the OSDs with a device on a drive that host presents, and the OSDs that may be: those whose devices are
// not all known, of host and of the hosts that share one of its shelves.
func (b *builder) behind(host string, shelves []string, unplaced map[string][]int32) ([]int32, []int32) {
	lost := []int32{}
	for _, id := range slices.Sorted(maps.Keys(b.osdDrives)) {
		for _, key := range b.osdDrives[id] {
			if b.drives[key].hosts[host] {
				lost = append(lost, id)
				break
			}
		}
	}
	hosts := map[string]bool{host: true}
	for _, s := range shelves {
		maps.Copy(hosts, b.shelves[s].hosts)
	}
	maybe := []int32{}
	for h := range hosts {
		maybe = append(maybe, unplaced[h]...)
	}
	slices.Sort(maybe)
	return lost, slices.Compact(maybe)
}

func compareSlots(x, y Slot) int {
	switch {
	case x.Number != nil && y.Number != nil && *x.Number != *y.Number:
		return cmp.Compare(*x.Number, *y.Number)
	case x.Number != nil && y.Number == nil:
		return -1
	case x.Number == nil && y.Number != nil:
		return 1
	}
	return cmp.Compare(x.ID, y.ID)
}

// shelfName is the product and the end of the logical identifier, or the host for a host's own enclosure.
func shelfName(s *Shelf) string {
	product := strings.TrimSpace(strings.Join([]string{s.Vendor, s.Product}, " "))
	if product == "" {
		product = "Enclosure"
	}
	switch {
	case s.LogicalID != "" && !strings.Contains(s.ID, ":"):
		id := s.LogicalID
		if len(id) > 6 {
			id = id[len(id)-6:]
		}
		return product + " …" + id
	case len(s.Hosts) == 1:
		return product + " in " + s.Hosts[0]
	default:
		return product
	}
}
