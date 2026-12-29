//go:build !windows

package plugin

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"github.com/omniviewdev/plugin-sdk/pkg/types"

	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// sshFile is a cluster file with one cluster, lab, whose nodes are the in-process SSH servers of c.
func sshFile(c *sshdtest.Cluster, run string) string {
	var section strings.Builder
	for _, line := range strings.Split(strings.TrimRight(c.SectionYAML(), "\n"), "\n") {
		section.WriteString("      " + line + "\n")
	}
	return "clusters:\n  - id: lab\n    name: Lab\n    hosts: [" + strings.Join(c.Hosts, ", ") + "]\n    run: {" + run + "}\n    ssh:\n" + section.String()
}

func sshAction(t *testing.T, h *harness, action string, input map[string]any) (map[string]any, error) {
	t.Helper()
	value, err := h.client.Action(context.Background(), resource.ActionRequest{Action: action, Input: mustValue(t, input)})
	if err != nil {
		return nil, err
	}
	native, err := resource.NativeFromValue(value)
	if err != nil {
		t.Fatal(err)
	}
	return native.(map[string]any), nil
}

func TestSSHFailoverIsVisibleOnTheClusterRecord(t *testing.T) {
	c := sshdtest.NewCluster(t)
	first := c.Add("n1", testFSID)
	second := c.Add("n2", testFSID)
	first.Stop()
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(c, "mode: plain")})
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := h.client.StartConnection(ctx, "lab"); err != nil || status.Status != types.ConnectionStatusConnected {
		t.Fatalf("%+v %v", status, err)
	}
	pinned, _ := h.pinned(ctx, t, "lab")
	records, err := h.list(pinned, t, "lab", typeCluster)
	if err != nil || len(records) != 1 {
		t.Fatalf("%v", err)
	}
	transport, _ := bodyMap(t, records[0])["transport"].(map[string]any)
	if transport["node"] != "n2" || transport["state"] != "connected" {
		t.Fatalf("the used node is visible: %v", transport)
	}
	if nodes, _ := transport["nodes"].([]any); len(nodes) != 2 || nodes[0] != "n1" || nodes[1] != "n2" {
		t.Fatalf("the nodes in the order they are tried: %v", transport["nodes"])
	}
	passed, _ := transport["passed"].([]any)
	if len(passed) != 1 {
		t.Fatalf("n1 was passed over: %v", transport["passed"])
	}
	if p, _ := passed[0].(map[string]any); p["node"] != "n1" || p["title"] == "" || p["message"] == "" {
		t.Fatalf("n1 is named with the reason: %v", passed[0])
	}
	snapshot, err := h.client.GetConnectionMetadata(ctx, "lab")
	if err != nil || snapshot.Entries[FactNode].Value != "n2" {
		t.Errorf("%v %+v", err, snapshot.Entries)
	}
	if second.Conns.Load() != 1 {
		t.Errorf("one SSH connection for the life of the session, got %d", second.Conns.Load())
	}

	// Stop ends the SSH connection with the session.
	if _, err := h.client.StopConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for second.OpenConns() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a stopped connection leaves its SSH connection open")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := h.provider.accesses.peek("lab"); ok {
		t.Error("a stopped connection leaves its access registered")
	}
}

