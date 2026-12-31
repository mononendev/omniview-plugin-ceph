// Package shelves places the OSDs of a cluster in the shelves and slots of their drives. The drives, shelves and slots
// come from the broker's host.drive-topology of each host, read passively; the OSDs' devices come from `osd metadata`.
//
// A person pulls a disk because of this, so a slot is never guessed. One rule gives a drive its slot, on the side of
// the slot and of the device alike: the slot is occupied by exactly this drive, every host that reports the slot or
// names the drive in a slot agrees, and the drive is in one bay only. Two numberings of one shelf (the enclosure's and
// the host bus adapter's) count as one bay only when they pair up the same way for every drive the two share. Anything
// else is not known, with the reason.
//
// An OSD is joined to a drive only through the devices that Ceph names for it (bluestore_bdev_devices, the DB and WAL
// devices), followed through partitions, LVM, dm-crypt and multipath on the host that runs it, and only when Ceph's
// device id or by-path name of that device agrees with the drive the host presents under the name now.
//
// What was not read is never free: a drive is used by no OSD only when every OSD whose devices are not all known is
// proven to be elsewhere, by its Ceph device id. Hosts that share a shelf report the same enclosure id and the same
// drive WWNs: such a shelf is one shelf with a path from each host.
package shelves

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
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
	UseNone    = "none"    // no OSD uses it, and every OSD whose devices are not all known is proven elsewhere
	UseUnknown = "unknown" // an OSD whose devices are not all known may use it: UseReason
)

// Host states.
const (
	HostRead    = "read"
	HostNotRead = "not_read"
	// HostReading: the read of the host had not ended when the answer was given; the next view uses it.
	HostReading = "reading"
	// HostStopped: a person stopped the start of the broker on the host; only the person's Try again starts it.
	HostStopped = "stopped"
)

// Why a place is worth a look.
const (
	LookLastCopy     = "last_copy"     // an OSD that is up and in, not placed, whose disk may hold the last copy of data
	LookDBDown       = "db_down"       // a DB or WAL drive whose OSDs are all down
	LookDown         = "down"          // an OSD that exists and is down
	LookOut          = "out"           // an OSD that exists, is up and is out
	LookNotPresented = "not_presented" // a slot in state no_os_device
)

const (
	// maxStack bounds how deep a device is followed through device-mapper and partitions.
	maxStack = 8
	// maxNamed bounds the OSDs a text names.
	maxNamed = 10
	// maxListed bounds the OSDs and places that a view lists.
	maxListed = 200
)

// Options say what an answer may hold.
type Options struct {
	// Sensitive: the cluster file allows serial numbers, WWNs and enclosure identifiers in answers (sensitive: true).
	// Without it drives carry neither, texts name drives by their host's device, and shelves and slots have ids
	// derived from them that do not reveal them.
	Sensitive bool
	// Pull says what pulling a drive does to the data when the OSDs known are on it; complete: no other OSD is. Nil:
	// the answer says nothing about it.
	Pull func(known []int32, complete bool) analysis.Pull
}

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
	// Upload is the broker on its way to the host, while State is HostReading.
	Upload *Upload
}

// Upload is the broker on its way to a host: Sent of Total bytes have arrived on the host, and SecondsLeft is the
// estimate at the present rate (0: not known). Phase is the step of the start: "connecting", "waiting" (for another
// upload to end), "uploading", "verifying" or "starting".
type Upload struct {
	Phase       string `json:"phase"`
	Sent        int64  `json:"sent"`
	Total       int64  `json:"total"`
	SecondsLeft int    `json:"seconds_left,omitempty"`
}

