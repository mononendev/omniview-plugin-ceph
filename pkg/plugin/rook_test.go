//go:build !windows

package plugin

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	logging "github.com/omniviewdev/plugin-sdk/log"
	"github.com/omniviewdev/plugin-sdk/log/logtest"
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

// A kubeconfig whose every string holds a marker: when the toolbox goes and the API server refuses, the record, the
// state of the connection, the facts, the errors and the log say why without any of its values.
func TestToolboxRecordQuotesNothingOfTheKubeconfig(t *testing.T) {
	const marker = "MARKERq7Zx"
	k := sshdtest.NewKube(t, testFSID)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	h := newHarnessOpts(t, harnessOptions{Ceph: rookFile(k.WriteKubeconfig(k.Hostile(marker).Doc))})
	// After the plugin is made: it sets the logger of the process.
	sink := &logtest.RecordingSink{}
	old := logging.Default()
	logging.SetDefault(logging.New(logging.Config{Backend: logging.NewSinkBackend(sink), Level: logging.NewLevelController(logging.LevelDebug)}))
	t.Cleanup(func() { logging.SetDefault(old) })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := h.client.LoadConnections(ctx); err != nil {
		t.Fatal(err)
	}
	if status, err := h.client.StartConnection(ctx, "kube"); err != nil || status.Status != types.ConnectionStatusConnected {
		t.Fatalf("%+v %v", status, err)
	}
	pinned, _ := h.pinned(ctx, t, "kube")
	k.ListCode.Store(403)
	k.Delete("rook-ceph-tools-5f7d8c9b6-a")
	var seen []string
	deadline := time.Now().Add(30 * time.Second)
	for {
		records, err := h.list(pinned, t, "kube", typeCluster)
		if err != nil || len(records) != 1 {
			t.Fatalf("%v", err)
		}
		body := bodyMap(t, records[0])
		transport, _ := body["transport"].(map[string]any)
		status, err := h.client.CheckConnection(ctx, "kube")
		snapshot, merr := h.client.GetConnectionMetadata(ctx, "kube")
		seen = []string{fmt.Sprint(body), fmt.Sprint(status), fmt.Sprint(err), fmt.Sprint(snapshot), fmt.Sprint(merr)}
		if failure, _ := transport["failure"].(map[string]any); failure["class"] == "forbidden" {
			if !strings.Contains(fmt.Sprint(failure["message"]), "may not list the pods") {
				t.Fatalf("the failure says why: %v", failure)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the refusal is not on the record: %v", transport)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(sink.Records()) == 0 {
		t.Fatal("the log was not captured")
	}
	for _, r := range sink.Records() {
		seen = append(seen, fmt.Sprint(r.ToMap()))
	}
	for _, text := range seen {
		if strings.Contains(text, marker) {
			t.Fatalf("the marker is in %s", text)
		}
	}
}
