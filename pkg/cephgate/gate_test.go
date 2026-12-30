package cephgate_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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
	var stopped *cephgate.Stopped
	switch {
	case errors.As(err, &stopped):
		// Sent one OSD at a time, and stopped: each OSD that went was one command, judged on the state before it.
		if len(m.Writes) != n+len(stopped.Sent) {
			t.Fatalf("%s: stopped after %v, and %d writes reached the cluster", w.Words(), stopped.Sent, len(m.Writes)-n)
		}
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
	refused(t, send(t, d, must(t)(cephgate.Out([]int32{0}))), "has not finished")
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
		// An OSD went out between the status and the OSD map: the counts of the status are from before it.
		"status older than the map": func(m *gatetest.Model) {
			m.OnRead = func(n cephcmd.Name, count int) {
				if n == cephcmd.CmdOSDDump && count == 1 {
					m.OSDs[5].In = false
				}
			}
		},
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

// A change by somebody else while the gate judges (here: between its full read and the read right before the write) is
// seen: nothing is sent, and the refusal says why. Check, which a dry run uses, gives the same words as Send.
func TestAChangeMadeWhileTheGateJudgesIsSeen(t *testing.T) {
	for name, change := range map[string]func(m *gatetest.Model){
		"another out":   func(m *gatetest.Model) { m.OSDs[2].In = false; m.Epoch++ },
		"a flag":        func(m *gatetest.Model) { m.Flags = append(m.Flags, "norebalance"); m.Epoch++ },
		"a pool size":   func(m *gatetest.Model) { m.Pools[0].Size = 2; m.Epoch++ },
		"the CRUSH map": func(m *gatetest.Model) { m.CrushVersion = 11; m.Epoch++ },
	} {
		m := gatetest.Hosts(1, 4, 2)
		m.OnRead = func(n cephcmd.Name, count int) {
			if n == cephcmd.CmdOSDDump && count == 2 {
				change(m)
			}
		}
		refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "changed while the change was judged")
		if len(m.Writes) != 0 {
			t.Fatalf("%s: written: %v", name, m.Writes)
		}
	}
	// An epoch that moves without a change of what was judged (a backfill does that) does not refuse.
	m := gatetest.Hosts(1, 4, 2)
	m.OnRead = func(n cephcmd.Name, count int) {
		if n == cephcmd.CmdOSDDump && count == 2 {
			m.Epoch++
		}
	}
	if err := send(t, m, must(t)(cephgate.Out([]int32{0}))); err != nil {
		t.Fatal(err)
	}
}

// The wait after an in or out compares two times of the cluster: the monitors' time of the last in or out and the
// managers' time of their statistics. This computer's clock does not count, whether it is behind or ahead.
func TestTheWaitAfterAnOutUsesTheClusterClockOnly(t *testing.T) {
	for _, skew := range []time.Duration{-3 * time.Hour, 0, 3 * time.Hour} {
		cluster := time.Now().Add(skew)
		m := gatetest.Hosts(1, 4, 2)
		m.Now = func() time.Time { return cluster }
		m.Settle()
		if err := send(t, m, must(t)(cephgate.Out([]int32{0}))); err != nil {
			t.Fatalf("skew %s: %v", skew, err)
		}
		// The data has moved, and 30 s have passed by the cluster's clock: still too early.
		m.Lock()
		m.Misplaced = 0
		m.Unlock()
		cluster = cluster.Add(30 * time.Second)
		refused(t, send(t, m, must(t)(cephgate.Out([]int32{1}))), "ago by the cluster's clock")
		cluster = cluster.Add(31 * time.Second)
		if err := send(t, m, must(t)(cephgate.Out([]int32{1}))); err != nil {
			t.Fatalf("skew %s, 61 s later: %v", skew, err)
		}
	}
	// Statistics of the managers older than the last in or out: refused, whatever the clocks say.
	m := gatetest.Hosts(1, 4, 2)
	m.InSince = time.Now().Add(time.Minute)
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "statistics are from before")
}

// Check judges as Send does, with the same words, and sends nothing.
func TestCheckSaysWhatSendWouldRefuse(t *testing.T) {
	m := gatetest.Hosts(1, 4, 2)
	if err := cephgate.Check(context.Background(), m, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{0, 2}))); err == nil {
		t.Fatal("two hosts at once passed the check")
	} else {
		sent := send(t, m, must(t)(cephgate.Out([]int32{0, 2})))
		if sent == nil || sent.Error() != err.Error() {
			t.Fatalf("check %q, send %v", err, sent)
		}
	}
	if err := cephgate.Check(context.Background(), m, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{0}))); err != nil {
		t.Fatal(err)
	}
	if len(m.Writes) != 0 {
		t.Fatalf("a check wrote: %v", m.Writes)
	}
}