func TestSSHHostKeyIsApprovedWhileTheConnectionCannotStart(t *testing.T) {
	c := sshdtest.NewCluster(t)
	node := c.Add("n1", testFSID)
	c.Unpinned = true
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(c, "mode: plain")})
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := h.client.StartConnection(ctx, "lab")
	// A class whose words a host replaces by its own ("Access denied") would hide the reason: a start that failed is a
	// connection error, with the plugin's sentence.
	if codeOf(err) != "CONNECTION_ERROR" || !contains(err.Error(), "offered the ssh-ed25519 host key", "which is not in") {
		t.Fatalf("%v", err)
	}
	// The whole reason, with its title and advice, is kept for the start page of the plugin.
	failures, err := sshAction(t, h, actionStartFailures, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := failures["failures"].([]any)
	if len(listed) != 1 {
		t.Fatalf("one failed start: %v", failures)
	}
	failure, _ := listed[0].(map[string]any)
	if failure["connection"] != "lab" || failure["class"] != "host_key_unknown" || failure["title"] == "" || !contains(failure["message"].(string), "offered the ssh-ed25519 host key") || failure["at"] == "" {
		t.Fatalf("the failure of lab in the plugin's words: %v", failure)
	}
	if suggestions, _ := failure["suggestions"].([]any); len(suggestions) == 0 {
		t.Errorf("the advice is kept: %v", failure)
	}
	if started, _ := failures["started"].(map[string]any); len(started) != 0 {
		t.Errorf("a connection that did not start is said to run: %v", started)
	}
	state, err := sshAction(t, h, actionSSHState, map[string]any{"connection": "lab"})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := state["hostKey"].(map[string]any)
	fingerprint, _ := key["fingerprint"].(string)
	if state["configured"] != true || state["node"] != "n1" || state["state"] != "host_key_unknown" || !strings.HasPrefix(fingerprint, "SHA256:") {
		t.Fatalf("the offered key is shown while the start failed: %v", state)
	}
	if _, err := sshAction(t, h, actionSSHTrustKey, map[string]any{"connection": "lab", "fingerprint": "SHA256:wrong"}); err == nil {
		t.Error("a fingerprint that was not offered is approved")
	}
	if _, err := sshAction(t, h, actionSSHTrustKey, map[string]any{"connection": "lab", "node": "n9", "fingerprint": fingerprint}); codeOf(err) != "NOT_FOUND" {
		t.Errorf("a node that is not the connection's: %v", err)
	}
	if _, err := sshAction(t, h, actionSSHTrustKey, map[string]any{"connection": "lab", "fingerprint": fingerprint}); err != nil {
		t.Fatal(err)
	}
	if status, err := h.client.StartConnection(ctx, "lab"); err != nil || status.Status != types.ConnectionStatusConnected {
		t.Fatalf("after approval: %+v %v", status, err)
	}
	failures, err = sshAction(t, h, actionStartFailures, map[string]any{})
	if err != nil || len(failures["failures"].([]any)) != 0 {
		t.Errorf("a start that worked clears the failure: %v %v", failures, err)
	}
	// The start page tells a connection that started and then lost its cluster from one that did not start.
	if started, _ := failures["started"].(map[string]any); started["lab"] == nil || started["lab"] == "" {
		t.Errorf("a connection that started is not said to run: %v", failures)
	}
	if _, err := h.client.StopConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	if failures, err := sshAction(t, h, actionStartFailures, map[string]any{}); err != nil || len(failures["started"].(map[string]any)) != 0 {
		t.Errorf("a stopped connection is said to run: %v %v", failures, err)
	}
	if node.Conns.Load() < 2 {
		t.Errorf("the check and the start both dialled: %d", node.Conns.Load())
	}
	// Never for an agent, never in a menu.
	for _, d := range h.provider.pluginActions().Actions {
		if d.Presentation == nil || d.Presentation.Agent == nil || *d.Presentation.Agent || d.Presentation.Palette == nil || *d.Presentation.Palette || !d.Hidden || d.Scope != sdkaction.ScopePlugin {
			t.Errorf("%s is offered to more than people: %+v", d.ID, d.Presentation)
		}
	}
}

