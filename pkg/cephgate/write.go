// Package cephgate is the change gate: the only way a write reaches a Ceph cluster.
//
// A write exists only as a typed Write: one flag of a closed set, a list of 1 to cephcmd.MaxChangeOSDs numeric OSD
// ids, or one placement group id of an upmap entry. No Write is ever made from a string. Send reads the cluster right
// before the write, computes the effect of the write on that state and refuses what is over the limits (limits.go),
// renders the argument vector itself, parses it back with a parser of its own (parse.go), and only when both agree
// hands a one-use Ticket to the runner. The runners (pkg/sshrunner) take a change only as a Ticket; their Run takes
// reads only. Every failure to read, decode or agree refuses the write: nothing is sent.
package cephgate

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// Verb is what a write does. The set is closed.
type Verb uint8

// The verbs. The zero Verb is no write.
const (
	verbNone Verb = iota
	VerbSet
	VerbUnset
	VerbOut
	VerbIn
	VerbRmUpmap
	VerbRmUpmapItems
	VerbRmUpmapPrimary
)

// names maps each verb to its entry of the change table.
var names = map[Verb]cephcmd.Name{
	VerbSet:            cephcmd.CmdOSDSet,
	VerbUnset:          cephcmd.CmdOSDUnset,
	VerbOut:            cephcmd.CmdOSDOut,
	VerbIn:             cephcmd.CmdOSDIn,
	VerbRmUpmap:        cephcmd.CmdRmPGUpmap,
	VerbRmUpmapItems:   cephcmd.CmdRmPGUpmapItems,
	VerbRmUpmapPrimary: cephcmd.CmdRmPGUpmapPrimary,
}

// UpmapTable is a table of upmap entries in the OSD map.
type UpmapTable string

// The three tables.
const (
	TableUpmap     UpmapTable = "pg_upmap"
	TableItems     UpmapTable = "pg_upmap_items"
	TablePrimaries UpmapTable = "pg_upmap_primaries"
)

// Write is one typed write. Only the constructors of this package make one; the zero Write is refused everywhere.
type Write struct {
	verb Verb
	flag cephcmd.Flag
	ids  []int32 // ascending, distinct
	pool int64
	ps   uint32
}

// maxID bounds an OSD id to the digits the parser reads back: Ceph's ids are far below it.
const maxID = 999_999_999

// maxPool bounds a pool id the same way.
const maxPool = 999_999_999

// SetFlag is `ceph osd set <f>` for one of cephcmd.ChangeFlags.
func SetFlag(f cephcmd.Flag) (Write, error) { return flagWrite(VerbSet, f) }

// UnsetFlag is `ceph osd unset <f>` for one of cephcmd.ChangeFlags.
func UnsetFlag(f cephcmd.Flag) (Write, error) { return flagWrite(VerbUnset, f) }

func flagWrite(v Verb, f cephcmd.Flag) (Write, error) {
	if !slices.Contains(cephcmd.ChangeFlags, f) {
		return Write{}, fmt.Errorf("cephgate: the flag %q is not one the plugin changes", f)
	}
	return Write{verb: v, flag: f}, nil
}

// Out is `ceph osd out <ids>`: 1 to cephcmd.MaxChangeOSDs distinct ids.
func Out(ids []int32) (Write, error) { return idsWrite(VerbOut, ids) }

// In is `ceph osd in <ids>`: 1 to cephcmd.MaxChangeOSDs distinct ids.
func In(ids []int32) (Write, error) { return idsWrite(VerbIn, ids) }

