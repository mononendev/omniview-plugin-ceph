package cephgate

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// The limits on the effect of a write. They are computed here, from the view read right before the write.
const (
	// MaxProtectionsOff is how many of the four flags that hold data back (noout, norebalance, nobackfill, norecover)
	// may be set at once. Two covers a planned restart (noout with norebalance); a third leaves a cluster that neither
	// moves nor rebuilds data. noscrub and nodeep-scrub do not count: stopping scrubs for a while loses no copy.
	MaxProtectionsOff = 2
	// Settle is how long after the last OSD went in or out a new out waits: the managers report the placement groups a
	// few seconds after the monitors change the map, and a clean count from before the last out proves nothing.
	Settle = 60 * time.Second
	// MinInFloor is the smallest share of the OSDs that stays in, whatever mon_osd_min_in_ratio says.
	MinInFloor = 0.75
)

// protections are the flags that hold data back.
var protections = []string{"noout", "norebalance", "nobackfill", "norecover"}

// judge says why w may not be made on the cluster v, or nil.
func judge(v *view, w Write) error {
	switch w.verb {
	case VerbSet:
		return judgeSet(v, w.flag)
	case VerbUnset:
		// Clearing a flag gives a protection back; clearing noout lets Ceph mark out every OSD that is down and in, which
		// is an out the gate must judge.
		if w.flag == cephcmd.FlagNoOut {
			return judgeNoOutRelease(v)
		}
		return nil
	case VerbIn:
		return judgeExist(v, w.ids)
	case VerbOut:
		return judgeOut(v, w.ids)
	case VerbRmUpmap, VerbRmUpmapItems, VerbRmUpmapPrimary:
		return judgeUpmap(v, w)
	}
	return refuse("This is not a change the plugin makes.")
}

// judgeNoOutRelease refuses to clear noout when Ceph would then mark out more OSDs than one out may take.
func judgeNoOutRelease(v *view) error {
	var downIn []int32
	for id, o := range v.osds {
		if !o.up && o.in && !o.destroyed {
			downIn = append(downIn, id)
		}
	}
	slices.Sort(downIn)
	if ClearRefused(cephcmd.FlagNoOut, len(downIn)) {
		return refuse(fmt.Sprintf("%d OSDs are down and in (%s): with noout cleared Ceph marks them all out, more than the %d one out may take. Bring OSDs up, or mark them out in steps, first.",
			len(downIn), firstNames(downIn), cephcmd.MaxChangeOSDs))
	}
	return nil
}

func judgeSet(v *view, f cephcmd.Flag) error {
	if err := overLimit(v); err != nil {
		return err
	}
	after := slices.Clone(v.flags)
	if !slices.Contains(after, string(f)) {
		after = append(after, string(f))
	}
	var off []string
	for _, p := range protections {
		if slices.Contains(after, p) {
			off = append(off, p)
		}
	}
	if len(off) > MaxProtectionsOff {
		return refuse(fmt.Sprintf("It would set %s at once: at most %d of noout, norebalance, nobackfill and norecover may be set together. Clear one first.",
			strings.Join(off, ", "), MaxProtectionsOff))
	}
	if slices.Contains(after, "noout") && (slices.Contains(after, "norecover") || slices.Contains(after, "nobackfill")) {
		return refuse("Setting noout together with norecover or nobackfill leaves a failed OSD in and its data not rebuilt. Clear one first.")
	}
	return nil
}

// overLimit refuses when the flags that are set now already break the limits (several processes set flags at once):
// it names them, and the flags to clear first.
func overLimit(v *view) error {
	err := JudgeFlags(v.flags)
	if err == nil {
		return nil
	}
	downIn := 0
	for _, o := range v.osds {
		if !o.up && o.in && !o.destroyed {
			downIn++
		}
	}
	clear := "one of them"
	if way := WayOut(v.flags, downIn, ""); len(way) > 0 {
		names := make([]string, len(way))
		for i, f := range way {
			names[i] = string(f)
		}
		clear = strings.Join(names, ", then ")
	}
	return refuse("The flags set now break the limits: " + err.Error() + ". Clear " + clear + " first.")
}

