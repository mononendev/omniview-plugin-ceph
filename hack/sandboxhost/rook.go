package main

// SANDBOX_TRANSPORT=rook drives the plugin binary against the toolbox of a Rook cluster instead: the cluster file names
// the kubeconfig (ROOK_KUBECONFIG, whose server must be a loopback IP address), ROOK_CONTEXT, ROOK_NAMESPACE,
// ROOK_DEPLOYMENT and SANDBOX_CEPHX. It checks that the SSH dialog says there is no SSH, starts the connection, lists
// and reads every type, runs every action, and, with ROOK_CTL (see hack/sandbox/rook.go), deletes the toolbox pod
// while the connection reads and follows the connection until the new pod answers.
//
//	SANDBOX_TRANSPORT=rook ROOK_KUBECONFIG=<file> ROOK_CONTEXT=<context> go run ./hack/sandboxhost build/bin/plugin

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/go-plugin"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	rp "github.com/omniviewdev/plugin-sdk/pkg/resource/v2/plugin"
	"github.com/omniviewdev/plugin-sdk/pkg/sdk"
	"github.com/omniviewdev/plugin-sdk/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
)

func rookMain() {
	kubeconfig, kubeContext := os.Getenv("ROOK_KUBECONFIG"), os.Getenv("ROOK_CONTEXT")
	if kubeconfig == "" || kubeContext == "" || !filepath.IsAbs(kubeconfig) {
		fmt.Fprintln(os.Stderr, "ROOK_KUBECONFIG (an absolute path) and ROOK_CONTEXT are required")
		os.Exit(2)
	}
	file, err := clientcmd.LoadFromFile(kubeconfig)
	must(err)
	kctx, ok := file.Contexts[kubeContext]
	if !ok || file.Clusters[kctx.Cluster] == nil {
		must(fmt.Errorf("the kubeconfig has no context %s", kubeContext))
	}
	u, err := url.Parse(file.Clusters[kctx.Cluster].Server)
	must(err)
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		must(fmt.Errorf("the server of the context must be a loopback IP address: this run is for a local sandbox"))
	}
	home, err := os.MkdirTemp("", "ceph-host-")
	must(err)
	defer func() { _ = os.RemoveAll(home) }()
	must(os.Chmod(home, 0o700))
	plugins := filepath.Join(home, ".omniview", "plugins", "ceph")
	must(os.MkdirAll(plugins, 0o755))
	manifest, err := os.ReadFile("plugin.yaml")
	must(err)
	must(os.WriteFile(filepath.Join(plugins, "plugin.yaml"), manifest, 0o600))
	cfg := filepath.Join(home, ".config", "omniview-ceph")
	must(os.MkdirAll(cfg, 0o755))
	namespace := os.Getenv("ROOK_NAMESPACE")
	if namespace == "" {
		namespace = "rook-ceph"
	}
	deployment := os.Getenv("ROOK_DEPLOYMENT")
	if deployment == "" {
		deployment = "rook-ceph-tools"
	}
	user := ""
	if cephx := strings.TrimPrefix(os.Getenv("SANDBOX_CEPHX"), "client."); cephx != "" {
		user = "user: " + cephx + ", "
	}
	text := fmt.Sprintf("clusters:\n  - id: lab\n    name: Lab\n    run: {mode: rook, %srook: {kubeconfig: %q, context: %q, namespace: %s, deployment: %s}}\n",
		user, kubeconfig, kubeContext, namespace, deployment)
	must(os.WriteFile(filepath.Join(cfg, "clusters.yaml"), []byte(text), 0o600))

	must(os.Setenv("HOME", home))
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  sdk.HandshakeConfig("ceph"),
		VersionedPlugins: map[int]plugin.PluginSet{sdk.CurrentProtocolVersion: {"resource": &rp.GRPCPlugin{}}},
		Cmd:              exec.Command(os.Args[1]), AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC}, StartTimeout: 30 * time.Second,
	})
	defer client.Kill()
	rpc, err := client.Client()
	must(err)
	raw, err := rpc.Dispense("resource")
	must(err)
	c := raw.(*rp.Client)
	c.Announce(resource.FeatureLinkKeys, resource.FeatureTypePresentation, resource.FeatureEnvironmentIdentity, resource.FeatureConnectionKeys, resource.FeatureConnectionTarget,
		resource.FeatureTypePlural, resource.FeatureSearchMetadata, resource.FeaturePointReads, resource.FeatureRelationships, resource.FeatureSchemaResolver,
		resource.FeatureConnectionMetadata, resource.FeatureSourceSessions)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	conns, err := c.LoadConnections(ctx)
	check("load connections", err, len(conns), " connection, labels ", func() any {
		if len(conns) == 0 {
			return nil
		}
		return conns[0].Labels
	}())
	state := action(ctx, c, "ssh-state", map[string]any{"connection": "lab"})
	failure, _ := state["failure"].(map[string]any)
	check("ssh-state: no SSH for a Rook cluster", nilIf(state["configured"] == false && strings.Contains(fmt.Sprint(failure["message"]), "Kubernetes"), fmt.Sprint(state)))

	status, err := c.StartConnection(ctx, "lab")
	check("start", err, status.Status)
	if err != nil {
		os.Exit(1)
	}
	meta, err := c.GetConnectionMetadata(ctx, "lab")
	check("connection facts", err, "fsid ", meta.Entries["ceph.fsid"].Value, " pod ", meta.Entries["ceph.node"].Value, " account ", meta.Entries["ceph.account"].Value)
	route := resource.AccessRoute{Connection: "lab"}
	catalog, err := c.Catalog(ctx, resource.CatalogRequest{Route: route})
	check("catalog", err, len(catalog.Types), " types, connection keys ", len(catalog.ConnectionKeys))
	pinned := resource.WithCatalogRevisionForRoute(resource.WithCatalogRevision(ctx, catalog.Revision), "ceph", route, catalog.Revision)
	time.Sleep(45 * time.Second) // the parts arrive in the snapshots after the first
	fmt.Println("note ", look(ctx, c, pinned, route))
	var firstOSD, firstPool, firstPG string
	for _, t := range catalog.Types {
		page, err := c.Enumerate(pinned, resource.EnumerateRequest{Target: resource.ReadTarget{Route: route, Provider: "ceph", Authority: "a", Type: t.Type,
			Scope: resource.QueryScope{{Dimension: "id", Match: resource.ScopeAny}}, Representation: "native"}, PageSize: 100})
		check("list "+t.Type, err, len(page.Records))
		if err != nil || len(page.Records) == 0 {
			continue
		}
		_, err = c.Get(pinned, resource.GetRequest{Route: route, Reference: page.Records[0].Reference, Representation: "native"})
		check("get "+t.Type, err, page.Records[0].Reference.Address.ID)
		switch t.Type {
		case "ceph::v1::OSD":
			firstOSD = page.Records[0].Reference.Address.ID
		case "ceph::v1::Pool":
			n, _ := resource.NativeFromValue(page.Records[0].Body)
			body, _ := n.(map[string]any)
			firstPool, _ = body["name"].(string)
		}
	}
	firstPG = "1.0"
	osd := atoi(strings.TrimPrefix(firstOSD, "osd."))
	for _, a := range []struct {
		name  string
		input map[string]any
	}{
		{"survival", map[string]any{}}, {"next-actions", map[string]any{}}, {"explain-osd", map[string]any{"osd": osd}},
		{"simulate-loss", map[string]any{"mode": "outage", "osds": []any{osd}}},
		{"simulate-loss", map[string]any{"mode": "permanent", "osds": []any{osd}}},
		{"locate-pg", map[string]any{"pg": firstPG}},
		{"pool-placement", map[string]any{"pool": firstPool}},
		{"locate-object", map[string]any{"pool": firstPool, "name": "sandbox-object"}},
	} {
		value, err := c.Action(pinned, resource.ActionRequest{Route: route, Action: a.name, Input: native(a.input)})
		check("action "+a.name+" "+fmt.Sprint(a.input), err, valueSize(value), " bytes")
	}
	if ctl := os.Getenv("ROOK_CTL"); ctl != "" {
		podRestart(ctx, c, pinned, route, ctl)
	}
	_, err = c.StopConnection(ctx, "lab")
	check("stop", err)
	if failed {
		os.Exit(1)
	}
}

