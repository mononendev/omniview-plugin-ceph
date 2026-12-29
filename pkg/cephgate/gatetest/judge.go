package gatetest

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The judge. It shares no code with the gate: its grammar is three regular expressions of its own, and its effect
// computation works on the model, not on the JSON the gate reads.

// Limits of the judge, written out again.
const (
	judgeMaxIDs       = 4
	judgeMaxProtected = 2
	judgeMinIn        = 0.75
)

var (
	reFlag  = regexp.MustCompile(`^--connect-timeout [1-9][0-9]? osd (set|unset) (noout|norebalance|nobackfill|norecover|noscrub|nodeep-scrub) --format json$`)
	reIDs   = regexp.MustCompile(`^--connect-timeout [1-9][0-9]? osd (out|in) ((?:0|[1-9][0-9]{0,8})(?: (?:0|[1-9][0-9]{0,8})){0,3}) --format json$`)
	reUpmap = regexp.MustCompile(`^--connect-timeout [1-9][0-9]? osd (rm-pg-upmap|rm-pg-upmap-items|rm-pg-upmap-primary) ((?:0|[1-9][0-9]{0,8})\.(?:0|[1-9a-f][0-9a-f]{0,7})) --format json$`)
)

// Cmd is a write as the judge reads it.
type Cmd struct {
	Verb, Flag, PG string
	IDs            []int32
}

// Read reads argv as a write, by the judge's own grammar.
func Read(argv []string) (Cmd, bool) {
	for _, w := range argv {
		if w == "" || strings.ContainsFunc(w, func(r rune) bool { return r <= ' ' || r > '~' }) {
			return Cmd{}, false
		}
	}
	line := strings.Join(argv, " ")
	if m := reFlag.FindStringSubmatch(line); m != nil {
		return Cmd{Verb: m[1], Flag: m[2]}, true
	}
	if m := reUpmap.FindStringSubmatch(line); m != nil {
		return Cmd{Verb: m[1], PG: m[2]}, true
	}
	m := reIDs.FindStringSubmatch(line)
	if m == nil {
		return Cmd{}, false
	}
	c := Cmd{Verb: m[1]}
	for _, w := range strings.Split(m[2], " ") {
		id, err := strconv.ParseInt(w, 10, 32)
		if err != nil || (len(c.IDs) > 0 && int32(id) <= c.IDs[len(c.IDs)-1]) {
			return Cmd{}, false
		}
		c.IDs = append(c.IDs, int32(id))
	}
	return c, len(c.IDs) <= judgeMaxIDs
}

func (m *Model) osd(id int32) (OSD, bool) {
	i := slices.IndexFunc(m.OSDs, func(o OSD) bool { return o.ID == id })
	if i < 0 {
		return OSD{}, false
	}
	return m.OSDs[i], true
}

// Permitted says whether the judge lets c be made on the model as it is now, and why not.
func (m *Model) Permitted(c Cmd) (bool, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch c.Verb {
	case "unset":
		return true, ""
	case "set":
		flags := slices.Clone(m.Flags)
		if !slices.Contains(flags, c.Flag) {
			flags = append(flags, c.Flag)
		}
		n := 0
		for _, f := range flags {
			if f == "noout" || f == "norebalance" || f == "nobackfill" || f == "norecover" {
				n++
			}
		}
		if n > judgeMaxProtected {
			return false, "too many protections off"
		}
		if slices.Contains(flags, "noout") && (slices.Contains(flags, "norecover") || slices.Contains(flags, "nobackfill")) {
			return false, "noout with norecover or nobackfill"
		}
		return true, ""
	case "in", "out":
		for _, id := range c.IDs {
			if o, ok := m.osd(id); !ok || o.Destroyed {
				return false, fmt.Sprintf("osd.%d does not exist", id)
			}
		}
		if c.Verb == "in" {
			return true, ""
		}
		return m.outPermitted(c.IDs)
	}
	// Ceph ignores an id below max_osd that no OSD has: an entry that names one in each mapping does nothing.
	gone := func(id int32) bool { _, ok := m.osd(id); return !ok && id >= 0 && id < m.MaxOSD }
	switch c.Verb {
	case "rm-pg-upmap":
		osds, ok := m.Upmap[c.PG]
		if ok && slices.ContainsFunc(osds, gone) {
			return true, ""
		}
	case "rm-pg-upmap-primary":
		p, ok := m.Primaries[c.PG]
		if ok && gone(p) {
			return true, ""
		}
	case "rm-pg-upmap-items":
		pairs, ok := m.Items[c.PG]
		all := ok && len(pairs) > 0
		for _, p := range pairs {
			all = all && (gone(p[0]) || gone(p[1]))
		}
		if all {
			return true, ""
		}
	}
	return false, "the entry does not exist or names OSDs that exist"
}