func TestSSHClusterWithoutASectionContactsNothing(t *testing.T) {
	c := sshdtest.NewCluster(t)
	node := c.Add("n1", testFSID)
	text := "clusters:\n  - {id: lab, hosts: [n1.test]}\n"
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: text})
	ctx := context.Background()
	cs, err := h.client.LoadConnections(ctx)
	if err != nil || len(cs) != 2 {
		t.Fatalf("the cluster is listed: %v %d", err, len(cs))
	}
	_, err = h.client.StartConnection(ctx, "lab")
	if codeOf(err) != "UNSUPPORTED" || !contains(err.Error(), "no ssh section", "clusters.yaml", "contacts nothing") {
		t.Fatalf("%v", err)
	}
	state, err := sshAction(t, h, actionSSHState, map[string]any{"connection": "lab"})
	if err != nil || state["configured"] != false {
		t.Fatalf("%v %v", state, err)
	}
	if _, err := sshAction(t, h, actionSSHCheck, map[string]any{"connection": "lab"}); err != nil {
		t.Fatal(err)
	}
	if node.Conns.Load() != 0 {
		t.Error("a cluster without an ssh section was contacted")
	}
}

func TestSSHAccountThatCannotUseCephSaysWhatItNeeds(t *testing.T) {
	c := sshdtest.NewCluster(t)
	node := c.Add("n1", testFSID)
	node.Set("fail", "1")
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(c, "mode: plain")})
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := h.client.StartConnection(ctx, "lab")
	if codeOf(err) != "CONNECTION_ERROR" || !contains(err.Error(), "tester", "keyring") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "EACCES") {
		t.Error("what the node printed reaches the error")
	}
	// Only the code and the message cross the wire: the advice is in the message, and fits it.
	if !contains(err.Error(), "run:", "README", "never reads or shows a keyring") {
		t.Errorf("%v", err)
	}
	if len(foldAdvice("m", (&accessError{node: "n1", sshUser: "tester"}).public().Suggestions)) > maxMessage {
		t.Error("the advice does not fit a message")
	}
}

