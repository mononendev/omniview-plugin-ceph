// Command sandboxchanges drives the compiled plugin binary as a host does against the throwaway Proxmox VE sandbox, to
// prove the guarded changes on a real cluster: each dry run beside what then really happened, a conflict, a cut
// connection during the write, a double run, a refusal by Ceph, and an out that leaves no place. It changes the sandbox
// and puts it back: no flags, every OSD in, the pools at their size. It needs the environment of hack/sandboxhost and
// SANDBOX_SSH, the command that runs a shell command on the node as root (the sandbox's ssh.sh), and the cephx users
// omniview-ro, omniview-rw and omniview-nocap (hack/caps). It never prints a record body.
//
//	SSH_AUTH_SOCK= SANDBOX_HOST=127.0.0.1 SANDBOX_PORT=28022 SANDBOX_IDENTITY=<key> SANDBOX_TRUST=<fingerprint> \
//	  SANDBOX_SSH="bash ~/.cache/pve-sandbox/ssh.sh" go run ./hack/sandboxchanges build/bin/plugin
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-plugin"
	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	rp "github.com/omniviewdev/plugin-sdk/pkg/resource/v2/plugin"
	"github.com/omniviewdev/plugin-sdk/pkg/sdk"
)

var (
	failed bool
	nodeSH string
	ctx    context.Context
)

