package connections

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/omniviewdev/plugin-sdk/pkg/link"
	"github.com/omniviewdev/systems-broker/pkg/sshsection"
)

const fsid = "6d8c3a1e-0b6f-4a8e-9a53-1f2f4c0d7b11"

func write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// The file of the Proxmox VE plugin holds a token. Nothing of it may reach a connection, an error or a spec.
const pveFileText = `
clusters:
  - id: home
    name: Home lab
    url: https://pve1.lan:8006
    token_id: root@pam!omniview
    token_secret: SECRET-TOKEN-VALUE
    insecure_skip_verify: true
    ssh:
      user: root
      port: 2222
      identity_files: [~/.ssh/pve]
      nodes:
        pve2: {address: 10.0.0.2}
  - id: plain
    url: https://10.1.2.3:8006
    token_id: a@pve!b
    token_secret: ANOTHER-SECRET
`

func TestProxmoxFileKeepsIDAndHost(t *testing.T) {
	file := write(t, "clusters.yaml", pveFileText)
	connections, err := Load(context.Background(), Files{Proxmox: []string{file}})
	if err != nil {
		t.Fatal(err)
	}
	if len(connections) != 2 || connections[0].ID != "home" || connections[0].Name != "Home lab" || connections[1].ID != "plain" || connections[1].Name != "plain" {
		t.Fatalf("connections: %+v", connections)
	}
	for _, c := range connections {
		dump := strings.Join([]string{toString(c.Data), toString(c.Labels), c.Target}, " ")
		for _, forbidden := range []string{"SECRET", "token", "identity", ".ssh"} {
			if strings.Contains(dump, forbidden) {
				t.Errorf("connection %s leaks %q: %s", c.ID, forbidden, dump)
			}
		}
	}
	spec, err := Resolve(Files{Proxmox: []string{file}}, connections[0])
	if err != nil {
		t.Fatal(err)
	}
	if spec.Hosts[0] != "pve1.lan" || spec.SSH == nil || spec.SSH.User != "root" || spec.SSH.Port != 2222 || spec.SSH.IdentityFiles[0] != "~/.ssh/pve" || spec.Run.Mode != RunPlain {
		t.Fatalf("spec: %+v", spec)
	}
}

func toString(m map[string]any) string {
	var b strings.Builder
	for k, v := range m {
		b.WriteString(k + "=")
		b.WriteString(strings.TrimSpace(strings.ReplaceAll(strings.ToLower(anyString(v)), "\n", " ")))
		b.WriteString(";")
	}
	return b.String()
}

func anyString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func TestProxmoxFileErrorsNeverQuoteTheFile(t *testing.T) {
	for name, text := range map[string]string{
		"syntax":    "clusters:\n  - id: a\n    token_secret: SECRET-TOKEN-VALUE\n  bad: [\n",
		"type":      "clusters:\n  - id: {x: 1}\n    token_secret: SECRET-TOKEN-VALUE\n",
		"url":       "clusters:\n  - id: a\n    url: ftp://x\n    token_secret: SECRET-TOKEN-VALUE\n",
		"duplicate": "clusters:\n  - {id: a, url: 'https://x:8006', token_secret: SECRET-TOKEN-VALUE}\n  - {id: a, url: 'https://y:8006', token_secret: SECRET-TOKEN-VALUE}\n",
	} {
		_, err := Load(context.Background(), Files{Proxmox: []string{write(t, "c.yaml", text)}})
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error quotes the secret: %v", name, err)
		}
	}
}

const cephFileText = `
clusters:
  - id: lab
    name: Lab
    fsid: ` + fsid + `
    hosts: [ceph1.lan, 10.0.0.2]
    ssh: {user: root, port: 22, identity_files: [~/.ssh/ceph]}
    run: {mode: cephadm, user: omniview-ro}
  - id: manual
    hosts: [ceph9.lan]
    run: {mode: plain, cluster: backup}
  - id: rook
    run:
      mode: rook
      user: omniview-ro
      rook: {kubeconfig: ~/.kube/prod.yaml, context: prod}
`