// The fsid a connection learned on its first start is the runner's on every later start: a node that another cluster
// answers on is then not a failover target.
func TestSSHLearnedFSIDGuardsFailoverAfterARestart(t *testing.T) {
	const other = "11111111-2222-4333-8444-555555555555"
	c := sshdtest.NewCluster(t)
	first := c.Add("n1", testFSID)
	c.Add("n2", other)
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(c, "mode: plain")})
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the first start learns the fsid, the second one uses what was learned
		if status, err := h.client.StartConnection(ctx, "lab"); err != nil || status.Status != types.ConnectionStatusConnected {
			t.Fatalf("%+v %v", status, err)
		}
		if _, err := h.client.StopConnection(ctx, "lab"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	first.Stop()
	pinned, _ := h.pinned(ctx, t, "lab")
	deadline := time.Now().Add(40 * time.Second)
	for {
		records, err := h.list(pinned, t, "lab", typeCluster)
		if err == nil && len(records) == 1 {
			if tr, _ := bodyMap(t, records[0])["transport"].(map[string]any); tr["wrong_cluster"] == other {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the node of another cluster was used after the node of this one went away")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// The dialog of a connection always speaks for the files as they are now: an approval never goes to a host that the
// present configuration does not name, and what a cluster left behind is gone with it.
func TestSSHActionsFollowTheFilesAsTheyAre(t *testing.T) {
	old := sshdtest.NewCluster(t)
	old.Unpinned = true
	old.Add("n1", testFSID)
	now := sshdtest.NewCluster(t)
	now.Unpinned = true
	now.Add("n3", testFSID)
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(old, "mode: plain")})
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err == nil {
		t.Fatal("an unknown key starts")
	}
	state, err := sshAction(t, h, actionSSHState, map[string]any{"connection": "lab"})
	if err != nil || state["node"] != "n1" {
		t.Fatalf("%v %v", state, err)
	}
	oldKey, _ := state["hostKey"].(map[string]any)
	oldPrint, _ := oldKey["fingerprint"].(string)

	// The file changes: another node, another key.
	if err := os.WriteFile(h.ceph, []byte(sshFile(now, "mode: plain")), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err = sshAction(t, h, actionSSHState, map[string]any{"connection": "lab"})
	if err != nil || state["node"] != "n3" {
		t.Fatalf("the dialog still speaks for the old file: %v %v", state, err)
	}
	if _, err := sshAction(t, h, actionSSHTrustKey, map[string]any{"connection": "lab", "fingerprint": oldPrint}); err == nil {
		t.Error("the key of a host that the file no longer names was approved")
	}
	if _, err := sshAction(t, h, actionSSHTrustKey, map[string]any{"connection": "lab", "node": "n1", "fingerprint": oldPrint}); codeOf(err) != "NOT_FOUND" {
		t.Errorf("a node that the file no longer names: %v", err)
	}

	// The cluster is removed from the file: nothing is left to approve, and nothing stays registered.
	if err := os.WriteFile(h.ceph, []byte("clusters: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := sshAction(t, h, actionSSHState, map[string]any{"connection": "lab"}); err == nil {
		t.Error("a removed cluster still answers")
	}
	if _, ok := h.provider.accesses.peek("lab"); ok {
		t.Error("an access of a removed cluster stays registered")
	}
}

// A started session keeps the access it runs on when the file changes; the dialog speaks for the new file.
func TestSSHStartedSessionKeepsItsAccessWhenTheFileChanges(t *testing.T) {
	old := sshdtest.NewCluster(t)
	node := old.Add("n1", testFSID)
	now := sshdtest.NewCluster(t)
	now.Unpinned = true
	now.Add("n3", testFSID)
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(old, "mode: plain")})
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := h.client.StartConnection(ctx, "lab"); err != nil || status.Status != types.ConnectionStatusConnected {
		t.Fatalf("%+v %v", status, err)
	}
	running, _ := h.provider.accesses.peek("lab")
	if err := os.WriteFile(h.ceph, []byte(sshFile(now, "mode: plain")), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := sshAction(t, h, actionSSHState, map[string]any{"connection": "lab"})
	if err != nil || state["node"] != "n3" {
		t.Fatalf("the dialog speaks for the present file: %v %v", state, err)
	}
	if still, _ := h.provider.accesses.peek("lab"); still != running || node.OpenConns() != 1 {
		t.Errorf("the running session lost its access (%d connections)", node.OpenConns())
	}
	if _, err := h.client.StopConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
}

// peek is the access of a connection, if any.
func (a *accesses) peek(id string) (*sshrunner.Access, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.byID[id]
	if !ok {
		return nil, false
	}
	return e.acc, true
}

// A host of the list that is this computer is not dialled, and the person is told why: the next node serves, and the
// cluster record names the one that was passed over.
func TestSSHHostThatIsThisComputerIsPassedOverWithItsReason(t *testing.T) {
	c := sshdtest.NewCluster(t)
	c.Add("n1", testFSID)
	// localhost has no entry under ssh.nodes: its address would come from the list, and the list is checked.
	file := strings.Replace(sshFile(c, "mode: plain"), "hosts: [n1.test]", "hosts: [localhost, n1.test]", 1)
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: file})
	ctx := context.Background()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := h.client.StartConnection(ctx, "lab"); err != nil || status.Status != types.ConnectionStatusConnected {
		t.Fatalf("%+v %v", status, err)
	}
	pinned, _ := h.pinned(ctx, t, "lab")
	records, err := h.list(pinned, t, "lab", typeCluster)
	if err != nil || len(records) != 1 {
		t.Fatalf("%v", err)
	}
	transport, _ := bodyMap(t, records[0])["transport"].(map[string]any)
	passed, _ := transport["passed"].([]any)
	if transport["node"] != "n1" || len(passed) != 1 {
		t.Fatalf("%v", transport)
	}
	if p, _ := passed[0].(map[string]any); p["node"] != "localhost" || !strings.Contains(p["message"].(string), "this computer") {
		t.Fatalf("the reason is in words: %v", passed[0])
	}
}
