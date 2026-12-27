//go:build !windows

package plugin

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/omniviewdev/plugin-sdk/pkg/types"

	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

func rookFile(path string) string {
	return "clusters:\n  - {id: kube, name: Kube, run: {mode: rook, rook: {kubeconfig: " + strconv.Quote(path) + ", context: " + sshdtest.KubeContext + "}}}\n"
}

// The toolbox pod in use is a connection fact that follows a move to another pod, and the record says when the
// kubeconfig does not check the certificate of the API server.
func TestToolboxPodIsAFactThatFollowsAMove(t *testing.T) {
	k := sshdtest.NewKube(t, testFSID)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	h := newHarnessOpts(t, harnessOptions{Ceph: rookFile(k.Kubeconfig(sshdtest.KubeconfigOptions{Insecure: true}))})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := h.client.StartConnection(ctx, "kube"); err != nil || status.Status != types.ConnectionStatusConnected {
		t.Fatalf("%+v %v", status, err)
	}
	fact := func() any {
		snapshot, err := h.client.GetConnectionMetadata(ctx, "kube")
		if err != nil {
			return err
		}
		return snapshot.Entries[FactNode].Value
	}
	deadline := time.Now().Add(10 * time.Second)
	for fact() != "rook-ceph-tools-5f7d8c9b6-a" {
		if time.Now().After(deadline) {
			t.Fatalf("the pod in use: %v", fact())
		}
		time.Sleep(50 * time.Millisecond)
	}
	pinned, _ := h.pinned(ctx, t, "kube")
	records, err := h.list(pinned, t, "kube", typeCluster)
	if err != nil || len(records) != 1 {
		t.Fatalf("%v", err)
	}
	transport, _ := bodyMap(t, records[0])["transport"].(map[string]any)
	if transport["via"] != "kubernetes" || transport["insecure_tls"] != true {
		t.Fatalf("transport %v", transport)
	}

	k.AddPod("rook-ceph-tools-5f7d8c9b6-b")
	k.Delete("rook-ceph-tools-5f7d8c9b6-a")
	deadline = time.Now().Add(30 * time.Second)
	for fact() != "rook-ceph-tools-5f7d8c9b6-b" {
		if time.Now().After(deadline) {
			t.Fatalf("the fact still names %v after the move", fact())
		}
		time.Sleep(100 * time.Millisecond)
	}
}
