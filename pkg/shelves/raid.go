package shelves

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// A RAID controller that presents its drives one by one (a passthrough) gives the kernel no slot for them, and the
// enclosure behind it may list none either. When the enclosure is the only one that the host reports on its
// controller, the drives behind that controller are counted as in it. That is concluded from the controller, not read
// from a slot, so the shelf says so and names no slot. It is a conclusion, not a proof: a drive in a bay that has no
// enclosure processor (rear or internal bays) or in an enclosure the broker did not report is counted too. A drive
// that is not provably behind that controller alone is left out, and the shelf then says it may be in it.

// behindSet are the drives concluded to be behind the controller of a shelf.
type behindSet struct {
	host   string
	driver string
	pci    string
	// keys are the qualified keys of the drives, by their device on the host.
	keys []string
}

// concludeControllers finds the shelves whose drives are concluded from the RAID controller, and marks those drives.
// A shelf qualifies when:
//   - it is one enclosure of one host, with no slot listed, and every processor of it is behind one RAID controller
//     whose PCI address the broker names;
//   - it is the only enclosure that the host reports (with a processor) on that controller;
//   - the host presents no logical volume of that driver: a volume is not tied to a controller, so a controller that
//     also holds volumes may hold drives that are not single;
//
// and a drive is a member when no slot names it, only this host presents it and every path of it is on that
// controller.
func (b *builder) concludeControllers() {
	for _, name := range slices.Sorted(maps.Keys(b.hosts)) {
		h := b.hosts[name]
		if slices.ContainsFunc(h.encs, func(e hostEnclosure) bool { return e.blind }) {
			continue
		}
		onPCI := map[string][]hostEnclosure{}
		for _, e := range h.encs {
			for pci := range e.pcis {
				onPCI[pci] = append(onPCI[pci], e)
			}
		}
		for _, pci := range slices.Sorted(maps.Keys(onPCI)) {
			encs := onPCI[pci]
			if pci == "" || len(encs) != 1 {
				continue
			}
			e := encs[0]
			if !e.raid || len(e.pcis) != 1 || len(e.drivers) != 1 {
				continue
			}
			driver := slices.Collect(maps.Keys(e.drivers))[0]
			acc := b.shelves[e.shelf]
			if acc.behind != nil || len(acc.slots) != 0 || len(acc.hosts) != 1 || h.volumes[driver] {
				continue
			}
			if set := b.behindDrives(h, pci, driver); len(set) > 0 {
				acc.behind = &behindSet{host: name, driver: driver, pci: pci, keys: set}
				for _, key := range set {
					b.drives[key].behind = e.shelf
				}
			}
		}
	}
}

// behindDrives are the drives that sit behind the controller of pci alone, by their device.
func (b *builder) behindDrives(h *hostIndex, pci, driver string) []string {
	type member struct{ key, device string }
	var members []member
	for _, drive := range h.drives {
		key := qualify(h.name, drive.GetDrive())
		d := b.drives[key]
		if d == nil || len(d.hosts) != 1 || len(d.conflicts) > 0 || len(b.byDrive[key]) > 0 || len(drive.GetPaths()) == 0 {
			continue
		}
		onlyHere := true
		devices := make([]string, 0, len(drive.GetPaths()))
		for _, p := range drive.GetPaths() {
			onlyHere = onlyHere && p.ControllerPci != nil && p.GetControllerPci() == pci && p.GetHostDriver() == driver
			devices = append(devices, p.GetBlockDevice())
		}
		if onlyHere {
			slices.Sort(devices)
			members = append(members, member{key, strings.Join(devices, ", ")})
		}
	}
	slices.SortFunc(members, func(x, y member) int { return cmp.Or(cmp.Compare(x.device, y.device), cmp.Compare(x.key, y.key)) })
	keys := make([]string, len(members))
	for i, m := range members {
		keys[i] = m.key
	}
	return keys
}

// behindReason says why a drive behind a controller has no slot.
func (b *builder) behindReason(shelf string) string {
	return "It sits behind the same RAID controller as " + b.shelfName(b.shelves[shelf]) + ". The RAID driver gives no slot, so its slot is not known."
}

// controllerOut is what a shelf says of the drives concluded from its controller, or nil.
func (b *builder) controllerOut(acc *shelfAcc) *Controller {
	set := acc.behind
	if set == nil {
		return nil
	}
	c := &Controller{Host: set.host, Driver: set.driver, DriveCount: len(set.keys), Drives: make([]BehindDrive, 0, len(set.keys)),
		Note: "The hosts list no slot of this enclosure. Its drives are concluded from the RAID controller (" + set.driver + ") of " + set.host +
			": it is the only enclosure that the host reports on that controller, and the drives listed here sit behind it, " +
			"also those in bays without an enclosure processor (rear or internal bays). " +
			"The RAID driver gives no slot, so no slot is known for them: a target number of the controller is a device id, not a slot."}
	for _, key := range set.keys {
		d := b.drives[key]
		x := BehindDrive{Drive: d.out, OSDs: b.users[key], key: key}
		if x.OSDs == nil {
			x.OSDs = []SlotOSD{}
		}
		devices := []string{}
		for _, p := range d.paths {
			if p.Host == set.host {
				devices = appendOnce(devices, p.Device)
			}
		}
		x.Device = strings.Join(devices, ", ")
		switch maybe := b.maybe[key]; {
		case len(x.OSDs) > 0:
			x.Use = UseOSD
		case len(maybe) > 0:
			x.Use = UseUnknown
			x.UseReason = "No OSD is known to use this drive, but nothing proves that " + osdList(maybe) + " " +
				pick(len(maybe) == 1, "does not: its devices are", "do not: their devices are") + " not all known (a host not read, or a device Ceph's id does not place)."
		default:
			x.Use = UseNone
		}
		c.Drives = append(c.Drives, x)
	}
	return c
}

// behindPulls gives the drives of a shelf's controller what pulling them does, like slots in withPulls.
func (r *Report) behindPulls(c *Controller) *Controller {
	if c == nil || r.drivePull == nil {
		return c
	}
	out := *c
	out.Drives = slices.Clone(c.Drives)
	for i := range out.Drives {
		out.Drives[i].Pull = r.drivePull(out.Drives[i].key)
	}
	return &out
}
