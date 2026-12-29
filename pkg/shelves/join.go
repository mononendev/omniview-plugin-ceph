package shelves

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/omniviewdev/systems-broker/api/v1"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// placeOSDs joins each OSD's devices to drives and slots.
func (b *builder) placeOSDs() {
	for i := range b.in.Metadata {
		m := &b.in.Metadata[i]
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
		b.devs[id] = []devRef{{}}
	}
}

type role struct {
	role  string
	names []string
	path  string
}

// rolesOf are the roles an OSD uses, with the devices Ceph names for each.
func rolesOf(m *cephcmd.OSDMeta) []role {
	data := m.BdevDevices
	dedicated := func(p *bool) bool { return p != nil && *p }
	if len(data) == 0 && len(m.Devices) > 0 && !dedicated(m.DedicatedDB) && !dedicated(m.DedicatedWAL) {
		// Older releases name only "devices": with no other device, they are the data devices.
		data = m.Devices
	}
	roles := []role{{RoleData, data, m.BdevPath}}
	if dedicated(m.DedicatedDB) {
		roles = append(roles, role{RoleDB, m.DBDevices, m.DBPath})
	}
	if dedicated(m.DedicatedWAL) {
		roles = append(roles, role{RoleWAL, m.WALDevices, m.WALPath})
	}
	return roles
}

// openAll records every device of an OSD whose host was not read as open, with Ceph's device ids.
func (b *builder) openAll(id int32, m *cephcmd.OSDMeta) {
	for _, r := range rolesOf(m) {
		if len(r.names) == 0 {
			b.devs[id] = append(b.devs[id], devRef{role: r.role})
		}
		for _, name := range r.names {
			b.devs[id] = append(b.devs[id], devRef{role: r.role, name: name, id: m.DeviceIDs[name]})
		}
	}
}

