package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/omniviewdev/plugin-sdk/pkg/link"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"github.com/omniviewdev/plugin-sdk/pkg/types"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
)

func TestPluginThroughTheSDKTransport(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Connect: the clusters of both files, the id of the Proxmox VE cluster as that plugin gives it.
	connections, err := h.client.LoadConnections(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, c := range connections {
		ids[c.ID] = true
	}
	if len(connections) != 4 || !ids["lab"] || !ids["home"] || !ids["kube"] || !ids["full"] {
		t.Fatalf("connections: %v", ids)
	}
	if _, err := h.client.StartConnection(ctx, "kube"); err == nil || codeOf(err) != "CONNECTION_ERROR" || !strings.Contains(err.Error(), "~/.kube/none.yaml does not exist") {
		t.Fatalf("a Rook cluster whose kubeconfig is missing says so: %v", err)
	}
	if status, err := h.client.StartConnection(ctx, "lab"); err != nil || status.Status != types.ConnectionStatusConnected {
		t.Fatalf("start: %+v %v", status, err)
	}
	h.waitAllRead(t, "lab")

	// The catalog holds every type, the identity of the cluster, and the key that the connection holds.
	pinned, catalog := h.pinned(ctx, t, "lab")
	if len(catalog.Types) != len(kinds) {
		t.Fatalf("%d types", len(catalog.Types))
	}
	if len(catalog.ConnectionKeys) != 1 || catalog.ConnectionKeys[0] != (link.ConnectionKey{Kind: link.KindCephFSID, Value: testFSID}) {
		t.Fatalf("connection keys: %+v", catalog.ConnectionKeys)
	}
	for _, ty := range catalog.Types {
		if len(ty.Environment) != 1 || ty.Environment[0].ID != testFSID {
			t.Errorf("%s has no identity: %+v", ty.Type, ty.Environment)
		}
	}
	snapshot, err := h.client.GetConnectionMetadata(ctx, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if entry := snapshot.Entries[FactFSID]; entry.Value != testFSID {
		t.Errorf("connection metadata %+v", snapshot.Entries)
	}

	// List and get.
	pools, err := h.list(pinned, t, "lab", typePool)
	if err != nil || len(pools) != 11 {
		t.Fatalf("pools %d: %v", len(pools), err)
	}
	pool := bodyMap(t, pools[0])
	if keys, _ := pool["keys"].(map[string]any); keys["pool"] != testFSID+"/"+pool["name"].(string) {
		t.Errorf("a pool holds ceph.pool: %v", pool["keys"])
	}
	if _, absent := pool["stored"]; absent {
		t.Error("usage was not read, so a pool has no stored member, not zero")
	}
	unread, _ := pool["unread"].([]any)
	if len(unread) == 0 {
		t.Error("a pool says which parts were not read")
	}
	got, err := h.client.Get(pinned, resource.GetRequest{Route: resource.AccessRoute{Connection: "lab"}, Reference: pools[0].Reference, Representation: representationID})
	if err != nil || got.Reference.Address.ID != pools[0].Reference.Address.ID {
		t.Fatalf("get: %v", err)
	}
	if _, err := h.client.Get(pinned, resource.GetRequest{Route: resource.AccessRoute{Connection: "lab"}, Reference: reference(target("lab", typePool, nil), "999"), Representation: representationID}); codeOf(err) != "NOT_FOUND" {
		t.Errorf("a pool that does not exist: %v", err)
	}
	osds, err := h.list(pinned, t, "lab", typeOSD)
	if err != nil || len(osds) != 36 {
		t.Fatalf("osds %d: %v", len(osds), err)
	}
	if hosts, err := h.list(pinned, t, "lab", typeHost); err != nil || len(hosts) == 0 {
		t.Fatalf("hosts: %v", err)
	}
	clusters, err := h.list(pinned, t, "lab", typeCluster)
	if err != nil || len(clusters) != 1 || clusters[0].Reference.Address.ID != testFSID {
		t.Fatalf("cluster: %v", err)
	}

	// A denied command is denied, not an empty list.
	_, err = h.list(pinned, t, "lab", typePG)
	if codeOf(err) != "FORBIDDEN" || !strings.Contains(err.Error(), "pg dump pgs_brief") {
		t.Fatalf("denied part: %v", err)
	}
	// The capability names the prefix that cephx matches, not the arguments.
	if !strings.Contains(err.Error(), `mgr 'allow command \"pg dump\"'`) || strings.Contains(err.Error(), `\"pg dump pgs_brief\"`) {
		t.Fatalf("denied part asks for %v", err)
	}
	if _, err := h.list(pinned, t, "lab", typeMonitor); codeOf(err) != "FORBIDDEN" {
		t.Fatalf("mons were refused too: %v", err)
	}

	// Watch: a snapshot, then only the record that changed.
	stream, err := h.client.OpenSourceStream(pinned, resource.SourceOpenRequest{
		SessionID: "s1", Generation: "g1", Target: target("lab", typeCluster, resource.QueryScope{}), Mode: resource.SourceModeSnapshotAndUpdates,
		Acquisition: resource.SourceAcquisition{Kind: resource.SourceAcquisitionEnumerate},
		Limits:      resource.SourceLimits{MaxFrameBytes: 1 << 20, MaxBatchItems: 100},
		Binding:     resource.RepresentationBinding{Representation: nativeRepresentation()},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	frames := make(chan resource.SourceFrame, 16)
	go func() {
		for {
			frame, err := stream.Recv()
			if err != nil {
				close(frames)
				return
			}
			frames <- frame
		}
	}()
	next := func(what string) resource.SourceFrame {
		select {
		case f, ok := <-frames:
			if !ok {
				t.Fatalf("the source ended before %s", what)
			}
			return f
		case <-time.After(20 * time.Second):
			t.Fatalf("no frame for %s", what)
		}
		return resource.SourceFrame{}
	}
	var snapshotFrame resource.SourceFrame
	for snapshotFrame.Snapshot == nil {
		snapshotFrame = next("the snapshot")
	}
	if len(snapshotFrame.Snapshot.Observations) != 1 {
		t.Fatalf("snapshot of %d records", len(snapshotFrame.Snapshot.Observations))
	}
	for next("the end of the snapshot").SnapshotEnd == nil {
	}
	h.runners["lab"].set(func(f *fakeRunner) { f.readOps = 4242 })
	var change resource.SourceFrame
	for change.Changes == nil {
		change = next("a change")
	}
	if len(change.Changes.Changes) != 1 || change.Changes.Changes[0].Kind != resource.SourceChangeUpsert {
		t.Fatalf("changes: %+v", change.Changes)
	}
	io, _ := bodyOfObservation(t, *change.Changes.Changes[0].Observation)["io"].(map[string]any)
	if client, _ := io["client"].(map[string]any); fmt.Sprint(client["read_ops_sec"]) != "4242" {
		t.Errorf("the change carries the new rate: %v", io)
	}

	// Metrics: the newest snapshot, with the time it was read, and a rate that was not reported is missing.
	session, _ := h.sessionOf(t, "lab")
	snap, _ := session.current()
	response := metricResults(snap, sdkMetricQuery(testFSID, typeCluster, "read_ops", "write_ops", "capacity_total", "nope"))
	byMetric := map[string]string{}
	for _, r := range response.Results {
		byMetric[r.MetricID] = r.Status
		if r.Status == statusOK && (r.Value == nil || r.ObservedAt == nil) {
			t.Errorf("%s: ok without value and time", r.MetricID)
		}
	}
	if byMetric["read_ops"] != statusOK || byMetric["write_ops"] != statusMissing || byMetric["capacity_total"] != statusOK || byMetric["nope"] != statusUnsupported {
		t.Errorf("metric statuses: %v", byMetric)
	}
	osdMetrics := metricResults(snap, sdkMetricQuery("osd.1", typeOSD, "used"))
	if osdMetrics.Results[0].Status != statusDenied && osdMetrics.Results[0].Status != statusUnsupported {
		t.Errorf("OSD usage was not readable and says so: %+v", osdMetrics.Results[0])
	}

	// Actions: read results, with the object name used and not returned.
	actionCtx := pinned
	locate := resource.ActionRequest{Route: resource.AccessRoute{Connection: "lab"}, Action: actionLocateObject, Input: mustValue(t, map[string]any{"pool": pool["name"], "name": "secret-object-name"})}
	value, err := h.client.Action(actionCtx, locate)
	if err != nil {
		t.Fatalf("locate: %v", err)
	}
	raw, _ := json.Marshal(value)
	if strings.Contains(string(raw), "secret-object-name") {
		t.Error("the object name is returned")
	}
	locate.Input = mustValue(t, map[string]any{"pool": "nope", "name": "x"})
	if _, err := h.client.Action(actionCtx, locate); codeOf(err) != "NOT_FOUND" {
		t.Errorf("unknown pool: %v", err)
	}
	locate.Input = mustValue(t, map[string]any{"pool": "rep_host", "name": "x", "extra": 1})
	if _, err := h.client.Action(actionCtx, locate); codeOf(err) != "INVALID_REQUEST" {
		t.Errorf("unknown parameter: %v", err)
	}
	next1 := resource.ActionRequest{Route: resource.AccessRoute{Connection: "lab"}, Action: actionNextActions, Input: mustValue(t, map[string]any{})}
	if _, err := h.client.Action(actionCtx, next1); err != nil {
		t.Errorf("next actions: %v", err)
	}
	explain := resource.ActionRequest{Route: resource.AccessRoute{Connection: "lab"}, Action: actionExplainOSD, Input: mustValue(t, map[string]any{"osd": 3})}
	if _, err := h.client.Action(actionCtx, explain); err != nil {
		t.Errorf("explain osd: %v", err)
	}
	explain.Input = mustValue(t, map[string]any{"osd": 9999})
	if _, err := h.client.Action(actionCtx, explain); codeOf(err) != "NOT_FOUND" {
		t.Errorf("unknown osd: %v", err)
	}

	// A lost connection is a state of the cluster, not a failure of the reads.
	h.runners["lab"].set(func(f *fakeRunner) { f.down = true })
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, err := h.client.CheckConnection(ctx, "lab")
		if err == nil && status.Status == types.ConnectionStatusUnavailable {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a lost connection is never reported: %+v %v", status, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	var lost resource.SourceFrame
	for lost.Changes == nil {
		lost = next("the lost state")
	}
	if connection, _ := bodyOfObservation(t, *lost.Changes.Changes[0].Observation)["connection"].(map[string]any); connection["state"] != "lost" {
		t.Errorf("the cluster record says: %v", connection)
	}
	if again, err := h.list(pinned, t, "lab", typePool); err != nil || len(again) != 11 {
		t.Errorf("the last data is still served while the connection is lost: %d %v", len(again), err)
	}

	// Stop: the runner is closed, the session is gone.
	runner := h.runners["lab"]
	runner.set(func(f *fakeRunner) { f.down = false })
	if _, err := h.client.StopConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	if !runner.isClosed() {
		t.Error("the runner of a stopped connection is closed")
	}
	if _, ok := h.sessions().get("lab"); ok {
		t.Error("a stopped connection leaves its session registered")
	}
	if _, err := h.list(pinned, t, "lab", typePool); err == nil {
		t.Error("a stopped connection serves no list")
	}
}

func TestDeniedStatusRefusesTheStart(t *testing.T) {
	h := newHarness(t)
	h.runners["lab"].set(func(f *fakeRunner) { f.deny[cephcmd.CmdStatus] = true })
	if _, err := h.client.LoadConnections(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := h.client.StartConnection(context.Background(), "lab")
	if codeOf(err) != "CONNECTION_ERROR" || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("a refused status: %v", err)
	}
	if !h.runners["lab"].isClosed() {
		t.Error("the runner of a failed start is closed")
	}
}

// The status that proved the cluster is its first read: a cluster that answers it starts, and one that is gone right
// after is lost in the snapshots that follow.
func TestAClusterLostRightAfterTheFirstReadStartsAndIsShownLost(t *testing.T) {
	h := newHarness(t)
	// Probe reads `status` (the one call that is answered) and every call after it fails.
	h.runners["lab"].set(func(f *fakeRunner) { f.downAfter = 2 })
	if _, err := h.client.LoadConnections(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(context.Background(), "lab"); err != nil {
		t.Fatalf("a cluster that answered its first read does not start: %v", err)
	}
	s, ok := h.sessions().get("lab")
	if !ok {
		t.Fatal("no session")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if snap := s.cluster.Latest(); snap != nil && snap.Conn.State == cluster.ConnLost {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cluster is not shown lost: %+v", s.cluster.Latest().Conn)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
