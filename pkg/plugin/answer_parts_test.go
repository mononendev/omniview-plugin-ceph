package plugin

import (
	"context"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
)

// TestAnswersNameThePartsTheyUse: a page tells an answer that is late from one that lacks a part for good by the parts
// that the answer was computed from. The answer names them, so that no page keeps a list of its own.
func TestAnswersNameThePartsTheyUse(t *testing.T) {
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
	for action, want := range map[string]struct {
		input map[string]any
		parts []string
	}{
		actionSurvival:      {map[string]any{}, []string{"osdmap", "pgs"}},
		actionLocatePG:      {map[string]any{"pg": "1.0"}, []string{"osdmap", "pgs"}},
		actionPoolPlacement: {map[string]any{"pool": "rep_host"}, []string{"osdmap", "pgs"}},
		actionSimulateLoss:  {map[string]any{"mode": "outage", "osds": []any{0}}, []string{"osdmap", "pgs", "pg_details", "usage", "pool_usage"}},
		// The monitors (MON_DOWN) and the devices too.
		actionNextActions: {map[string]any{}, []string{"status", "health", "osdmap", "pgs", "usage", "pool_usage", "balancer", "crashes", "mons", "devices"}},
		// The reasons of an OSD come from the health checks and the crash reports too.
		actionExplainOSD: {map[string]any{"osd": 3}, []string{"status", "health", "osdmap", "pgs", "usage", "metadata", "config", "devices", "crashes"}},
	} {
		value, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: action, Input: mustValue(t, want.input)})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		native, err := resource.NativeFromValue(value)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := native.(map[string]any)["data"].(map[string]any)
		parts, _ := data["parts"].([]any)
		used := map[string]bool{}
		for _, p := range parts {
			used[p.(string)] = true
		}
		if len(used) != len(want.parts) {
			t.Errorf("%s names %v, want %v", action, parts, want.parts)
		}
		for _, p := range want.parts {
			if !used[p] {
				t.Errorf("%s does not name %s", action, p)
			}
		}
	}
}