func row(name string, ok bool, format string, args ...any) {
	mark := "ok  "
	if !ok {
		mark, failed = "FAIL", true
	}
	fmt.Printf("%s  %-34s %s\n", mark, name, fmt.Sprintf(format, args...))
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

// node runs a command on the node as root: the other person, and the truth.
func node(cmd string) string {
	out, err := exec.CommandContext(ctx, "bash", "-c", nodeSH+" "+shellQuote(cmd)).CombinedOutput()
	if err != nil {
		return strings.TrimSpace(string(out)) + " (" + err.Error() + ")"
	}
	return strings.TrimSpace(string(out))
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func flags() string {
	return node(`ceph osd dump -f json | python3 -c 'import json,sys; print(",".join(f for f in json.load(sys.stdin)["flags_set"] if f in ("noout","norebalance","nobackfill","norecover","noscrub","nodeep-scrub")) or "-")'`)
}

func osdIn() string {
	return node(`ceph osd dump -f json | python3 -c 'import json,sys; print(" ".join("osd.%d=%s" % (o["osd"], "in" if o["in"] else "out") for o in json.load(sys.stdin)["osds"]))'`)
}

func waitClean(limit time.Duration) string {
	start := time.Now()
	for time.Since(start) < limit {
		s := node(`ceph pg stat`)
		if strings.Contains(s, "active+clean;") && !strings.Contains(s, "remapped") && !strings.Contains(s, "degraded") && !strings.Contains(s, "misplaced") && !strings.Contains(s, "backfill") {
			return fmt.Sprintf("clean after %ds", int(time.Since(start).Seconds()))
		}
		time.Sleep(5 * time.Second)
	}
	return "NOT clean: " + node(`ceph pg stat`)
}

type harness struct {
	c      *rp.Client
	pinned context.Context
	route  resource.AccessRoute
	fsid   string
}

func (h *harness) ref(typ, id string) resource.ResourceReference {
	r := resource.ResourceReference{Address: resource.ResourceAddress{Provider: "ceph", Authority: "a", Type: typ, Scope: []resource.ScopeEntry{}, ID: id}}
	if typ == "ceph::v1::Cluster" {
		r.Incarnation = &h.fsid
	}
	return r
}

func (h *harness) req(action string, in map[string]any, rev string) resource.ActionRequest {
	v, err := resource.ValueFromNative(in)
	must(err)
	r := resource.ActionRequest{Route: h.route, Reference: h.ref("ceph::v1::Cluster", h.fsid), Action: action, Input: v}
	if rev != "" {
		r.ExpectedRevision = &rev
	}
	return r
}

func (h *harness) preview(action string, in map[string]any) sdkaction.Preview {
	p, err := h.c.PreviewAction(h.pinned, h.req(action, in, ""))
	if err != nil {
		row("preview "+action, false, "%v", err)
		return sdkaction.Preview{}
	}
	return p
}

func (h *harness) run(action string, in map[string]any, rev string) (map[string]any, error) {
	v, err := h.c.Action(h.pinned, h.req(action, in, rev))
	if err != nil {
		return nil, err
	}
	n, _ := resource.NativeFromValue(v)
	m, _ := n.(map[string]any)
	return m, nil
}

func (h *harness) plan(in map[string]any) map[string]any {
	v, err := resource.ValueFromNative(in)
	must(err)
	out, err := h.c.Action(h.pinned, resource.ActionRequest{Route: h.route, Action: "plan_change", Input: v})
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	n, _ := resource.NativeFromValue(out)
	m, _ := n.(map[string]any)
	return m
}

func show(p sdkaction.Preview) string {
	return fmt.Sprintf("blockers=%q warnings=%q", p.Blockers, p.Warnings)
}

func errText(err error) string {
	if err == nil {
		return "no error"
	}
	return fmt.Sprintf("refused=%v %v", resource.IsWriteRefused(err), err)
}

// waitSnapshot gives the plugin's snapshot time to see a change that was made (one status read and the map).
func waitSnapshot() { time.Sleep(25 * time.Second) }

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: sandboxchanges <plugin binary>")
		os.Exit(2)
	}
	host, identity := os.Getenv("SANDBOX_HOST"), os.Getenv("SANDBOX_IDENTITY")
	nodeSH = os.Getenv("SANDBOX_SSH")
	if !net.ParseIP(host).IsLoopback() || identity == "" || os.Getenv("SSH_AUTH_SOCK") != "" || nodeSH == "" {
		fmt.Fprintln(os.Stderr, "SANDBOX_HOST must be a loopback IP address, SANDBOX_IDENTITY and SANDBOX_SSH are required, and SSH_AUTH_SOCK must be empty")
		os.Exit(2)
	}
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	home, err := os.MkdirTemp("", "ceph-changes-")
	must(err)
	defer func() { _ = os.RemoveAll(home) }()
	plugins := filepath.Join(home, ".omniview", "plugins", "ceph")
	must(os.MkdirAll(plugins, 0o755))
	manifest, err := os.ReadFile("plugin.yaml")
	must(err)
	must(os.WriteFile(filepath.Join(plugins, "plugin.yaml"), manifest, 0o600))
	ssh := filepath.Join(home, "ssh")
	must(os.MkdirAll(ssh, 0o700))
	must(os.WriteFile(filepath.Join(ssh, "known_hosts"), nil, 0o600))
	must(os.WriteFile(filepath.Join(ssh, "config"), nil, 0o600))
	cfg := filepath.Join(home, ".config", "omniview-ceph", "clusters.yaml")
	must(os.MkdirAll(filepath.Dir(cfg), 0o755))
	port := os.Getenv("SANDBOX_PORT")
	write := func(changeUser string) {
		file := fmt.Sprintf(`clusters:
  - id: lab
    name: Lab
    hosts: [n1.sandbox]
    changes: true
    run: {mode: plain, user: omniview-ro, change_user: %s}
    ssh:
      user: root
      agent: false
      identity_files: ["%s"]
      ssh_config: "%s"
      known_hosts_files: ["%s"]
      nodes:
        n1: {address: %s, port: %s}
`, changeUser, identity, filepath.Join(ssh, "config"), filepath.Join(ssh, "known_hosts"), host, port)
		must(os.WriteFile(cfg, []byte(file), 0o600))
	}
	write("omniview-rw")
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
	c.Announce(resource.FeatureLinkKeys, resource.FeatureTypePresentation, resource.FeatureConnectionKeys, resource.FeatureConnectionTarget,
		resource.FeatureTypePlural, resource.FeaturePointReads, resource.FeatureRelationships, resource.FeatureSchemaResolver,
		resource.FeatureConnectionMetadata, resource.FeatureSourceSessions, resource.FeatureActionPreview, resource.FeatureActionRevision, resource.FeatureActionReversedBy)
	h := &harness{c: c, route: resource.AccessRoute{Connection: "lab"}}
	start := func() {
		_, err := c.LoadConnections(ctx)
		must(err)
		if _, err = c.StartConnection(ctx, "lab"); err != nil && strings.Contains(err.Error(), "which is not in") {
			_, err = c.Action(ctx, resource.ActionRequest{Action: "ssh-trust-host-key", Input: mustValue(map[string]any{"connection": "lab", "fingerprint": os.Getenv("SANDBOX_TRUST")})})
			must(err)
			_, err = c.StartConnection(ctx, "lab")
		}
		must(err)
		catalog, err := c.Catalog(ctx, resource.CatalogRequest{Route: h.route})
		must(err)
		h.pinned = resource.WithCatalogRevisionForRoute(resource.WithCatalogRevision(ctx, catalog.Revision), "ceph", h.route, catalog.Revision)
		meta, err := c.GetConnectionMetadata(ctx, "lab")
		must(err)
		h.fsid, _ = meta.Entries["ceph.fsid"].Value.(string)
		time.Sleep(45 * time.Second) // every part read once
	}
	mark := node("date -u +%s")
	start()
	fmt.Println("before:", flags(), "|", osdIn())
	actions, err := c.GetActions(h.pinned, h.route, "ceph::v1::Cluster")
	ids := []string{}
	for _, d := range actions {
		ids = append(ids, fmt.Sprintf("%s(agent=%v)", d.ID, d.AgentEligible()))
	}
	off := os.Getenv("OMNIVIEW_CEPH_NO_CHANGES") != ""
	if off {
		row("cluster actions, kill switch on", err == nil && !slices.ContainsFunc(actions, func(d sdkaction.Descriptor) bool { return d.ID == "set-flag" || d.ID == "out-osds" }), "%v %v", ids, err)
	} else {
		row("cluster actions", err == nil && len(actions) == 5, "%v %v", ids, err)
	}

	var p sdkaction.Preview
	var out map[string]any
	only := os.Getenv("SANDBOX_ONLY")
	want := func(name string) bool { return only == "" || strings.Contains(only, name) }
	// expected are the writes that the plugin was allowed to make, to compare with the audit log of the cluster.
	var expected []string
	if want("kill") {
		// The kill switch: nothing is offered, a dry run and a run are refused, and nothing reaches the cluster.
		_, perr := h.c.PreviewAction(h.pinned, h.req("set-flag", map[string]any{"flag": "noscrub"}, ""))
		_, err = h.run("set-flag", map[string]any{"flag": "noscrub"}, "c1:none")
		row("kill switch", off && perr != nil && err != nil, "preview: %v | run: %s | truth flags=%s", perr, errText(err), flags())
	}
	if want("guards") {
		guards(h, &expected)
	}
	if want("moving") {
		moving(h, &expected)
	}
	if want("flags") {
		// 1. set and unset a flag: the dry run, the run, the truth, the undo.
		p := h.preview("set-flag", map[string]any{"flag": "noscrub"})
		row("preview set noscrub", len(p.Blockers) == 0 && p.Revision != "", "%s", show(p))
		out, err = h.run("set-flag", map[string]any{"flag": "noscrub"}, p.Revision)
		row("run set noscrub", err == nil, "%v | %v | truth flags=%s", out, errText(err), flags())
		waitSnapshot()
		p = h.preview("unset-flag", map[string]any{"flag": "noscrub"})
		_, err = h.run("unset-flag", map[string]any{"flag": "noscrub"}, p.Revision)
		row("undo: unset noscrub", err == nil, "preview %s | %v | truth flags=%s", show(p), errText(err), flags())
		waitSnapshot()

		// 2. conflict: somebody sets another flag between the dry run and the run.
		p = h.preview("set-flag", map[string]any{"flag": "norebalance"})
		node("ceph osd set nodeep-scrub")
		_, err = h.run("set-flag", map[string]any{"flag": "norebalance"}, p.Revision)
		row("conflict", resource.IsWriteRefused(err), "%s | truth flags=%s", errText(err), flags())
		node("ceph osd unset nodeep-scrub")
		waitSnapshot()

		// 3. double run: two presses at once with the same dry run.
		p = h.preview("set-flag", map[string]any{"flag": "noscrub"})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Go(func() { _, errs[i] = h.run("set-flag", map[string]any{"flag": "noscrub"}, p.Revision) })
		}
		wg.Wait()
		audit := node(`ceph log last 50 info audit | grep -c 'client.omniview-rw.*osd set.*noscrub.*finished'`)
		row("double run", (errs[0] == nil) != (errs[1] == nil), "%s / %s | truth flags=%s, audit lines of the set=%s", errText(errs[0]), errText(errs[1]), flags(), audit)
		node("ceph osd unset noscrub")
		waitSnapshot()

	}
	if want("cut") {
		// 4. a cut connection during the write: the node kills the plugin's SSH session as soon as the command runs.
		p = h.preview("set-flag", map[string]any{"flag": "norecover"})
		watch := exec.CommandContext(ctx, "bash", "-c", nodeSH+" "+shellQuote(`for i in $(seq 600); do pid=$(pgrep -f "osd set norecove[r]" | head -1); if [ -n "$pid" ]; then sid=$(ps -o sid= -p $pid | tr -d " "); sshd=$(ps -o ppid= -p $sid | tr -d " "); kill -9 $sshd; echo "killed sshd $sshd of ceph $pid"; exit 0; fi; sleep 0.02; done; echo missed`))
		var watched []byte
		wd := make(chan struct{})
		go func() { watched, _ = watch.CombinedOutput(); close(wd) }()
		time.Sleep(2 * time.Second)
		out, err = h.run("set-flag", map[string]any{"flag": "norecover"}, p.Revision)
		<-wd
		expected = append(expected, "osd set norecover")
		row("cut connection during the write", true, "watcher=%s | %v | %s | truth flags=%s", strings.TrimSpace(string(watched)), out, errText(err), flags())
		node("ceph osd unset norecover")
		time.Sleep(40 * time.Second)

	}
	if want("out") {
		// 5. an out that leaves no place: 3 OSDs, pools of size 3.
		pl := h.plan(map[string]any{"action": "out-osds", "osds": []any{2}})
		row("out with no place is refused", len(asList(pl["blockers"])) > 0, "blockers=%v", pl["blockers"])
		p = h.preview("out-osds", map[string]any{"osds": []any{2}})
		_, err = h.run("out-osds", map[string]any{"osds": []any{2}}, "c1:none")
		row("its run is refused", resource.IsWriteRefused(err), "%s | truth %s", errText(err), osdIn())

		// 6. an out that can run: the pools at size 2, then the dry run beside what moved.
		node("ceph osd pool set sbpool size 2 --yes-i-really-mean-it; ceph osd pool set .mgr size 2 --yes-i-really-mean-it; ceph osd pool set sbpool min_size 1; ceph osd pool set .mgr min_size 1")
		fmt.Println("pools at size 2:", waitClean(5*time.Minute))
		time.Sleep(45 * time.Second)
		before := node(`ceph pg ls-by-osd 2 -f json | python3 -c 'import json,sys; d=json.load(sys.stdin); s=d["pg_stats"] if isinstance(d,dict) else d; print(len(s), sum(p["stat_sum"]["num_bytes"] for p in s), sum(p["stat_sum"]["num_objects"] for p in s))'`)
		pl = h.plan(map[string]any{"action": "out-osds", "osds": []any{2}})
		detail, _ := pl["detail"].(map[string]any)
		row("plan out osd.2", len(asList(pl["blockers"])) == 0, "pgs_move=%v bytes_move=%v bytes_move_high=%v short=%v below_min=%v blockers=%v warnings=%v | truth on osd.2 now (PGs bytes objects): %s",
			detail["pgs_move"], detail["bytes_move"], detail["bytes_move_high"], detail["pgs_short"], detail["pgs_below_min_size"], pl["blockers"], pl["warnings"], before)
		rev, _ := pl["revision"].(string)
		out, err = h.run("out-osds", map[string]any{"osds": []any{2}}, rev)
		row("run out osd.2", err == nil, "%v | %s | truth %s", out, errText(err), osdIn())
		time.Sleep(20 * time.Second)
		fmt.Println("after out:", waitClean(10*time.Minute), "| PGs on osd.2 now:", node(`ceph pg ls-by-osd 2 2>/dev/null | grep -c active`))
		time.Sleep(45 * time.Second)
		pl = h.plan(map[string]any{"action": "in-osds", "osds": []any{2}})
		detail, _ = pl["detail"].(map[string]any)
		rev, _ = pl["revision"].(string)
		_, err = h.run("in-osds", map[string]any{"osds": []any{2}}, rev)
		row("undo: in osd.2", err == nil, "plan pgs_move=%v bytes_move=%v bytes_move_high=%v | %s | truth %s", detail["pgs_move"], detail["bytes_move"], detail["bytes_move_high"], errText(err), osdIn())
		time.Sleep(20 * time.Second)
		fmt.Println("after in:", waitClean(10*time.Minute), "| osd.2 now:", node(`ceph pg ls-by-osd 2 -f json | python3 -c 'import json,sys; d=json.load(sys.stdin); s=d["pg_stats"] if isinstance(d,dict) else d; print(len(s), sum(p["stat_sum"]["num_bytes"] for p in s), sum(p["stat_sum"]["num_objects"] for p in s))'`))
		if want("race") {
			// 6b. another computer: as soon as the plugin reads the OSD map right before its write, somebody marks
			// osd.1 out. Either the read before sees it (refused), or the answer says it and judges both together.
			time.Sleep(45 * time.Second)
			pl = h.plan(map[string]any{"action": "out-osds", "osds": []any{2}})
			rev, _ = pl["revision"].(string)
			watch := exec.CommandContext(ctx, "bash", "-c", nodeSH+" "+shellQuote(`for i in $(seq 1500); do if pgrep -f "omniview-r[o].*osd dump" >/dev/null; then ceph osd out 1 >/dev/null 2>&1; echo "osd.1 out by the other"; exit 0; fi; sleep 0.01; done; echo missed`))
			var watched []byte
			wd := make(chan struct{})
			go func() { watched, _ = watch.CombinedOutput(); close(wd) }()
			time.Sleep(1 * time.Second)
			out, err = h.run("out-osds", map[string]any{"osds": []any{2}}, rev)
			<-wd
			row("two computers", true, "watcher=%s | %v | %s | truth %s", strings.TrimSpace(string(watched)), out, errText(err), osdIn())
			node("ceph osd in 1 2")
			fmt.Println("after race:", waitClean(10*time.Minute))
		}
		node("ceph osd pool set sbpool size 3; ceph osd pool set .mgr size 3; ceph osd pool set sbpool min_size 2; ceph osd pool set .mgr min_size 2")
		fmt.Println("pools at size 3:", waitClean(5*time.Minute))

	}
	if want("upmap") {
		// 7. upmap leftovers: none in the sandbox.
		p = h.preview("remove-upmap-leftovers", map[string]any{})
		row("upmap leftovers", len(p.Blockers) == 1, "%s", show(p))
	}
	if want("nocap") {
		// 8. Ceph refuses: the change user has no capability for it.
		_, _ = c.StopConnection(ctx, "lab")
		write("omniview-nocap")
		start()
		p = h.preview("set-flag", map[string]any{"flag": "noscrub"})
		_, err = h.run("set-flag", map[string]any{"flag": "noscrub"}, p.Revision)
		row("refusal by Ceph", resource.IsWriteRefused(err), "%s | truth flags=%s", errText(err), flags())
		expected = append(expected, "osd set noscrub (refused by Ceph)")
	}
	_, _ = c.StopConnection(ctx, "lab")

	// The audit log of the cluster: every command of the plugin's cephx users other than a read, since the start.
	got := audit(mark)
	fmt.Printf("audit of the plugin's users since the start (%d):\n", len(got))
	for _, a := range got {
		fmt.Println("  ", a)
	}
	fmt.Printf("permitted by the gate and expected (%d):\n", len(expected))
	for _, e := range expected {
		fmt.Println("  ", e)
	}

	fmt.Println("after:", node("ceph health"), "|", flags(), "|", osdIn())
	if failed {
		os.Exit(1)
	}
}