func (b *builder) place(o *OSD, m *cephcmd.OSDMeta) {
	if o.Host == "" {
		o.Reason = "Ceph reports no host name for this OSD."
		b.openAll(o.ID, m)
		return
	}
	t, read := b.topo[o.Host]
	h := b.hosts[o.Host]
	if h == nil {
		o.Reason = "The drives of " + o.Host + " were not read."
		if read && t.Reason != "" {
			o.Reason = t.Reason
		}
		b.openAll(o.ID, m)
		return
	}
	known := true
	problem := func(reason string) {
		if known {
			o.Reason = reason
		}
		known = false
	}
	for _, r := range rolesOf(m) {
		if len(r.names) == 0 {
			d := Device{Role: r.role, Reason: "Ceph names no device for the " + roleWord(r.role) + " of this OSD."}
			problem(d.Reason)
			o.Devices = append(o.Devices, d)
			b.devs[o.ID] = append(b.devs[o.ID], devRef{role: r.role})
			continue
		}
		stack, stackReason := b.stack(h, r.path)
		for _, name := range r.names {
			d, key := b.join(h, m, r.role, name, stack, stackReason)
			if key == "" {
				problem(d.Reason)
				b.devs[o.ID] = append(b.devs[o.ID], devRef{role: r.role, name: name, id: m.DeviceIDs[name]})
				o.Devices = append(o.Devices, d)
				continue
			}
			drive := b.drives[key]
			switch {
			case drive.placeReason != "":
				d.Reason = drive.placeReason
				problem(d.Reason)
			case !drive.placed() && drive.behind != "":
				d.Shelf = drive.behind
				d.Reason = b.behindReason(drive.behind)
			case !drive.placed():
				d.Reason = b.noSlotReason(h)
			default:
				d.Slot = drive.place[0]
				d.Shelf = b.slots[d.Slot].shelf
			}
			if !slices.ContainsFunc(b.devs[o.ID], func(x devRef) bool { return x.drive == key && x.role == r.role }) {
				b.devs[o.ID] = append(b.devs[o.ID], devRef{role: r.role, name: name, drive: key})
			}
			// The paths of a multipath drive are one device of the OSD.
			if i := slices.IndexFunc(o.Devices, func(x Device) bool { return x.Role == d.Role && x.Drive == d.Drive }); i >= 0 {
				o.Devices[i].Name += ", " + d.Name
				continue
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
	return b.below(h, name, 0)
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

// join finds the drive of one device that Ceph names: its key, or "" with the reason in the device.
func (b *builder) join(h *hostIndex, m *cephcmd.OSDMeta, role, name string, stack map[string]bool, stackReason string) (Device, string) {
	d := Device{Role: role, Name: name}
	keys, reason := b.below(h, name, 0)
	if reason != "" {
		d.Reason = "Ceph names " + name + " for the " + roleWord(role) + ", but " + reason + "."
		return d, ""
	}
	if len(keys) != 1 {
		d.Reason = "Ceph names " + name + " for the " + roleWord(role) + ", which lies on " + strconv.Itoa(len(keys)) + " drives; it is not one drive."
		return d, ""
	}
	key := slices.Collect(maps.Keys(keys))[0]
	if stack != nil && !stack[key] {
		d.Reason = "Ceph names " + name + " for the " + roleWord(role) + ", but the device it is on lies on another drive on " + h.name + " now."
		return d, ""
	}
	drive := b.drives[key]
	confirmed, conflict := b.confirm(h, drive, m, name)
	switch {
	case conflict != "":
		d.Reason = conflict
		return d, ""
	case !confirmed:
		d.Reason = "Nothing confirms that " + name + " on " + h.name + " is still the device Ceph named when the OSD started: Ceph gives no device id or by-path name that the drive has."
		if stackReason != "" {
			d.Reason += " The device it is on cannot be followed: " + stackReason + "."
		}
		return d, ""
	}
	d.Drive = drive.out
	return d, key
}

// confirm checks Ceph's device id and by-path name of name against the drive that h presents under it. A value that
// disagrees is a conflict; one that agrees confirms.
func (b *builder) confirm(h *hostIndex, drive *driveAcc, m *cephcmd.OSDMeta, name string) (bool, string) {
	confirmed := false
	if id := m.DeviceIDs[name]; id != "" {
		switch compareID(id, drive.ref) {
		case idSame:
			confirmed = true
			b.idProven[modelOf(drive.ref)] = true
		case idDifferent:
			if b.opts.Sensitive {
				return false, "Ceph's device id of " + name + " (" + id + ") names another drive than " + name + " on " + h.name + " now (serial " +
					drive.ref.GetSerial() + "): the device names changed since the OSD started."
			}
			return false, "Ceph's device id of " + name + " names another drive than " + name + " on " + h.name +
				" now (another serial number): the device names changed since the OSD started."
		}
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
			shown := ""
			if b.opts.Sensitive {
				shown = " (" + want + ")"
			}
			return false, "Ceph's by-path name of " + name + shown + " is not a path of the drive that " + h.name + " presents as " + name +
				" now: the device names changed since the OSD started."
		}
	}
	return confirmed, ""
}

type idMatch int

const (
	idUnknown idMatch = iota
	idSame
	idDifferent
)

// minSerial is the shortest serial number that confirms a drive as the end of a device id whose vendor and model are
// written otherwise: a shorter one ("1") ends many ids by chance.
const minSerial = 6

// normID writes a value as Ceph writes it in a device id: trimmed, with spaces as "_".
func normID(s string) string { return strings.ReplaceAll(strings.TrimSpace(s), " ", "_") }

// compareID compares Ceph's device id with a drive. Ceph writes VENDOR_MODEL_SERIAL with spaces as "_", ATA disks
// often without the vendor, and virtio disks as the serial number alone. The id is the drive's when it is one of
// these forms, or when it ends with "_" and a serial number of at least minSerial characters (vendor and model
// written otherwise). It is another drive's when it does not even contain the serial number. Anything else, and a
// drive without a serial number, is not known.
func compareID(id string, ref *v1.DriveRef) idMatch {
	s := normID(ref.GetSerial())
	if id == "" || s == "" {
		return idUnknown
	}
	model, vendor := normID(ref.GetModel()), normID(ref.GetVendor())
	switch {
	case id == s, model != "" && id == model+"_"+s, model != "" && vendor != "" && id == vendor+"_"+model+"_"+s:
		return idSame
	case len(s) >= minSerial && strings.HasSuffix(id, "_"+s):
		return idSame
	case strings.Contains(strings.ToUpper(id), strings.ToUpper(s)):
		return idUnknown
	default:
		return idDifferent
	}
}

// identify is the one drive, of those the hosts present, that Ceph's device id names, or "".
func (b *builder) identify(id string) string {
	if id == "" {
		return ""
	}
	if key, ok := b.ident[id]; ok {
		return key
	}
	found := map[string]bool{}
	candidates := []string{id}
	for i := range len(id) {
		if id[i] == '_' {
			candidates = append(candidates, id[i+1:])
		}
	}
	for _, s := range candidates {
		for _, key := range b.serials[s] {
			if compareID(id, b.drives[key].ref) == idSame {
				found[key] = true
			}
		}
	}
	key := ""
	if len(found) == 1 {
		key = slices.Collect(maps.Keys(found))[0]
	}
	b.ident[id] = key
	return key
}

// excluded: Ceph's device id proves that the device is not this drive. It counts only when an id has confirmed a
// drive of the same vendor and model here, so that a model whose ids carry other serial numbers than the broker reads
// proves nothing.
func (b *builder) excluded(id, key string) bool {
	d := b.drives[key]
	return id != "" && b.idProven[modelOf(d.ref)] && compareID(id, d.ref) == idDifferent
}

// modelOf names a drive's vendor and model.
func modelOf(ref *v1.DriveRef) string { return normID(ref.GetVendor()) + "|" + normID(ref.GetModel()) }