// An OSD whose CRUSH weight is 0 takes no data: it is no place for a copy. With two of four hosts at weight 0, a pool of
// size 3 and min_size 2 has two places, and an out of one more leaves one: refused (GuardReader's probe).
func TestAnOSDOfWeightZeroIsNoPlace(t *testing.T) {
	m := gatetest.Hosts(1, 4, 1)
	m.OSDs[2].Weightless, m.OSDs[3].Weightless = true, true
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "places its min_size needs")
}

// Data that is not whole refuses an out also when no OSD is out: undersized, degraded or inconsistent groups.
func TestAnOutWaitsForUncleanDataWithNoOSDOut(t *testing.T) {
	m := gatetest.Hosts(1, 4, 2)
	m.Degraded = 5000
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "The cluster has not finished moving or repairing data")
	m = gatetest.Hosts(1, 4, 2)
	m.Inconsistent = 1
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "inconsistent")
}

// Clearing noout lets Ceph mark out every OSD that is down and in: more than one out may take is refused.
func TestClearingNooutIsAnOutOfTheDownOSDs(t *testing.T) {
	m := gatetest.Hosts(1, 5, 1)
	m.Flags = []string{"noout"}
	for i := range 5 {
		m.OSDs[i].Up = false
	}
	refused(t, send(t, m, must(t)(cephgate.UnsetFlag(cephcmd.FlagNoOut))), "5 OSDs are down and in")
	m.OSDs[4].Up = true
	if err := send(t, m, must(t)(cephgate.UnsetFlag(cephcmd.FlagNoOut))); err != nil {
		t.Fatal(err)
	}
}

// The floor of 75 % holds when mon_osd_min_in_ratio is lower.
func TestTheFloorHoldsUnderALowMinInRatio(t *testing.T) {
	m := gatetest.Hosts(1, 8, 1)
	m.Pools[0].Rule = gatetest.RuleOSD
	m.MinIn = "0.3"
	for _, id := range []int32{0, 1} {
		if err := send(t, m, must(t)(cephgate.Out([]int32{id}))); err != nil {
			t.Fatal(err)
		}
		m.Settle()
	}
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{2}))), "below 75 %")
}

// A cluster in stretch mode refuses every out.
func TestStretchModeRefusesAnOut(t *testing.T) {
	m := gatetest.Hosts(1, 4, 2)
	m.Stretch = true
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "stretch mode")
}

// An out of several OSDs goes one OSD at a time, each a command of its own on a judgement of its own. The data its own
// earlier OSDs move, and their own in or out, do not hold back the next; anything else that changed the OSD map since
// the first stops the rest, and the error says which OSDs went and which did not.
func TestAnOutOfSeveralOSDsGoesOneAtATime(t *testing.T) {
	m := gatetest.Hosts(1, 4, 4)
	if err := send(t, m, must(t)(cephgate.Out([]int32{0, 1, 2, 3}))); err != nil {
		t.Fatal(err)
	}
	// Each OSD: the status before the OSD map and once more right before the write.
	if len(m.Writes) != 4 || m.Reads[cephcmd.CmdStatus] != 8 {
		t.Fatalf("%d writes on %d reads of the status: %v", len(m.Writes), m.Reads[cephcmd.CmdStatus], m.Writes)
	}
	for name, change := range map[string]func(m *gatetest.Model){
		"an out":      func(m *gatetest.Model) { m.OSDs[6].In = false; m.InSince = time.Now() },
		"an in":       func(m *gatetest.Model) { m.OSDs[15].In = true },
		"a flag":      func(m *gatetest.Model) { m.Flags = append(m.Flags, "noscrub") },
		"a pool size": func(m *gatetest.Model) { m.Pools[0].MinSize = 1 },
	} {
		m := gatetest.Hosts(1, 4, 4)
		m.OSDs[15].In = false
		m.Settle()
		m.OnRead = func(n cephcmd.Name, count int) {
			// The first read of the second OSD.
			if n == cephcmd.CmdStatus && count == 3 {
				change(m)
				m.Epoch++
			}
		}
		_, err := cephgate.Send(context.Background(), m, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{0, 1, 2})))
		var stopped *cephgate.Stopped
		if !errors.As(err, &stopped) || !slices.Equal(stopped.Sent, []int32{0}) || !slices.Equal(stopped.Rest, []int32{1, 2}) || len(m.Writes) != 1 {
			t.Fatalf("%s: %v, %v", name, err, m.Writes)
		}
		refused(t, stopped.Err, "changed after osd.0 went out, besides this change")
	}
}

