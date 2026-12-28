package analysis

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// Monitor options that decide whether a down OSD is marked out, with their defaults.
var markOutDefaults = map[string]string{
	"mon_osd_down_out_interval":      "600",
	"mon_osd_down_out_subtree_limit": "rack",
	"mon_osd_min_in_ratio":           "0.75",
}

// monOption is the stored text of a monitor option for mon or global (mon wins); set is false when none is stored.
// unknown says why the stored configuration cannot tell.
func monOption(snap *cluster.Snapshot, name string) (text string, set bool, unknown string) {
	switch part := snap.Part(cluster.PartConfig); {
	case !part.HasData():
		return "", false, "the stored configuration was not read (" + string(part.State) + ")"
	case !snap.Sensitive:
		return "", false, "the values of the stored configuration are not shown for this connection"
	}
	rank := 0
	for _, c := range snap.Config {
		if c.Name != name || c.Mask != "" || c.ValueHidden {
			continue
		}
		if r := map[string]int{"global": 1, "mon": 2}[c.Section]; r > rank {
			text, rank = c.Value, r
		}
	}
	return text, rank > 0, ""
}

// downOutInterval is how long after an OSD goes down Ceph marks it out: mon_osd_down_out_interval, or its default when
// the stored configuration does not tell or holds no number of seconds.
func downOutInterval(snap *cluster.Snapshot) time.Duration {
	if text, set, _ := monOption(snap, "mon_osd_down_out_interval"); set {
		if v, ok := siInt(text); ok && v >= 0 && v <= math.MaxInt64/int64(time.Second) {
			return time.Duration(v) * time.Second
		}
	}
	v, _ := siInt(markOutDefaults["mon_osd_down_out_interval"])
	return time.Duration(v) * time.Second
}

// siInt parses an integer option as Ceph's strict_si_cast does: digits with
// an optional sign and an optional unit prefix K, M, G, T, P or E (powers of
// 1000).
func siInt(text string) (int64, bool) {
	scale := int64(1)
	if n := len(text); n > 0 {
		if i := strings.IndexByte("KMGTPE", text[n-1]); i >= 0 {
			for range i + 1 {
				scale *= 1000
			}
			text = text[:n-1]
		}
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil || (v != 0 && (v*scale)/scale != v) {
		return 0, false
	}
	return v * scale, true
}

// markOut tells which OSDs of gone Ceph marks out by itself. It follows OSDMonitor::tick and can_mark_out: nothing with
// the noout flag or mon_osd_down_out_interval 0; else the OSDs that are down and in are taken in turn, those that are
// down already first (their interval ends first), then the lost ones by id. One without noout of its own is marked out
// while at least mon_osd_min_in_ratio of the OSDs are in, unless every OSD of its containing subtree of type
// mon_osd_down_out_subtree_limit or larger is down.
func markOut(snap *cluster.Snapshot, gone map[int32]bool) MarkOut {
	out := MarkOut{Reasons: []string{}, Assumed: []string{}}
	// opt returns the value of an option that parse accepts, or the default, which is then listed in Assumed.
	opt := func(name string, parse func(string) bool) string {
		def := markOutDefaults[name]
		text, set, unknown := monOption(snap, name)
		switch {
		case unknown != "":
			out.Assumed = append(out.Assumed, name+" = "+def+" (the default: "+unknown+")")
		case !set:
		case parse(text):
			return text
		default:
			out.Assumed = append(out.Assumed, fmt.Sprintf("%s = %s (the default: the stored value %q cannot be read)", name, def, text))
		}
		return def
	}
	interval, _ := siInt(opt("mon_osd_down_out_interval", func(v string) bool { _, ok := siInt(v); return ok }))
	limit := opt("mon_osd_down_out_subtree_limit", func(string) bool { return true })
	finite := func(v string) bool {
		f, err := strconv.ParseFloat(v, 64)
		return err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	}
	ratio, _ := strconv.ParseFloat(opt("mon_osd_min_in_ratio", finite), 64)

	exists, in := 0, 0
	var earlier, lost []cluster.OSD
	for _, o := range snap.OSDs {
		if !o.Exists {
			continue
		}
		exists++
		if !o.In {
			continue
		}
		in++
		switch {
		case gone[o.ID]:
			lost = append(lost, o)
		case !o.Up:
			earlier = append(earlier, o)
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
	var noout, stayed, before []string
	downSubtrees := map[string]bool{}
	for _, o := range append(earlier, lost...) {
		mine := gone[o.ID]
		switch {
		case o.NoOut:
			if mine {
				noout = append(noout, o.Name)
			}
		case float64(float32(in)/float32(exists)) < ratio:
			if mine {
				stayed = append(stayed, o.Name)
			}
		default:
			if b := tree.downSubtree(o.ID); b != "" {
				if mine {
					downSubtrees[b] = true
				}
				continue
			}
			in--
			if mine {
				out.Automatic++
			} else {
				before = append(before, o.Name)
			}
		}
	}
	if len(noout) > 0 {
		out.Reasons = append(out.Reasons, listed(noout)+" (noout set on the OSD, its device class or a CRUSH bucket above it): Ceph does not mark them out")
	}
	if len(downSubtrees) > 0 {
		names := slices.Sorted(maps.Keys(downSubtrees))
		out.Reasons = append(out.Reasons, fmt.Sprintf("every OSD of %s is down, and Ceph does not mark out the OSDs of a down %s or larger (mon_osd_down_out_subtree_limit = %s)",
			listed(names), limit, limit))
	}
	if len(stayed) > 0 {
		verb := "stay"
		if len(stayed) == 1 {
			verb = "stays"
		}
		why := fmt.Sprintf("Ceph stops marking OSDs out when fewer than %s %% of the OSDs are in (mon_osd_min_in_ratio = %s): %s %s in",
			strconv.FormatFloat(ratio*100, 'f', -1, 64), strconv.FormatFloat(ratio, 'f', -1, 64), listed(stayed), verb)
		if len(before) > 0 {
			why += "; " + listed(before) + " (down already) are marked out first"
		}
		out.Reasons = append(out.Reasons, why)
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
