package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
)

// The gate judges on the cluster as it reads it, whatever the dry run said: a write that the dry run allows and the
// limits do not is refused, and nothing is sent.
func TestTheGateHasTheLastWord(t *testing.T) {
	h, w, s := startWrites(t, changesFile)
	// noout is set on the fixture: nobackfill with it would leave a failed OSD in and its data not rebuilt. The dry run
	// that a person sees says so, in the gate's words, and offers no run.
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "nobackfill"})
	const why = "Setting noout together with norecover or nobackfill leaves a failed OSD in and its data not rebuilt. Clear one first."
	if len(p.Blockers) != 1 || p.Blockers[0] != why || p.Revision != "" {
		t.Fatalf("the dry run does not say what the gate refuses: %+v", p)
	}
	// A run whose dry run did not see it (the plan alone, as if the cluster changed after the dry run) is refused by the
	// gate with the same words, and nothing is sent.
	pl, _, err := s.planChange(context.Background(), changeRequest{action: actionSetFlag, flag: cephcmd.FlagNoBackfill})
	if err != nil || len(pl.blockers) != 0 {
		t.Fatalf("%v %v", err, pl.blockers)
	}
	_, err = run(t, h, s, actionSetFlag, map[string]any{"flag": "nobackfill"}, pl.revision)
	if codeOf(err) != "CONFLICT" || !strings.Contains(err.Error(), "Refused by the change limits") || !strings.Contains(err.Error(), why) || !resource.IsWriteRefused(err) {
		t.Fatalf("%v", err)
	}
	if w.sent != 0 {
		t.Fatalf("%d writes were sent", w.sent)
	}
	// The kill switch is stronger than the file: no change is offered or run.
	t.Setenv(cephgate.OffVariable, "1")
	_ = sdkPreview(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"})
	if _, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "noscrub"}, "x"); codeOf(err) != "FORBIDDEN" || w.sent != 0 {
		t.Fatalf("%v, %d sent", err, w.sent)
	}
}

// sdkPreview is the dry run; with the kill switch on it is refused.
func sdkPreview(t *testing.T, h *harness, s *session, action string, input map[string]any) error {
	t.Helper()
	_, err := h.provider.previewChange(context.Background(), s, changeReq(t, s, action, input))
	if codeOf(err) != "FORBIDDEN" {
		t.Fatalf("the dry run with the switch on: %v", err)
	}
	return err
}

// writesOf are the writes a change request names, as the planners build them.
func writesOf(c changeRequest) (cephgate.Write, error) {
	switch c.action {
	case actionSetFlag:
		return cephgate.SetFlag(c.flag)
	case actionUnsetFlag:
		return cephgate.UnsetFlag(c.flag)
	case actionOutOSDs:
		return cephgate.Out(c.osds)
	case actionInOSDs:
		return cephgate.In(c.osds)
	}
	return cephgate.Write{}, errors.New("no write")
}

// From the input of the host to the vector that the fake ceph program gets: whatever the host sends, what reaches the
// cluster is a write that the judge of the gate's tests reads and allows on the model, and no pool of the model stops.
func FuzzHostInputToArgv(f *testing.F) {
	for _, seed := range []struct {
		action, input, name string
	}{
		{actionOutOSDs, `{"osds":[0,1,2]}`, ""}, {actionOutOSDs, `{"osds":[0,4,8]}`, ""}, {actionInOSDs, `{"osds":[3]}`, ""},
		{actionSetFlag, `{"flag":"noout"}`, ""}, {actionSetFlag, `{"flag":"pause"}`, ""}, {actionUnsetFlag, `{"flag":"noout","revision":"x"}`, ""},
		{actionOSDOut, `{}`, "osd.3"}, {actionOSDOut, `null`, "osd.any"}, {actionOSDIn, `{}`, "osd.-1"}, {actionOutOSDs, `{"osds":["any"]}`, ""},
		{actionOutOSDs, `{"osds":[1.5]}`, ""}, {actionOutOSDs, `{"osds":[0,1,2,3,4,5,6,7]}`, ""}, {actionOutOSDs, `{"osds":[1e10]}`, ""},
		{actionRemoveLeftover, `{}`, ""}, {"purge", `{"osds":[1]}`, ""},
	} {
		f.Add(seed.action, []byte(seed.input), seed.name)
	}
	f.Fuzz(func(t *testing.T, action string, input []byte, name string) {
		var v resource.Value
		if json.Valid(input) {
			var err error
			if v, err = resource.JSONToValue(input); err != nil {
				return
			}
		}
		req := resource.ActionRequest{Action: action, Input: v, Reference: resource.ResourceReference{Address: resource.ResourceAddress{ID: name}}}
		c, err := readChange(req)
		if err != nil {
			return
		}
		w, err := writesOf(c)
		if err != nil {
			return
		}
		m := gatetest.Hosts(1, 4, 3)
		judge, before := m.Copy(), m.Take()
		_, _ = cephgate.Send(context.Background(), m, cephcmd.Tentacle, w)
		for _, argv := range m.Writes {
			cmd, ok := gatetest.Read(argv)
			if !ok {
				t.Fatalf("the judge cannot read %q", argv)
			}
			if ok, why := judge.Permitted(cmd); !ok {
				t.Fatalf("%q: %s", argv, why)
			}
		}
		if err := m.Invariants(m.Settled(), before); err != nil {
			t.Fatal(err)
		}
	})
}