// The exception for an out whose OSDs are all down, while data is not clean, keeps every other limit.
func TestAnOutOfDownOSDsOnUncleanDataKeepsEveryOtherLimit(t *testing.T) {
	down := func(m *gatetest.Model, ids ...int32) {
		for _, id := range ids {
			m.OSDs[id].Up = false
		}
		m.Settle() // Degraded stays: the down OSDs are in.
	}
	// The out of the down OSDs of one host passes, one at a time.
	m := gatetest.Hosts(1, 8, 2)
	down(m, 0, 1)
	if err := send(t, m, must(t)(cephgate.Out([]int32{0, 1}))); err != nil {
		t.Fatal(err)
	}
	// The sum over time: the next out, also of a down OSD, waits until data is clean, since OSDs are out.
	down(m, 2)
	m.Lock()
	m.InSince = time.Now().Add(-time.Hour)
	m.Unlock()
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{2}))), "and osd.0, osd.1 are out")
	// An up OSD with the down one: refused.
	m = gatetest.Hosts(1, 8, 2)
	down(m, 0)
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0, 1}))), "The cluster has not finished moving or repairing data")
	// The failure domain: down OSDs of two hosts are lost together.
	m = gatetest.Hosts(1, 8, 2)
	down(m, 0, 2)
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "different hosts")
	// The 75 % floor.
	m = gatetest.Hosts(1, 2, 3)
	m.Pools[0].Size, m.Pools[0].MinSize = 2, 1
	down(m, 0, 1, 2)
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0, 1, 2}))), "below 75 %")
	// min_size and CRUSH weight: a down OSD serves no copy, so its out takes no place; the pool at its min_size keeps it.
	// The judge's invariants (in send) check the places after the out.
	m = gatetest.Hosts(1, 4, 1)
	m.Pools[0].Size, m.Pools[0].MinSize = 3, 3
	m.OSDs[3].Weightless = true
	down(m, 0)
	if err := send(t, m, must(t)(cephgate.Out([]int32{0}))); err != nil {
		t.Fatal(err)
	}
}

// The refusals added in 0.2.0 come from Check, which a dry run shows, in the same words as from Send.
func TestCheckGivesTheNewRefusalsAsSendDoes(t *testing.T) {
	for name, c := range map[string]struct {
		prep  func(m *gatetest.Model)
		w     func(t *testing.T) cephgate.Write
		words string
	}{
		"weight 0": {func(m *gatetest.Model) {
			m.OSDs[2].Weightless, m.OSDs[3].Weightless, m.OSDs[4].Weightless = true, true, true
		},
			func(t *testing.T) cephgate.Write { return must(t)(cephgate.Out([]int32{0})) }, "places its min_size needs"},
		"unclean data": {func(m *gatetest.Model) { m.Degraded = 5000 },
			func(t *testing.T) cephgate.Write { return must(t)(cephgate.Out([]int32{0})) }, "The cluster has not finished moving or repairing data"},
		"inconsistent": {func(m *gatetest.Model) { m.Inconsistent = 1 },
			func(t *testing.T) cephgate.Write { return must(t)(cephgate.Out([]int32{0})) }, "active+clean+inconsistent"},
		"noout with 5 down": {func(m *gatetest.Model) {
			m.Flags = []string{"noout"}
			for i := range 5 {
				m.OSDs[i].Up = false
			}
		}, func(t *testing.T) cephgate.Write { return must(t)(cephgate.UnsetFlag(cephcmd.FlagNoOut)) }, "5 OSDs are down and in"},
	} {
		m := gatetest.Hosts(1, 5, 1)
		c.prep(m)
		check := cephgate.Check(context.Background(), m, cephcmd.Tentacle, c.w(t))
		if check == nil || !strings.Contains(check.Error(), c.words) {
			t.Fatalf("%s: %v", name, check)
		}
		sent := send(t, m, c.w(t))
		if sent == nil || sent.Error() != check.Error() || len(m.Writes) != 0 {
			t.Fatalf("%s: check %q, send %v", name, check, sent)
		}
	}
}