// Report is where the OSDs are. Build gives all of it; the views of views.go give the parts that fit an answer.
type Report struct {
	// View is "all", or the view that cut it: "overview", "shelf" or "osd".
	View string `json:"view"`
	// Sensitive: serial numbers, WWNs and enclosure identifiers are in it. Without it they were held back.
	Sensitive bool   `json:"sensitive"`
	Hosts     []Host `json:"hosts"`
	// Shelves; an overview leaves out their slots.
	Shelves []Shelf `json:"shelves"`
	// Drives are the drives that the slots and devices here refer to, each once, by Ref.
	Drives []Drive `json:"drives"`
	// OSDs; an overview lists only those not placed, without their devices.
	OSDs []OSD `json:"osds"`
	// Anywhere are the OSDs not placed that may be in every shelf and behind every host that was read: they belong to
	// every Shelf.Unplaced and Host.BehindUnplaced, which leave them out to keep the answer small.
	Anywhere []int32 `json:"anywhere"`
	// MoreOSDs counts the OSDs that the view leaves out of OSDs.
	MoreOSDs int `json:"more_osds,omitempty"`
	// Look are the places a person may look at, most urgent first: OSDs that are down or out, and slots whose drive no
	// host presents. MoreLook counts those left out.
	Look     []Look   `json:"look"`
	MoreLook int      `json:"more_look,omitempty"`
	Crush    []Bucket `json:"crush"`
	// Actions are the OSDs that CRUSH puts in another shelf than the one their disk is in, by bucket and shelf.
	Actions []analysis.Action `json:"actions"`
	// Placed and Unplaced count the OSDs whose devices are all known, and the others.
	Placed   int `json:"placed"`
	Unplaced int `json:"unplaced"`

	// actionOSDs are the OSDs and shelves of each action, by its id.
	actionOSDs map[string]actionScope
	// pull says what pulling the drive of a slot, or the data drive of an OSD, does; views call it for what they show.
	slotPull  func(id string) *analysis.Pull
	drivePull func(key string) *analysis.Pull
	osdPull   func(id int32) *analysis.Pull
}

type actionScope struct {
	osds    []int32
	shelves []string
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
	// Upload is set while the broker is on its way to the host and the host is still being read.
	Upload *Upload `json:"upload,omitempty"`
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
	// BehindUnplaced, with Report.Anywhere, are the OSDs whose devices are not all known and that may have one on a
	// drive this host presents.
	BehindUnplaced []int32 `json:"behind_unplaced"`
}

// Shelf is one enclosure: a disk shelf or the backplane of a server.
type Shelf struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Vendor  string `json:"vendor,omitempty"`
	Product string `json:"product,omitempty"`
	// LogicalID is the enclosure's identifier, only with Sensitive.
	LogicalID string `json:"logical_id,omitempty"`
	// Hosts reach the shelf; more than one is a shared shelf, with a path from each.
	Hosts []string `json:"hosts"`
	// Scale is how the slots are numbered: "ses", "kernel", "firmware" or "kernel_and_firmware"; hosts that number
	// them differently are in Notes, and the slots of each numbering are listed.
	Scale string `json:"scale"`
	// SlotCount is the number of slots, and States counts them by state; a bay of two numberings counts in each.
	SlotCount int            `json:"slot_count"`
	States    map[string]int `json:"states"`
	// Slots; an overview leaves them out.
	Slots []Slot `json:"slots,omitempty"`
	// OSDs have a device in the shelf: losing it loses them.
	OSDs []int32 `json:"osds"`
	// Unplaced, with Report.Anywhere, are the other OSDs that may have a device in the shelf: losing it may lose them.
	Unplaced []int32  `json:"unplaced"`
	Notes    []string `json:"notes"`
	// Controller is set when the enclosure lists no slot and the shelf's drives are concluded from the RAID controller
	// they share with it.
	Controller *Controller `json:"controller,omitempty"`
}

// Controller says which drives are counted as part of a shelf only because they sit behind the same RAID controller.
// The kernel gives no slot for such an enclosure and the RAID driver gives none for its drives: a SCSI target number
// of the controller is a device id, not a slot, so none is named.
type Controller struct {
	Host   string `json:"host"`
	Driver string `json:"driver"`
	// Note says in words how the membership was concluded and what is not known.
	Note string `json:"note"`
	// DriveCount is the number of drives behind the controller; Drives lists them, except in the overview.
	DriveCount int           `json:"drive_count"`
	Drives     []BehindDrive `json:"drives,omitempty"`
}