// The dry run that a person sees already says what the gate would refuse, in the gate's words: no change is offered
// and then refused for a limit that the dry run did not tell.
func TestThePreviewSaysWhatTheGateRefuses(t *testing.T) {
	// As recorded, osd.8 is out and placement groups are degraded: a new out waits.
	h, w, s := startWrites(t, changesFile)
	p := previewOf(t, h, s, actionOutOSDs, map[string]any{"osds": osdIDs(11)})
	if !slices.ContainsFunc(p.Blockers, func(b string) bool {
		return strings.HasPrefix(b, "The cluster has not finished moving or repairing data") && strings.Contains(b, "and osd.8 is out.")
	}) || p.Revision != "" {
		t.Fatalf("%+v", p.Blockers)
	}
	// More than 4 OSDs are not even planned.
	if _, err := h.provider.previewChange(context.Background(), s, changeReq(t, s, actionOutOSDs, map[string]any{"osds": osdIDs(1, 2, 4, 5, 6)})); codeOf(err) == "" || !strings.Contains(err.Error(), "more than 4") {
		t.Fatalf("%v", err)
	}
	if w.sent != 0 {
		t.Fatalf("%d writes were sent", w.sent)
	}
	// With the data settled: OSDs of two hosts at once are two failure domains.
	h, w, s = startWrites(t, changesFile, settled)
	simpleRules(w)
	p = previewOf(t, h, s, actionOutOSDs, map[string]any{"osds": osdIDs(11, 30)})
	if !slices.ContainsFunc(p.Blockers, func(b string) bool { return strings.Contains(b, "At most one failure domain at a time.") }) || p.Revision != "" {
		t.Fatalf("%+v", p.Blockers)
	}
	// The plan read of the page gives the same blockers.
	v, err := h.provider.planChangeAction(context.Background(), s, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"},
		Input: mustValue(t, map[string]any{"action": actionOutOSDs, "osds": osdIDs(11, 30)})})
	if err != nil || !strings.Contains(fmt.Sprint(v), "At most one failure domain at a time.") {
		t.Fatalf("%v %v", v, err)
	}
	if w.sent != 0 {
		t.Fatalf("%d writes were sent", w.sent)
	}
}

// The dry run shows the refusals that the gate added in 0.2.0, in the gate's own words: data that is not clean while no
// OSD is out, and clearing noout while more than 4 OSDs are down and in. (CRUSH weight 0: pkg/cephgate, where Check and
// Send are compared.)
func TestThePreviewSaysTheNewRefusalsOfTheGate(t *testing.T) {
	// No OSD is out, and the recorded placement groups are degraded.
	h, _, s := startWrites(t, changesFile, func(w *cephWrites) { setOSD(w, []int{8}, new(true), nil, "") })
	p := previewOf(t, h, s, actionOutOSDs, map[string]any{"osds": osdIDs(11)})
	if !slices.ContainsFunc(p.Blockers, func(b string) bool {
		return strings.HasPrefix(b, "The cluster has not finished") && strings.Contains(b, "and no OSD is out.")
	}) || p.Revision != "" {
		t.Fatalf("unclean data: %+v", p.Blockers)
	}
	// noout is set, and osd.3 and osd.14 are down and in as recorded: three more make five.
	h, w, s := startWrites(t, changesFile, func(w *cephWrites) {
		w.edit(func(d map[string]any) { d["flags_set"] = append(d["flags_set"].([]any), "noout") })
		setOSD(w, []int{0, 1, 2}, nil, new(false), "")
	})
	p = previewOf(t, h, s, actionUnsetFlag, map[string]any{"flag": "noout"})
	if !slices.ContainsFunc(p.Blockers, func(b string) bool {
		return strings.HasPrefix(b, "5 OSDs are down and in (osd.0, osd.1, osd.2, osd.3 and 1 more)")
	}) || p.Revision != "" {
		t.Fatalf("noout: %+v", p.Blockers)
	}
	if w.sent != 0 {
		t.Fatalf("%d writes were sent", w.sent)
	}
}