// The approval of the gate holds 20 seconds from the start of its read, and no longer: a runner that takes longer to
// connect gets ErrTicketOld and sends nothing.
func TestTheApprovalRunsOutAfterTwentySeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := gatetest.Hosts(1, 4, 1)
		k := &keeper{Model: m}
		if _, err := cephgate.Send(context.Background(), k, cephcmd.Tentacle, must(t)(cephgate.SetFlag(cephcmd.FlagNoScrub))); err != nil {
			t.Fatal(err)
		}
		time.Sleep(19 * time.Second)
		if err := k.ticket.Usable(); err != nil {
			t.Fatalf("after 19 s: %v", err)
		}
		time.Sleep(2 * time.Second)
		if _, err := k.ticket.Argv(); !errors.Is(err, cephgate.ErrTicketOld) {
			t.Fatalf("after 21 s: %v", err)
		}
	})
}

// keeper keeps the ticket it gets, as a runner that is still connecting.
type keeper struct {
	*gatetest.Model
	ticket *cephgate.Ticket
}

func (k *keeper) Write(_ context.Context, tk *cephgate.Ticket, _ cephcmd.Limits) (cephcmd.Output, error) {
	k.ticket = tk
	return cephcmd.Output{}, nil
}

// The kill switch set after the gate judged stops the write: a runner that takes the ticket then gets no vector.
func TestTheKillSwitchStopsATicketAlreadyGiven(t *testing.T) {
	k := &keeper{Model: gatetest.Hosts(1, 4, 1)}
	if _, err := cephgate.Send(context.Background(), k, cephcmd.Tentacle, must(t)(cephgate.SetFlag(cephcmd.FlagNoScrub))); err != nil {
		t.Fatal(err)
	}
	t.Setenv(cephgate.OffVariable, "1")
	if argv, err := k.ticket.Argv(); !errors.Is(err, cephgate.ErrNoTicket) {
		t.Fatalf("%q %v", argv, err)
	}
}

// An out and an in by somebody else between the status and the OSD map keep the counts equal, but the status is of the
// moment before them: its time of the last in or out and its counts of moving data are old. The status is read once
// more after the OSD map, and the write is refused (GuardReader's case: out osd.3, in osd.15 between the reads).
func TestAnOutAndAnInBetweenTheReadsAreSeen(t *testing.T) {
	m := gatetest.Hosts(1, 4, 4)
	m.OSDs[15].In = false
	m.Settle()
	m.OnRead = func(n cephcmd.Name, count int) {
		if n == cephcmd.CmdOSDDump && count == 1 {
			m.OSDs[3].In, m.OSDs[15].In = false, true
			m.InSince, m.Misplaced = time.Now(), 5000
			m.Epoch++
		}
	}
	_, err := cephgate.Send(context.Background(), m, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{8})))
	refused(t, err, "went in or out while the change was judged")
	if len(m.Writes) != 0 {
		t.Fatalf("written: %v", m.Writes)
	}
}

// lossy is a runner whose write number lose reaches the cluster, and whose answer is lost.
type lossy struct {
	*gatetest.Model
	n, lose int
}

func (l *lossy) Write(ctx context.Context, tk *cephgate.Ticket, lim cephcmd.Limits) (cephcmd.Output, error) {
	l.n++
	out, err := l.Model.Write(ctx, tk, lim)
	if err == nil && l.n == l.lose {
		return cephcmd.Output{}, fmt.Errorf("connection lost: %w", cephcmd.ErrTransport)
	}
	return out, err
}

// A command of a change of several OSDs that was sent and whose answer was lost is neither sent nor not sent: Stopped
// names it apart, and the rest is not sent.
func TestALostAnswerInTheMiddleIsNotKnown(t *testing.T) {
	m := gatetest.Hosts(1, 4, 4)
	l := &lossy{Model: m, lose: 2}
	_, err := cephgate.Send(context.Background(), l, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{0, 1, 2})))
	var stopped *cephgate.Stopped
	if !errors.As(err, &stopped) || !slices.Equal(stopped.Sent, []int32{0}) || !slices.Equal(stopped.Unknown, []int32{1}) || !slices.Equal(stopped.Rest, []int32{2}) {
		t.Fatalf("%#v", err)
	}
	if len(m.Writes) != 2 || !strings.Contains(err.Error(), "osd.1 was sent, but its answer was lost") {
		t.Fatalf("%v, %v", err, m.Writes)
	}
}

// A bucket of CRUSH weight 0 takes no data, whatever the weights of the OSDs under it.
func TestAHostOfWeightZeroIsNoPlace(t *testing.T) {
	m := gatetest.Hosts(1, 4, 1)
	m.WeightlessHosts = []string{"host02", "host03"}
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "places its min_size needs")
}