func (m *Model) outPermitted(ids []int32) (bool, string) {
	var take []int32
	for _, id := range ids {
		if o, _ := m.osd(id); o.In {
			take = append(take, id)
		}
	}
	if len(take) == 0 {
		return true, ""
	}
	moving := m.Misplaced > 0 || m.Degraded > 0 || m.Unfound > 0
	exists, in := 0, 0
	anyOut := false
	for _, o := range m.OSDs {
		exists++
		if o.In {
			in++
		} else {
			anyOut = true
		}
	}
	if moving && anyOut {
		return false, "an OSD is out and data still moves"
	}
	ratio := judgeMinIn
	if f, err := strconv.ParseFloat(m.MinIn, 64); err == nil && f > ratio {
		ratio = f
	}
	if after := in - len(take); after < 1 || float64(after) < ratio*float64(exists) {
		return false, "below the in ratio"
	}
	classes := map[string]int{}
	for _, o := range m.OSDs {
		if o.In && !slices.Contains(take, o.ID) {
			classes[o.Class]++
		}
	}
	for _, o := range m.OSDs {
		if o.In && classes[o.Class] == 0 {
			return false, "the last OSD of class " + o.Class
		}
	}
	affected := slices.Clone(take)
	if moving {
		for _, o := range m.OSDs {
			if !o.Up {
				affected = append(affected, o.ID)
			}
		}
	}
	for _, p := range m.Pools {
		domains := map[string]bool{}
		for _, id := range affected {
			o, _ := m.osd(id)
			if p.Rule == RuleSSD && o.Class != "ssd" {
				continue
			}
			domains[domainOf(p.Rule, o)] = true
		}
		if len(domains) > 1 {
			return false, "more than one failure domain of pool " + p.Name
		}
		live := func(o OSD) bool { return o.Up && o.In }
		before := m.available(p, live)
		after := m.available(p, func(o OSD) bool { return live(o) && !slices.Contains(take, o.ID) })
		if after < p.MinSize && after < before {
			return false, "pool " + p.Name + " would stop"
		}
	}
	return true, ""
}

func domainOf(rule int64, o OSD) string {
	switch rule {
	case RuleRack:
		return o.Rack
	case RuleOSD:
		return strconv.Itoa(int(o.ID))
	}
	return o.Host
}

// available is how many copies or shards of pool p find a place among the OSDs for which live is true.
func (m *Model) available(p Pool, live func(OSD) bool) int {
	if p.Rule == RuleEC {
		racks := map[string]map[string]bool{}
		for _, o := range m.OSDs {
			if live(o) {
				if racks[o.Rack] == nil {
					racks[o.Rack] = map[string]bool{}
				}
				racks[o.Rack][o.Host] = true
			}
		}
		var per []int
		for _, hs := range racks {
			per = append(per, min(2, len(hs)))
		}
		slices.Sort(per)
		slices.Reverse(per)
		n := 0
		for i, v := range per {
			if i == p.Size {
				break
			}
			n += v
		}
		return n
	}
	places := map[string]bool{}
	for _, o := range m.OSDs {
		if live(o) && (p.Rule != RuleSSD || o.Class == "ssd") {
			places[domainOf(p.Rule, o)] = true
		}
	}
	return min(len(places), p.Size)
}

// Snapshot is what the invariants compare a write with.
type Snapshot struct {
	available map[int64]int
	out       map[int32]bool
}

// Take is the state before a write.
func (m *Model) Take() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.take()
}

func (m *Model) take() Snapshot {
	s := Snapshot{available: map[int64]int{}, out: map[int32]bool{}}
	for _, p := range m.Pools {
		s.available[p.ID] = m.available(p, func(o OSD) bool { return o.Up && o.In })
	}
	for _, o := range m.OSDs {
		s.out[o.ID] = !o.In
	}
	return s
}

// Invariants says what is wrong with the model after a write, compared with the state since the last Settle: no more
// than judgeMaxIDs OSDs went out while data moves, and no pool lost the places its min_size needs.
func (m *Model) Invariants(settled Snapshot, before Snapshot) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := 0
	for _, o := range m.OSDs {
		if !o.In && !settled.out[o.ID] {
			pending++
		}
	}
	if pending > judgeMaxIDs {
		return fmt.Errorf("%d OSDs went out since the cluster was last clean", pending)
	}
	for _, p := range m.Pools {
		now := m.available(p, func(o OSD) bool { return o.Up && o.In })
		if now < p.MinSize && now < before.available[p.ID] {
			return fmt.Errorf("pool %s has %d places, min_size %d", p.Name, now, p.MinSize)
		}
	}
	return nil
}

// Copy is a copy of the state that the judge reads.
func (m *Model) Copy() *Model {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := &Model{OSDs: slices.Clone(m.OSDs), Pools: slices.Clone(m.Pools), Flags: slices.Clone(m.Flags), MaxOSD: m.MaxOSD,
		Misplaced: m.Misplaced, Degraded: m.Degraded, Unfound: m.Unfound, MinIn: m.MinIn,
		Items: maps.Clone(m.Items), Upmap: maps.Clone(m.Upmap), Primaries: maps.Clone(m.Primaries)}
	return c
}