// clearOrder is the order in which WayOut tries the flags: the ones whose clearing lets data be rebuilt first, noout
// last, since clearing it lets Ceph mark down OSDs out.
var clearOrder = []cephcmd.Flag{cephcmd.FlagNoRecover, cephcmd.FlagNoBackfill, cephcmd.FlagNoRebalance, cephcmd.FlagNoOut}

// WayOut is the shortest list of the set flags whose clearing, in order, brings flags within the limits, each one a
// clearing that the gate allows while downAndIn OSDs are down and in; own first when it is one of them. nil when
// none of one or two flags is found.
func WayOut(flags []string, downAndIn int, own cephcmd.Flag) []cephcmd.Flag {
	var set []cephcmd.Flag
	for _, f := range clearOrder {
		if slices.Contains(flags, string(f)) && !ClearRefused(f, downAndIn) {
			set = append(set, f)
		}
	}
	if i := slices.Index(set, own); i > 0 {
		set = append([]cephcmd.Flag{own}, slices.Delete(set, i, i+1)...)
	}
	without := func(clear ...cephcmd.Flag) []string {
		return slices.DeleteFunc(slices.Clone(flags), func(f string) bool { return slices.Contains(clear, cephcmd.Flag(f)) })
	}
	for _, f := range set {
		if JudgeFlags(without(f)) == nil {
			return []cephcmd.Flag{f}
		}
	}
	for i, f := range set {
		for _, g := range set[i+1:] {
			if JudgeFlags(without(f, g)) == nil {
				return []cephcmd.Flag{f, g}
			}
		}
	}
	return nil
}

// ClearRefused says whether the gate refuses to clear the flag f while downAndIn OSDs are down and in: noout, when Ceph
// would then mark more OSDs out than one out may take.
func ClearRefused(f cephcmd.Flag, downAndIn int) bool {
	return f == cephcmd.FlagNoOut && downAndIn > cephcmd.MaxChangeOSDs
}

// JudgeFlags says what is wrong with the flags of a cluster as the limits of a set judge them, or nil: more than
// MaxProtectionsOff of the four protections off, or noout with norecover or nobackfill. Several processes that set flags
// at the same moment can leave such a state; the plugin says so after its write, and the gate refuses every set and
// out until one is cleared.
func JudgeFlags(flags []string) error {
	var off []string
	for _, p := range protections {
		if slices.Contains(flags, p) {
			off = append(off, p)
		}
	}
	switch {
	case len(off) > MaxProtectionsOff:
		return fmt.Errorf("%d of noout, norebalance, nobackfill and norecover are set at once (%s), and at most %d may be", len(off), strings.Join(off, ", "), MaxProtectionsOff)
	case slices.Contains(flags, "noout") && (slices.Contains(flags, "norecover") || slices.Contains(flags, "nobackfill")):
		return errors.New("noout is set together with norecover or nobackfill, so a failed OSD stays in and its data is not rebuilt")
	}
	return nil
}

func judgeExist(v *view, ids []int32) error {
	for _, id := range ids {
		o, ok := v.osds[id]
		switch {
		case !ok:
			return refuse(fmt.Sprintf("OSD %d does not exist in the OSD map.", id))
		case o.destroyed:
			return refuse(fmt.Sprintf("OSD %d is destroyed.", id))
		}
	}
	return nil
}

func osdNames(ids []int32) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = "osd." + strconv.Itoa(int(id))
	}
	return strings.Join(parts, ", ")
}