// Weight sets (choose_args) change where CRUSH puts data, and the gate does not read them: an out is refused.
func TestWeightSetsRefuseAnOut(t *testing.T) {
	m := gatetest.Hosts(1, 4, 2)
	m.WeightSets = true
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "weight sets")
	if err := send(t, m, must(t)(cephgate.SetFlag(cephcmd.FlagNoScrub))); err != nil {
		t.Fatal(err)
	}
}

// A command whose answer was lost on the first OSD is not known either: Stopped names it, the rest was not sent. Also
// for a change of one OSD.
func TestALostAnswerOnTheFirstOSDIsNotKnown(t *testing.T) {
	for _, ids := range [][]int32{{0, 1, 2}, {0}} {
		m := gatetest.Hosts(1, 4, 4)
		_, err := cephgate.Send(context.Background(), &lossy{Model: m, lose: 1}, cephcmd.Tentacle, must(t)(cephgate.Out(ids)))
		var stopped *cephgate.Stopped
		if !errors.As(err, &stopped) || len(stopped.Sent) != 0 || !slices.Equal(stopped.Unknown, []int32{0}) || !slices.Equal(stopped.Rest, ids[1:]) || len(m.Writes) != 1 {
			t.Fatalf("%v: %#v, %v", ids, err, m.Writes)
		}
	}
}

// A status behind the OSD map in both of its reads says the same twice, but counts other OSDs in than the map: refused.
func TestAStatusBehindTheMapInBothReadsIsRefused(t *testing.T) {
	m := gatetest.Hosts(1, 4, 4)
	m.OSDs[3].In = false
	m.StatusInLag = 1
	_, err := cephgate.Send(context.Background(), m, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{8})))
	refused(t, err, "The status counts other OSDs up or in than the OSD map")
	if len(m.Writes) != 0 {
		t.Fatalf("written: %v", m.Writes)
	}
}

// Weight sets are judged from the CRUSH map read for each OSD's own approval: weight sets that appear after the first
// OSD stop the rest.
func TestWeightSetsAppearingBetweenTwoOSDsStopTheRest(t *testing.T) {
	m := gatetest.Hosts(1, 4, 4)
	m.OnRead = func(n cephcmd.Name, count int) {
		if n == cephcmd.CmdOSDCrushDump && count == 2 {
			m.WeightSets = true
		}
	}
	_, err := cephgate.Send(context.Background(), m, cephcmd.Tentacle, must(t)(cephgate.Out([]int32{0, 1, 2})))
	var stopped *cephgate.Stopped
	if !errors.As(err, &stopped) || !slices.Equal(stopped.Sent, []int32{0}) || !slices.Equal(stopped.Rest, []int32{1, 2}) || len(m.Writes) != 1 {
		t.Fatalf("%v, %v", err, m.Writes)
	}
	refused(t, stopped.Err, "weight sets")
}

// With more protections off than the limit (several processes set flags at once), every set and out is refused, and
// clearing a flag stays possible.
func TestFlagsOverTheLimitRefuseSetsAndOuts(t *testing.T) {
	m := gatetest.Hosts(1, 4, 2)
	m.Flags = []string{"nobackfill", "noout", "norebalance"}
	refused(t, send(t, m, must(t)(cephgate.SetFlag(cephcmd.FlagNoScrub))), "The flags set now break the limits: 3 of noout, norebalance, nobackfill and norecover are set at once")
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{0}))), "Clear nobackfill first")
	// The words are of the flags that are set, not of the flag that a person sets.
	m.Flags = []string{"nobackfill", "noout"}
	err := send(t, m, must(t)(cephgate.SetFlag(cephcmd.FlagNoScrub)))
	refused(t, err, "The flags set now break the limits: noout is set together with norecover or nobackfill")
	refused(t, err, "Clear nobackfill first")
	if strings.Contains(err.Error(), "Setting noout") {
		t.Fatal(err)
	}
	if err := send(t, m, must(t)(cephgate.UnsetFlag(cephcmd.FlagNoBackfill))); err != nil {
		t.Fatal(err)
	}
}

// An OSD of CRUSH weight 0 holds no data: it does not keep its class in. With the other OSD of the class at weight 0,
// the out of the last weighted one is refused.
func TestAnOSDOfWeightZeroDoesNotKeepItsClass(t *testing.T) {
	m := gatetest.Hosts(1, 8, 2)
	m.OSDs[6].Class, m.OSDs[7].Class = "ssd", "ssd"
	m.OSDs[7].Weightless = true
	refused(t, send(t, m, must(t)(cephgate.Out([]int32{6}))), "class ssd")
}
