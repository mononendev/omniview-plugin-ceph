package shelves

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	v1 "github.com/omniviewdev/systems-broker/api/v1"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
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

// complete: the shelf lists slots, every one is known to be empty or to hold a placed drive, and every host lists all
// of them, so a drive that is not in its slots is not in the shelf. A shelf with no slot lists nothing to prove it.
func (b *builder) complete(shelf string) bool {
	acc := b.shelves[shelf]
	if acc.complete == nil {
		complete := acc.listsAll && len(acc.slots) > 0
		for _, id := range acc.slots {
			if s := b.slots[id]; s.slot.State != SlotEmpty && s.drive == "" {
				complete = false
			}
		}
		acc.complete = &complete
	}
	return *acc.complete
}

// linked: the shelf lists slots, none of which is empty or unknown: each holds a drive that the slot rule proves, and
// every enclosure processor was read completely. The slots listed are then the slots there are, provided that every
// host's enclosure lists them all (listsItsSlots), or that no host of the shelf missed a device: a shelf known only
// from the bays that hold a drive lacks the bay of a drive that a partial host did not see. A drive of strong
// identity (a WWN or a serial number, the same on every host) that is in none of them is not in the shelf.
func (b *builder) linked(shelf string) bool {
	acc := b.shelves[shelf]
	if acc.linked == nil {
		linked := len(acc.slots) > 0 && !acc.badRead
		for host := range acc.hosts {
			linked = linked && (acc.sesList || !b.hosts[host].partial)
		}
		for _, id := range acc.slots {
			if s := b.slots[id]; s.slot.State != SlotOccupied || s.drive == "" || !b.strong(s.drive) {
				linked = false
				break
			}
		}
		acc.linked = &linked
	}
	return *acc.linked
}

// strong: the drive is named by a WWN or a serial number, so that two hosts' keys of one drive are equal.
func (b *builder) strong(key string) bool {
	d := b.drives[key]
	if d == nil || len(d.conflicts) > 0 {
		return false
	}
	switch d.ref.GetStrength() {
	case v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_WWN, v1.DriveIdentityStrength_DRIVE_IDENTITY_STRENGTH_SERIAL:
		return true
	}
	return false
}

// driveMayBeIn: a drive whose bay is not proven may be in the shelf, unless every slot of the shelf holds another drive
// or the drive is concluded to be behind the RAID controller of another shelf (raid.go).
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
	return !b.complete(shelf) && (!b.strong(key) || !b.linked(shelf) && (d.behind == "" || d.behind == shelf))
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
				may = may || !h.qual[dev.drive] && b.partlySeen(h, dev.drive)
			case b.identify(dev.id) != "":
				key := b.identify(dev.id)
				may = may || h.qual[key] || b.partlySeen(h, key)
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

// partlySeen: a host that could not see every device may reach the drive, which another host presents: the drive
// has no bay, or its bay is in a shelf the host reaches.
func (b *builder) partlySeen(h *hostIndex, key string) bool {
	if !h.partial {
		return false
	}
	d := b.drives[key]
	return !d.placed() || h.shelves[b.slots[d.place[0]].shelf]
}