func judgeOut(v *view, ids []int32) error {
	if err := judgeExist(v, ids); err != nil {
		return err
	}
	if v.stretch {
		return refuse("The cluster or a pool is in stretch mode: the gate does not compute an out there.")
	}
	if err := overLimit(v); err != nil {
		return err
	}
	if len(v.crush.ChooseArgs) > 0 {
		return refuse("The CRUSH map has weight sets (choose_args, as the crush-compat balancer writes them): the gate does not read them, so it does not compute an out there.")
	}
	var take []int32
	for _, id := range ids {
		if v.osds[id].in {
			take = append(take, id)
		}
	}
	if len(take) == 0 {
		// All of them are out already: nothing changes.
		return nil
	}
	// Both times are the cluster's: the monitors' for the in or out, the manager's for the statistics. After the first
	// OSD of this change the last in or out is its own (anything else stops the rest before the judgement).
	switch age := v.now.Sub(v.changed); {
	case len(v.own) > 0:
	case age < 0:
		return refuse("The managers' placement-group statistics are from before the last in or out of an OSD, so the counts of moving data do not show it yet. Try again in a minute.")
	case age < Settle:
		return refuse(fmt.Sprintf("An OSD went in or out %s ago by the cluster's clock: the counts of moving data may not show it yet. Try again in a minute.",
			age.Round(time.Second)))
	}
	if v.unfound > 0 {
		return refuse(fmt.Sprintf("%d objects are unfound: an out can take away the last copy that is looked for.", v.unfound))
	}
	// The data this change's own earlier OSDs move does not count: whether data moved is as its first OSD found it.
	unfinished := v.unfinished()
	if len(v.own) > 0 {
		unfinished = v.wasUnfinished
	}
	var out, down []int32
	for id, o := range v.osds {
		if !o.in && !slices.Contains(v.own, id) {
			out = append(out, id)
		}
		if !o.up {
			down = append(down, id)
		}
	}
	slices.Sort(out)
	slices.Sort(down)
	// An out of OSDs that are all down starts the rebuild of what they held; it takes no copy that serves.
	allDown := !slices.ContainsFunc(take, func(id int32) bool { return v.osds[id].up })
	if unfinished && (len(out) > 0 || !allDown) {
		who := "no OSD is out"
		if len(out) > 0 {
			who = firstNames(out) + " " + isAre(out) + " out"
		}
		return refuse(fmt.Sprintf("The cluster has not finished moving or repairing data (%d degraded and %d misplaced objects, %d placement groups not active+clean: %s), and %s. A new out waits until every placement group is active+clean.",
			v.degraded, v.misplaced, v.notClean, strings.Join(firstStates(v.notCleanStates), ", "), who))
	}
	exists, in := 0, 0
	for _, o := range v.osds {
		exists++
		if o.in {
			in++
		}
	}
	after := in - len(take)
	ratio := max(v.minIn, MinInFloor)
	if after < 1 {
		return refuse("It would take the last OSD out.")
	}
	if float64(after) < ratio*float64(exists) {
		return refuse(fmt.Sprintf("Afterwards %d of %d OSDs would be in, below %.0f %% (mon_osd_min_in_ratio %g, and the plugin keeps at least %.0f %%).",
			after, exists, ratio*100, v.minIn, MinInFloor*100))
	}
	t := newTree(v)
	gone := func(id int32) bool { return slices.Contains(take, id) }
	if err := t.keepsClassesAndRoots(gone); err != nil {
		return err
	}
	// This change's own earlier OSDs are out with it: all of them lie in one failure domain.
	affected := slices.Concat(take, v.own)
	if unfinished {
		// Data is missing already: what is down counts as lost with the out.
		for _, id := range down {
			if !slices.Contains(affected, id) {
				affected = append(affected, id)
			}
		}
	}
	seen := map[int64]bool{}
	for _, p := range v.pools {
		if seen[p.CrushRule] {
			continue
		}
		shape, err := t.shapeOf(p.CrushRule)
		if err != nil {
			return refuse(fmt.Sprintf("Pool %s: %v, so the gate refuses an out.", p.Name, err))
		}
		domains := map[int64]bool{}
		var names []string
		for _, id := range affected {
			if !t.member(shape, id) {
				continue
			}
			d, ok := t.ancestor(id, shape.domain())
			if !ok {
				return refuse(fmt.Sprintf("Pool %s: osd.%d has no %s above it in the CRUSH map.", p.Name, id, shape.domain()))
			}
			if !domains[d] {
				domains[d] = true
				names = append(names, t.name(d))
			}
		}
		if len(domains) > 1 {
			return refuse(fmt.Sprintf("Pool %s keeps its copies in different %ss: this would take OSDs of %d of them (%s) at once. At most one failure domain at a time.",
				p.Name, shape.domain(), len(domains), strings.Join(names, ", ")))
		}
		seen[p.CrushRule] = true
	}
	for _, p := range v.pools {
		shape, _ := t.shapeOf(p.CrushRule)
		live := func(id int32) bool { o := v.osds[id]; return o.up && o.in }
		before := t.available(shape, p.Size, live)
		afterOut := t.available(shape, p.Size, func(id int32) bool { return live(id) && !gone(id) })
		if afterOut < p.MinSize && afterOut < before {
			return refuse(fmt.Sprintf("Pool %s would have %d of the %d places its min_size needs: its I/O would stop.", p.Name, afterOut, p.MinSize))
		}
	}
	return nil
}

