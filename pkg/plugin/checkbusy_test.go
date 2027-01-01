package plugin

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/omniviewdev/plugin-sdk/pkg/types"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

// checkOf is the answer of CheckConnection for a session whose cluster is in conn, with uploading telling whether bytes of
// an upload arrive.
func checkOf(t *testing.T, conn cluster.Connection, uploading func() bool) types.ConnectionStatus {
	t.Helper()
	acc := &sshrunner.Access{}
	var sent int64
	acc.Uploads.SetSource(func() map[string]int64 {
		if !uploading() {
			return nil
		}
		sent++
		return map[string]int64{"n1": sent}
	})
	// A first look proves nothing, a later one sees the bytes change.
	acc.Uploads.Moving("")
	s := &session{spec: connections.Spec{ID: "lab"}, acc: acc, latest: &cluster.Snapshot{FSID: "f", Conn: conn}}
	status, err := checkConnection(context.Background(), types.Connection{ID: "lab"}, s)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

// A status that is late only because the broker is uploaded says pending, which the host takes for no word against the
// server: it keeps the open views, counts no failure and asks again in a few seconds. Every other way to be silent stays
// as it was, and so does a cluster that hangs for real once the upload has ended or the bound is over.
func TestAStatusThatIsLateBecauseOfAnUploadIsPendingAndNothingElseChanges(t *testing.T) {
	now := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	nowFunc = func() time.Time { return now }
	t.Cleanup(func() { nowFunc = time.Now })
	since := now.Add(-40 * time.Second)
	uploading := func() bool { return true }

	busy := checkOf(t, cluster.Connection{State: cluster.ConnNoAnswer, Since: since, Busy: true}, uploading)
	if busy.Status != types.ConnectionStatusPending || !strings.Contains(busy.Details, "busy with the upload of the broker") || !strings.Contains(busy.Details, "40s ago") {
		t.Fatalf("busy: %+v", busy)
	}
	// Not busy: the status did not come and nothing says why.
	if got := checkOf(t, cluster.Connection{State: cluster.ConnNoAnswer, Since: since}, uploading); got.Status != types.ConnectionStatusUnavailable {
		t.Fatalf("not busy: %+v", got)
	}
	// Busy that ends: the upload is over, and a cluster that is silent then is said so at once.
	if got := checkOf(t, cluster.Connection{State: cluster.ConnNoAnswer, Since: since, Busy: true}, func() bool { return false }); got.Status != types.ConnectionStatusUnavailable {
		t.Fatalf("the upload ended: %+v", got)
	}
	// A cluster that hangs for real while an upload goes on is said so after 3 minutes at the latest.
	for _, c := range []struct {
		age  time.Duration
		want types.ConnectionStatusCode
	}{{2*time.Minute + 59*time.Second, types.ConnectionStatusPending}, {3*time.Minute + time.Second, types.ConnectionStatusUnavailable}} {
		if got := checkOf(t, cluster.Connection{State: cluster.ConnNoAnswer, Since: now.Add(-c.age), Busy: true}, uploading); got.Status != c.want {
			t.Fatalf("silent for %s during an upload: %+v", c.age, got)
		}
	}
	// A lost connection and no quorum are never busy.
	for _, state := range []cluster.ConnState{cluster.ConnLost, cluster.ConnNoQuorum} {
		if got := checkOf(t, cluster.Connection{State: state, Since: since, Busy: true}, uploading); got.Status != types.ConnectionStatusUnavailable {
			t.Fatalf("%s: %+v", state, got)
		}
	}
}