// podRestart deletes the toolbox pod in use while the connection reads, and follows the connection and the cluster
// record until the new pod answers.
func podRestart(ctx context.Context, c *rp.Client, pinned context.Context, route resource.AccessRoute, ctl string) {
	old := recordPod(c, pinned, route)
	check("pod in use, as the cluster record says", nilIf(old != "", "none"), old)
	out, err := exec.CommandContext(ctx, ctl, "delete-pod", old).CombinedOutput()
	check("delete the pod in use", err, strings.TrimSpace(string(out)))
	start := time.Now()
	var now string
	for time.Since(start) < 120*time.Second {
		status, err := c.CheckConnection(ctx, "lab")
		fmt.Printf("      +%3ds check=%s %s | %s\n", int(time.Since(start).Seconds()), status.Status, strings.TrimSpace(status.Error+" "+status.Details), look(ctx, c, pinned, route))
		if err == nil {
			now = recordPod(c, pinned, route)
		}
		if now != old && now != "" && status.Status == types.ConnectionStatusConnected && time.Since(start) > 30*time.Second {
			break
		}
		time.Sleep(5 * time.Second)
	}
	check("the connection reads through the new pod", nilIf(now != old && now != "", "still "+now), old, " -> ", now)
	page, err := c.Enumerate(pinned, resource.EnumerateRequest{Target: resource.ReadTarget{Route: route, Provider: "ceph", Authority: "a", Type: "ceph::v1::PlacementGroup",
		Scope: resource.QueryScope{{Dimension: "id", Match: resource.ScopeAny}}, Representation: "native"}, PageSize: 100})
	check("list after the restart", err, len(page.Records))
	value, err := c.Action(pinned, resource.ActionRequest{Route: route, Action: "survival", Input: native(map[string]any{})})
	check("action after the restart", err, valueSize(value), " bytes")
}

// recordPod is the pod that the cluster record names as the one that runs ceph.
func recordPod(c *rp.Client, pinned context.Context, route resource.AccessRoute) string {
	page, err := c.Enumerate(pinned, resource.EnumerateRequest{Target: resource.ReadTarget{Route: route, Provider: "ceph", Authority: "a", Type: "ceph::v1::Cluster",
		Scope: resource.QueryScope{{Dimension: "id", Match: resource.ScopeAny}}, Representation: "native"}, PageSize: 10})
	if err != nil || len(page.Records) == 0 {
		return ""
	}
	n, _ := resource.NativeFromValue(page.Records[0].Body)
	body, _ := n.(map[string]any)
	transport, _ := body["transport"].(map[string]any)
	pod, _ := transport["node"].(string)
	return pod
}
