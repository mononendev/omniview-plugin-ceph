package shelves

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// compareCrush matches each CRUSH bucket of a shelf type to the physical shelf that holds the data of most of its
// placed OSDs, and names each placed OSD whose data is in another shelf than its bucket's.
func (b *builder) compareCrush(shelves []Shelf) ([]Bucket, []analysis.Action) {
	byID := map[int32]*cluster.CrushBucket{}
	for i := range b.in.Buckets {
		byID[b.in.Buckets[i].ID] = &b.in.Buckets[i]
	}
	names := map[string]string{}
	for i := range shelves {
		names[shelves[i].ID] = shelves[i].Name
	}
	buckets := []Bucket{}
	actions := []analysis.Action{}
	matched := map[string][]string{} // physical shelf to the buckets that match it
	type member struct {
		bucket string
		osd    int32
		shelf  string
	}
	var members []member
	for i := range b.in.Buckets {
		c := &b.in.Buckets[i]
		if !slices.Contains(ShelfTypes(), c.Type) {
			continue
		}
		bucket := Bucket{Name: c.Name, Type: c.Type, OSDs: osdsBelow(c, byID)}
		count := map[string]int{}
		placed := 0
		for _, id := range bucket.OSDs {
			shelf := b.dataShelf(id)
			if shelf == "" {
				continue
			}
			placed++
			count[shelf]++
			members = append(members, member{bucket: c.Name, osd: id, shelf: shelf})
		}
		switch best := mostOf(count); {
		case placed == 0:
			bucket.Reason = "None of its OSDs has a known shelf."
		case count[best]*2 <= placed:
			parts := make([]string, 0, len(count))
			for _, s := range slices.Sorted(maps.Keys(count)) {
				parts = append(parts, names[s]+" ("+strconv.Itoa(count[s])+")")
			}
			bucket.Reason = "Its OSDs are in several shelves, none with most of them: " + strings.Join(parts, ", ") + "."
		default:
			bucket.Shelf = best
			matched[best] = append(matched[best], c.Name)
		}
		buckets = append(buckets, bucket)
	}
	shelfOf := map[string]string{}
	for i := range buckets {
		shelfOf[buckets[i].Name] = buckets[i].Shelf
	}
	for _, m := range members {
		want := shelfOf[m.bucket]
		if want == "" || m.shelf == want {
			continue
		}
		osd := "osd." + strconv.Itoa(int(m.osd))
		a := analysis.Action{
			ID: "CRUSH_SHELF_MISMATCH:" + osd, Severity: "warning",
			Title:    osd + " is in another shelf than CRUSH says",
			Reason:   "CRUSH says shelf " + m.bucket + ", the disk is in shelf " + names[m.shelf] + ". A rule that spreads copies over shelves then puts copies in one shelf without knowing it.",
			Evidence: []string{},
			Commands: []string{},
			Subjects: []string{osd},
		}
		if others := matched[m.shelf]; len(others) > 0 {
			a.Evidence = append(a.Evidence, "The CRUSH bucket of "+names[m.shelf]+" is "+strings.Join(others, " and ")+".")
		}
		for _, d := range b.placed[m.osd].Devices {
			if d.Role == RoleData && d.Slot != "" {
				a.Evidence = append(a.Evidence, "The data of "+osd+" is on "+d.Name+" of "+b.placed[m.osd].Host+", slot "+b.slots[d.Slot].key+" of "+names[d.Shelf]+".")
			}
		}
		a.Evidence = append(a.Evidence, "Most OSDs of "+m.bucket+" are in "+names[shelfOf[m.bucket]]+".")
		actions = append(actions, a)
	}
	slices.SortFunc(buckets, func(x, y Bucket) int { return cmp.Compare(x.Name, y.Name) })
	return buckets, actions
}

// dataShelf is the one shelf that holds the data of a placed OSD, or "".
func (b *builder) dataShelf(id int32) string {
	o := b.placed[id]
	if o == nil || !o.Known {
		return ""
	}
	shelf := ""
	for _, d := range o.Devices {
		if d.Role != RoleData {
			continue
		}
		if d.Shelf == "" || shelf != "" && d.Shelf != shelf {
			return ""
		}
		shelf = d.Shelf
	}
	return shelf
}

// mostOf is the key with the highest count, the first by name on a tie.
func mostOf(count map[string]int) string {
	best := ""
	for _, k := range slices.Sorted(maps.Keys(count)) {
		if best == "" || count[k] > count[best] {
			best = k
		}
	}
	return best
}

// osdsBelow are the OSDs below c, sorted.
func osdsBelow(c *cluster.CrushBucket, byID map[int32]*cluster.CrushBucket) []int32 {
	out := []int32{}
	seen := map[int32]bool{}
	var walk func(*cluster.CrushBucket)
	walk = func(c *cluster.CrushBucket) {
		if seen[c.ID] {
			return
		}
		seen[c.ID] = true
		for _, child := range c.Children {
			if child >= 0 {
				out = append(out, child)
			} else if sub := byID[child]; sub != nil {
				walk(sub)
			}
		}
	}
	walk(c)
	slices.Sort(out)
	return slices.Compact(out)
}
