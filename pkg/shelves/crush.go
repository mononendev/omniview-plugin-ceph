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

// compareCrush matches each CRUSH bucket of a shelf type to the physical shelf that holds the data of most of all its
// OSDs, placed or not, and names the placed OSDs whose data is in another shelf than its bucket's: one action for each
// bucket and shelf they are in.
func (b *builder) compareCrush(shelves []Shelf) ([]Bucket, []analysis.Action, map[string]actionScope) {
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
	scopes := map[string]actionScope{}
	matched := map[string][]string{} // physical shelf to the buckets that match it
	type tally struct {
		count  map[string]int
		placed int
	}
	tallies := map[string]tally{}
	for i := range b.in.Buckets {
		c := &b.in.Buckets[i]
		if !slices.Contains(ShelfTypes(), c.Type) {
			continue
		}
		bucket := Bucket{Name: c.Name, Type: c.Type, OSDs: osdsBelow(c, byID)}
		t := tally{count: map[string]int{}}
		for _, id := range bucket.OSDs {
			if shelf := b.dataShelf(id); shelf != "" {
				t.placed++
				t.count[shelf]++
			}
		}
		tallies[c.Name] = t
		total := len(bucket.OSDs)
		switch best := mostOf(t.count); {
		case total == 0:
			bucket.Reason = "It has no OSD."
		case t.placed == 0:
			bucket.Reason = "None of its " + strconv.Itoa(total) + " OSDs has a known shelf."
		case t.count[best]*2 <= total:
			parts := make([]string, 0, len(t.count))
			for _, s := range slices.Sorted(maps.Keys(t.count)) {
				parts = append(parts, names[s]+" "+strconv.Itoa(t.count[s]))
			}
			bucket.Reason = "No shelf holds most of its " + strconv.Itoa(total) + " OSDs: " + strings.Join(parts, ", ")
			if t.placed < total {
				bucket.Reason += "; " + strconv.Itoa(total-t.placed) + " have no known shelf"
			}
			bucket.Reason += "."
		default:
			bucket.Shelf = best
			matched[best] = append(matched[best], c.Name)
		}
		buckets = append(buckets, bucket)
	}
	slices.SortFunc(buckets, func(x, y Bucket) int { return cmp.Compare(x.Name, y.Name) })
	for _, bucket := range buckets {
		if bucket.Shelf == "" {
			continue
		}
		t := tallies[bucket.Name]
		total, in := len(bucket.OSDs), t.count[bucket.Shelf]
		elsewhere := map[string][]int32{}
		for _, id := range bucket.OSDs {
			if shelf := b.dataShelf(id); shelf != "" && shelf != bucket.Shelf {
				elsewhere[shelf] = append(elsewhere[shelf], id)
			}
		}
		most := "Most OSDs of " + bucket.Name + " are in " + names[bucket.Shelf] + ": " + strconv.Itoa(in) + " of " + strconv.Itoa(total) +
			"; " + strconv.Itoa(t.placed-in) + " " + plural(t.placed-in, "is", "are") + " in other shelves"
		if t.placed < total {
			most += ", " + strconv.Itoa(total-t.placed) + " have no known shelf"
		}
		most += "."
		for _, shelf := range slices.Sorted(maps.Keys(elsewhere)) {
			osds := elsewhere[shelf]
			a := analysis.Action{
				ID: "CRUSH_SHELF_MISMATCH:" + bucket.Name + ":" + shelf, Severity: "warning",
				Evidence: []string{most}, Commands: []string{}, Subjects: []string{},
			}
			if len(osds) == 1 {
				osd := "osd." + strconv.Itoa(int(osds[0]))
				a.Title = osd + " is in another shelf than CRUSH says"
				a.Reason = "CRUSH says shelf " + bucket.Name + " for " + osd + ", the disk is in shelf " + names[shelf] + "."
			} else {
				a.Title = strconv.Itoa(len(osds)) + " OSDs are in another shelf than CRUSH says"
				a.Reason = "CRUSH says shelf " + bucket.Name + " for " + osdList(osds) + ", their disks are in shelf " + names[shelf] + "."
			}
			a.Reason += " A rule that spreads copies over shelves then puts copies in one shelf without knowing it."
			if others := matched[shelf]; len(others) > 0 {
				a.Evidence = append(a.Evidence, "The CRUSH bucket of "+names[shelf]+" is "+and(others)+".")
			}
			for _, id := range osds {
				if len(a.Subjects) == analysis.MaxExamples {
					a.Truncated = true
					break
				}
				a.Subjects = append(a.Subjects, "osd."+strconv.Itoa(int(id)))
				if len(a.Evidence) < analysis.MaxExamples {
					a.Evidence = append(a.Evidence, b.dataWords(id, names)...)
				}
			}
			if len(a.Evidence) > analysis.MaxExamples {
				a.Evidence, a.Truncated = a.Evidence[:analysis.MaxExamples], true
			}
			actions = append(actions, a)
			scopes[a.ID] = actionScope{osds: osds, shelves: []string{bucket.Shelf, shelf}}
		}
	}
	return buckets, actions, scopes
}

// dataWords say where the data of a placed OSD is.
func (b *builder) dataWords(id int32, names map[string]string) []string {
	var out []string
	o := b.placed[id]
	for _, d := range o.Devices {
		if d.Role == RoleData && d.Slot != "" {
			out = append(out, "The data of osd."+strconv.Itoa(int(id))+" is on "+d.Name+" of "+o.Host+", slot "+b.slots[d.Slot].key+" of "+names[d.Shelf]+".")
		}
	}
	return out
}

// dataShelf is the one shelf that holds the data of a placed OSD in a slot, or "".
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
		// A drive concluded to be behind a RAID controller has a shelf but no slot: that is no place for CRUSH to differ from.
		if d.Slot == "" || d.Shelf == "" || shelf != "" && d.Shelf != shelf {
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
