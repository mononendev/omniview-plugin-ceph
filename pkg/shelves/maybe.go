package shelves

import (
	"cmp"
	"maps"
	"slices"
)

// What was not read is never free. An open device (one whose drive is not joined) may be on a drive unless Ceph's
// device id proves otherwise: it names another drive that a host presents, or it is proven not to be this one.

// mayBeOn: dev may be on the drive of key.
func (b *builder) mayBeOn(dev devRef, key string) bool {
	if dev.drive != "" {
		return dev.drive == key
	}
	if found := b.identify(dev.id); found != "" {
		return found == key
	}
	return !b.excluded(dev.id, key)
}

// complete: every slot of the shelf is known to be empty or to hold a placed drive, and every host lists all of them,
// so a drive that is not in its slots is not in the shelf.
func (b *builder) complete(shelf string) bool {
	acc := b.shelves[shelf]
	if acc.complete == nil {
		complete := acc.listsAll
		for _, id := range acc.slots {
			if s := b.slots[id]; s.slot.State != SlotEmpty && s.drive == "" {
				complete = false
			}
		}
		acc.complete = &complete
	}
	return *acc.complete
}

// driveMayBeIn: a drive whose bay is not proven may be in the shelf.
func (b *builder) driveMayBeIn(key, shelf string) bool {
	d := b.drives[key]
	if d.placed() {
		return b.slots[d.place[0]].shelf == shelf
	}
	for _, id := range b.byDrive[key] {
		if b.slots[id].shelf == shelf {
			return true
		}
	}
	return !b.complete(shelf)
}

// mayBeIn: the OSD may have a device in the shelf, beyond the devices the slot rule places in it.
func (b *builder) mayBeIn(osd int32, shelf string) bool {
	for _, dev := range b.devs[osd] {
		key := dev.drive
		if key == "" {
			key = b.identify(dev.id)
		}
		if key != "" {
			if b.driveMayBeIn(key, shelf) {
				return true
			}
			continue
		}
		if !b.complete(shelf) {
			return true
		}
		for _, id := range b.shelves[shelf].slots {
			if s := b.slots[id]; s.drive != "" && !b.excluded(dev.id, s.drive) {
				return true
			}
		}
	}
	return false
}

// behind are the OSDs with a device on a drive that host presents, and the OSDs that may have one.
func (b *builder) behind(h *hostIndex) ([]int32, []int32) {
	lost, maybe := []int32{}, []int32{}
	for _, id := range slices.Sorted(maps.Keys(b.devs)) {
		on, may := false, false
		for _, dev := range b.devs[id] {
			switch {
			case dev.drive != "":
				on = on || h.qual[dev.drive]
			case b.identify(dev.id) != "":
				may = may || h.qual[b.identify(dev.id)]
			case h.partial:
				may = true
			default:
				for key := range h.qual {
					if !b.excluded(dev.id, key) {
						may = true
						break
					}
				}
			}
		}
		switch {
		case on:
			lost = append(lost, id)
		case may:
			maybe = append(maybe, id)
		}
	}
	return lost, maybe
}

// useSlots says which OSDs use the drive of each occupied slot, and which may.
func (b *builder) useSlots() {
	users := map[string][]SlotOSD{}
	for _, id := range slices.Sorted(maps.Keys(b.devs)) {
		for _, dev := range b.devs[id] {
			if dev.drive == "" {
				continue
			}
			u := b.slotOSD(id, dev.role)
			if !slices.ContainsFunc(users[dev.drive], func(s SlotOSD) bool { return s.ID == u.ID && s.Role == u.Role }) {
				users[dev.drive] = append(users[dev.drive], u)
			}
		}
	}
	type open struct {
		osd int32
		dev devRef
	}
	var opens []open
	for _, id := range slices.Sorted(maps.Keys(b.devs)) {
		for _, dev := range b.devs[id] {
			if dev.drive == "" {
				opens = append(opens, open{id, dev})
			}
		}
	}
	maybe := map[string][]int32{}
	for key := range b.drives {
		if len(users[key]) > 0 {
			continue
		}
		for _, o := range opens {
			if b.mayBeOn(o.dev, key) {
				maybe[key] = appendOnce(maybe[key], o.osd)
			}
		}
	}
	for _, acc := range b.slots {
		if acc.drive == "" {
			continue
		}
		s := acc.slot
		s.OSDs = append(s.OSDs, users[acc.drive]...)
		switch {
		case len(s.OSDs) > 0:
			s.Use = UseOSD
		case len(maybe[acc.drive]) > 0:
			s.Use = UseUnknown
			one := len(maybe[acc.drive]) == 1
			s.UseReason = "No OSD is known to use this drive, but nothing proves that " + osdList(maybe[acc.drive]) + " " +
				pick(one, "does not: its devices are", "do not: their devices are") + " not all known (a host not read, or a device Ceph's id does not place)."
		default:
			s.Use = UseNone
		}
	}
}

