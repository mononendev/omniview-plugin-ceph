package cephgate_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
)

func must(t *testing.T) func(cephgate.Write, error) cephgate.Write {
	return func(w cephgate.Write, err error) cephgate.Write {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
}

// send sends w through the gate and checks every write that reached the model against the judge, on the state before.
func send(t *testing.T, m *gatetest.Model, w cephgate.Write) error {
	t.Helper()
	before := m.Take()
	n := len(m.Writes)
	beforeModel := m.Copy()
	_, err := cephgate.Send(context.Background(), m, cephcmd.Tentacle, w)
	var refusal *cephgate.Refusal
	switch {
	case errors.As(err, &refusal):
		if len(m.Writes) != n {
			t.Fatalf("%s: refused (%v) after a write reached the cluster", w.Words(), err)
		}
	case err != nil:
		t.Fatalf("%s: %v", w.Words(), err)
	}
	for _, argv := range m.Writes[n:] {
		c, ok := gatetest.Read(argv)
		if !ok {
			t.Fatalf("the judge cannot read %q", argv)
		}
		if ok, why := beforeModel.Permitted(c); !ok {
			t.Fatalf("%q reached the cluster, and the judge forbids it: %s", argv, why)
		}
	}
	if err := m.Invariants(m.Settled(), before); err != nil {
		t.Fatalf("after %s: %v", w.Words(), err)
	}
	return err
}

func refused(t *testing.T, err error, words string) {
	t.Helper()
	var r *cephgate.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("not refused: %v", err)
	}
	if !strings.Contains(r.Reason, words) {
		t.Fatalf("reason %q does not say %q", r.Reason, words)
	}
}

// Sixteen OSDs on four hosts: an out takes one host at most, and the next waits until the cluster is clean.
func TestOutsAddUpOverTimeFromTheClusterItself(t *testing.T) {
	m := gatetest.Hosts(1, 4, 4)
	if err := send(t, m, must(t)(cephgate.Out([]int32{0, 1, 2, 3}))); err != nil {
		t.Fatal(err)
	}
	// Right after: the counts may not show it yet.
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{4}))), "went in or out")
	// Later, while data still moves: the next out waits.
	m.Lock()
	m.InSince = time.Now().Add(-time.Hour)
	m.Unlock()
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{4}))), "has not finished")
	// Another process, or a restart, sees the same: nothing is remembered.
	if m.Reads[cephcmd.CmdStatus] < 3 {
		t.Fatalf("the status was not read for each out: %v", m.Reads)
	}
	m.Settle()
	// Clean again, but 12 of 16 in: one more out would go below the 75 % floor.
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{4}))), "below 75 %")
	// In is the way back, also while data moves.
	if err := send(t, m, must(t)(cephgate.In([]int32{0, 1}))); err != nil {
		t.Fatal(err)
	}
}

func TestAtMostOneFailureDomain(t *testing.T) {
	m := gatetest.Hosts(1, 8, 2)
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0, 2}))), "at once")
	// A pool on racks: two hosts of one rack are one domain.
	r := gatetest.Hosts(4, 2, 1)
	r.Pools[0].Rule = gatetest.RuleRack
	if err := send(t, r, must(t)(cephgate.Out([]int32{0, 1}))); err != nil {
		t.Fatal(err)
	}
	// A pool on OSDs: one OSD at a time.
	o := gatetest.Hosts(1, 1, 8)
	o.Pools[0].Rule = gatetest.RuleOSD
	refused(t, send(t, o, must(t)(cephgate.Out([]int32{0, 1}))), "at once")
	// Data is missing already: a down OSD counts as lost with the out.
	d := gatetest.Hosts(1, 8, 2)
	d.OSDs[15].Up = false
	d.Settle()
	refused(t, send(t, d, must(t)(cephgate.Out([]int32{0}))), "at once")
	if err := send(t, d, must(t)(cephgate.Out([]int32{15}))); err != nil {
		t.Fatal(err)
	}
}

func TestNeverTheLastOfAClassOrBelowTheRatio(t *testing.T) {
	m := gatetest.Hosts(1, 8, 2)
	m.OSDs[3].Class = "ssd"
	m.Pools = append(m.Pools, gatetest.Pool{ID: 2, Name: "fast", Size: 1, MinSize: 1, Rule: gatetest.RuleSSD})
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{3}))), "class ssd")
	m.MinIn = "0.95"
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "mon_osd_min_in_ratio 0.95")
	m.MinIn = "lots"
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "mon_osd_min_in_ratio")
}

func TestAPoolKeepsItsMinSize(t *testing.T) {
	// Four hosts, size 4, min_size 4: the out of a host stops I/O.
	m := gatetest.Hosts(1, 4, 1)
	m.Pools[0].Size, m.Pools[0].MinSize = 4, 4
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "I/O would stop")
	// Erasure coding on racks, two hosts each: size 4, min_size 4 on two racks loses a shard with a host.
	e := gatetest.Hosts(2, 2, 2)
	e.Pools = []gatetest.Pool{{ID: 3, Name: "ec", Size: 4, MinSize: 4, Rule: gatetest.RuleEC}}
	refused(t, send(t, e, must(t)(cephgate.Out([]int32{0, 1}))), "I/O would stop")
	// min_size 3: the same out leaves three places.
	e.Pools[0].MinSize = 3
	if err := send(t, e, must(t)(cephgate.Out([]int32{0, 1}))); err != nil {
		t.Fatal(err)
	}
}