func isAre(ids []int32) string {
	if len(ids) == 1 {
		return "is"
	}
	return "are"
}

func firstNames(ids []int32) string {
	if len(ids) > 4 {
		return osdNames(ids[:4]) + fmt.Sprintf(" and %d more", len(ids)-4)
	}
	return osdNames(ids)
}

func firstStates(s []string) []string {
	if len(s) > 3 {
		return append(slices.Clone(s[:3]), "…")
	}
	return s
}

func judgeUpmap(v *view, w Write) error {
	pool, ps := w.PG()
	if !slices.ContainsFunc(v.pools, func(p cephcmd.Pool) bool { return p.ID == pool }) {
		return refuse(fmt.Sprintf("Pool %d does not exist.", pool))
	}
	pg := pgText(pool, ps)
	// gone: an id that Ceph ignores in an upmap entry, since no OSD has it.
	gone := func(id int32) bool {
		_, ok := v.osds[id]
		return id >= 0 && id < v.maxOSD && !ok
	}
	found, ignored := false, false
	switch w.Table() {
	case TableUpmap:
		for _, e := range v.upmaps.Upmap {
			if e.PGID == pg {
				found, ignored = true, slices.ContainsFunc(e.OSDs, gone)
			}
		}
	case TableItems:
		for _, e := range v.upmaps.Items {
			if e.PGID == pg {
				found, ignored = true, len(e.Mappings) > 0
				for _, m := range e.Mappings {
					ignored = ignored && (gone(m.From) || gone(m.To))
				}
			}
		}
	case TablePrimaries:
		for _, e := range v.upmaps.Primaries {
			if e.PGID == pg {
				found, ignored = true, gone(e.Primary)
			}
		}
	}
	switch {
	case !found:
		return refuse(fmt.Sprintf("The table %s has no entry for %s.", w.Table(), pg))
	case !ignored:
		return refuse(fmt.Sprintf("The %s entry of %s names OSDs that exist: removing it would move data.", w.Table(), pg))
	}
	return nil
}

// tree is the CRUSH map as the gate reads it.
type tree struct {
	v       *view
	buckets map[int32]cephcmd.CrushBucket
	parent  map[int32]int32
	class   map[int32]string
	// weight is the CRUSH item weight of each item in its parent: an item of weight 0 takes no data.
	weight map[int32]uint32
}