func TestCephFileDirectClusters(t *testing.T) {
	file := write(t, "ceph.yaml", cephFileText)
	files := Files{Ceph: []string{file}}
	connections, err := Load(context.Background(), files)
	if err != nil {
		t.Fatal(err)
	}
	if len(connections) != 3 {
		t.Fatalf("got %d connections", len(connections))
	}
	byID := map[string]int{}
	for i, c := range connections {
		byID[c.ID] = i
	}
	lab := connections[byID["lab"]]
	if len(lab.Keys) != 1 || lab.Keys[0] != (link.ConnectionKey{Kind: link.KindCephFSID, Value: fsid}) {
		t.Errorf("keys: %+v", lab.Keys)
	}
	if !strings.HasPrefix(lab.Target, "sha256:") || len(lab.Target) > 128 {
		t.Errorf("target %q", lab.Target)
	}
	if strings.Contains(toString(lab.Data)+toString(lab.Labels), ".ssh") {
		t.Error("the identity file reached the connection")
	}
	if manual := connections[byID["manual"]]; len(manual.Keys) != 0 || manual.Target != "" {
		t.Errorf("an unpinned cluster states no key and no target: %+v %q", manual.Keys, manual.Target)
	}
	spec, err := Resolve(files, lab)
	if err != nil || spec.Run != (Run{Mode: RunCephadm, User: "omniview-ro"}) || spec.SSH.IdentityFiles[0] != "~/.ssh/ceph" || spec.FSID != fsid {
		t.Fatalf("spec %+v: %v", spec, err)
	}
	rook, err := Resolve(files, connections[byID["rook"]])
	if err != nil {
		t.Fatal(err)
	}
	if want := (Rook{Kubeconfig: "~/.kube/prod.yaml", Context: "prod", Namespace: "rook-ceph", Deployment: "rook-ceph-tools"}); rook.Run.Rook == nil || *rook.Run.Rook != want || rook.Run.User != "omniview-ro" {
		t.Errorf("rook defaults: %+v", rook.Run.Rook)
	}
	var noSSH *NotConfiguredError
	if err := rook.Reachable(); !errors.As(err, &noSSH) || !noSSH.Rook || !strings.Contains(err.Error(), "Kubernetes") {
		t.Errorf("a rook cluster has no SSH, and says so: %v", err)
	}
	if strings.Contains(toString(connections[byID["rook"]].Labels)+toString(connections[byID["rook"]].Data), "kube/prod") {
		t.Error("the path of the kubeconfig reached the connection")
	}
}

