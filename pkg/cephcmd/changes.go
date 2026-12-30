package cephcmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The change table is a second table, apart from the read table: the commands that change the cluster, which the
// plugin runs only on a connection whose entry in the plugin's own cluster file says `changes: true`, and only through
// the guarded actions (pkg/plugin). This file holds only what the table is; a write is built, judged and sent by the
// change gate (pkg/cephgate) alone, and the runners take no change from anywhere else. It has its own allowlist test and its own capabilities (ChangeCapabilities), for a
// cephx user of its own. No entry takes `--yes-i-really-mean-it` or any other confirmation flag, and no entry can stop
// client I/O, hide a failure, remove an OSD or change CRUSH, a pool, the configuration or a key.

// The change table.
const (
	CmdOSDSet           Name = "osd set"
	CmdOSDUnset         Name = "osd unset"
	CmdOSDOut           Name = "osd out"
	CmdOSDIn            Name = "osd in"
	CmdRmPGUpmap        Name = "osd rm-pg-upmap"
	CmdRmPGUpmapItems   Name = "osd rm-pg-upmap-items"
	CmdRmPGUpmapPrimary Name = "osd rm-pg-upmap-primary"
)

// Flag is a cluster flag that the plugin may set and clear.
type Flag string

// The six flags of a maintenance. pause, nodown, noup and noin are not among them: they stop client I/O or hide
// failures.
const (
	FlagNoOut       Flag = "noout"
	FlagNoRebalance Flag = "norebalance"
	FlagNoBackfill  Flag = "nobackfill"
	FlagNoRecover   Flag = "norecover"
	FlagNoScrub     Flag = "noscrub"
	FlagNoDeepScrub Flag = "nodeep-scrub"
)

// ChangeFlags are the flags that OSDSet and OSDUnset take, in the order a person reads them.
var ChangeFlags = []Flag{FlagNoOut, FlagNoRebalance, FlagNoBackfill, FlagNoRecover, FlagNoScrub, FlagNoDeepScrub}

// MaxChangeOSDs is the most OSDs one out or in names. Four: one command moves the data of at most four OSDs, the
// OSDs of a small host or a slice of a large one; a large host is drained in steps, and the change gate (pkg/cephgate)
// lets the next step start only when the cluster has finished the last. Ceph itself takes any number, `all` and `any`.
const MaxChangeOSDs = 4

var changeTable = []Spec{
	{Name: CmdOSDSet, Prefix: []string{"osd", "set"}, Params: []string{"flag (one of ChangeFlags)"}},
	{Name: CmdOSDUnset, Prefix: []string{"osd", "unset"}, Params: []string{"flag (one of ChangeFlags)"}},
	{Name: CmdOSDOut, Prefix: []string{"osd", "out"}, Params: []string{"ids (1 to 4 distinct OSD ids, ascending)"}},
	{Name: CmdOSDIn, Prefix: []string{"osd", "in"}, Params: []string{"ids (1 to 4 distinct OSD ids, ascending)"}},
	{Name: CmdRmPGUpmap, Prefix: []string{"osd", "rm-pg-upmap"}, Params: []string{"pgid (pool.ps in hex)"}},
	{Name: CmdRmPGUpmapItems, Prefix: []string{"osd", "rm-pg-upmap-items"}, Params: []string{"pgid (pool.ps in hex)"}},
	{Name: CmdRmPGUpmapPrimary, Prefix: []string{"osd", "rm-pg-upmap-primary"}, Params: []string{"pgid (pool.ps in hex)"}, MinRelease: Reef},
}

func init() {
	for i := range changeTable {
		s := &changeTable[i]
		s.Service, s.Change, s.MaxBytes, s.Timeout = ServiceMon, true, 64*kib, 30*time.Second
		if s.MinRelease == 0 {
			s.MinRelease = OldestSupported
		}
	}
}

// ChangeTable returns a copy of every entry of the change table.
func ChangeTable() []Spec {
	out := make([]Spec, len(changeTable))
	for i, s := range changeTable {
		s.Prefix, s.Args, s.Params = slices.Clone(s.Prefix), slices.Clone(s.Args), slices.Clone(s.Params)
		out[i] = s
	}
	return out
}

// LookupChange returns the entry of the change table for a name.
func LookupChange(n Name) (Spec, bool) {
	for _, s := range ChangeTable() {
		if s.Name == n {
			return s, true
		}
	}
	return Spec{}, false
}

// ChangeCapabilities returns the mon capabilities of the change user: `osd set` and `osd unset` only with one of the
// six flags, and out, in and the removal of upmap entries with any arguments (`osd out any` included: a capability
// cannot limit them, see sshrunner.ChangeUserWarning). Every entry is a monitor
// command. It holds no read; the plugin reads with the read-only user.
func ChangeCapabilities() string {
	var m []string
	for _, s := range changeTable {
		switch s.Name {
		case CmdOSDSet, CmdOSDUnset:
			for _, f := range ChangeFlags {
				m = append(m, `allow command "`+s.CapabilityPrefix()+`" with key="`+string(f)+`"`)
			}
		default:
			m = append(m, `allow command "`+s.CapabilityPrefix()+`"`)
		}
	}
	return strings.Join(m, ", ")
}

// ChangeIDs checks the OSDs of an out or in and returns them ascending: 1 to MaxChangeOSDs distinct ids, none negative.
func ChangeIDs(ids []int32) ([]int32, error) {
	if len(ids) == 0 || len(ids) > MaxChangeOSDs {
		return nil, fmt.Errorf("cephcmd: an out or in names 1 to %d OSDs", MaxChangeOSDs)
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	for i, id := range sorted {
		if id < 0 || (i > 0 && sorted[i-1] == id) {
			return nil, errors.New("cephcmd: OSD ids are distinct and not negative")
		}
	}
	return sorted, nil
}
