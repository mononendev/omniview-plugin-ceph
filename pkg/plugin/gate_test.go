package plugin

import (
	"context"
	"encoding/json"
	"errors"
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
	// noout is set on the fixture: nobackfill with it would leave a failed OSD in and its data not rebuilt.
	p := previewOf(t, h, s, actionSetFlag, map[string]any{"flag": "nobackfill"})
	if len(p.Blockers) != 0 {
		t.Fatalf("the dry run refuses already: %v", p.Blockers)
	}
	_, err := run(t, h, s, actionSetFlag, map[string]any{"flag": "nobackfill"}, p.Revision)
	if codeOf(err) != "CONFLICT" || !strings.Contains(err.Error(), "Refused by the change limits") || !resource.IsWriteRefused(err) {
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
