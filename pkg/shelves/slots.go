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
			drives: map[string]*v1.PhysicalDrive{}, qual: map[string]bool{}, partial: t.Partial(), shelves: map[string]bool{}}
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
	local := map[string]string{} // record id to shelf id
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
			acc = &shelfAcc{hosts: map[string]bool{}, osds: map[int32]bool{}, listsAll: true, shelf: Shelf{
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

// mergeSlots merges what the hosts say about each slot.
func (b *builder) mergeSlots() {
	for _, id := range slices.Sorted(maps.Keys(b.slots)) {
		b.mergeSlot(b.slots[id])
	}
}

// mergeSlot gives a slot a drive only when every host that reports it agrees: no host names another drive, reports it
// empty, finds conflicting evidence in it, or reports a drive it does not present while it presents this one.
func (b *builder) mergeSlot(acc *slotAcc) {
	s := &Slot{ID: acc.id, Key: acc.key, Number: acc.number, Label: acc.label, OSDs: []SlotOSD{}, Hosts: []string{}}
	acc.slot = s
	drives := map[string][]string{} // drive key to the hosts that name it
	var empty, noDevice, hidden, conflicting []string
	var reasons []string
	evidence := ""
	for _, o := range acc.seen {
		s.Hosts = appendOnce(s.Hosts, o.host)
		switch {
		case o.drive != "":
			drives[o.drive] = append(drives[o.drive], o.host)
			if evidence == "" || o.evidence == client.SlotEvidenceEnclosure {
				evidence = string(o.evidence)
			}
		case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_EMPTY:
			empty = append(empty, o.host)
		case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_NO_OS_DEVICE:
			noDevice = append(noDevice, o.host)
		case o.occupancy == v1.SlotOccupancy_SLOT_OCCUPANCY_HIDDEN_BY_CONTROLLER:
			hidden = append(hidden, o.host)
		default:
			why := o.reason
			if len(o.conflicts) != 0 {
				conflicting = append(conflicting, o.host)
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
	keys := slices.Sorted(maps.Keys(drives))
	unknown := func(reason string) { s.State, s.Reason = SlotUnknown, reason }
	switch {
	case len(keys) > 1:
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = and(drives[k]) + " " + verb(drives[k], "names", "name") + " " + b.driveName(k)
		}
		unknown("The hosts name different drives in this slot: " + strings.Join(parts, "; ") + ".")
	case len(keys) == 1 && len(empty) > 0:
		unknown(and(drives[keys[0]]) + " " + verb(drives[keys[0]], "names", "name") + " a drive in this slot; " + and(empty) + " " +
			verb(empty, "reports", "report") + " it empty.")
	case len(keys) == 1 && len(conflicting) > 0:
		unknown(and(drives[keys[0]]) + " " + verb(drives[keys[0]], "names", "name") + " a drive in this slot; " + strings.Join(reasons, "; ") + ".")
	case len(keys) == 1 && slices.ContainsFunc(noDevice, func(h string) bool { return b.hosts[h].qual[keys[0]] }):
		unknown(and(drives[keys[0]]) + " " + verb(drives[keys[0]], "names", "name") + " " + b.driveName(keys[0]) + " in this slot; " + and(noDevice) +
			", which also " + verb(noDevice, "presents", "present") + " that drive, " + verb(noDevice, "reports", "report") + " a drive in it that " +
			verb(noDevice, "it does", "they do") + " not present.")
	case len(keys) == 1:
		s.State, s.Evidence, acc.drive = SlotOccupied, evidence, keys[0]
	case len(empty) > 0 && len(noDevice)+len(hidden) > 0:
		unknown(and(empty) + " " + verb(empty, "reports", "report") + " this slot empty; " + and(append(noDevice, hidden...)) + " report a drive in it.")
	case len(hidden) > 0:
		s.State = SlotHidden
		s.Reason = "A RAID controller shows only logical volumes, so the drive in this slot is not visible."
	case len(noDevice) > 0:
		s.State = SlotNoOSDevice
		s.Reason = "The enclosure reports a drive in this slot that " + and(noDevice) + " " + verb(noDevice, "does", "do") +
			" not present: a failed drive the kernel removed, or one that only another host reaches."
	case len(empty) > 0 && len(reasons) == 0:
		s.State = SlotEmpty
	default:
		unknown(strings.Join(reasons, "; "))
		if s.Reason == "" {
			s.Reason = "No host says whether this slot holds a drive."
		}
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

// pairKey names two numberings of one shelf.
type pairKey struct{ shelf, x, y string }

// pairing gives, for each two numberings of a shelf, the differences between the numbers that they give one drive.
// Two numberings are one bay only when every drive they share differs by the same amount.
func (b *builder) pairing() map[pairKey]map[int]bool {
	out := map[pairKey]map[int]bool{}
	for _, key := range slices.Sorted(maps.Keys(b.byDrive)) {
		ids := b.byDrive[key]
		for i, x := range ids {
			for _, y := range ids[i+1:] {
				sx, sy := b.slots[x], b.slots[y]
				nx, ax, okx := numbering(sx.key)
				ny, ay, oky := numbering(sy.key)
				if sx.shelf != sy.shelf || nx == ny || sx.drive != key || sy.drive != key {
					continue
				}
				if nx > ny {
					nx, ny, ax, ay = ny, nx, ay, ax
				}
				p := pairKey{sx.shelf, nx, ny}
				if out[p] == nil {
					out[p] = map[int]bool{}
				}
				if !okx || !oky {
					// Without numbers nothing pairs them: two differences are never one.
					out[p][-1<<30] = true
					out[p][1<<30] = true
					continue
				}
				out[p][ay-ax] = true
			}
		}
	}
	return out
}

// placeDrives gives each drive that slots name its bay, or the reason it has none; the slots of a drive without a bay
// are not known either.
func (b *builder) placeDrives() {
	pairs := b.pairing()
	for _, key := range slices.Sorted(maps.Keys(b.byDrive)) {
		d := b.drives[key]
		ids := b.byDrive[key]
		reason := b.placeProblem(d, ids, pairs)
		if reason == "" {
			d.place = slices.Clone(ids)
			slices.SortFunc(d.place, func(x, y string) int {
				return cmp.Or(cmp.Compare(evidenceRank(b.slots[x].slot.Evidence), evidenceRank(b.slots[y].slot.Evidence)), cmp.Compare(x, y))
			})
			for _, id := range d.place {
				s := b.slots[id].slot
				s.Drive = d.out
				for _, other := range d.place {
					if other != id {
						s.Same = append(s.Same, other)
					}
				}
			}
			continue
		}
		d.placeReason = reason
		for _, id := range ids {
			if s := b.slots[id]; s.drive == key {
				s.drive = ""
				s.slot.State, s.slot.Evidence, s.slot.Reason = SlotUnknown, "", reason
			}
		}
	}
}

func evidenceRank(e string) int {
	switch client.SlotEvidence(e) {
	case client.SlotEvidenceEnclosure:
		return 0
	case client.SlotEvidenceTwoReaders:
		return 1
	default:
		return 2
	}
}

// placeProblem says why the slots that name a drive do not prove its bay, or "".
func (b *builder) placeProblem(d *driveAcc, ids []string, pairs map[pairKey]map[int]bool) string {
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
	byNumbering := map[string][]string{}
	for _, id := range ids {
		n, _, _ := numbering(b.slots[id].key)
		byNumbering[n] = append(byNumbering[n], b.slots[id].key)
	}
	for _, n := range slices.Sorted(maps.Keys(byNumbering)) {
		if keys := byNumbering[n]; len(keys) > 1 {
			slices.Sort(keys)
			return "Slots " + and(keys) + " of one numbering name " + name + ": a drive is in one bay, so which one is not known."
		}
	}
	numberings := slices.Sorted(maps.Keys(byNumbering))
	for i, x := range numberings {
		for _, y := range numberings[i+1:] {
			if len(pairs[pairKey{b.slots[ids[0]].shelf, x, y}]) > 1 {
				return "The hosts number this shelf in two ways, and slots " + byNumbering[x][0] + " and " + byNumbering[y][0] + " name " + name +
					", but the two numberings do not pair up the same way for every drive, so they are not proven to be one bay."
			}
		}
	}
	return ""
}
