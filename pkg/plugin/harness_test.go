package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goplugin "github.com/hashicorp/go-plugin"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	resourceplugin "github.com/omniviewdev/plugin-sdk/pkg/resource/v2/plugin"
	"github.com/omniviewdev/plugin-sdk/pkg/sdk"
	sdkmetric "github.com/omniviewdev/plugin-sdk/pkg/v1/metric"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

const (
	testFSID    = "6d8c3a1e-0b6f-4a8e-9a53-1f2f4c0d7b11"
	fixturesDir = "../placement/testdata/vectors/osdmaps/shelves_healthy"
)

// fakeRunner is a throwaway cephcmd.Runner: the OSD map, CRUSH map and OSD tree of a fixture, a `status` that follows
// its fields, a refusal of whatever is listed in deny, and "no valid command" for the rest.
type fakeRunner struct {
	mu      sync.Mutex
	maps    map[cephcmd.Name][]byte
	readOps uint64
	deny    map[cephcmd.Name]bool
	down    bool
	// downAfter, when positive, is the number of calls that are answered before the host is gone.
	downAfter int
	closed    bool
	calls     map[cephcmd.Name]int
}

func newFakeRunner(t *testing.T) *fakeRunner {
	t.Helper()
	f := &fakeRunner{maps: map[cephcmd.Name][]byte{}, deny: map[cephcmd.Name]bool{}, calls: map[cephcmd.Name]int{}, readOps: 100}
	for name, file := range map[cephcmd.Name]string{
		cephcmd.CmdOSDDump: ".osd_dump.json", cephcmd.CmdOSDCrushDump: ".crush_dump.json", cephcmd.CmdOSDTree: ".osd_tree.json",
	} {
		raw, err := os.ReadFile(fixturesDir + file)
		if err != nil {
			t.Fatal(err)
		}
		if name == cephcmd.CmdOSDDump {
			var dump map[string]any
			if err := json.Unmarshal(raw, &dump); err != nil {
				t.Fatal(err)
			}
			dump["fsid"] = testFSID
			if raw, err = json.Marshal(dump); err != nil {
				t.Fatal(err)
			}
		}
		f.maps[name] = raw
	}
	return f
}

func (f *fakeRunner) status() []byte {
	var dump struct {
		Epoch uint32           `json:"epoch"`
		OSDs  []map[string]any `json:"osds"`
		Pools []map[string]any `json:"pools"`
	}
	_ = json.Unmarshal(f.maps[cephcmd.CmdOSDDump], &dump)
	doc := map[string]any{
		"fsid":           testFSID,
		"health":         map[string]any{"status": "HEALTH_OK", "checks": map[string]any{}},
		"election_epoch": 5, "quorum": []int{0, 1, 2}, "quorum_names": []string{"a", "b", "c"},
		"monmap": map[string]any{"epoch": 1, "num_mons": 3, "min_mon_release_name": "squid"},
		"osdmap": map[string]any{"epoch": dump.Epoch, "num_osds": len(dump.OSDs), "num_up_osds": len(dump.OSDs), "num_in_osds": len(dump.OSDs), "num_remapped_pgs": 0},
		"pgmap": map[string]any{
			"pgs_by_state": []map[string]any{{"state_name": "active+clean", "count": 64}}, "num_pgs": 64, "num_pools": len(dump.Pools),
			"num_objects": 1000, "data_bytes": 1 << 30, "bytes_used": 3 << 30, "bytes_avail": 97 << 30, "bytes_total": 100 << 30,
			"read_op_per_sec": f.readOps,
		},
	}
	raw, _ := json.Marshal(doc)
	return raw
}

func (f *fakeRunner) Run(ctx context.Context, v cephcmd.Vector, _ cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return cephcmd.Output{}, err
	}
	if f.downAfter > 0 {
		if f.downAfter--; f.downAfter == 0 {
			f.down = true
		}
	}
	if f.down {
		return cephcmd.Output{}, fmt.Errorf("the host is gone: %w", cephcmd.ErrTransport)
	}
	spec, _, err := cephcmdtest.Resolve(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	name := spec.Name
	f.calls[name]++
	switch {
	case f.deny[name]:
		return cephcmd.Output{ExitCode: 13, Stderr: []byte("Error EACCES: access denied")}, nil
	case name == cephcmd.CmdStatus:
		return cephcmd.Output{Stdout: f.status()}, nil
	case f.maps[name] != nil:
		return cephcmd.Output{Stdout: f.maps[name]}, nil
	}
	return cephcmd.Output{ExitCode: 22, Stderr: []byte("no valid command found; 10 closest matches:")}, nil
}

