package plugin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// TestPausedClusterIsSaidWithWhatSurvives: `ceph osd set pause` stops all client I/O, so an answer about what survives
// or what a loss does must say so beside its verdicts, and the cluster record holds the flags that a page names.
func TestPausedClusterIsSaidWithWhatSurvives(t *testing.T) {
	h := newHarness(t)
	h.runners["home"].set(func(f *fakeRunner) {
		var dump map[string]any
		if err := json.Unmarshal(f.maps[cephcmd.CmdOSDDump], &dump); err != nil {
			t.Fatal(err)
		}
		dump["flags"], dump["flags_set"] = "pauserd,pausewr", []string{"pauserd", "pausewr"}
		raw, err := json.Marshal(dump)
		if err != nil {
			t.Fatal(err)
		}
		f.maps[cephcmd.CmdOSDDump] = raw
	})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "home"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "home")
	pinned, _ := h.pinned(ctx, t, "home")
	for _, req := range []resource.ActionRequest{
		{Action: actionSurvival, Input: mustValue(t, map[string]any{})},
		{Action: actionSurvival, Input: mustValue(t, map[string]any{"pool": "rep_host"})},
		{Action: actionSimulateLoss, Input: mustValue(t, map[string]any{"mode": "outage", "osds": []any{0}})},
	} {
		req.Route = resource.AccessRoute{Connection: "home"}
		value, err := h.client.Action(pinned, req)
		if err != nil {
			t.Fatalf("%s: %v", req.Action, err)
		}
		native, err := resource.NativeFromValue(value)
		if err != nil {
			t.Fatal(err)
		}
		stopped, _ := native.(map[string]any)["io_stopped"].(string)
		if !strings.Contains(stopped, "pauserd") || !strings.Contains(stopped, "pausewr") {
			t.Errorf("%s: io_stopped is %q", req.Action, stopped)
		}
	}
	clusters, err := h.list(pinned, t, "home", typeCluster)
	if err != nil || len(clusters) != 1 {
		t.Fatalf("cluster: %v", err)
	}
	raw, _ := json.Marshal(bodyMap(t, clusters[0])["flags"])
	if !contains(string(raw), "pauserd", "pausewr") {
		t.Errorf("flags of the cluster record: %s", raw)
	}
}
