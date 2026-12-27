// Command sandboxhost drives the compiled plugin binary as a host does, through the go-plugin handshake and the
// resource v2 client of the SDK, against one real cluster: connect, the first approval of the host key, every type, every
// action, a watch, and stop. It needs the same environment as hack/sandbox (SANDBOX_HOST, SANDBOX_PORT,
// SANDBOX_IDENTITY, SANDBOX_USER) and the path of the plugin binary as its argument. It never prints a record body.
//
//	SSH_AUTH_SOCK= SANDBOX_HOST=127.0.0.1 SANDBOX_PORT=28022 SANDBOX_IDENTITY=<key> go run ./hack/sandboxhost build/bin/plugin
//
// It accepts only a loopback IP address and writes only in a temporary home. SANDBOX_TRANSPORT=rook drives it against
// the toolbox of a Rook cluster instead: see rook.go.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/go-plugin"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	rp "github.com/omniviewdev/plugin-sdk/pkg/resource/v2/plugin"
	"github.com/omniviewdev/plugin-sdk/pkg/sdk"
)

var failed bool

func check(name string, err error, detail ...any) {
	if err != nil {
		failed = true
		fmt.Printf("FAIL  %-40s %v\n", name, err)
		return
	}
	fmt.Printf("ok    %-40s %s\n", name, fmt.Sprint(detail...))
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: sandboxhost <plugin binary>")
		os.Exit(2)
	}
	if os.Getenv("SANDBOX_TRANSPORT") == "rook" {
		rookMain()
		return
	}
	host, identity := os.Getenv("SANDBOX_HOST"), os.Getenv("SANDBOX_IDENTITY")
	if !net.ParseIP(host).IsLoopback() || identity == "" || os.Getenv("SSH_AUTH_SOCK") != "" {
		fmt.Fprintln(os.Stderr, "SANDBOX_HOST must be a loopback IP address, SANDBOX_IDENTITY is required, and SSH_AUTH_SOCK must be empty")
		os.Exit(2)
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
	ssh := filepath.Join(home, "ssh")
	must(os.MkdirAll(ssh, 0o700))
	must(os.WriteFile(filepath.Join(ssh, "known_hosts"), nil, 0o600))
	must(os.WriteFile(filepath.Join(ssh, "config"), nil, 0o600))
	cfg := filepath.Join(home, ".config", "omniview-ceph")
	must(os.MkdirAll(cfg, 0o755))
	port := os.Getenv("SANDBOX_PORT")
	if port == "" {
		port = "22"
	}
	user := os.Getenv("SANDBOX_USER")
	if user == "" {
		user = "root"
	}
	run := os.Getenv("SANDBOX_RUN")
	if run == "" {
		run = "mode: plain"
	}
	file := fmt.Sprintf(`clusters:
  - id: lab
    name: Lab
    hosts: [%s]
    run: {%s}
    ssh:
      user: %s
      agent: false
      identity_files: ["%s"]
      ssh_config: "%s"
      known_hosts_files: ["%s"]
      nodes:
        n1: {address: %s, port: %s}
`, "n1.sandbox", run, user, identity, filepath.Join(ssh, "config"), filepath.Join(ssh, "known_hosts"), host, port)
	must(os.WriteFile(filepath.Join(cfg, "clusters.yaml"), []byte(file), 0o600))

	// go-plugin appends the environment of this process to the command's, so the temporary home is set here.
	must(os.Setenv("HOME", home))
	cmd := exec.Command(os.Args[1])
	client := plugin.NewClient(&plugin.ClientConfig{
		HandshakeConfig:  sdk.HandshakeConfig("ceph"),
		VersionedPlugins: map[int]plugin.PluginSet{sdk.CurrentProtocolVersion: {"resource": &rp.GRPCPlugin{}}},
		Cmd:              cmd, AllowedProtocols: []plugin.Protocol{plugin.ProtocolGRPC}, StartTimeout: 30 * time.Second,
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
	check("load connections", err, len(conns), " connection")

	// First approval: the start fails on the unknown key, the dialog's actions show it, and the approval is by fingerprint.
	_, err = c.StartConnection(ctx, "lab")
	check("first start is refused: key not approved", expect(err, "which is not in"))
	state := action(ctx, c, "ssh-state", map[string]any{"connection": "lab"})
	key, _ := state["hostKey"].(map[string]any)
	fingerprint, _ := key["fingerprint"].(string)
	check("ssh-state offers the key", nilIf(state["state"] == "host_key_unknown" && strings.HasPrefix(fingerprint, "SHA256:"), fmt.Sprint(state)), fingerprint)
	if want := os.Getenv("SANDBOX_TRUST"); want != fingerprint {
		fmt.Printf("compare on the node: %v\nrun again with SANDBOX_TRUST=%s\n", key["verify"], fingerprint)
		os.Exit(3)
	}
	state = action(ctx, c, "ssh-check-host-key", map[string]any{"connection": "lab"})
	check("ssh-check-host-key", nilIf(state["hostKey"] != nil, "no key"))
	trusted := action(ctx, c, "ssh-trust-host-key", map[string]any{"connection": "lab", "fingerprint": fingerprint})
	check("ssh-trust-host-key", nilIf(trusted["trusted"] != nil, fmt.Sprint(trusted)))

	status, err := c.StartConnection(ctx, "lab")
	check("start after approval", err, status.Status)
	if err != nil {
		os.Exit(1)
	}
	meta, err := c.GetConnectionMetadata(ctx, "lab")
	check("connection facts", err, "fsid ", meta.Entries["ceph.fsid"].Value, " node ", meta.Entries["ceph.node"].Value)
	route := resource.AccessRoute{Connection: "lab"}
	catalog, err := c.Catalog(ctx, resource.CatalogRequest{Route: route})
	check("catalog", err, len(catalog.Types), " types, connection keys ", len(catalog.ConnectionKeys))
	pinned := resource.WithCatalogRevisionForRoute(resource.WithCatalogRevision(ctx, catalog.Revision), "ceph", route, catalog.Revision)
	time.Sleep(45 * time.Second) // the parts arrive in the snapshots after the first
	var firstOSD, firstPool string
	for _, t := range catalog.Types {
		page, err := c.Enumerate(pinned, resource.EnumerateRequest{Target: resource.ReadTarget{Route: route, Provider: "ceph", Authority: "a", Type: t.Type,
			Scope: resource.QueryScope{{Dimension: "id", Match: resource.ScopeAny}}, Representation: "native"}, PageSize: 100})
		check("list "+t.Type, err, len(page.Records))
		if err == nil && len(page.Records) > 0 {
			switch t.Type {
			case "ceph::v1::OSD":
				firstOSD = page.Records[0].Reference.Address.ID
			case "ceph::v1::Pool":
				firstPool = page.Records[0].Reference.Address.ID
			}
		}
	}
	_ = firstPool
	osd := strings.TrimPrefix(firstOSD, "osd.")
	for _, a := range []struct {
		name  string
		input map[string]any
	}{
		{"survival", map[string]any{}}, {"next-actions", map[string]any{}}, {"explain-osd", map[string]any{"osd": atoi(osd)}},
		{"locate-object", map[string]any{"pool": "sbpool", "name": "sandbox-object"}},
	} {
		value, err := c.Action(pinned, resource.ActionRequest{Route: route, Action: a.name, Input: native(a.input)})
		check("action "+a.name, err, valueSize(value), " bytes")
	}
	if ctl := os.Getenv("SANDBOX_CTL"); ctl != "" {
		daemons(ctx, c, pinned, route, ctl)
	}
	_, err = c.StopConnection(ctx, "lab")
	check("stop", err)
	if failed {
		os.Exit(1)
	}
}

func atoi(s string) int {
	n := 0
	_, _ = fmt.Sscanf(s, "%d", &n)
	return n
}

func valueSize(v resource.Value) int { b, _ := resource.NativeFromValue(v); return len(fmt.Sprint(b)) }

func native(m map[string]any) resource.Value {
	v, err := resource.ValueFromNative(m)
	must(err)
	return v
}

func action(ctx context.Context, c *rp.Client, name string, in map[string]any) map[string]any {
	v, err := c.Action(ctx, resource.ActionRequest{Action: name, Input: native(in)})
	if err != nil {
		fmt.Printf("FAIL  %-40s %v\n", name, err)
		failed = true
		return map[string]any{}
	}
	n, _ := resource.NativeFromValue(v)
	m, _ := n.(map[string]any)
	return m
}

func expect(err error, text string) error {
	if err == nil || !strings.Contains(err.Error(), text) {
		return fmt.Errorf("got %v", err)
	}
	return nil
}

func nilIf(ok bool, why string) error {
	if ok {
		return nil
	}
	return fmt.Errorf("%s", why)
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

// look reads the cluster record and says in one line what a person sees: health, OSDs, manager, connection, parts.
func look(ctx context.Context, c *rp.Client, pinned context.Context, route resource.AccessRoute) string {
	page, err := c.Enumerate(pinned, resource.EnumerateRequest{Target: resource.ReadTarget{Route: route, Provider: "ceph", Authority: "a", Type: "ceph::v1::Cluster",
		Scope: resource.QueryScope{{Dimension: "id", Match: resource.ScopeAny}}, Representation: "native"}, PageSize: 10})
	if err != nil || len(page.Records) == 0 {
		return fmt.Sprint("no record: ", err)
	}
	n, _ := resource.NativeFromValue(page.Records[0].Body)
	body, _ := n.(map[string]any)
	pick := func(m map[string]any, keys ...string) any {
		var v any = m
		for _, k := range keys {
			mm, ok := v.(map[string]any)
			if !ok {
				return nil
			}
			v = mm[k]
		}
		return v
	}
	var notOK []string
	if parts, ok := body["parts"].([]any); ok {
		for _, p := range parts {
			if pm, ok := p.(map[string]any); ok && pm["state"] != "ok" {
				notOK = append(notOK, fmt.Sprintf("%v=%v", pm["part"], pm["state"]))
			}
		}
	}
	return fmt.Sprintf("health=%v osds=%v manager=%v connection=%v transport=%v/%v notok=%v", pick(body, "health", "status"), pick(body, "counts", "osds"),
		pick(body, "manager", "state"), pick(body, "connection", "state"), pick(body, "transport", "state"), pick(body, "transport", "node"), notOK)
}

// daemons stops one daemon at a time on the node (through the control command given), shows what the cluster record
// says until it changes, starts the daemon again and waits for HEALTH_OK.
func daemons(ctx context.Context, c *rp.Client, pinned context.Context, route resource.AccessRoute, ctl string) {
	run := func(args string) string {
		out, err := exec.CommandContext(ctx, "bash", "-c", ctl+" "+args).CombinedOutput()
		if err != nil {
			return fmt.Sprint(err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	for _, step := range []struct{ name, stop, start string }{
		{"osd.2", "systemctl stop ceph-osd@2", "systemctl start ceph-osd@2"},
		{"manager", "systemctl stop ceph-mgr@pve-sandbox", "systemctl start ceph-mgr@pve-sandbox"},
		{"monitor", "systemctl stop ceph-mon@pve-sandbox", "systemctl start ceph-mon@pve-sandbox"},
	} {
		fmt.Printf("----  stop %s: %s\n", step.name, run("'"+step.stop+"'"))
		start := time.Now()
		for time.Since(start) < 100*time.Second {
			fmt.Printf("      +%3ds %s\n", int(time.Since(start).Seconds()), look(ctx, c, pinned, route))
			time.Sleep(10 * time.Second)
		}
		fmt.Printf("----  start %s: %s\n", step.name, run("'"+step.start+"'"))
		start = time.Now()
		for time.Since(start) < 70*time.Second {
			fmt.Printf("      +%3ds %s\n", int(time.Since(start).Seconds()), look(ctx, c, pinned, route))
			time.Sleep(10 * time.Second)
		}
	}
	fmt.Println("final:", look(ctx, c, pinned, route))
}