// BehindDrive is one drive behind the controller of a shelf: its slot is not known.
type BehindDrive struct {
	// Drive is the Ref of the drive; Device is the host's block device of it.
	Drive  string `json:"drive"`
	Device string `json:"device,omitempty"`
	// Use: see Slot.Use.
	Use       string         `json:"use"`
	UseReason string         `json:"use_reason,omitempty"`
	OSDs      []SlotOSD      `json:"osds"`
	Pull      *analysis.Pull `json:"pull,omitempty"`
	key       string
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
	Evidence string `json:"evidence,omitempty"`
	// Drive is the Ref of the drive in an occupied slot.
	Drive string `json:"drive,omitempty"`
	// Same are the slots of the same bay in the other numberings of the shelf.
	Same      []string  `json:"same,omitempty"`
	Use       string    `json:"use,omitempty"`
	UseReason string    `json:"use_reason,omitempty"`
	OSDs      []SlotOSD `json:"osds"`
	Hosts     []string  `json:"hosts"`
	// Pull says what pulling the drive does to the data: in the views of a shelf and of an OSD, for a slot with a
	// drive or whose drive no host presents.
	Pull *analysis.Pull `json:"pull,omitempty"`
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

// Drive is one physical drive. Serial numbers and WWNs identify hardware: they are here only with Sensitive.
type Drive struct {
	// Ref names the drive in this report.
	Ref       string      `json:"ref"`
	WWN       string      `json:"wwn,omitempty"`
	Serial    string      `json:"serial,omitempty"`
	Vendor    string      `json:"vendor,omitempty"`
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
	// Known: every device of the OSD is joined to its drive, and the place of each drive is known or is in no slot.
	Known bool `json:"known"`
	// Reason says why not, for an OSD that is not Known.
	Reason string `json:"reason,omitempty"`
	// Devices; an overview leaves them out.
	Devices []Device `json:"devices,omitempty"`
	// Shelves have a device of the OSD.
	Shelves []string `json:"shelves"`
	// Pull says what pulling its data drive does to the data, in the view of the OSD.
	Pull *analysis.Pull `json:"pull,omitempty"`
}

// Device is one device that Ceph names for an OSD.
type Device struct {
	Role string `json:"role"`
	// Name is Ceph's kernel name of the device.
	Name string `json:"name"`
	// Drive is the Ref of its drive, when it is joined.
	Drive string `json:"drive,omitempty"`
	Shelf string `json:"shelf,omitempty"`
	Slot  string `json:"slot,omitempty"`
	// Reason says why the drive or its slot is not known.
	Reason string `json:"reason,omitempty"`
}

// Look is one place worth a look: an OSD that is down or out, or a slot whose drive no host presents.
type Look struct {
	// ID names the entry in the answer.
	ID  string `json:"id"`
	Why string `json:"why"`
	// Cause is the ID of the entry of a failed DB or WAL drive that this OSD's data drive is down because of.
	Cause string `json:"cause,omitempty"`
	// Pull says what pulling the drive does to the data.
	Pull *analysis.Pull `json:"pull,omitempty"`
	// OSDs use the drive: every OSD on it, with its role; for a slot not presented, none is known.
	OSDs []SlotOSD `json:"osds"`
	Host string    `json:"host,omitempty"`
	// Shelf and Slot are where the drive is, when the slot rule proves it.
	Shelf      string  `json:"shelf,omitempty"`
	ShelfName  string  `json:"shelf_name,omitempty"`
	Slot       string  `json:"slot,omitempty"`
	SlotNumber *uint32 `json:"slot_number,omitempty"`
	SlotLabel  string  `json:"slot_label,omitempty"`
	// Model and Serial are the drive's; Serial only with Sensitive.
	Model  string `json:"model,omitempty"`
	Serial string `json:"serial,omitempty"`
	// Reason says why the place is not known, or what the slot's state means.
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
func Build(in Input, topologies map[string]Topology, opts Options) *Report {
	b := newBuilder(in, topologies, opts)
	b.readHosts()
	b.mergeSlots()
	b.placeDrives()
	b.concludeControllers()
	b.placeOSDs()
	b.useSlots()
	return b.report()
}

type builder struct {
	in   Input
	opts Options
	topo map[string]Topology
	// hosts are the hosts that were read.
	hosts  map[string]*hostIndex
	osds   map[int32]*cluster.OSD
	drives map[string]*driveAcc
	// slots and shelves by their id in the report.
	slots   map[string]*slotAcc
	shelves map[string]*shelfAcc
	placed  map[int32]*OSD
	// byDrive lists the slots that name a drive, by qualified drive key.
	byDrive map[string][]string
	// devs are the devices of each OSD: joined to a drive, or open with Ceph's device id.
	devs map[int32][]devRef
	// idProven: a Ceph device id confirmed a drive of this vendor and model, so its ids carry the serial numbers the broker
	// reads: an id that does not is another drive.
	idProven map[string]bool
	serials  map[string][]string // normalized serial number to drive keys
	// users are the OSDs on each joined drive, with their roles; maybe those whose devices are not all known and that
	// may be on it.
	users map[string][]SlotOSD
	maybe map[string][]int32
	ident map[string]string // Ceph device id to the one drive it names, or ""
}

type hostIndex struct {
	name    string
	disks   map[string]*v1.DiskDetails
	parent  map[string]string // partition name to its disk
	drives  map[string]*v1.PhysicalDrive
	qual    map[string]bool // qualified keys of the drives it presents
	partial bool
	shelves map[string]bool
	// encs are the enclosures the host reports, with the controllers of their processors; volumes are the drivers of
	// the RAID controllers that present logical volumes.
	encs    []hostEnclosure
	volumes map[string]bool
}

// hostEnclosure is one enclosure as one host reports it.
type hostEnclosure struct {
	shelf string
	// pcis and drivers are those of its enclosure processors; raid: every processor is behind a RAID controller.
	pcis    map[string]bool
	drivers map[string]bool
	raid    bool
	// blind: a processor behind a RAID controller names no PCI address, so which controller it is on is not known.
	blind bool
}

type driveAcc struct {
	ref       *v1.DriveRef
	key       string
	out       string // Ref
	paths     []DrivePath
	conflicts []string
	hosts     map[string]bool
	// place are the slots of its bay, the preferred numbering first, when the slot rule proves it.
	place []string
	// placeReason says why a drive that slots name has no place.
	placeReason string
	// behind is the shelf whose RAID controller the drive sits behind, when that is concluded (raid.go).
	behind string
}

// placed: the slot rule gives the drive its bay.
func (d *driveAcc) placed() bool { return len(d.place) > 0 }

// devRef is one device of an OSD. A joined device has its drive; an open one has Ceph's device id, if any.
type devRef struct {
	role  string
	name  string
	drive string
	id    string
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
	// bay are the slots of its bay in every numbering of the shelf, itself included.
	bay []string
	// drive is the qualified key of the drive that occupies the slot under the slot rule.
	drive string
}

type shelfAcc struct {
	shelf   Shelf
	logical string
	hosts   map[string]bool
	osds    map[int32]bool
	slots   []string
	// listsAll: every host's enclosure lists every slot (it has an enclosure processor); a shelf known only from the
	// HBA lists only the bays that hold a drive it sees.
	listsAll bool
	// sesList: every host's enclosure has a processor, so its slots are those of the enclosure, not only the bays that
	// hold a drive the host sees. Unlike listsAll it does not depend on the host having seen every device.
	sesList bool
	// complete and linked cache builder.complete and builder.linked.
	complete *bool
	linked   *bool
	// badRead: an enclosure processor was not read completely, so its slots may be only those that hold a drive.
	badRead bool
	// behind is the host and the RAID controller whose drives are concluded to be in the shelf (raid.go).
	behind *behindSet
}

func newBuilder(in Input, topologies map[string]Topology, opts Options) *builder {
	b := &builder{
		in: in, opts: opts, topo: topologies, hosts: map[string]*hostIndex{}, osds: map[int32]*cluster.OSD{},
		drives: map[string]*driveAcc{}, slots: map[string]*slotAcc{}, shelves: map[string]*shelfAcc{}, placed: map[int32]*OSD{},
		byDrive: map[string][]string{}, devs: map[int32][]devRef{}, idProven: map[string]bool{},
		serials: map[string][]string{}, ident: map[string]string{},
	}
	for i := range in.OSDs {
		b.osds[in.OSDs[i].ID] = &in.OSDs[i]
	}
	return b
}

// outID is the id of a shelf in the report: the enclosure's own with Sensitive, else one derived from it that does
// not reveal it.
func (b *builder) outID(raw string) string {
	if b.opts.Sensitive {
		return raw
	}
	sum := sha256.Sum256([]byte("omniview-ceph-shelf\x00" + raw))
	return "shelf-" + hex.EncodeToString(sum[:8])
}

// driveName names a drive in a text: its model and, with Sensitive, its WWN or serial number, else the devices its
// hosts present it as.
func (b *builder) driveName(key string) string {
	d := b.drives[key]
	if d == nil {
		return "a drive"
	}
	name := d.ref.GetModel()
	if name == "" {
		name = "drive"
	}
	if b.opts.Sensitive {
		return name + " " + shortKey(d.ref)
	}
	paths := make([]string, 0, len(d.paths))
	for _, p := range d.paths {
		paths = appendOnce(paths, p.Host+" "+p.Device)
	}
	slices.Sort(paths)
	return name + " (" + strings.Join(paths, ", ") + ")"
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

func (b *builder) driveOut(key string) Drive {
	acc := b.drives[key]
	d := Drive{Ref: acc.out, Vendor: acc.ref.GetVendor(), Model: acc.ref.GetModel(), Transport: transportWord(acc.ref.GetTransport()),
		Paths: append([]DrivePath{}, acc.paths...)}
	if b.opts.Sensitive {
		d.WWN, d.Serial = acc.ref.GetWwn(), acc.ref.GetSerial()
	}
	slices.SortFunc(d.Paths, func(x, y DrivePath) int { return cmp.Or(cmp.Compare(x.Host, y.Host), cmp.Compare(x.Device, y.Device)) })
	return d
}

func transportWord(t v1.DriveTransport) string {
	if t == v1.DriveTransport_DRIVE_TRANSPORT_UNSPECIFIED {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(t.String(), "DRIVE_TRANSPORT_"))
}

func appendOnce[T comparable](list []T, v T) []T {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

// osdList names OSDs in a text, at most maxNamed of them.
func osdList(ids []int32) string {
	parts := make([]string, 0, min(len(ids), maxNamed)+1)
	for i, id := range ids {
		if i == maxNamed {
			parts = append(parts, "and "+strconv.Itoa(len(ids)-maxNamed)+" more")
			break
		}
		parts = append(parts, "osd."+strconv.Itoa(int(id)))
	}
	return strings.Join(parts, ", ")
}

// and joins words as a person writes them: "a", "a and b", "a, b and c".
func and(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

func (b *builder) report() *Report {
	r := &Report{View: "all", Sensitive: b.opts.Sensitive, Hosts: []Host{}, Shelves: []Shelf{}, Drives: []Drive{}, OSDs: []OSD{},
		Look: []Look{}, Crush: []Bucket{}, Actions: []analysis.Action{}}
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
		r.Hosts = append(r.Hosts, b.hostOut(name, byHost[name]))
	}
	for _, key := range slices.SortedFunc(maps.Keys(b.drives), func(x, y string) int { return cmp.Compare(b.drives[x].out, b.drives[y].out) }) {
		r.Drives = append(r.Drives, b.driveOut(key))
	}
	slices.SortFunc(r.Drives, func(x, y Drive) int { return cmp.Compare(refNumber(x.Ref), refNumber(y.Ref)) })
	for _, id := range slices.Sorted(maps.Keys(b.shelves)) {
		r.Shelves = append(r.Shelves, b.shelfOut(id))
	}
	r.Anywhere = anywhere(r)
	r.Crush, r.Actions, r.actionOSDs = b.compareCrush(r.Shelves)
	r.Look = b.look(r.Shelves)
	r.slotPull, r.osdPull, r.drivePull = b.slotPull, b.osdPull, b.drivePull
	return r
}

// anywhere takes the OSDs that every shelf and every host that was read lists as maybe lost out of those lists. A
// host not read, or OSDs without device ids, would otherwise repeat them in every list.
func anywhere(r *Report) []int32 {
	var lists []*[]int32
	for i := range r.Shelves {
		lists = append(lists, &r.Shelves[i].Unplaced)
	}
	for i := range r.Hosts {
		if r.Hosts[i].State == HostRead {
			lists = append(lists, &r.Hosts[i].BehindUnplaced)
		}
	}
	out := []int32{}
	if len(lists) == 0 {
		return out
	}
	count := map[int32]int{}
	for _, l := range lists {
		for _, id := range *l {
			count[id]++
		}
	}
	for _, id := range slices.Sorted(maps.Keys(count)) {
		if count[id] == len(lists) {
			out = append(out, id)
		}
	}
	for _, l := range lists {
		*l = slices.DeleteFunc(*l, func(id int32) bool { return count[id] == len(lists) })
	}
	return out
}

func refNumber(ref string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(ref, "d"))
	return n
}

func (b *builder) hostOut(name string, osds []int32) Host {
	h := Host{Name: name, OSDs: osds, Shelves: []string{}, State: HostNotRead, Behind: []int32{}, BehindUnplaced: []int32{}}
	t, ok := b.topo[name]
	if !ok {
		h.Reason = "The drives of " + name + " were not read."
		return h
	}
	h.Node, h.Reason, h.Fix, h.NeedsRetry, h.RetryAt, h.Upload = t.Node, t.Reason, t.Fix, t.NeedsRetry, t.RetryAt, t.Upload
	if t.State != "" {
		h.State = t.State
	}
	x := b.hosts[name]
	if x == nil {
		return h
	}
	h.State, h.Partial, h.Drives = HostRead, x.partial, len(x.drives)
	at := t.ReadAt
	h.ReadAt = &at
	h.Shelves = append(h.Shelves, slices.Sorted(maps.Keys(x.shelves))...)
	h.Behind, h.BehindUnplaced = b.behind(x)
	return h
}

func (b *builder) shelfOut(id string) Shelf {
	acc := b.shelves[id]
	s := acc.shelf
	s.Hosts = slices.Sorted(maps.Keys(acc.hosts))
	s.Name = b.shelfName(acc)
	s.OSDs = slices.Sorted(maps.Keys(acc.osds))
	s.Slots = make([]Slot, 0, len(acc.slots))
	s.States = map[string]int{}
	for _, slot := range acc.slots {
		x := *b.slots[slot].slot
		s.Slots = append(s.Slots, x)
		s.States[x.State]++
	}
	s.SlotCount = len(s.Slots)
	slices.SortFunc(s.Slots, compareSlots)
	s.Notes = slices.Clone(acc.shelf.Notes)
	if s.Notes == nil {
		s.Notes = []string{}
	}
	for _, host := range s.Hosts {
		// True while the shelf is not proven to list every slot: a host that could not see every device does not list a
		// bay whose drive it did not see, unless the enclosure itself lists the slots (linked).
		if b.hosts[host].partial && !b.linked(id) {
			s.Notes = appendOnce(s.Notes, host+" could not see every device: a slot it does not list is not known to be empty.")
		}
	}
	s.Controller = b.controllerOut(acc)
	s.Unplaced = []int32{}
	notRead := map[string][]int32{}
	var noHost []int32
	for _, osd := range slices.Sorted(maps.Keys(b.placed)) {
		if acc.osds[osd] || !b.mayBeIn(osd, id) {
			continue
		}
		s.Unplaced = append(s.Unplaced, osd)
		switch host := b.placed[osd].Host; {
		case host == "":
			noHost = append(noHost, osd)
		case b.hosts[host] == nil:
			notRead[host] = append(notRead[host], osd)
		}
	}
	if len(notRead) > 0 {
		hosts := slices.Sorted(maps.Keys(notRead))
		if len(hosts) > maxNamed {
			hosts = append(hosts[:maxNamed], strconv.Itoa(len(hosts)-maxNamed)+" more")
		}
		s.Notes = append(s.Notes, "The drives of "+and(hosts)+" were not read, so nothing proves that "+
			pick(len(notRead) == 1, "its", "their")+" OSDs are not in this shelf: losing it may lose them, and a drive they may use is not shown as free.")
	}
	if len(noHost) > 0 {
		s.Notes = append(s.Notes, "Ceph names no host or no devices for "+osdList(noHost)+": they may be in this shelf.")
	}
	return s
}

// shelfName is the product and the end of the logical identifier (with Sensitive) or of the shelf's id, or the host
// for a host's own enclosure. A shelf without a model is named by its hosts and its bays, so that two of them are told
// apart: "Enclosure in ceph1, 8 slots".
func (b *builder) shelfName(acc *shelfAcc) string {
	s := &acc.shelf
	product := strings.TrimSpace(strings.Join([]string{s.Vendor, s.Product}, " "))
	hosts := slices.Sorted(maps.Keys(acc.hosts))
	own := acc.logical == "" && len(hosts) == 1
	if own && product != "" {
		return product + " in " + hosts[0]
	}
	if product == "" {
		product = "Enclosure in " + and(hosts) + ", " + b.bayWords(acc)
		if own {
			return product
		}
	}
	id := s.ID
	if b.opts.Sensitive && acc.logical != "" {
		id = acc.logical
	}
	if len(id) > 6 {
		id = id[len(id)-6:]
	}
	return product + " …" + id
}

// bayWords counts the bays of a shelf: a bay that two numberings both list counts once.
func (b *builder) bayWords(acc *shelfAcc) string {
	bays := map[string]bool{}
	for _, id := range acc.slots {
		bay := []string{id}
		if x := b.slots[id]; x != nil && len(x.bay) > 0 {
			bay = x.bay
		}
		bays[slices.Min(bay)] = true
	}
	switch len(bays) {
	case 0:
		return "no slot listed"
	case 1:
		return "1 slot"
	default:
		return strconv.Itoa(len(bays)) + " slots"
	}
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
