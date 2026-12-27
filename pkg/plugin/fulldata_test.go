package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
)

// TestFullDataThroughTheSDKTransport serves the recorded fixtures of pkg/cephcmd, where every part has data, so that
// usage, I/O, placement groups and monitors reach the records end to end.
func TestFullDataThroughTheSDKTransport(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
	pinned, _ := h.pinned(ctx, t, "full")

	pools, err := h.list(pinned, t, "full", typePool)
	if err != nil || len(pools) != 11 {
		t.Fatalf("pools %d: %v", len(pools), err)
	}
	var rep map[string]any
	for _, p := range pools {
		if b := bodyMap(t, p); b["name"] == "rep_host" {
			rep = b
		}
	}
	if rep == nil || rep["stored"] == nil || rep["max_avail"] == nil {
		t.Fatalf("pool usage missing: %v", rep)
	}
	if io, _ := rep["io"].(map[string]any); fmt.Sprint(io["read_bytes_sec"]) != "1048576" {
		t.Errorf("pool io: %v", rep["io"])
	}
	if unread, _ := rep["unread"].([]any); len(unread) != 0 {
		t.Errorf("every part was read, yet: %v", unread)
	}

	osds, err := h.list(pinned, t, "full", typeOSD)
	if err != nil {
		t.Fatal(err)
	}
	var osd13 map[string]any
	for _, o := range osds {
		if b := bodyMap(t, o); fmt.Sprint(b["id"]) == "13" {
			osd13 = b
		}
	}
	if osd13 == nil || osd13["kb_used"] == nil || osd13["utilization"] == nil || osd13["version"] != "19.2.8" || osd13["pgs"] == nil {
		t.Fatalf("osd.13 usage and metadata: %v", osd13)
	}

	pgs, err := h.list(pinned, t, "full", typePG)
	if err != nil || len(pgs) != 165 {
		t.Fatalf("problem PGs %d: %v", len(pgs), err)
	}
	peered := 0
	for _, pg := range pgs {
		if bodyMap(t, pg)["state"] == "undersized+degraded+peered" {
			peered++
		}
	}
	if peered != 8 {
		t.Errorf("%d inactive PGs, want 8", peered)
	}

	mons, err := h.list(pinned, t, "full", typeMonitor)
	if err != nil || len(mons) != 3 {
		t.Fatalf("mons %d: %v", len(mons), err)
	}
	if b := bodyMap(t, mons[0]); b["in_quorum"] != true {
		t.Errorf("monitor quorum: %v", b)
	}

	clusters, err := h.list(pinned, t, "full", typeCluster)
	if err != nil || len(clusters) != 1 {
		t.Fatalf("cluster: %v", err)
	}
	c := bodyMap(t, clusters[0])
	if health, _ := c["health"].(map[string]any); health["status"] != "HEALTH_WARN" {
		t.Errorf("health %v", c["health"])
	}
	if counts, _ := c["counts"].(map[string]any); counts["mons"] == nil || counts["problem_pgs"] == nil {
		t.Errorf("counts %v", c["counts"])
	}

	session, _ := h.sessionOf(t, "full")
	snap, _ := session.current()
	used := metricResults(snap, sdkMetricQuery("osd.13", typeOSD, "used"))
	if used.Results[0].Status != statusOK || used.Results[0].Value == nil {
		t.Errorf("OSD usage metric: %+v", used.Results[0])
	}

	next := resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionNextActions, Input: mustValue(t, map[string]any{})}
	value, err := h.client.Action(pinned, next)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(value)
	for _, code := range []string{"OSD_DOWN", "OSDMAP_FLAGS", "ceph osd unset noout"} {
		if !json.Valid(raw) || !containsBytes(raw, code) {
			t.Errorf("next actions lack %q", code)
		}
	}
	survival := resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionSurvival, Input: mustValue(t, map[string]any{"pool": "rep_host"})}
	value, err = h.client.Action(pinned, survival)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(value)
	if !containsBytes(raw, `verified`) {
		t.Errorf("survival is not verified against the fixture's PG list: %s", raw[:min(len(raw), 300)])
	}
	if _, err := h.client.StopConnection(ctx, "full"); err != nil {
		t.Fatal(err)
	}
}

func containsBytes(b []byte, s string) bool { return contains(string(b), s) }

// TestAnalysisDoesNotHoldCallers: one analysis runs per snapshot without a lock held; a caller whose context ends
// leaves at once, the others get the shared result.
func TestAnalysisDoesNotHoldCallers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &session{life: ctx}
	release := make(chan struct{})
	var runs atomic.Int32
	compute := func(context.Context) (*analysis.Report, error) {
		runs.Add(1)
		<-release
		return &analysis.Report{Seq: 7}, nil
	}
	short, stop := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer stop()
	start := time.Now()
	if _, err := await(short, s, &s.reports.rep, 7, compute); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short caller: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("a caller waited for the analysis past its deadline")
	}
	var wg sync.WaitGroup
	results := make([]*analysis.Report, 3)
	for i := range results {
		wg.Go(func() { results[i], _ = await(context.Background(), s, &s.reports.rep, 7, compute) })
	}
	time.Sleep(20 * time.Millisecond)
	// The lock is free while the analysis runs: another snapshot's check can start.
	checkDone := make(chan struct{})
	go func() {
		await(context.Background(), s, &s.reports.check, 7, func(context.Context) (*analysis.PlacementCheck, error) {
			return &analysis.PlacementCheck{}, nil
		})
		close(checkDone)
	}()
	select {
	case <-checkDone:
	case <-time.After(2 * time.Second):
		t.Fatal("the cache lock is held while an analysis runs")
	}
	close(release)
	wg.Wait()
	for _, r := range results {
		if r == nil || r.Seq != 7 {
			t.Fatalf("results %v", results)
		}
	}
	if n := runs.Load(); n != 1 {
		t.Fatalf("analysis ran %d times", n)
	}
	// A newer snapshot starts a new analysis; a failed one is retried.
	failing := func(context.Context) (*analysis.Report, error) { runs.Add(1); return nil, errors.New("boom") }
	if _, err := await(context.Background(), s, &s.reports.rep, 8, failing); err == nil {
		t.Fatal("error lost")
	}
	if _, err := await(context.Background(), s, &s.reports.rep, 8, compute); err != nil || runs.Load() != 3 {
		t.Fatalf("failed analysis not retried: %v, %d runs", err, runs.Load())
	}
}