func (f *fakeRunner) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func (f *fakeRunner) set(change func(*fakeRunner)) {
	f.mu.Lock()
	change(f)
	f.mu.Unlock()
}

func (f *fakeRunner) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// harness is the plugin of this repository, registered as the real one is, behind the gRPC transport of the SDK.
type harness struct {
	client  *resourceplugin.Client
	runners map[string]*fakeRunner
	// fixtures serves the recorded fixtures of pkg/cephcmd: every part has data.
	fixtures *cephcmdtest.Runner
	// twin serves the same fixtures for a second connection.
	twin     *cephcmdtest.Runner
	ceph     string
	pve      string
	provider *provider
	// override replaces the runner of a connection, by its id.
	override map[string]cephcmd.Runner
}

// harnessOptions let a test replace the cluster file and reach the cluster over SSH instead of the fake runners.
type harnessOptions struct {
	// Ceph is the text of the plugin's own cluster file; empty keeps the default.
	Ceph string
	// SSH reaches the clusters through the real SSH transport.
	SSH bool
}

func newHarness(t *testing.T) *harness { return newHarnessOpts(t, harnessOptions{}) }

func newHarnessOpts(t *testing.T, opts harnessOptions) *harness {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	// The SDK reads the manifest of the installed plugin; this is the manifest of the repository.
	manifest, err := os.ReadFile("../../plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(dir, ".omniview", "plugins", "ceph")
	if err := os.MkdirAll(installed, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installed, "plugin.yaml"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	cephFile := filepath.Join(dir, ".config", "omniview-ceph", "clusters.yaml")
	pveFile := filepath.Join(dir, ".config", "omniview-proxmox", "clusters.yaml")
	cephText := "clusters:\n  - {id: lab, name: Lab, hosts: [ceph1.lan], run: {mode: cephadm}}\n  - {id: kube, run: {mode: rook, rook: {kubeconfig: ~/.kube/none.yaml, context: prod}}}\n  - {id: full, name: Full, hosts: [ceph2.lan], run: {mode: plain}}\n"
	if opts.Ceph != "" {
		cephText = opts.Ceph
	}
	for path, text := range map[string]string{
		cephFile: cephText,
		pveFile:  "clusters:\n  - {id: home, name: Home, url: 'https://pve1.lan:8006', token_id: 'root@pam!x', token_secret: SECRET}\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lab := newFakeRunner(t)
	lab.deny[cephcmd.CmdPGDumpBrief], lab.deny[cephcmd.CmdMonDump] = true, true
	fixtures, err := cephcmdtest.NewRunner("../cephcmd/testdata/fixtures/squid")
	if err != nil {
		t.Fatal(err)
	}
	twin, err := cephcmdtest.NewRunner("../cephcmd/testdata/fixtures/squid")
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{runners: map[string]*fakeRunner{"lab": lab, "home": newFakeRunner(t)}, fixtures: fixtures, twin: twin, ceph: cephFile, pve: pveFile}
	old := refreshInterval
	refreshInterval = 2 * time.Second
	t.Cleanup(func() { refreshInterval = old })

	plugin := sdk.NewPlugin(sdk.PluginOpts{ID: "ceph", Settings: Settings()})
	dial := func(_ context.Context, spec connections.Spec) (cephcmd.Runner, error) {
		if r, ok := h.override[spec.ID]; ok {
			return r, nil
		}
		switch spec.ID {
		case "full":
			return h.fixtures, nil
		case "twin":
			return h.twin, nil
		case "kube":
			return toolboxDial(context.Background(), spec)
		}
		return h.runners[spec.ID], nil
	}
	options := Options{Dial: dial}
	if opts.SSH {
		options.Dial = nil
	}
	if h.provider, err = register(plugin, options); err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(resourceplugin.ServerOptions()...)
	registered := false
	for _, capability := range plugin.GetPluginMap() {
		if grpcPlugin, ok := capability.(goplugin.GRPCPlugin); ok {
			if _, isResource := capability.(*resourceplugin.GRPCPlugin); isResource {
				if err := grpcPlugin.GRPCServer(nil, server); err != nil {
					t.Fatal(err)
				}
				registered = true
			}
		}
	}
	if !registered {
		t.Fatal("the plugin registered no resource capability")
	}
	listener := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(listener) }()
	conn, connErr := grpc.NewClient("passthrough:///ceph",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if connErr != nil {
		t.Fatal(connErr)
	}
	h.client = resourceplugin.NewClient(conn)
	t.Cleanup(func() {
		// A connection that a test leaves open runs commands that write into the directories of the test: end it, and
		// wait for them, before the directories are removed.
		h.provider.sessions.mu.RLock()
		open := slices.Collect(maps.Keys(h.provider.sessions.sessions))
		h.provider.sessions.mu.RUnlock()
		for _, id := range open {
			if _, err := h.client.StopConnection(context.Background(), id); err != nil {
				t.Errorf("stop %s: %v", id, err)
			}
		}
		_ = conn.Close()
		server.Stop()
		_ = listener.Close()
	})
	h.client.Announce(
		resource.FeatureLinkKeys, resource.FeatureTypePresentation, resource.FeatureEnvironmentIdentity, resource.FeatureConnectionKeys,
		resource.FeatureConnectionTarget, resource.FeatureTypePlural, resource.FeatureSearchMetadata, resource.FeaturePointReads,
		resource.FeatureRelationships, resource.FeatureSchemaResolver, resource.FeatureConnectionMetadata, resource.FeatureSourceSessions,
	)
	return h
}

func (h *harness) pinned(ctx context.Context, t *testing.T, connection string) (context.Context, resource.Catalog) {
	t.Helper()
	route := resource.AccessRoute{Connection: connection}
	catalog, err := h.client.Catalog(ctx, resource.CatalogRequest{Route: route})
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	return resource.WithCatalogRevisionForRoute(resource.WithCatalogRevision(ctx, catalog.Revision), providerID, route, catalog.Revision), catalog
}

func target(connection, typ string, scope resource.QueryScope) resource.ReadTarget {
	if len(scope) == 0 {
		scope = scopeAny()
	}
	return resource.ReadTarget{
		Route: resource.AccessRoute{Connection: connection}, Provider: providerID, Authority: "authority", Type: typ,
		Scope: scope, Representation: representationID,
	}
}

func (h *harness) list(ctx context.Context, t *testing.T, connection, typ string) ([]resource.Record, error) {
	t.Helper()
	var records []resource.Record
	var cursor *string
	for {
		page, err := h.client.Enumerate(ctx, resource.EnumerateRequest{Target: target(connection, typ, resource.QueryScope{}), PageSize: 50, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		records = append(records, page.Records...)
		if page.NextCursor == nil {
			return records, nil
		}
		cursor = page.NextCursor
	}
}

func bodyMap(t *testing.T, r resource.Record) map[string]any {
	t.Helper()
	native, err := resource.NativeFromValue(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := native.(map[string]any)
	if !ok {
		t.Fatalf("body is %T", native)
	}
	return m
}

func codeOf(err error) string {
	var op *resource.ResourceOperationError
	if errors.As(err, &op) {
		return op.Code
	}
	return resource.ErrorCode(err)
}

func contains(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

func (h *harness) sessions() *registry { return h.provider.sessions }

func (h *harness) sessionOf(t *testing.T, id string) (*session, bool) {
	t.Helper()
	s, ok := h.sessions().get(id)
	if !ok {
		t.Fatalf("no session for %s", id)
	}
	return s, ok
}

func mustValue(t *testing.T, v any) resource.Value {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	value, err := resource.JSONToValue(raw)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func bodyOfObservation(t *testing.T, o resource.SourceObservation) map[string]any {
	t.Helper()
	native, err := resource.NativeFromValue(o.Record.Body)
	if err != nil {
		t.Fatal(err)
	}
	return native.(map[string]any)
}

func sdkMetricQuery(id, typ string, metrics ...string) sdkmetric.ResourceMetricsQuery {
	return sdkmetric.ResourceMetricsQuery{
		Targets:   []sdkmetric.ResourceMetricTarget{{Token: "t", Reference: reference(resource.ReadTarget{Provider: providerID, Authority: "a", Type: typ}, id)}},
		MetricIDs: metrics, Shape: shapeCurrent,
	}
}

// waitAllRead waits until the started connection has tried every part once.
func (h *harness) waitAllRead(t *testing.T, id string) {
	t.Helper()
	s, _ := h.sessionOf(t, id)
	waitFor(t, s, allRead)
}