// useSlots says which OSDs use each drive, and which may: those of the slot and those of a pull.
func (b *builder) useSlots() {
	b.users, b.maybe = map[string][]SlotOSD{}, map[string][]int32{}
	type open struct {
		osd int32
		dev devRef
	}
	var opens []open
	for _, id := range slices.Sorted(maps.Keys(b.devs)) {
		for _, dev := range b.devs[id] {
			if dev.drive == "" {
				opens = append(opens, open{id, dev})
				continue
			}
			u := b.slotOSD(id, dev.role)
			if !slices.ContainsFunc(b.users[dev.drive], func(s SlotOSD) bool { return s.ID == u.ID && s.Role == u.Role }) {
				b.users[dev.drive] = append(b.users[dev.drive], u)
			}
		}
	}
	for key := range b.drives {
		for _, o := range opens {
			if b.mayBeOn(o.dev, key) && !slices.ContainsFunc(b.users[key], func(u SlotOSD) bool { return u.ID == o.osd }) {
				b.maybe[key] = appendOnce(b.maybe[key], o.osd)
			}
		}
	}
	for _, acc := range b.slots {
		if acc.drive == "" {
			continue
		}
		s := acc.slot
		s.OSDs = append(s.OSDs, b.users[acc.drive]...)
		maybe := b.maybe[acc.drive]
		switch {
		case len(s.OSDs) > 0:
			s.Use = UseOSD
		case len(maybe) > 0:
			s.Use = UseUnknown
			s.UseReason = "No OSD is known to use this drive, but nothing proves that " + osdList(maybe) + " " +
				pick(len(maybe) == 1, "does not: its devices are", "do not: their devices are") + " not all known (a host not read, or a device Ceph's id does not place)."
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

func ids(users []SlotOSD) []int32 {
	out := []int32{}
	for _, u := range users {
		out = appendOnce(out, u.ID)
	}
	return out
}

// pullOf says what pulling a drive does when the OSDs known are on it and those of maybe may be. complete: no other
// OSD is on it. When the verdict is worse than that of the known OSDs alone, it rests on OSDs not known to be on the
// drive: it names them in Assumed (those of maybe, else the OSDs with a device on no known drive, down ones first),
// and a last copy is only a maybe.
func (b *builder) pullOf(known, maybe []int32, complete bool) *analysis.Pull {
	if b.opts.Pull == nil {
		return nil
	}
	known = slices.Compact(slices.Sorted(slices.Values(known)))
	if complete && len(maybe) == 0 {
		p := b.opts.Pull(known, true)
		return &p
	}
	assumed := slices.Clone(maybe)
	if len(assumed) == 0 && !complete {
		assumed = b.openOSDs(known)
	}
	if len(assumed) == 0 {
		// No other OSD has a device that could be on the drive: the known ones are all of them.
		p := b.opts.Pull(known, true)
		p.OSDs, p.Partial = append([]int32{}, known...), true
		return &p
	}
	p := b.opts.Pull(slices.Concat(known, maybe), complete)
	p.OSDs, p.Partial = append([]int32{}, known...), true
	if alone := b.opts.Pull(known, true); verdictRank[p.Verdict] < verdictRank[alone.Verdict] {
		p.Assumed = assumed
		if p.Verdict == analysis.PullLastCopy {
			p.Verdict = analysis.PullMaybeLast
		}
		if len(maybe) > 0 {
			p.Reason = "If " + osdList(maybe) + " also " + pick(len(maybe) == 1, "uses", "use") + " this drive: " + lowerFirst(p.Reason)
		}
	}
	return &p
}

// lowerFirst lowers the first letter of a sentence that goes on after a colon; a word in capitals (PG, OSD) stays.
func lowerFirst(s string) string {
	if len(s) > 1 && 'A' <= s[0] && s[0] <= 'Z' && 'a' <= s[1] && s[1] <= 'z' {
		return string(s[0]+'a'-'A') + s[1:]
	}
	return s
}

// verdictRank orders pull verdicts, worst first.
var verdictRank = map[analysis.PullVerdict]int{analysis.PullLastCopy: 0, analysis.PullMaybeLast: 1, analysis.PullStopsIO: 2,
	analysis.PullMissing: 3, analysis.PullUnknown: 4, analysis.PullInUse: 5, analysis.PullElsewhere: 6}

// maxAssumed bounds the OSDs named in Assumed when no OSD of a drive can be named.
const maxAssumed = 20

// openOSDs are the OSDs, other than known, with a device on no known drive: they may be on a drive whose OSDs are
// not known. Down OSDs first, at most maxAssumed.
func (b *builder) openOSDs(known []int32) []int32 {
	var down, up []int32
	for _, id := range slices.Sorted(maps.Keys(b.devs)) {
		if slices.Contains(known, id) || !slices.ContainsFunc(b.devs[id], func(d devRef) bool { return d.drive == "" }) {
			continue
		}
		if x := b.osds[id]; x != nil && x.Exists && !x.Up {
			down = append(down, id)
		} else {
			up = append(up, id)
		}
	}
	all := slices.Concat(down, up)
	return all[:min(len(all), maxAssumed)]
}

// drivePull is the pull of a joined drive.
func (b *builder) drivePull(key string) *analysis.Pull {
	return b.pullOf(ids(b.users[key]), b.maybe[key], true)
}

// slotPull is the pull of the drive of a slot, for a slot with a drive or whose drive no host presents.
func (b *builder) slotPull(id string) *analysis.Pull {
	acc := b.slots[id]
	switch {
	case acc == nil:
		return nil
	case acc.drive != "":
		return b.drivePull(acc.drive)
	case acc.slot.State == SlotNoOSDevice:
		return b.pullOf(nil, nil, false)
	}
	return nil
}

// osdPull is the pull of the data drives of an OSD.
func (b *builder) osdPull(id int32) *analysis.Pull {
	known, maybe, complete := []int32{id}, []int32{}, true
	for _, dev := range b.devs[id] {
		if dev.role != RoleData {
			continue
		}
		if dev.drive == "" {
			complete = false
			continue
		}
		known = append(known, ids(b.users[dev.drive])...)
		maybe = append(maybe, b.maybe[dev.drive]...)
	}
	return b.pullOf(known, maybe, complete)
}

// look lists what a person may look at: first the entries whose pull may lose the last copy of data, then a failed
// DB or WAL drive of two or more OSDs, each data drive of an OSD that exists and is down, each slot whose drive no
// host presents (often the failed drive itself), and each data drive of an OSD that is out.
func (b *builder) look(shelves []Shelf) []Look {
	names := map[string]string{}
	for i := range shelves {
		names[shelves[i].ID] = shelves[i].Name
	}
	var lastCopy, dbDown, down, out, absent []Look
	cause := map[int32]string{} // OSD to the entry of its failed DB or WAL drive
	alone := map[int32]bool{}   // and that drive serves only this OSD: either of its drives may have failed
	for _, key := range slices.Sorted(maps.Keys(b.users)) {
		users := b.users[key]
		shared := 0
		allDown := true
		for _, u := range users {
			if u.Role != RoleData {
				shared++
			}
			x := b.osds[u.ID]
			allDown = allDown && x != nil && x.Exists && !x.Up
		}
		if shared < 1 || !allDown {
			continue
		}
		e := b.lookDrive(Look{ID: "db:" + b.drives[key].out, Why: LookDBDown, OSDs: users}, key, names)
		if shared == 1 {
			e.Reason = joinReasons(e.Reason, "The only OSD that keeps its DB or WAL on this drive is down: this drive or its data drive may have failed.")
		} else {
			e.Reason = joinReasons(e.Reason, "The OSDs that keep their DB or WAL on this drive are all down: it is likely the failed drive.")
		}
		for _, u := range users {
			cause[u.ID], alone[u.ID] = e.ID, shared == 1
		}
		dbDown = append(dbDown, e)
	}
	for _, id := range slices.Sorted(maps.Keys(b.placed)) {
		x := b.osds[id]
		if x != nil && x.Exists && x.Up && x.In && !b.placed[id].Known {
			// An OSD that runs but is not placed shows nowhere else; its disk may hold the last copy.
			if p := b.osdPull(id); lastRank(p) < 2 {
				o := b.placed[id]
				lastCopy = append(lastCopy, Look{ID: "last:osd." + strconv.Itoa(int(id)), Why: LookLastCopy, Host: o.Host,
					OSDs: []SlotOSD{b.slotOSD(id, RoleData)}, Reason: o.Reason, Pull: p})
			}
		}
		if x == nil || !x.Exists || x.Up && x.In {
			continue
		}
		why := LookDown
		if x.Up {
			why = LookOut
		}
		for _, e := range b.lookOSD(b.placed[id], why, names) {
			if why == LookOut {
				out = append(out, e)
				continue
			}
			switch e.Cause = cause[id]; {
			case e.Cause != "" && alone[id]:
				e.Reason = joinReasons(e.Reason, "Its DB or WAL drive may have failed instead of this data drive: look at both before pulling one.")
			case e.Cause != "":
				e.Reason = joinReasons(e.Reason, "Its DB or WAL is on a drive whose OSDs are all down: look at that drive first.")
			}
			for _, dev := range b.devs[id] {
				if dev.role != RoleData && dev.drive == "" {
					e.Reason = joinReasons(e.Reason, "Its "+strings.ToUpper(dev.role)+" device "+dev.name+
						" is on no drive that a host presents now: that drive may have failed instead of this data drive; look at it before pulling this one.")
				}
			}
			down = append(down, e)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(b.slots)) {
		acc := b.slots[id]
		if acc.slot.State != SlotNoOSDevice {
			continue
		}
		absent = append(absent, Look{ID: "slot:" + id, Why: LookNotPresented, OSDs: []SlotOSD{}, Shelf: acc.shelf, ShelfName: names[acc.shelf], Slot: id,
			SlotNumber: acc.number, SlotLabel: acc.label, Reason: acc.slot.Reason, Pull: b.slotPull(id)})
	}
	all := append([]Look{}, slices.Concat(lastCopy, dbDown, down, absent, out)...)
	slices.SortStableFunc(all, func(x, y Look) int { return cmp.Compare(lastRank(x.Pull), lastRank(y.Pull)) })
	return all
}

// joinReasons adds a sentence to a reason.
func joinReasons(reason, more string) string {
	if reason == "" {
		return more
	}
	return reason + " " + more
}

// lastRank puts the pulls to keep first: last copy, maybe the last copy, then I/O that stops; a verdict that only
// OSDs assumed on the drive give is not one of them.
func lastRank(p *analysis.Pull) int {
	if p == nil || len(p.Assumed) > 0 {
		return 3
	}
	switch p.Verdict {
	case analysis.PullLastCopy:
		return 0
	case analysis.PullMaybeLast:
		return 1
	case analysis.PullStopsIO:
		return 2
	}
	return 3
}

// lookDrive fills an entry with the place of a joined drive and its pull.
func (b *builder) lookDrive(e Look, key string, names map[string]string) Look {
	d := b.drives[key]
	e.Model = d.ref.GetModel()
	if b.opts.Sensitive {
		e.Serial = d.ref.GetSerial()
	}
	switch {
	case d.placed():
		s := b.slots[d.place[0]]
		e.Shelf, e.ShelfName, e.Slot, e.SlotNumber, e.SlotLabel = s.shelf, names[s.shelf], s.id, s.number, s.label
	case d.placeReason != "":
		e.Reason = d.placeReason
	default:
		e.Reason = "No slot names its drive: it is inside the server, or no enclosure says which slot holds it."
		if d.behind != "" {
			e.Shelf, e.ShelfName, e.Reason = d.behind, names[d.behind], b.behindReason(d.behind)
		}
	}
	e.Pull = b.drivePull(key)
	return e
}

// lookOSD is one entry for each data drive of a down or out OSD: its slot when the slot rule proves it, else why not.
func (b *builder) lookOSD(o *OSD, why string, names map[string]string) []Look {
	var entries []Look
	id := "osd." + strconv.Itoa(int(o.ID))
	for i, dev := range b.devs[o.ID] {
		if dev.role != RoleData {
			continue
		}
		e := Look{ID: why + ":" + id + ":" + strconv.Itoa(i), Why: why, Host: o.Host, OSDs: []SlotOSD{b.slotOSD(o.ID, RoleData)}}
		if dev.drive == "" {
			e.Reason = o.Reason
			e.Pull = b.pullOf([]int32{o.ID}, nil, false)
			entries = append(entries, e)
			continue
		}
		e.OSDs = b.users[dev.drive]
		entries = append(entries, b.lookDrive(e, dev.drive, names))
	}
	if len(entries) == 0 {
		entries = append(entries, Look{ID: why + ":" + id, Why: why, Host: o.Host, OSDs: []SlotOSD{b.slotOSD(o.ID, RoleData)}, Reason: cmp.Or(o.Reason,
			"Ceph names no data device for this OSD."), Pull: b.pullOf([]int32{o.ID}, nil, false)})
	}
	return entries
}