func (b *builder) slotOSD(id int32, role string) SlotOSD {
	u := SlotOSD{ID: id, Role: role}
	if x := b.osds[id]; x != nil {
		u.Up, u.In, u.Class, u.Utilization = x.Up, x.In, x.Class, x.Utilization
	}
	return u
}

// look lists what a person may look at, most urgent first: each data drive of an OSD that exists and is down, then
// each slot whose drive no host presents (often the failed drive itself), then each data drive of an OSD that is out.
func (b *builder) look(shelves []Shelf) []Look {
	names := map[string]string{}
	for i := range shelves {
		names[shelves[i].ID] = shelves[i].Name
	}
	var down, out, absent []Look
	for _, id := range slices.Sorted(maps.Keys(b.placed)) {
		x := b.osds[id]
		if x == nil || !x.Exists || x.Up && x.In {
			continue
		}
		why := LookDown
		if x.Up {
			why = LookOut
		}
		o := b.placed[id]
		entries := b.lookOSD(o, why, names)
		if why == LookDown {
			down = append(down, entries...)
		} else {
			out = append(out, entries...)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(b.slots)) {
		acc := b.slots[id]
		if acc.slot.State != SlotNoOSDevice {
			continue
		}
		absent = append(absent, Look{Why: LookNotPresented, OSDs: []SlotOSD{}, Shelf: acc.shelf, ShelfName: names[acc.shelf], Slot: id,
			SlotNumber: acc.number, SlotLabel: acc.label, Reason: acc.slot.Reason})
	}
	return append([]Look{}, slices.Concat(down, absent, out)...)
}

// lookOSD is one entry for each data drive of a down or out OSD: its slot when the slot rule proves it, else why not.
func (b *builder) lookOSD(o *OSD, why string, names map[string]string) []Look {
	var entries []Look
	for _, dev := range b.devs[o.ID] {
		if dev.role != RoleData {
			continue
		}
		e := Look{Why: why, Host: o.Host, OSDs: []SlotOSD{b.slotOSD(o.ID, RoleData)}}
		if dev.drive == "" {
			e.Reason = o.Reason
			entries = append(entries, e)
			continue
		}
		d := b.drives[dev.drive]
		e.Model = d.ref.GetModel()
		if b.opts.Sensitive {
			e.Serial = d.ref.GetSerial()
		}
		switch {
		case d.placed():
			s := b.slots[d.place[0]]
			e.OSDs = s.slot.OSDs
			e.Shelf, e.ShelfName, e.Slot, e.SlotNumber, e.SlotLabel = s.shelf, names[s.shelf], s.id, s.number, s.label
		case d.placeReason != "":
			e.Reason = d.placeReason
		default:
			e.Reason = "No slot names its drive: it is inside the server, or no enclosure says which slot holds it."
		}
		entries = append(entries, e)
	}
	if len(entries) == 0 {
		entries = append(entries, Look{Why: why, Host: o.Host, OSDs: []SlotOSD{b.slotOSD(o.ID, RoleData)}, Reason: cmp.Or(o.Reason,
			"Ceph names no data device for this OSD.")})
	}
	return entries
}