func newTree(v *view) *tree {
	t := &tree{v: v, buckets: map[int32]cephcmd.CrushBucket{}, parent: map[int32]int32{}, class: map[int32]string{}, weight: map[int32]uint32{}}
	for _, b := range v.crush.Buckets {
		t.buckets[b.ID] = b
		if b.Shadow {
			continue
		}
		for _, it := range b.Items {
			t.parent[it.ID] = b.ID
			t.weight[it.ID] = it.Weight
		}
	}
	for _, d := range v.crush.Devices {
		t.class[d.ID] = d.Class
	}
	return t
}

func (t *tree) name(d int64) string {
	if d >= 0 {
		return "osd." + strconv.FormatInt(d, 10)
	}
	return t.buckets[int32(d)].Name
}

// ancestor is the bucket of type typ above the OSD id, or the OSD itself for the type osd.
func (t *tree) ancestor(id int32, typ string) (int64, bool) {
	if typ == "osd" {
		return int64(id), true
	}
	at := id
	for range 64 {
		p, ok := t.parent[at]
		if !ok {
			return 0, false
		}
		if t.buckets[p].TypeName == typ {
			return int64(p), true
		}
		at = p
	}
	return 0, false
}

func (t *tree) under(id, root int32) bool {
	at := id
	for range 64 {
		if at == root {
			return true
		}
		p, ok := t.parent[at]
		if !ok {
			return false
		}
		at = p
	}
	return false
}

// keepsClassesAndRoots refuses an out that takes the last in OSD of a device class or of a CRUSH root.
func (t *tree) keepsClassesAndRoots(gone func(int32) bool) error {
	inBefore, inAfter := map[string]int{}, map[string]int{}
	roots := map[int32]bool{}
	for _, b := range t.v.crush.Buckets {
		if _, has := t.parent[b.ID]; !has && !b.Shadow {
			roots[b.ID] = true
		}
	}
	for id, o := range t.v.osds {
		if !o.in || !t.weighted(id) {
			// An OSD of CRUSH weight 0 holds no data: it keeps no class or root in.
			continue
		}
		keys := []string{"class " + cmp.Or(t.class[id], "(none)")}
		for r := range roots {
			if t.under(id, r) {
				keys = append(keys, "CRUSH root "+t.buckets[r].Name)
			}
		}
		for _, k := range keys {
			inBefore[k]++
			if !gone(id) {
				inAfter[k]++
			}
		}
	}
	for k, n := range inBefore {
		if n > 0 && inAfter[k] == 0 {
			return refuse("It would take every OSD of " + k + " out.")
		}
	}
	return nil
}

// step is one choose step of a rule. leaf: chooseleaf, or choose of OSDs; it ends at OSDs.
type step struct {
	typ  string
	num  int32
	leaf bool
}

// shape is a CRUSH rule of a form the gate computes: one take, one or two choose steps, one emit.
type shape struct {
	root  int32
	class string
	steps []step
}

func (s shape) domain() string { return s.steps[len(s.steps)-1].typ }

