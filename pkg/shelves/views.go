package shelves

import (
	"slices"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
)

// Views of a report, each small enough for the answer of an action: an overview without slots and devices, one shelf
// with its slots, or one OSD with its slots. All of them come from one report, so they agree.
const (
	ViewAll      = "all"
	ViewOverview = "overview"
	ViewShelf    = "shelf"
	ViewOSD      = "osd"
)

func (r *Report) cut(view string) *Report {
	v := *r
	v.View = view
	v.Drives = []Drive{}
	v.OSDs = []OSD{}
	v.MoreOSDs = 0
	v.Look = []Look{}
	v.MoreLook = 0
	return &v
}

// Overview is every host and shelf without slots, the OSDs not placed without their devices and the places worth a
// look, each list cut at maxListed.
func (r *Report) Overview() *Report {
	v := r.cut(ViewOverview)
	v.Shelves = make([]Shelf, len(r.Shelves))
	for i, s := range r.Shelves {
		s.Slots = nil
		if s.Controller != nil {
			c := *s.Controller
			c.Drives = nil
			s.Controller = &c
		}
		v.Shelves[i] = s
	}
	for _, o := range r.OSDs {
		if o.Known {
			continue
		}
		if len(v.OSDs) == maxListed {
			v.MoreOSDs++
			continue
		}
		o.Devices = nil
		v.OSDs = append(v.OSDs, o)
	}
	v.Look = r.Look[:min(len(r.Look), maxListed)]
	v.MoreLook = len(r.Look) - len(v.Look)
	return v
}

// ShelfView is one shelf with its slots, its hosts, the drives of its slots, the OSDs with a device in it (with their
// devices) and those that may have one (without, cut at maxListed), its CRUSH buckets and the actions about it.
func (r *Report) ShelfView(id string) (*Report, bool) {
	i := slices.IndexFunc(r.Shelves, func(s Shelf) bool { return s.ID == id })
	if i < 0 {
		return nil, false
	}
	shelf := r.withPulls(r.Shelves[i])
	v := r.cut(ViewShelf)
	v.Shelves = []Shelf{shelf}
	v.Hosts = filter(r.Hosts, func(h Host) bool { return slices.Contains(shelf.Hosts, h.Name) })
	refs := map[string]bool{}
	for _, s := range shelf.Slots {
		refs[s.Drive] = true
	}
	if shelf.Controller != nil {
		for _, d := range shelf.Controller.Drives {
			refs[d.Drive] = true
		}
	}
	for _, o := range r.OSDs {
		maybe := slices.Contains(shelf.Unplaced, o.ID) || slices.Contains(r.Anywhere, o.ID)
		switch {
		case slices.Contains(shelf.OSDs, o.ID):
			for _, d := range o.Devices {
				refs[d.Drive] = true
			}
			v.OSDs = append(v.OSDs, o)
		case maybe && len(v.OSDs) < len(shelf.OSDs)+maxListed:
			o.Devices = nil
			v.OSDs = append(v.OSDs, o)
		case maybe:
			v.MoreOSDs++
		}
	}
	v.Drives = filter(r.Drives, func(d Drive) bool { return refs[d.Ref] })
	v.Crush = filter(r.Crush, func(c Bucket) bool { return c.Shelf == id })
	v.Actions = filter(r.Actions, func(a analysis.Action) bool { return slices.Contains(r.actionOSDs[a.ID].shelves, id) })
	v.Look = filter(r.Look, func(l Look) bool { return l.Shelf == id })
	return v, true
}

// OSDView is one OSD with its devices, the slots of its shelves that it uses, their drives, its host and the actions
// about it.
func (r *Report) OSDView(id int32) (*Report, bool) {
	i := slices.IndexFunc(r.OSDs, func(o OSD) bool { return o.ID == id })
	if i < 0 {
		return nil, false
	}
	o := r.OSDs[i]
	if r.osdPull != nil {
		o.Pull = r.osdPull(id)
	}
	v := r.cut(ViewOSD)
	v.OSDs = []OSD{o}
	v.Hosts = filter(r.Hosts, func(h Host) bool { return h.Name == o.Host })
	refs := map[string]bool{}
	for _, d := range o.Devices {
		refs[d.Drive] = true
	}
	v.Shelves = []Shelf{}
	for _, shelf := range r.Shelves {
		if !slices.Contains(o.Shelves, shelf.ID) {
			continue
		}
		shelf.Slots = filter(shelf.Slots, func(s Slot) bool {
			return slices.ContainsFunc(s.OSDs, func(u SlotOSD) bool { return u.ID == id })
		})
		if c := shelf.Controller; c != nil {
			own := *c
			own.Drives = filter(c.Drives, func(d BehindDrive) bool {
				return slices.ContainsFunc(d.OSDs, func(u SlotOSD) bool { return u.ID == id })
			})
			for _, d := range own.Drives {
				refs[d.Drive] = true
			}
			shelf.Controller = &own
		}
		v.Shelves = append(v.Shelves, r.withPulls(shelf))
	}
	v.Drives = filter(r.Drives, func(d Drive) bool { return refs[d.Ref] })
	v.Crush = []Bucket{}
	v.Actions = filter(r.Actions, func(a analysis.Action) bool { return slices.Contains(r.actionOSDs[a.ID].osds, id) })
	v.Look = filter(r.Look, func(l Look) bool { return slices.ContainsFunc(l.OSDs, func(u SlotOSD) bool { return u.ID == id }) })
	return v, true
}

func filter[T any](list []T, keep func(T) bool) []T {
	out := []T{}
	for _, x := range list {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

// withPulls gives the slots of a shelf what pulling their drive does.
func (r *Report) withPulls(s Shelf) Shelf {
	s.Controller = r.behindPulls(s.Controller)
	if r.slotPull == nil {
		return s
	}
	s.Slots = slices.Clone(s.Slots)
	for i := range s.Slots {
		s.Slots[i].Pull = r.slotPull(s.Slots[i].ID)
	}
	return s
}