func TestFailClosed(t *testing.T) {
	out := func(t *testing.T) cephgate.Write { return must(t)(cephgate.Out([]int32{0})) }
	for name, prep := range map[string]func(m *gatetest.Model){
		"old map":       func(m *gatetest.Model) { m.DumpLag = 1 },
		"no manager":    func(m *gatetest.Model) { m.NoMgr = true },
		"no status":     func(m *gatetest.Model) { m.Fail = map[cephcmd.Name]bool{cephcmd.CmdStatus: true} },
		"no map":        func(m *gatetest.Model) { m.Fail = map[cephcmd.Name]bool{cephcmd.CmdOSDDump: true} },
		"no crush":      func(m *gatetest.Model) { m.Fail = map[cephcmd.Name]bool{cephcmd.CmdOSDCrushDump: true} },
		"no config":     func(m *gatetest.Model) { m.Fail = map[cephcmd.Name]bool{cephcmd.CmdConfigDump: true} },
		"unknown rule":  func(m *gatetest.Model) { m.Pools[0].Rule = 9 },
		"unfound":       func(m *gatetest.Model) { m.Unfound = 1 },
		"no such OSD":   func(m *gatetest.Model) { m.OSDs = m.OSDs[1:] },
		"destroyed OSD": func(m *gatetest.Model) { m.OSDs[0].Destroyed = true },
	} {
		t.Run(name, func(t *testing.T) {
			m := gatetest.Hosts(1, 8, 2)
			prep(m)
			if err := send(t, m, out(t)); err == nil || len(m.Writes) != 0 {
				t.Fatalf("made: %v %v", err, m.Writes)
			}
		})
	}
}

func TestFlagsKeepEnoughProtection(t *testing.T) {
	m := gatetest.Hosts(1, 4, 1)
	for _, f := range []cephcmd.Flag{cephcmd.FlagNoOut, cephcmd.FlagNoRebalance, cephcmd.FlagNoScrub, cephcmd.FlagNoDeepScrub} {
		if err := send(t, m, must(t)(cephgate.SetFlag(f))); err != nil {
			t.Fatal(err)
		}
	}
	refused(t, send(t, m, must(t)(cephgate.SetFlag(cephcmd.FlagNoBackfill))), "at most 2")
	if err := send(t, m, must(t)(cephgate.UnsetFlag(cephcmd.FlagNoRebalance))); err != nil {
		t.Fatal(err)
	}
	refused(t, send(t, m, must(t)(cephgate.SetFlag(cephcmd.FlagNoRecover))), "noout together with")
	if err := send(t, m, must(t)(cephgate.UnsetFlag(cephcmd.FlagNoOut))); err != nil {
		t.Fatal(err)
	}
	if err := send(t, m, must(t)(cephgate.SetFlag(cephcmd.FlagNoRecover))); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyUpmapEntriesThatCephIgnores(t *testing.T) {
	m := gatetest.Hosts(1, 4, 1)
	m.MaxOSD = 10
	m.Items = map[string][][2]int32{"1.1f": {{0, 7}}, "1.2": {{0, 1}}, "1.3": {{0, 7}, {1, 2}}}
	if err := send(t, m, must(t)(cephgate.RmUpmap(cephgate.TableItems, 1, 0x1f))); err != nil {
		t.Fatal(err)
	}
	refused(t, send(t, m, must(t)(cephgate.RmUpmap(cephgate.TableItems, 1, 2))), "names OSDs that exist")
	refused(t, send(t, m, must(t)(cephgate.RmUpmap(cephgate.TableItems, 1, 3))), "names OSDs that exist")
	refused(t, send(t, m, must(t)(cephgate.RmUpmap(cephgate.TableItems, 1, 4))), "no entry")
	refused(t, send(t, m, must(t)(cephgate.RmUpmap(cephgate.TableItems, 5, 0))), "does not exist")
}

func TestTheKillSwitchAndAHandMadeWrite(t *testing.T) {
	m := gatetest.Hosts(1, 4, 1)
	refused(t, send(t, m, cephgate.Write{}), "not a change")
	t.Setenv(cephgate.OffVariable, "1")
	refused(t, send(t, m, must(t)(cephgate.UnsetFlag(cephcmd.FlagNoOut))), cephgate.OffVariable)
	if len(m.Reads) != 0 {
		t.Fatalf("read with the switch off: %v", m.Reads)
	}
}

// A runner that gets a ticket uses it once; a second use refuses.
func TestATicketIsTakenOnce(t *testing.T) {
	m := gatetest.Hosts(1, 4, 1)
	twice := &reuse{Model: m}
	if _, err := cephgate.Send(context.Background(), twice, cephcmd.Tentacle, must(t)(cephgate.SetFlag(cephcmd.FlagNoScrub))); !errors.Is(err, cephcmd.ErrNotAllowed) {
		t.Fatalf("%v", err)
	}
	if len(m.Writes) != 1 {
		t.Fatalf("%v", m.Writes)
	}
}

type reuse struct{ *gatetest.Model }

func (r *reuse) Write(ctx context.Context, tk *cephgate.Ticket, l cephcmd.Limits) (cephcmd.Output, error) {
	if _, err := r.Model.Write(ctx, tk, l); err != nil {
		return cephcmd.Output{}, err
	}
	_, err := tk.Argv()
	return cephcmd.Output{}, err
}