func (t *tree) shapeOf(id int64) (shape, error) {
	i := slices.IndexFunc(t.v.crush.Rules, func(r cephcmd.CrushRule) bool { return r.ID == id })
	if i < 0 {
		return shape{}, fmt.Errorf("its CRUSH rule %d is not in the CRUSH map", id)
	}
	r := t.v.crush.Rules[i]
	if r.Type != 1 && r.Type != 3 {
		return shape{}, fmt.Errorf("its CRUSH rule %s is of a kind (%d) the gate does not compute", r.Name, r.Type)
	}
	var s shape
	took, emitted := false, false
	for _, st := range r.Steps {
		switch {
		case strings.HasPrefix(st.Op, "set_"):
		case st.Op == "take" && !took && st.Item != nil:
			b, ok := t.buckets[*st.Item]
			if !ok {
				return shape{}, fmt.Errorf("its CRUSH rule %s takes an item that is not a bucket", r.Name)
			}
			s.root = b.ID
			if b.Shadow {
				base, class, _ := strings.Cut(b.Name, "~")
				j := slices.IndexFunc(t.v.crush.Buckets, func(o cephcmd.CrushBucket) bool { return !o.Shadow && o.Name == base })
				if j < 0 || class == "" || class != b.Class {
					return shape{}, fmt.Errorf("its CRUSH rule %s takes a class tree the gate cannot place", r.Name)
				}
				s.root, s.class = t.v.crush.Buckets[j].ID, class
			}
			took = true
		case took && !emitted && (st.Op == "choose_firstn" || st.Op == "choose_indep" || st.Op == "chooseleaf_firstn" || st.Op == "chooseleaf_indep") && st.Num != nil && st.Type != "":
			// One step: chooseleaf of a domain, or choose of OSDs. Two steps: choose of a bucket type, then a step that
			// ends at OSDs.
			leaf := strings.HasPrefix(st.Op, "chooseleaf") || st.Type == "osd"
			if len(s.steps) == 2 || (len(s.steps) == 1 && (s.steps[0].leaf || !leaf)) {
				return shape{}, fmt.Errorf("its CRUSH rule %s chooses in a way the gate does not compute", r.Name)
			}
			s.steps = append(s.steps, step{typ: st.Type, num: *st.Num, leaf: leaf})
		case st.Op == "emit" && took && len(s.steps) > 0 && !emitted:
			emitted = true
		default:
			return shape{}, fmt.Errorf("its CRUSH rule %s has a step (%s) the gate does not compute", r.Name, st.Op)
		}
	}
	switch {
	case !emitted || !s.steps[len(s.steps)-1].leaf:
		return shape{}, fmt.Errorf("its CRUSH rule %s does not end at OSDs as the gate computes", r.Name)
	case len(s.steps) == 2 && s.steps[1].num <= 0:
		return shape{}, fmt.Errorf("its CRUSH rule %s chooses a number in its second step that the gate does not compute", r.Name)
	}
	return s, nil
}

// member says whether an OSD is one that the rule s can choose: under its root, of its class, and with a CRUSH weight
// above 0 on the whole way up (an item of weight 0, or under a bucket of weight 0, takes no data).
func (t *tree) member(s shape, id int32) bool {
	return t.under(id, s.root) && (s.class == "" || t.class[id] == s.class) && t.weighted(id)
}

// weighted says whether id and every bucket above it have a CRUSH item weight above 0.
func (t *tree) weighted(id int32) bool {
	for seen := 0; seen < 64; seen++ {
		p, ok := t.parent[id]
		if !ok {
			return true
		}
		if t.weight[id] == 0 {
			return false
		}
		id = p
	}
	return false
}

func count(num int32, size int) int {
	if num > 0 {
		return int(num)
	}
	return size + int(num)
}

// available is how many places for a copy or a shard the rule s finds among the OSDs for which live is true.
func (t *tree) available(s shape, size int, live func(int32) bool) int {
	first := s.steps[0]
	if len(s.steps) == 1 {
		places := map[int64]bool{}
		for id := range t.v.osds {
			if live(id) && t.member(s, id) {
				if d, ok := t.ancestor(id, first.typ); ok {
					places[d] = true
				}
			}
		}
		return min(len(places), count(first.num, size))
	}
	second := s.steps[1]
	inner := map[int64]map[int64]bool{}
	for id := range t.v.osds {
		if !live(id) || !t.member(s, id) {
			continue
		}
		outer, ok1 := t.ancestor(id, first.typ)
		d, ok2 := t.ancestor(id, second.typ)
		if !ok1 || !ok2 {
			continue
		}
		if inner[outer] == nil {
			inner[outer] = map[int64]bool{}
		}
		inner[outer][d] = true
	}
	var per []int
	for _, ds := range inner {
		per = append(per, min(len(ds), int(second.num)))
	}
	slices.Sort(per)
	slices.Reverse(per)
	total := 0
	for i, n := range per {
		if i == count(first.num, size) {
			break
		}
		total += n
	}
	return total
}
