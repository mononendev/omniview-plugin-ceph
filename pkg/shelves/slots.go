package shelves

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/omniviewdev/systems-broker/api/v1"
	"github.com/omniviewdev/systems-broker/pkg/client"
)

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
			drives: map[string]*v1.PhysicalDrive{}, qual: map[string]bool{}, partial: t.Partial(), shelves: map[string]bool{}, volumes: map[string]bool{}}
		b.hosts[name] = h
		for _, d := range t.Disks {
			h.disks[d.GetName()] = d
			if driver := d.GetRaidController(); driver != "" {
				h.volumes[driver] = true
			}
			for _, p := range d.GetPartitions() {
				h.parent[p.GetName()] = d.GetName()
			}
		}
		for _, d := range t.Drives {
			h.drives[d.GetDrive().GetKey()] = d
			key := qualify(name, d.GetDrive())
			h.qual[key] = true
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
	for i, key := range slices.Sorted(maps.Keys(b.drives)) {
		d := b.drives[key]
		d.out = "d" + strconv.Itoa(i+1)
		if s := normID(d.ref.GetSerial()); s != "" {
			b.serials[s] = append(b.serials[s], key)
		}
	}
}

// readEnclosures merges the enclosures and slots of one host. An enclosure without a logical identifier, or one whose
// id the broker had to make unique on this host, is the host's own: another host's enclosure of the same id is
// another one.
func (b *builder) readEnclosures(h *hostIndex, batch *v1.Batch) {
	local := map[string]string{}  // record id to shelf id
	listed := map[string]uint32{} // record id of an enclosure to the slot records that came with it
	for _, r := range batch.GetRecords() {
		if s := r.GetDriveSlot(); s != nil {
			listed[s.GetEnclosureId()]++
		}
	}
	for _, r := range batch.GetRecords() {
		e := r.GetEnclosure()
		if e == nil {
			continue
		}
		raw, own := r.GetId(), e.LogicalIdentifier == nil || strings.Contains(r.GetId(), "@")
		if own {
			raw = h.name + ":" + raw
		}
		shelf := b.outID(raw)
		local[r.GetId()] = shelf
		h.shelves[shelf] = true
		acc := b.shelves[shelf]
		scale := scaleWord(e.GetSlotNumberSource())
		if acc == nil {
			acc = &shelfAcc{hosts: map[string]bool{}, osds: map[int32]bool{}, listsAll: true, sesList: true, shelf: Shelf{
				ID: shelf, Vendor: e.GetVendor(), Product: e.GetProduct(), Scale: scale,
			}}
			if !own {
				acc.logical = strconv.FormatUint(e.GetLogicalIdentifier(), 16)
				if b.opts.Sensitive {
					acc.shelf.LogicalID = acc.logical
				}
			}
			b.shelves[shelf] = acc
		}
		acc.hosts[h.name] = true
		acc.listsAll = acc.listsAll && len(e.GetProcessors()) > 0 && !h.partial
		acc.sesList = acc.sesList && listsItsSlots(e, listed[r.GetId()])
		he := hostEnclosure{shelf: shelf, pcis: map[string]bool{}, drivers: map[string]bool{}, raid: len(e.GetProcessors()) > 0}
		for _, p := range e.GetProcessors() {
			he.pcis[p.GetControllerPci()] = true
			he.drivers[p.GetHostDriver()] = true
			he.raid = he.raid && p.GetBehindRaidController()
			he.blind = he.blind || p.GetBehindRaidController() && p.GetControllerPci() == ""
			switch p.GetRead() {
			case v1.EnclosureRead_ENCLOSURE_READ_COMPLETE, v1.EnclosureRead_ENCLOSURE_READ_UNSPECIFIED,
				// Never asked, which is how this plugin runs the broker: nothing failed, and the kernel's list stands.
				v1.EnclosureRead_ENCLOSURE_READ_NOT_GRANTED, v1.EnclosureRead_ENCLOSURE_READ_REFUSED_KNOWN_RISK:
			default:
				acc.badRead = true
			}
		}
		h.encs = append(h.encs, he)
		if scale != acc.shelf.Scale {
			acc.shelf.Notes = appendOnce(acc.shelf.Notes, "The hosts number the slots of this shelf differently ("+acc.shelf.Scale+" and "+scale+
				"); slots of each numbering are listed, and a drive is in a slot only when the two numberings pair up the same way for every drive.")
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
		key := r.GetId()[strings.LastIndexByte(r.GetId(), '/')+1:]
		id := shelf + "/" + key
		acc := b.slots[id]
		if acc == nil {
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

// listsItsSlots: the host's list of the enclosure's slots is all of them, not only the bays that hold a drive it sees.
// The slots are numbered by the enclosure (SES) or by the kernel, not by the host bus adapter's firmware; SES numbers
// count only when every processor was read completely, and the slot records that came are as many as the enclosure
// counts (the broker may cut them off and mark the host partial).
func listsItsSlots(e *v1.Enclosure, got uint32) bool {
	if len(e.GetProcessors()) == 0 || got != e.GetSlotCount() {
		return false
	}
	switch e.GetSlotNumberSource() {
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL, v1.SlotNumberSource_SLOT_NUMBER_SOURCE_KERNEL_AND_FIRMWARE:
		// Where the kernel and the adapter agree, the broker still lists every slot that the kernel knows.
		return true
	case v1.SlotNumberSource_SLOT_NUMBER_SOURCE_SES:
		for _, p := range e.GetProcessors() {
			if p.GetRead() != v1.EnclosureRead_ENCLOSURE_READ_COMPLETE {
				return false
			}
		}
		return true
	}
	return false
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

// mergeSlots merges what the hosts say about each bay. A shelf numbered one way has a bay for each slot. A shelf that
// the hosts number in several ways has one bay for the slots of all numberings only when every two numberings are
// proven to pair up: every drive that both name gives the same difference of numbers. Then a disagreement between
// numberings makes the bay not known, like one within a numbering. Without that proof no slot of the shelf is known:
// an empty slot in one numbering may be a filled one in the other.
func (b *builder) mergeSlots() {
	byShelf := map[string][]string{}
	for id, acc := range b.slots {
		byShelf[acc.shelf] = append(byShelf[acc.shelf], id)
	}
	for _, shelf := range slices.Sorted(maps.Keys(byShelf)) {
		ids := byShelf[shelf]
		slices.Sort(ids)
		bays, reason := b.bays(ids)
		if reason != "" {
			for _, id := range ids {
				acc := b.slots[id]
				acc.bay = []string{id}
				acc.slot = &Slot{ID: id, Key: acc.key, Number: acc.number, Label: acc.label, OSDs: []SlotOSD{}, Hosts: hostsOf(acc.seen),
					State: SlotUnknown, Reason: reason}
			}
			continue
		}
		for _, members := range bays {
			b.mergeBay(members)
		}
	}
}

func hostsOf(seen []observation) []string {
	out := []string{}
	for _, o := range seen {
		out = appendOnce(out, o.host)
	}
	return out
}

// bays groups the slots of one shelf into bays, or says why the numberings of the shelf are not proven to pair up.
func (b *builder) bays(ids []string) ([][]string, string) {
	type num struct {
		numbering string
		n         int
	}
	nums := map[string]num{}
	numberings := map[string]bool{}
	numeric := true
	for _, id := range ids {
		x, n, ok := numbering(b.slots[id].key)
		nums[id] = num{x, n}
		numberings[x] = true
		numeric = numeric && ok
	}
	if len(numberings) == 1 {
		out := make([][]string, len(ids))
		for i, id := range ids {
			out[i] = []string{id}
		}
		return out, ""
	}
	names := slices.Sorted(maps.Keys(numberings))
	notPaired := "The hosts number this shelf in " + strconv.Itoa(len(names)) + " ways (" + and(names) + "), and "
	if !numeric {
		return nil, notPaired + "a slot without a number cannot be paired with the other numbering, so no slot of it is known."
	}
	// The differences between the numbers that the base numbering and each other one give a drive.
	base := names[0]
	diffs := map[string]map[int]int{} // numbering to difference to the number of drives that give it
	for _, key := range slices.Sorted(maps.Keys(b.byDrive)) {
		var at []string
		for _, id := range b.byDrive[key] {
			if _, ok := nums[id]; ok && b.namedBy(id, key) {
				at = append(at, id)
			}
		}
		for _, x := range at {
			for _, y := range at {
				if nums[x].numbering == base && nums[y].numbering != base {
					if diffs[nums[y].numbering] == nil {
						diffs[nums[y].numbering] = map[int]int{}
					}
					diffs[nums[y].numbering][nums[y].n-nums[x].n]++
				}
			}
		}
	}
	offset := map[string]int{base: 0}
	for _, y := range names[1:] {
		switch len(diffs[y]) {
		case 0:
			return nil, notPaired + "no drive is named in both " + base + " and " + y + ", so which slots are one bay is not known, and no slot of it is known."
		case 1:
			// One drive could have moved between the reads of the two hosts; two that agree prove the shift.
			d := slices.Collect(maps.Keys(diffs[y]))[0]
			if diffs[y][d] < minPairing {
				return nil, notPaired + "only one drive is named in both " + base + " and " + y + ", which does not prove how they pair up (it may have moved between the reads), so no slot of it is known."
			}
			offset[y] = d
		default:
			return nil, notPaired + "the drives that " + base + " and " + y + " both name do not pair them up the same way (a host read during a swap, or numbers that are not one shift), so no slot of it is known."
		}
	}
	byBay := map[int][]string{}
	for _, id := range ids {
		n := nums[id].n - offset[nums[id].numbering]
		byBay[n] = append(byBay[n], id)
	}
	out := make([][]string, 0, len(byBay))
	for _, n := range slices.Sorted(maps.Keys(byBay)) {
		out = append(out, byBay[n])
	}
	return out, ""
}

// minPairing is the number of drives that must agree on how two numberings of a shelf pair up.
const minPairing = 2

// namedBy: a host names the drive in the slot.
func (b *builder) namedBy(id, key string) bool {
	return slices.ContainsFunc(b.slots[id].seen, func(o observation) bool { return o.drive == key })
}

// mergeBay gives a bay a drive only when every host that reports one of its slots agrees: no host names another
// drive, reports it empty, finds conflicting evidence in it, or reports a drive it does not present while it presents
// this one. Each slot of the bay gets the result.
func (b *builder) mergeBay(members []string) {
	m := &Slot{OSDs: []SlotOSD{}, Hosts: []string{}}
	drives := map[string][]string{} // drive key to the hosts that name it
	var empty, noDevice, hidden, conflicting []string
	var reasons []string
	evidence := ""
	for _, id := range members {
		for _, o := range b.slots[id].seen {
			m.Hosts = appendOnce(m.Hosts, o.host)
			switch {
			case o.drive != "":
				drives[o.drive] = appendOnce(drives[o.drive], o.host)
				if evidence == "" || o.evidence == client.SlotEvidenceEnclosure {
					evidence = string(o.evidence)
				}
			case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_EMPTY:
				empty = appendOnce(empty, o.host)
			case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_NO_OS_DEVICE:
				noDevice = appendOnce(noDevice, o.host)
			case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_HIDDEN_BY_CONTROLLER:
				hidden = appendOnce(hidden, o.host)
			default:
				why := o.reason
				if len(o.conflicts) != 0 {
					conflicting = appendOnce(conflicting, o.host)
					if why == "" {
						why = b.conflictWords(o.conflicts)
					}
				}
				if why == "" {
					why = "nothing shows whether it holds a drive"
				}
				reasons = appendOnce(reasons, o.host+": "+why)
			}
		}
	}
	slices.Sort(m.Hosts)
	keys := slices.Sorted(maps.Keys(drives))
	drive := ""
	unknown := func(reason string) { m.State, m.Reason = SlotUnknown, reason }
	switch {
	case len(keys) > 1:
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = and(drives[k]) + " " + verb(drives[k], "names", "name") + " " + b.driveName(k)
		}
		unknown("The hosts name different drives in this bay: " + strings.Join(parts, "; ") + ".")
	case len(keys) == 1 && len(empty) > 0:
		unknown(and(drives[keys[0]]) + " " + verb(drives[keys[0]], "names", "name") + " a drive in this bay; " + and(empty) + " " +
			verb(empty, "reports", "report") + " it empty.")
	case len(keys) == 1 && len(conflicting) > 0:
		unknown(and(drives[keys[0]]) + " " + verb(drives[keys[0]], "names", "name") + " a drive in this bay; " + strings.Join(reasons, "; ") + ".")
	case len(keys) == 1 && slices.ContainsFunc(noDevice, func(h string) bool { return b.hosts[h].qual[keys[0]] }):
		unknown(and(drives[keys[0]]) + " " + verb(drives[keys[0]], "names", "name") + " " + b.driveName(keys[0]) + " in this bay; " + and(noDevice) +
			", which also " + verb(noDevice, "presents", "present") + " that drive, " + verb(noDevice, "reports", "report") + " a drive in it that " +
			verb(noDevice, "it does", "they do") + " not present.")
	case len(keys) == 1:
		m.State, m.Evidence, drive = SlotOccupied, evidence, keys[0]
	case len(empty) > 0 && len(noDevice)+len(hidden) > 0:
		unknown(and(empty) + " " + verb(empty, "reports", "report") + " this bay empty; " + and(append(noDevice, hidden...)) + " report a drive in it.")
	case len(hidden) > 0:
		m.State = SlotHidden
		m.Reason = "A RAID controller shows only logical volumes, so the drive in this slot is not visible."
	case len(noDevice) > 0:
		m.State = SlotNoOSDevice
		m.Reason = "The enclosure reports a drive in this slot that " + and(noDevice) + " " + verb(noDevice, "does", "do") +
			" not present: a failed drive the kernel removed, or one that only another host reaches."
	case len(empty) > 0 && len(reasons) == 0:
		m.State = SlotEmpty
	default:
		unknown(strings.Join(reasons, "; "))
		if m.Reason == "" {
			m.Reason = "No host says whether this slot holds a drive."
		}
	}
	for _, id := range members {
		acc := b.slots[id]
		s := *m
		s.ID, s.Key, s.Number, s.Label = id, acc.key, acc.number, acc.label
		s.OSDs, s.Hosts = []SlotOSD{}, slices.Clone(m.Hosts)
		for _, other := range members {
			if other != id {
				s.Same = append(s.Same, other)
			}
		}
		acc.slot, acc.drive, acc.bay = &s, drive, members
	}
}

// verb is the form of a verb for one subject or for several.
func verb(subjects []string, one, many string) string {
	if len(subjects) == 1 {
		return one
	}
	return many
}

// conflictWords says that a slot's evidence conflicts; the broker's words name drive keys and appear only with
// Sensitive.
func (b *builder) conflictWords(conflicts []string) string {
	if b.opts.Sensitive {
		return "the evidence conflicts: " + strings.Join(conflicts, "; ")
	}
	return "the evidence conflicts (" + strconv.Itoa(len(conflicts)) + " " + plural(len(conflicts), "report", "reports") + ")"
}

func plural(n int, one, many string) string { return pick(n == 1, one, many) }

func pick(first bool, a, b string) string {
	if first {
		return a
	}
	return b
}

// numbering splits a slot key into its numbering and its number: "n5" is 5 of numbering "n", "s0t1-e7" is 7 of
// "s0t1-e".
func numbering(key string) (string, int, bool) {
	i := len(key)
	for i > 0 && key[i-1] >= '0' && key[i-1] <= '9' {
		i--
	}
	n, err := strconv.Atoi(key[i:])
	return key[:i], n, err == nil
}

// placeDrives gives each drive that slots name its bay, or the reason it has none; the slots of a drive without a bay
// are not known either.
func (b *builder) placeDrives() {
	for _, key := range slices.Sorted(maps.Keys(b.byDrive)) {
		d := b.drives[key]
		ids := b.byDrive[key]
		reason := b.placeProblem(d, ids)
		if reason == "" {
			d.place = slices.Clone(ids)
			slices.SortFunc(d.place, func(x, y string) int {
				return cmp.Or(cmp.Compare(numberingRank(b.slots[x].key), numberingRank(b.slots[y].key)), cmp.Compare(x, y))
			})
			for _, id := range d.place {
				b.slots[id].slot.Drive = d.out
			}
			continue
		}
		d.placeReason = reason
		for _, id := range ids {
			if s := b.slots[id]; s.drive == key {
				for _, member := range s.bay {
					m := b.slots[member]
					m.drive = ""
					m.slot.State, m.slot.Evidence, m.slot.Reason = SlotUnknown, "", reason
				}
			}
		}
	}
}

// numberingRank prefers the enclosure's own numbers (SES), then the kernel's, then the host bus adapter's.
func numberingRank(key string) int {
	x, _, _ := numbering(key)
	switch {
	case strings.HasSuffix(x, "n"):
		return 0
	case strings.HasSuffix(x, "k"):
		return 1
	default:
		return 2
	}
}

// placeProblem says why the slots that name a drive do not prove its bay, or "".
func (b *builder) placeProblem(d *driveAcc, ids []string) string {
	name := b.driveName(d.key)
	if len(d.conflicts) != 0 {
		return "The paths of " + name + " report different identities: " + strings.Join(d.conflicts, "; ") + "."
	}
	shelves := map[string]bool{}
	for _, id := range ids {
		shelves[b.slots[id].shelf] = true
	}
	if len(shelves) > 1 {
		names := make([]string, 0, len(shelves))
		for _, s := range slices.Sorted(maps.Keys(shelves)) {
			names = append(names, b.shelfName(b.shelves[s]))
		}
		return "Different shelves name " + name + ": " + and(names) + "; it is in one of them at most."
	}
	for _, id := range ids {
		if s := b.slots[id]; s.drive != d.key {
			return "Slot " + s.key + " names " + name + ", but it is not known: " + s.slot.Reason
		}
	}
	// Every slot that names the drive must be of one bay.
	bay := b.slots[ids[0]].bay
	var keys []string
	for _, id := range ids {
		keys = append(keys, b.slots[id].key)
		if !slices.Contains(bay, id) {
			slices.Sort(keys)
			for _, other := range ids {
				keys = appendOnce(keys, b.slots[other].key)
			}
			slices.Sort(keys)
			return "Slots " + and(keys) + " name " + name + ", and they are not one bay: a drive is in one bay, so which one is not known."
		}
	}
	return ""
}
