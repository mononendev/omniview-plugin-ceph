package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

// TestPlacementActionsThroughTheSDKTransport asks the placement questions as a window does. The SDK's controller
// checks each input and each answer against the schemas of the action.
func TestPlacementActionsThroughTheSDKTransport(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "full")
	pinned, _ := h.pinned(ctx, t, "full")
	call := func(action string, input map[string]any) (map[string]any, error) {
		value, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: action, Input: mustValue(t, input)})
		if err != nil {
			return nil, err
		}
		native, err := resource.NativeFromValue(value)
		if err != nil {
			t.Fatal(err)
		}
		return native.(map[string]any), nil
	}

	shelf := map[string]any{"name": "shelf A", "osds": []int{0, 6, 12}}
	loss, err := call(actionSimulateLoss, map[string]any{"mode": "permanent", "osds": []int{1}, "buckets": []string{"host00"}, "groups": []any{shelf}})
	if err != nil {
		t.Fatal(err)
	}
	// host00 holds osd.0 to osd.5 in two shelf buckets; the group adds two more.
	if fmt.Sprint(loss["osds"]) != "8" || len(loss["targets"].([]any)) != 3 || len(loss["pools"].([]any)) != 11 || loss["recovery"] == nil {
		t.Errorf("loss: osds %v targets %v", loss["osds"], loss["targets"])
	}
	// The caller says that other OSDs may be on the disks: the answer repeats it.
	partial, err := call(actionSimulateLoss, map[string]any{"mode": "permanent", "groups": []any{shelf}, "other_osds_may_be_on_the_disks": true})
	if err != nil || partial["other_osds_may_be_on_the_disks"] != true {
		t.Errorf("other OSDs may be on the disks: %v %v", partial["other_osds_may_be_on_the_disks"], err)
	}
	if loss["other_osds_may_be_on_the_disks"] != nil {
		t.Errorf("not asked: %v", loss["other_osds_may_be_on_the_disks"])
	}
	outage, err := call(actionSimulateLoss, map[string]any{"mode": "outage", "buckets": []string{"host00"}})
	if err != nil {
		t.Fatal(err)
	}
	if outage["verdict"] == "data_lost" || outage["recovery"] != nil {
		t.Errorf("an outage loses no data and has no recovery: %v", outage["verdict"])
	}

	located, err := call(actionLocatePG, map[string]any{"pg": "1.0"})
	if err != nil || located["pg"] != "1.0" || len(located["crush"].([]any)) == 0 {
		t.Errorf("locate pg: %v %v", located, err)
	}
	placed, err := call(actionPoolPlacement, map[string]any{"pool": "rep_host"})
	if err != nil || placed["source"] != "cluster" || len(placed["osds"].([]any)) == 0 {
		t.Errorf("pool placement: %v %v", placed, err)
	}
	explained, err := call(actionExplainOSD, map[string]any{"osd": 3})
	if err != nil {
		t.Fatal(err)
	}
	config, _ := explained["config"].(map[string]any)
	if config["state"] != "ok" || len(config["options"].([]any)) == 0 {
		t.Errorf("config %v", config)
	}
	// This connection did not opt in to configuration values.
	for _, o := range config["options"].([]any) {
		if option := o.(map[string]any); option["value"] != nil || option["value_hidden"] != true {
			t.Errorf("a value without the opt-in: %v", option)
		}
	}

	for name, c := range map[string]struct {
		action string
		input  map[string]any
		code   string
	}{
		"nothing lost":      {actionSimulateLoss, map[string]any{"mode": "outage"}, "INVALID_INPUT"},
		"unknown bucket":    {actionSimulateLoss, map[string]any{"mode": "outage", "buckets": []string{"nope"}}, "NOT_FOUND"},
		"unknown osd":       {actionSimulateLoss, map[string]any{"mode": "outage", "osds": []int{4000}}, "NOT_FOUND"},
		"many buckets":      {actionSimulateLoss, map[string]any{"mode": "outage", "buckets": strings.Split(strings.Repeat("host00,", 1000)+"host00", ",")}, "INVALID_INPUT"},
		"long name":         {actionSimulateLoss, map[string]any{"mode": "outage", "groups": []any{map[string]any{"name": strings.Repeat("x", 257), "osds": []int{1}}}}, "INVALID_INPUT"},
		"unknown pg":        {actionLocatePG, map[string]any{"pg": "1.ffff"}, "NOT_FOUND"},
		"not a pg":          {actionLocatePG, map[string]any{"pg": "pool"}, "NOT_FOUND"},
		"unknown pool":      {actionPoolPlacement, map[string]any{"pool": "nope"}, "NOT_FOUND"},
		"mode not known":    {actionSimulateLoss, map[string]any{"mode": "fire", "osds": []int{1}}, "INVALID_REQUEST"},
		"group without osd": {actionSimulateLoss, map[string]any{"mode": "outage", "groups": []any{map[string]any{"name": "x"}}}, "INVALID_REQUEST"},
		"others not a bool": {actionSimulateLoss, map[string]any{"mode": "outage", "osds": []int{1}, "other_osds_may_be_on_the_disks": "yes"}, "INVALID_REQUEST"},
	} {
		if _, err := call(c.action, c.input); codeOf(err) != c.code {
			t.Errorf("%s: %v (%s), want %s", name, err, codeOf(err), c.code)
		}
	}
}

// TestOneSimulationAtATime: a second caller waits, and one that gives up leaves the place to others.
func TestOneSimulationAtATime(t *testing.T) {
	life, stop := context.WithCancel(context.Background())
	defer stop()
	s := &session{life: life, changed: make(chan struct{}), simulations: make(chan struct{}, 1)}
	s.publish(&cluster.Snapshot{Seq: 1})
	loss, err := lossRequest(mustValue(t, map[string]any{"mode": "outage", "osds": []int{1}}))
	if err != nil {
		t.Fatal(err)
	}
	s.simulations <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := s.simulate(ctx, loss); ctx.Err() == nil || err == nil {
		t.Errorf("a caller does not wait for the running simulation: %v", err)
	}
	<-s.simulations
	if _, err := s.simulate(context.Background(), loss); codeOf(placementError(err)) != "UNAVAILABLE" {
		t.Errorf("a cluster without maps: %v", err)
	}
	if len(s.simulations) != 0 {
		t.Error("a simulation that ended keeps its place")
	}
	s.simulations <- struct{}{}
	stop()
	if _, err := s.simulate(context.Background(), loss); err == nil {
		t.Error("a closed session still waits")
	}
}

// Every list of an answer is a list, never null, which the schema of the action would not accept.
func TestSimulationHasNoNull(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "lab")
	s, _ := h.sessionOf(t, "lab")
	for _, mode := range []string{"outage", "permanent"} {
		loss, err := lossRequest(mustValue(t, map[string]any{"mode": mode, "osds": []int{3}}))
		if err != nil {
			t.Fatal(err)
		}
		rep, err := s.simulate(ctx, loss)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(rep)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "null") {
			t.Errorf("%s: %s", mode, raw)
		}
	}
}