func TestRookSection(t *testing.T) {
	spec, err := parseClusterFile([]byte("clusters:\n  - {id: a, run: {mode: rook, rook: {kubeconfig: /k, context: 'admin@prod', namespace: ceph, selector: 'app in (tools),tier=ceph', container: ceph}}}\n"), "f")
	if err != nil {
		t.Fatal(err)
	}
	if want := (Rook{Kubeconfig: "/k", Context: "admin@prod", Namespace: "ceph", Selector: "app in (tools),tier=ceph", Container: "ceph"}); *spec[0].Run.Rook != want {
		t.Fatalf("%+v", spec[0].Run.Rook)
	}
	for name, rook := range map[string]string{
		"no kubeconfig":        "{context: c}",
		"relative kubeconfig":  "{kubeconfig: kube.yaml, context: c}",
		"home without slash":   "{kubeconfig: '~kube', context: c}",
		"no context":           "{kubeconfig: /k}",
		"control in context":   "{kubeconfig: /k, context: \"a\\nb\"}",
		"deployment and label": "{kubeconfig: /k, context: c, deployment: d, selector: a=b}",
		"bad namespace":        "{kubeconfig: /k, context: c, namespace: Rook_Ceph}",
		"bad deployment":       "{kubeconfig: /k, context: c, deployment: 'tools;sh'}",
		"empty selector":       "{kubeconfig: /k, context: c, selector: ' '}",
		"bad selector":         "{kubeconfig: /k, context: c, selector: 'a=(b'}",
		"bad container":        "{kubeconfig: /k, context: c, container: '-x'}",
		"unknown key":          "{kubeconfig: /k, context: c, token: x}",
	} {
		if _, err := parseClusterFile([]byte("clusters:\n  - {id: a, run: {mode: rook, rook: "+rook+"}}\n"), "f"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCephFileRefusals(t *testing.T) {
	for name, text := range map[string]string{
		"unknown field":        "clusters:\n  - {id: a, hosts: [h], keyring: /etc/ceph/k}\n",
		"unknown run field":    "clusters:\n  - {id: a, hosts: [h], run: {mode: plain, key: x}}\n",
		"no hosts":             "clusters:\n  - {id: a}\n",
		"bad host":             "clusters:\n  - {id: a, hosts: ['h; rm -rf /']}\n",
		"option as host":       "clusters:\n  - {id: a, hosts: ['-oProxyCommand=x']}\n",
		"user at host":         "clusters:\n  - {id: a, hosts: ['root@h']}\n",
		"repeated host":        "clusters:\n  - {id: a, hosts: [h, H]}\n",
		"bad id":               "clusters:\n  - {id: A b, hosts: [h]}\n",
		"bad fsid":             "clusters:\n  - {id: a, hosts: [h], fsid: 00000000-0000-0000-0000-000000000000}\n",
		"bad mode":             "clusters:\n  - {id: a, hosts: [h], run: {mode: docker}}\n",
		"option as user":       "clusters:\n  - {id: a, hosts: [h], run: {user: '-x'}}\n",
		"cluster with cephadm": "clusters:\n  - {id: a, hosts: [h], run: {mode: cephadm, cluster: c}}\n",
		"rook with hosts":      "clusters:\n  - {id: a, hosts: [h], run: {mode: rook, rook: {kubeconfig: /k, context: c}}}\n",
		"rook with ssh":        "clusters:\n  - {id: a, ssh: {user: root}, run: {mode: rook, rook: {kubeconfig: /k, context: c}}}\n",
		"rook no context":      "clusters:\n  - {id: a, run: {mode: rook, rook: {}}}\n",
		"rook no section":      "clusters:\n  - {id: a, run: {mode: rook}}\n",
		"rook with cluster":    "clusters:\n  - {id: a, run: {mode: rook, cluster: c, rook: {kubeconfig: /k, context: c}}}\n",
		"rook section only":    "clusters:\n  - {id: a, hosts: [h], run: {rook: {kubeconfig: /k, context: c}}}\n",
		"two documents":        "clusters: []\n---\nclusters: []\n",
		"duplicate":            "clusters:\n  - {id: a, hosts: [h]}\n  - {id: a, hosts: [h]}\n",
	} {
		if _, err := parseClusterFile([]byte(text), "f"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The opt-in to changes is only in the plugin's own file, so a Proxmox VE cluster can need an entry in both files. It
// is one connection then, the own entry, and the other clusters of the Proxmox VE file stay.
func TestOwnEntryReplacesTheProxmoxEntryOfTheSameID(t *testing.T) {
	pve := write(t, "pve.yaml", pveFileText)
	ceph := write(t, "ceph.yaml", "clusters:\n  - {id: home, name: Own, hosts: [h], changes: true}\n")
	both := Files{Ceph: []string{ceph}, Proxmox: []string{pve}}
	connections, err := Load(context.Background(), both)
	if err != nil {
		t.Fatal(err)
	}
	if len(connections) != 2 || connections[0].ID != "home" || connections[0].Name != "Own" || connections[0].Labels["source"] != "Ceph cluster file" || connections[1].ID != "plain" {
		t.Fatalf("connections: %+v", connections)
	}
	spec, err := Resolve(both, connections[0])
	if err != nil || !spec.Changes || len(spec.Hosts) != 1 || spec.Hosts[0] != "h" || spec.SSH != nil {
		t.Fatalf("the own entry must come alone, with nothing of the other: %v %+v", err, spec)
	}

	// A connection that the host remembers from the Proxmox VE file.
	before, err := Load(context.Background(), Files{Proxmox: []string{pve}})
	if err != nil {
		t.Fatal(err)
	}
	if spec, err = Resolve(both, before[0]); err != nil || spec.Name != "Own" || !spec.Changes {
		t.Fatalf("a remembered connection must get the own entry: %v %+v", err, spec)
	}
	if spec, err = Resolve(both, before[1]); err != nil || spec.ID != "plain" || spec.Changes {
		t.Fatalf("a cluster without an own entry stays as it was: %v %+v", err, spec)
	}
	// Without the own entry the opt-in is gone.
	if err := os.WriteFile(ceph, []byte("clusters: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if spec, err = Resolve(both, before[0]); err != nil || spec.Changes || spec.Name != "Home lab" {
		t.Fatalf("the Proxmox VE entry must be back, read-only: %v %+v", err, spec)
	}
	if _, err = Resolve(both, connections[0]); err == nil {
		t.Fatal("a connection of the own file must be refused once its entry is gone")
	}
}

func TestTwoFilesOfOneKindDoNotShareIDs(t *testing.T) {
	own := "clusters:\n  - {id: home, hosts: [h]}\n"
	for name, files := range map[string]Files{
		"own files":        {Ceph: []string{write(t, "a.yaml", own), write(t, "b.yaml", own)}},
		"Proxmox VE files": {Proxmox: []string{write(t, "a.yaml", pveFileText), write(t, "b.yaml", pveFileText)}},
		"Proxmox VE files with an own entry": {
			Ceph:    []string{write(t, "own.yaml", own)},
			Proxmox: []string{write(t, "a.yaml", pveFileText), write(t, "b.yaml", pveFileText)},
		},
	} {
		if _, err := Load(context.Background(), files); err == nil || !strings.Contains(err.Error(), `"home"`) {
			t.Errorf("%s: an id in two of them must be refused: %v", name, err)
		}
	}
}

func TestMissingFilesAreSkippedAndResolveReadsOnlyListedFiles(t *testing.T) {
	file := write(t, "ceph.yaml", "clusters:\n  - {id: a, hosts: [h]}\n")
	files := Files{Ceph: []string{filepath.Join(t.TempDir(), "none.yaml"), file}}
	connections, err := Load(context.Background(), files)
	if err != nil || len(connections) != 1 {
		t.Fatalf("%v %+v", err, connections)
	}
	other := write(t, "other.yaml", "clusters:\n  - {id: a, hosts: [elsewhere]}\n")
	c := connections[0]
	c.Data = map[string]any{dataSource: string(SourceCeph), dataFile: other}
	if _, err := Resolve(files, c); err == nil {
		t.Error("a file that is not listed must not be read")
	}
	c.Data = map[string]any{dataSource: "x", dataFile: file}
	if _, err := Resolve(files, c); err == nil {
		t.Error("an unknown source must be refused")
	}
	if err := os.WriteFile(file, []byte("clusters: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Resolve(files, connections[0]); err == nil {
		t.Error("a cluster removed from its file must be refused")
	}
}

func TestNodesAreNamedAndOrdered(t *testing.T) {
	spec := Spec{Hosts: []string{"Ceph1.lan", "10.0.0.2", "ceph1.other", "-bad.lan"}, SSH: &sshsection.Section{User: "root", Nodes: map[string]sshsection.Node{"zeta": {Address: "10.0.0.9"}, "alpha": {Address: "10.0.0.8"}, "ceph1": {}}}}
	var got []string
	for _, n := range spec.Nodes() {
		got = append(got, n.Name+"="+n.Host)
	}
	want := "ceph1=Ceph1.lan n2=10.0.0.2 n3=ceph1.other n4=-bad.lan alpha= zeta="
	if strings.Join(got, " ") != want {
		t.Fatalf("%v", got)
	}
}

func TestClusterWithoutASectionIsListedAndSaysWhatIsMissing(t *testing.T) {
	file := write(t, "clusters.yaml", "clusters:\n  - {id: a, hosts: [h]}\n")
	files := Files{Ceph: []string{file}}
	cs, err := Load(context.Background(), files)
	if err != nil || len(cs) != 1 || cs[0].Labels["ssh"] != "not configured" {
		t.Fatalf("%v %+v", err, cs)
	}
	spec, err := Resolve(files, cs[0])
	if err != nil {
		t.Fatal(err)
	}
	var missing *NotConfiguredError
	if err := spec.Reachable(); !errors.As(err, &missing) || !strings.Contains(err.Error(), "clusters.yaml") || !strings.Contains(err.Error(), "contacts nothing") {
		t.Fatalf("%v", err)
	}
}

func TestSectionIsDecodedStrictlyAndErrorsNameTheLine(t *testing.T) {
	for name, text := range map[string]string{
		"unknown key":   "clusters:\n  - id: a\n    hosts: [h]\n    ssh:\n      user: root\n      passwd: x\n",
		"no user":       "clusters:\n  - id: a\n    hosts: [h]\n    ssh:\n      port: 22\n",
		"empty section": "clusters:\n  - id: a\n    hosts: [h]\n    ssh:\n",
		"old key":       "clusters:\n  - id: a\n    hosts: [h]\n    ssh: {user: root, identity_file: x}\n",
	} {
		file := write(t, "c.yaml", text)
		files := Files{Ceph: []string{file}}
		cs, err := Load(context.Background(), files)
		if err != nil || len(cs) != 1 || cs[0].Labels["ssh"] != "invalid" {
			t.Errorf("%s: an invalid section lists the cluster: %v", name, err)
			continue
		}
		spec, _ := Resolve(files, cs[0])
		err = spec.Reachable()
		if err == nil || !strings.Contains(err.Error(), "line") || !strings.Contains(err.Error(), "c.yaml") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// From the same ssh section the plugin dials what the Proxmox VE plugin dials: a node the file names. The host of the API
// URL is a node only when it is a name; an address there may be a port forward, a tunnel or a virtual address.
func TestProxmoxURLDialsOnlyWhatTheFileNamesAsANode(t *testing.T) {
	text := `
clusters:
  - id: forwarded
    url: https://127.0.0.1:28006
    ssh:
      user: root
      nodes:
        pve-sandbox: {address: 127.0.0.1, port: 28022}
  - id: loopback
    url: https://localhost:8006
    ssh: {user: root, port: 28022}
  - id: address
    url: https://10.1.2.3:8006
    ssh:
      user: root
      nodes:
        pve1: {address: 10.1.2.4}
  - id: lone-address
    url: https://10.1.2.3:8006
    ssh: {user: root}
  - id: named
    url: https://pve1.lan:8006
    ssh: {user: root}
`
	file := write(t, "clusters.yaml", text)
	files := Files{Proxmox: []string{file}}
	cs, err := Load(context.Background(), files)
	if err != nil {
		t.Fatal(err)
	}
	specs := map[string]Spec{}
	for _, c := range cs {
		spec, err := Resolve(files, c)
		if err != nil {
			t.Fatal(err)
		}
		specs[c.ID] = spec
		if c.ID == "loopback" && c.Labels["ssh"] != "no node" {
			t.Errorf("a cluster with no node to dial says so on its connection: %v", c.Labels)
		}
	}
	nodes := func(id string) string {
		var got []string
		for _, n := range specs[id].Nodes() {
			got = append(got, n.Name+"="+n.Host)
		}
		return strings.Join(got, " ")
	}
	if got := nodes("forwarded"); got != "pve-sandbox=" {
		t.Errorf("a forwarded URL is never dialled; the node of the section is: %q", got)
	}
	if err := specs["forwarded"].Reachable(); err != nil {
		t.Errorf("%v", err)
	}
	var missing *NotConfiguredError
	if err := specs["loopback"].Reachable(); !errors.As(err, &missing) || !strings.Contains(err.Error(), "localhost") || !strings.Contains(err.Error(), "ssh.nodes") || !strings.Contains(err.Error(), "clusters.yaml") {
		t.Errorf("a loopback address of the URL alone is refused with the way out: %v", err)
	}
	if got := nodes("address"); got != "pve1=" {
		t.Errorf("an address in the URL gives way to the nodes of the section: %q", got)
	}
	if got := nodes("lone-address"); got != "n1=10.1.2.3" || !strings.Contains(specs["lone-address"].HostsFrom, "url") {
		t.Errorf("an address that is all the file names is dialled, and said to come from the URL: %q %q", got, specs["lone-address"].HostsFrom)
	}
	if got := nodes("named"); got != "pve1=pve1.lan" || !strings.Contains(specs["named"].HostsFrom, "url") {
		t.Errorf("a node name in the URL is a node: %q %q", got, specs["named"].HostsFrom)
	}
}

// keep_broker reaches the spec from both files, as the shared section reads it: on only with broker.enabled's own key
// beside it, off when absent, and a value that is not exactly true or false is refused with its line, as the Proxmox VE
// plugin refuses it.
func TestKeepBrokerReachesTheSpecFromBothFiles(t *testing.T) {
	section := func(keep string) string {
		return "ssh:\n      user: root\n      nodes: {n1: {address: 10.0.0.2}}\n      broker: {enabled: true" + keep + "}\n"
	}
	own := func(keep string) string {
		return "clusters:\n  - id: a\n    hosts: [n1]\n    " + section(keep)
	}
	pve := func(keep string) string {
		return "clusters:\n  - id: a\n    url: https://n1.lan:8006\n    token_id: a@pve!b\n    token_secret: S\n    " + section(keep)
	}
	for kind, text := range map[string]func(string) string{"ceph": own, "proxmox": pve} {
		files := func(file string) Files {
			if kind == "ceph" {
				return Files{Ceph: []string{file}}
			}
			return Files{Proxmox: []string{file}}
		}
		for keep, want := range map[string]bool{"": false, ", keep_broker: true": true, ", keep_broker: false": false} {
			file := write(t, kind+".yaml", text(keep))
			cs, err := Load(context.Background(), files(file))
			if err != nil || len(cs) != 1 {
				t.Fatalf("%s %q: %v", kind, keep, err)
			}
			spec, err := Resolve(files(file), cs[0])
			if err != nil || spec.SSH == nil || !spec.SSH.Broker.Enabled || spec.SSH.Broker.KeepBroker != want {
				t.Errorf("%s %q: %+v %v", kind, keep, spec.SSH, err)
			}
		}
		file := write(t, kind+".yaml", text(", keep_broker: yes"))
		cs, _ := Load(context.Background(), files(file))
		spec, _ := Resolve(files(file), cs[0])
		if err := spec.Reachable(); err == nil || !strings.Contains(err.Error(), "keep_broker must be true or false") || !strings.Contains(err.Error(), "line") {
			t.Errorf("%s: a value that is not a bool: %v", kind, err)
		}
	}
}