func asList(v any) []any { l, _ := v.([]any); return l }

// audit lists the commands of the users omniview-* in the audit log of the cluster since the time mark (seconds), one
// line per command and state (dispatch, finished), without the reads.
func audit(mark string) []string {
	script := `import json,sys,datetime
mark=int(sys.argv[1])
reads=("status","health","osd dump","osd crush dump","osd tree","osd df","pg dump","pg ls","osd pool ls","df","osd pool stats","osd erasure-code-profile ls","osd erasure-code-profile get","osd pool autoscale-status","balancer status","progress json","config dump","osd metadata","mon dump","mgr dump","fs dump","versions","device ls","crash ls","log last")
for e in json.load(sys.stdin):
    t=datetime.datetime.strptime(e["stamp"][:19],"%Y-%m-%dT%H:%M:%S").replace(tzinfo=datetime.timezone.utc).timestamp()
    m=e["message"]
    if t<mark or "entity='client.omniview" not in m: continue
    ent=m.split("entity='")[1].split("'")[0]
    cmd=json.loads(m.split("cmd=",1)[1].rsplit(":",1)[0].strip().strip("'"))
    c=cmd[0] if isinstance(cmd,list) else cmd
    if c.get("prefix") in reads: continue
    args={k:v for k,v in c.items() if k not in ("prefix","format")}
    print(e["stamp"][11:19], ent, c.get("prefix"), json.dumps(args,sort_keys=True), m.rsplit(":",1)[1].strip())`
	out := node("ceph log last 10000 info audit -f json | python3 -c " + shellQuote(script) + " " + mark)
	if out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// moving proves that a second out waits while the data of the first still moves, after the 60 s: the 64 MiB of the
// sandbox move in seconds, so the admin holds the movement back with nobackfill and norecover before the first out.
func moving(h *harness, expected *[]string) {
	time.Sleep(70 * time.Second)
	node("ceph osd set nobackfill; ceph osd set norecover")
	waitSnapshot()
	p := h.preview("out-osds", map[string]any{"osds": []any{2}})
	out, err := h.run("out-osds", map[string]any{"osds": []any{2}}, p.Revision)
	row("moving: run out osd.2", err == nil && out["outcome"] == "done", "preview %s | %v | %s | truth %s", show(p), out["message"], errText(err), osdIn())
	if err == nil {
		*expected = append(*expected, "osd out [2]")
	}
	time.Sleep(70 * time.Second)
	truth := node("ceph pg stat")
	second := h.preview("out-osds", map[string]any{"osds": []any{1}})
	row("moving: second out while data moves", len(second.Blockers) > 0 && second.Revision == "", "%s | truth: %s", show(second), truth)
	p = h.preview("in-osds", map[string]any{"osds": []any{2}})
	_, err = h.run("in-osds", map[string]any{"osds": []any{2}}, p.Revision)
	row("moving: in osd.2", err == nil, "%s | truth %s", errText(err), osdIn())
	if err == nil {
		*expected = append(*expected, "osd in [2]")
	}
	node("ceph osd unset nobackfill; ceph osd unset norecover")
	fmt.Println("after moving:", waitClean(10*time.Minute))
}

// guards proves the limits of the change gate with the real plugin: an out and in of one OSD at size 2, a second out
// while the first still moves, a list of all OSDs, noout with norecover. Each dry run that the gate refuses must say
// so in its words; expected gets each write that the gate let through.
func guards(h *harness, expected *[]string) {
	node("ceph osd pool set sbpool size 2 --yes-i-really-mean-it; ceph osd pool set .mgr size 2 --yes-i-really-mean-it; ceph osd pool set sbpool min_size 1; ceph osd pool set .mgr min_size 1")
	fmt.Println("pools at size 2:", waitClean(5*time.Minute))
	time.Sleep(70 * time.Second)

	// Before the out: the dry run of a second out, green now.
	early := h.preview("out-osds", map[string]any{"osds": []any{1}})
	p := h.preview("out-osds", map[string]any{"osds": []any{2}})
	row("guards: preview out osd.2", len(p.Blockers) == 0 && p.Revision != "", "%s", show(p))
	out, err := h.run("out-osds", map[string]any{"osds": []any{2}}, p.Revision)
	row("guards: run out osd.2", err == nil && out["outcome"] == "done", "%v | %s | truth %s", out["message"], errText(err), osdIn())
	if err == nil {
		*expected = append(*expected, "osd out [2]")
	}
	// Within 60 s of the out, by the cluster's clock: a second out is refused by the dry run, in the gate's words.
	waitSnapshot()
	second := h.preview("out-osds", map[string]any{"osds": []any{1}})
	row("guards: second out within 60 s", len(second.Blockers) > 0 && second.Revision == "", "%s", show(second))
	_, err = h.run("out-osds", map[string]any{"osds": []any{1}}, early.Revision)
	row("guards: its run with the early dry run", resource.IsWriteRefused(err), "%s | truth %s", errText(err), osdIn())
	fmt.Println("after out:", waitClean(10*time.Minute))
	time.Sleep(70 * time.Second)
	p = h.preview("in-osds", map[string]any{"osds": []any{2}})
	out, err = h.run("in-osds", map[string]any{"osds": []any{2}}, p.Revision)
	row("guards: in osd.2", err == nil && out["outcome"] == "done", "preview %s | %v | %s | truth %s", show(p), out["message"], errText(err), osdIn())
	if err == nil {
		*expected = append(*expected, "osd in [2]")
	}
	fmt.Println("after in:", waitClean(10*time.Minute))
	time.Sleep(70 * time.Second)

	// Every OSD at once: refused by the dry run and its run; five ids are not even read.
	all := h.preview("out-osds", map[string]any{"osds": []any{0, 1, 2, 3}})
	row("guards: out of all OSDs", len(all.Blockers) > 0 && all.Revision == "", "%s", show(all))
	_, err = h.c.PreviewAction(h.pinned, h.req("out-osds", map[string]any{"osds": []any{0, 1, 2, 3, 4}}, ""))
	row("guards: five OSDs", err != nil, "%v", err)

	// noout, then norecover with it: the dry run refuses, in the gate's words.
	p = h.preview("set-flag", map[string]any{"flag": "noout"})
	_, err = h.run("set-flag", map[string]any{"flag": "noout"}, p.Revision)
	row("guards: set noout", err == nil, "%s | truth flags=%s", errText(err), flags())
	if err == nil {
		*expected = append(*expected, "osd set noout")
	}
	waitSnapshot()
	p = h.preview("set-flag", map[string]any{"flag": "norecover"})
	row("guards: norecover with noout", len(p.Blockers) > 0 && p.Revision == "", "%s | truth flags=%s", show(p), flags())
	p = h.preview("unset-flag", map[string]any{"flag": "noout"})
	_, err = h.run("unset-flag", map[string]any{"flag": "noout"}, p.Revision)
	row("guards: unset noout", err == nil, "%s | truth flags=%s", errText(err), flags())
	if err == nil {
		*expected = append(*expected, "osd unset noout")
	}
	waitSnapshot()
	node("ceph osd pool set sbpool size 3; ceph osd pool set .mgr size 3; ceph osd pool set sbpool min_size 2; ceph osd pool set .mgr min_size 2")
	fmt.Println("pools at size 3:", waitClean(5*time.Minute))
}

func mustValue(m map[string]any) resource.Value {
	v, err := resource.ValueFromNative(m)
	must(err)
	return v
}
