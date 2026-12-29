//go:build !windows

package plugin

import (
	"context"
	"strings"
	"testing"
	"time"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/broker"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// shelvesOf starts the SSH cluster lab with extra lines in its ssh section and asks for its shelves as a window does.
func shelvesOf(t *testing.T, extra string) (map[string]any, *sshdtest.Node) {
	t.Helper()
	c := sshdtest.NewCluster(t)
	c.Extra = extra
	node := c.Add("n1", testFSID)
	h := newHarnessOpts(t, harnessOptions{SSH: true, Ceph: sshFile(c, "mode: plain")})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.StartConnection(ctx, "lab"); err != nil {
		t.Fatal(err)
	}
	h.waitAllRead(t, "lab")
	pinned, _ := h.pinned(ctx, t, "lab")
	value, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "lab"}, Action: actionShelves, Input: mustValue(t, map[string]any{})})
	if err != nil {
		t.Fatal(err)
	}
	native, err := resource.NativeFromValue(value)
	if err != nil {
		t.Fatal(err)
	}
	return native.(map[string]any), node
}

// Without broker.enabled nothing is uploaded or started: the answer says how to turn it on, for the cluster and for
// each host, and no OSD is placed.
func TestShelvesWithoutTheBrokerSayHowToTurnItOn(t *testing.T) {
	out, node := shelvesOf(t, "")
	if out["broker"] != brokerOff || !strings.Contains(out["fix"].(string), "broker: {enabled: true}") {
		t.Fatalf("broker %v: %v", out["broker"], out["fix"])
	}
	// The fake node answers only status: each host that a metadata names says the same.
	hosts, _ := out["hosts"].([]any)
	for _, h := range hosts {
		host := h.(map[string]any)
		if host["state"] != brokerOff || host["fix"] == "" {
			t.Fatalf("host %v", host)
		}
	}
	if out["placed"] != int64(0) {
		t.Fatalf("placed %v", out["placed"])
	}
	if node.Conns.Load() != 1 {
		t.Fatalf("the shelves opened %d SSH connections", node.Conns.Load())
	}
}

// With broker.enabled and a build without the broker, the answer says so, and nothing is uploaded.
func TestShelvesOfABuildWithoutTheBrokerSaySo(t *testing.T) {
	if broker.Source.Bundled() == nil {
		t.Skip("this build has the broker")
	}
	out, node := shelvesOf(t, "broker: {enabled: true}\n")
	if out["broker"] != brokerNotBundled || !strings.Contains(out["fix"].(string), "make broker") {
		t.Fatalf("broker %v: %v", out["broker"], out["fix"])
	}
	if node.Conns.Load() != 1 {
		t.Fatalf("the shelves opened %d SSH connections", node.Conns.Load())
	}
}

// Every OSD of a cluster whose hosts are not read has a reason, and the answer follows its schema through the SDK.
func TestShelvesGiveEveryUnplacedOSDAReason(t *testing.T) {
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
	value, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionShelves, Input: mustValue(t, map[string]any{})})
	if err != nil {
		t.Fatal(err)
	}
	native, err := resource.NativeFromValue(value)
	if err != nil {
		t.Fatal(err)
	}
	out := native.(map[string]any)
	hosts, _ := out["hosts"].([]any)
	osds, _ := out["osds"].([]any)
	if len(hosts) == 0 || len(osds) == 0 || out["broker"] != brokerNoSSH {
		t.Fatalf("broker %v, %d hosts, %d OSDs", out["broker"], len(hosts), len(osds))
	}
	for _, o := range osds {
		osd := o.(map[string]any)
		if osd["known"] != false || osd["reason"] == "" || osd["reason"] == nil {
			t.Fatalf("osd without a reason: %v", osd)
		}
	}
	// The overview of a cluster file without sensitive: true says that serial numbers are held back.
	if out["view"] != "overview" || out["sensitive"] != false {
		t.Fatalf("view %v, sensitive %v", out["view"], out["sensitive"])
	}
	for _, input := range []map[string]any{{"osd": 0, "shelf": "shelf-1"}, {"shelf": "shelf-none"}} {
		if _, err := h.client.Action(pinned, resource.ActionRequest{Route: resource.AccessRoute{Connection: "full"}, Action: actionShelves, Input: mustValue(t, input)}); err == nil {
			t.Fatalf("%v was answered", input)
		}
	}
}
