package analysis

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// Monitor options that decide whether a down OSD is marked out, with their defaults.
var markOutDefaults = map[string]string{
	"mon_osd_down_out_interval":      "600",
	"mon_osd_down_out_subtree_limit": "rack",
	"mon_osd_min_in_ratio":           "0.75",
}

// monOption is the value of a monitor option: the stored value for mon or global (mon wins), or the default. assumed
// says why the default is taken without knowing that it applies.
func monOption(snap *cluster.Snapshot, name string) (value, assumed string) {
	value = markOutDefaults[name]
	switch part := snap.Part(cluster.PartConfig); {
	case !part.HasData():
		return value, "the stored configuration was not read (" + string(part.State) + ")"
	case !snap.Sensitive:
		return value, "the values of the stored configuration are not shown for this connection"
	}
	rank := 0
	for _, c := range snap.Config {
		if c.Name != name || c.Mask != "" || c.ValueHidden {
			continue
		}
		r := map[string]int{"global": 1, "mon": 2}[c.Section]
		if r > rank {
			value, rank = c.Value, r
		}
	}
	return value, ""
}

// markOut tells which OSDs of gone Ceph marks out by itself. It follows OSDMonitor::tick and can_mark_out: nothing with
// the noout flag or mon_osd_down_out_interval 0; else in order of id, an OSD that is in and has no noout of its own
// is marked out while at least mon_osd_min_in_ratio of the OSDs are in, unless every OSD of its containing subtree of
// type mon_osd_down_out_subtree_limit or larger is down. OSDs that are down now and not in gone are left out.
func markOut(snap *cluster.Snapshot, gone map[int32]bool) MarkOut {
	out := MarkOut{Reasons: []string{}, Assumed: []string{}}
	opt := func(name string) string {
		v, why := monOption(snap, name)
		if why != "" {
			out.Assumed = append(out.Assumed, name+" = "+v+" (the default: "+why+")")
		}
		return v
	}
	interval, _ := strconv.ParseFloat(opt("mon_osd_down_out_interval"), 64)
	limit := opt("mon_osd_down_out_subtree_limit")
	ratio, _ := strconv.ParseFloat(opt("mon_osd_min_in_ratio"), 64)

	exists, in := 0, 0
	var lost []cluster.OSD
	for _, o := range snap.OSDs {
		if !o.Exists {
			continue
		}
		exists++
		if o.In {
			in++
			if gone[o.ID] {
				lost = append(lost, o)
			}
		}
	}
	out.In = len(lost)
	if len(lost) == 0 {
		return out
	}
	switch {
	case slices.Contains(snap.Flags, "noout"):
		out.Reasons = append(out.Reasons, "the noout flag is set: Ceph marks no OSD out")
		return out
	case interval <= 0:
		out.Reasons = append(out.Reasons, "mon_osd_down_out_interval is 0: Ceph never marks a down OSD out")
		return out
	}
	tree := newDownTree(snap, gone, limit)
	var noout, stayed []string
	downSubtrees := map[string]bool{}
	for _, o := range lost {
		switch {
		case o.NoOut:
			noout = append(noout, o.Name)
		case float64(float32(in)/float32(exists)) < ratio:
			stayed = append(stayed, o.Name)
		default:
			if b := tree.downSubtree(o.ID); b != "" {
				downSubtrees[b] = true
				continue
			}
			in--
			out.Automatic++
		}
	}
	if len(noout) > 0 {
		out.Reasons = append(out.Reasons, listed(noout)+" (noout set on the OSD, its device class or a CRUSH bucket above it): Ceph does not mark them out")
	}
	if len(downSubtrees) > 0 {
		names := slices.Sorted(func(yield func(string) bool) {
			for b := range downSubtrees {
				if !yield(b) {
					return
				}
			}
		})
		out.Reasons = append(out.Reasons, fmt.Sprintf("every OSD of %s is down, and Ceph does not mark out the OSDs of a down %s or larger (mon_osd_down_out_subtree_limit = %s)",
			listed(names), limit, limit))
	}
	if len(stayed) > 0 {
		verb := "stay"
		if len(stayed) == 1 {
			verb = "stays"
		}
		out.Reasons = append(out.Reasons, fmt.Sprintf("Ceph stops marking OSDs out when fewer than %s %% of the OSDs are in (mon_osd_min_in_ratio = %s): %s %s in",
			strconv.FormatFloat(ratio*100, 'f', -1, 64), strconv.FormatFloat(ratio, 'f', -1, 64), listed(stayed), verb))
	}
	return out
}

// listed names at most MaxExamples items and counts the rest.
func listed(names []string) string {
	if len(names) <= MaxExamples {
		return strings.Join(names, ", ")
	}
	return strings.Join(names[:MaxExamples], ", ") + fmt.Sprintf(" and %d more", len(names)-MaxExamples)
}

// downTree answers OSDMap::containing_subtree_is_down for the OSDs after the loss.
type downTree struct {
	limit   int32 // type id; 0 or less: the check is off, as in Ceph
	typeOf  map[int32]int32
	nameOf  map[int32]string
	parent  map[int32]int32
	kids    map[int32][]int32
	up      map[int32]bool
	cache   map[int32]bool
	visited map[int32]bool
}

func newDownTree(snap *cluster.Snapshot, gone map[int32]bool, limit string) *downTree {
	t := &downTree{limit: -1, typeOf: map[int32]int32{}, nameOf: map[int32]string{}, parent: map[int32]int32{},
		kids: map[int32][]int32{}, up: map[int32]bool{}, cache: map[int32]bool{}, visited: map[int32]bool{}}
	types := map[string]int32{}
	for _, ty := range snap.CrushTypes {
		types[ty.Name] = ty.ID
	}
	if id, ok := types[limit]; ok {
		t.limit = id
	}
	// The snapshot keeps the buckets in index order (-1, -2, ...); Ceph takes the first bucket that holds an item.
	for _, b := range snap.CrushBuckets {
		t.typeOf[b.ID], t.nameOf[b.ID], t.kids[b.ID] = types[b.Type], b.Name, b.Children
		for _, c := range b.Children {
			if _, ok := t.parent[c]; !ok {
				t.parent[c] = b.ID
			}
		}
	}
	for _, o := range snap.OSDs {
		t.up[o.ID] = o.Exists && o.Up && !gone[o.ID]
	}
	return t
}

// down: an OSD that is not up (or does not exist), or a bucket whose items are all down.
func (t *downTree) down(id int32) bool {
	if id >= 0 {
		return !t.up[id]
	}
	if d, ok := t.cache[id]; ok {
		return d
	}
	if t.visited[id] { // a loop in a hostile map: not down
		return false
	}
	t.visited[id] = true
	d := true
	for _, c := range t.kids[id] {
		if !t.down(c) {
			d = false
			break
		}
	}
	t.cache[id] = d
	return d
}

// downSubtree returns the name of the bucket of type limit or larger, reached through down subtrees from the OSD,
// or "" when there is none and Ceph marks it out.
func (t *downTree) downSubtree(osd int32) string {
	if t.limit <= 0 {
		return ""
	}
	seen := map[int32]bool{}
	for id := osd; !seen[id]; {
		seen[id] = true
		if !t.down(id) {
			return ""
		}
		if id < 0 && t.typeOf[id] >= t.limit {
			return t.nameOf[id]
		}
		p, ok := t.parent[id]
		if !ok {
			return ""
		}
		id = p
	}
	return ""
}