func idsWrite(v Verb, ids []int32) (Write, error) {
	if len(ids) == 0 || len(ids) > cephcmd.MaxChangeOSDs {
		return Write{}, fmt.Errorf("cephgate: an out or in names 1 to %d OSDs", cephcmd.MaxChangeOSDs)
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	for i, id := range sorted {
		if id < 0 || id > maxID || (i > 0 && sorted[i-1] == id) {
			return Write{}, errors.New("cephgate: OSD ids are distinct, not negative and below a billion")
		}
	}
	return Write{verb: v, ids: sorted}, nil
}

// RmUpmap removes the entry of one placement group from one upmap table.
func RmUpmap(table UpmapTable, pool int64, ps uint32) (Write, error) {
	var v Verb
	switch table {
	case TableUpmap:
		v = VerbRmUpmap
	case TableItems:
		v = VerbRmUpmapItems
	case TablePrimaries:
		v = VerbRmUpmapPrimary
	default:
		return Write{}, fmt.Errorf("cephgate: no upmap table %q", table)
	}
	if pool < 0 || pool > maxPool {
		return Write{}, errors.New("cephgate: a pool id is not negative and below a billion")
	}
	return Write{verb: v, pool: pool, ps: ps}, nil
}

// valid says whether w is a write that a constructor makes.
func (w Write) valid() bool {
	switch w.verb {
	case VerbSet, VerbUnset:
		_, err := flagWrite(w.verb, w.flag)
		return err == nil && w.ids == nil && w.pool == 0 && w.ps == 0
	case VerbOut, VerbIn:
		again, err := idsWrite(w.verb, w.ids)
		return err == nil && slices.Equal(again.ids, w.ids) && w.flag == "" && w.pool == 0 && w.ps == 0
	case VerbRmUpmap, VerbRmUpmapItems, VerbRmUpmapPrimary:
		return w.pool >= 0 && w.pool <= maxPool && w.flag == "" && w.ids == nil
	}
	return false
}

func (w Write) equal(o Write) bool {
	return w.verb == o.verb && w.flag == o.flag && slices.Equal(w.ids, o.ids) && w.pool == o.pool && w.ps == o.ps
}

// Verb is what the write does.
func (w Write) Verb() Verb { return w.verb }

// verbWord is "out" or "in" for an out or an in.
func (w Write) verbWord() string {
	if w.verb == VerbIn {
		return "in"
	}
	return "out"
}

// Name is the entry of the change table.
func (w Write) Name() cephcmd.Name { return names[w.verb] }

// Flag is the flag of a set or an unset.
func (w Write) Flag() cephcmd.Flag { return w.flag }

// IDs are the OSDs of an out or an in, ascending.
func (w Write) IDs() []int32 { return slices.Clone(w.ids) }

// Table is the upmap table of a removal.
func (w Write) Table() UpmapTable {
	switch w.verb {
	case VerbRmUpmap:
		return TableUpmap
	case VerbRmUpmapItems:
		return TableItems
	case VerbRmUpmapPrimary:
		return TablePrimaries
	}
	return ""
}

// PG is the placement group of an upmap removal.
func (w Write) PG() (pool int64, ps uint32) { return w.pool, w.ps }

// Words is the write as a person types it, for a page: `ceph osd out 3 4`.
func (w Write) Words() string {
	argv := render(w)
	if argv == nil {
		return ""
	}
	return "ceph " + strings.Join(argv[2:len(argv)-2], " ")
}

// pgText writes a placement group id as Ceph does: the pool in decimal, the seed in hex.
func pgText(pool int64, ps uint32) string {
	return strconv.FormatInt(pool, 10) + "." + strconv.FormatUint(uint64(ps), 16)
}

// render is the only renderer of a write: the --connect-timeout of its entry, its prefix, its parameters, and
// `--format json`. nil for a write that no constructor makes.
func render(w Write) []string {
	if !w.valid() {
		return nil
	}
	spec, ok := cephcmd.LookupChange(names[w.verb])
	if !ok {
		return nil
	}
	out := append(spec.ConnectArgs(), spec.Prefix...)
	switch w.verb {
	case VerbSet, VerbUnset:
		out = append(out, string(w.flag))
	case VerbOut, VerbIn:
		for _, id := range w.ids {
			out = append(out, strconv.FormatInt(int64(id), 10))
		}
	default:
		out = append(out, pgText(w.pool, w.ps))
	}
	return append(out, "--format", "json")
}
