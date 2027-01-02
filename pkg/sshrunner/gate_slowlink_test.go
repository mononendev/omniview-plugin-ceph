//go:build slowlink

package sshrunner

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// The time of a change through the gate on a slow link (800 ms, 0.9 Mbit/s, answers of the size of 100 OSDs): alone, and
// beside a page that reads the same things. Run: go test -tags slowlink -run TestTheGateOnASlowLink -v ./pkg/sshrunner
func TestTheGateOnASlowLink(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	acc, err := NewAccess(c.Spec(connections.RunPlain))
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Access: acc, Run: connections.Run{Mode: connections.RunPlain, ChangeUser: "rw"}, FSID: fsidA, Changes: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); acc.Close() })
	warm(t, r)
	m := gatetest.Hosts(1, 10, 10)
	dir := t.TempDir()
	pad := map[string]int{"osd_dump": 160 << 10, "osd_crush_dump": 70 << 10}
	var lines []string
	for file, cmd := range map[string]cephcmd.AnyCommand{"status": cephcmd.Status(), "osd_dump": cephcmd.OSDDump(), "osd_crush_dump": cephcmd.OSDCrushDump(),
		"config": cephcmd.ConfigDump(), "pg": cephcmd.PGDumpSummary()} {
		out, err := m.Run(context.Background(), cmd.ArgvFor(cephcmd.Tentacle), cephcmd.Limits{})
		if err != nil {
			t.Fatal(err)
		}
		// padded to the size of 100 OSDs (blanks after the JSON)
		out.Stdout = append(out.Stdout, []byte(strings.Repeat(" ", max(0, pad[file]-len(out.Stdout))))...)
		t.Logf("%s: %d bytes", file, len(out.Stdout))
		path := filepath.Join(dir, file)
		if err := os.WriteFile(path, out.Stdout, 0o600); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, strings.Join(cmd.Spec().Prefix, " ")+"\tcat\t"+path)
	}
	line := newLine(800*time.Millisecond, 0.9, 512<<10)
	t.Cleanup(line.Close)
	ssh, err := line.Proxy(fmt.Sprintf("127.0.0.1:%d", n.Port))
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ssh)
	if _, err := fmt.Sscan(port, &n.Port); err != nil {
		t.Fatal(err)
	}
	// a new connection through the line
	_ = r.Close()
	acc.Close()
	if acc, err = NewAccess(c.Spec(connections.RunPlain)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(acc.Close)
	r, err = New(Options{Access: acc, Run: connections.Run{Mode: connections.RunPlain, ChangeUser: "rw"}, FSID: fsidA, Changes: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	warm(t, r)
	rules(n, lines...)
	gate := func(beside bool) time.Duration {
		var wg sync.WaitGroup
		if beside {
			wg.Go(func() {
				// the page: its reads go in a batch, on the same connection
				_ = cephcmd.ExecBatch(context.Background(), r, cephcmd.Tentacle, []cephcmd.AnyCommand{cephcmd.Status(), cephcmd.OSDDump(), cephcmd.OSDCrushDump(), cephcmd.PGDumpSummary(), cephcmd.OSDDump()},
					func(int, cephcmd.Output, error) {})
			})
			time.Sleep(time.Second)
		}
		w, err := cephgate.Out([]int32{0})
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, err = cephgate.Send(context.Background(), r, cephcmd.Tentacle, w)
		d := time.Since(start)
		if err != nil {
			t.Logf("refused or failed after %s: %v", d.Round(10*time.Millisecond), err)
		}
		wg.Wait()
		return d
	}
	for i := range 2 {
		alone := gate(false)
		beside := gate(true)
		t.Logf("run %d: the gate alone %s, beside a page %s", i+1, alone.Round(10*time.Millisecond), beside.Round(10*time.Millisecond))
	}
}
