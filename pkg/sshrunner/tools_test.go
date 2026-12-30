package sshrunner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

func toolArgv(t *testing.T) (rbdInfo, rgwStats []string) {
	t.Helper()
	img, err := cephcmd.NewImageRef(cephcmd.PoolRef{Pool: "vms", Namespace: "k8s"}, "vm-100-disk-0")
	if err != nil {
		t.Fatal(err)
	}
	info, err := cephcmd.RBDInfoOf(img)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := cephcmd.NewBucketRef("acme", "photos")
	stats, err := cephcmd.RGWBucketStatsOf(b)
	if err != nil {
		t.Fatal(err)
	}
	return info.Argv().Words(), stats.Argv().Words()
}

func TestToolVectorsRunAsTheirOwnUser(t *testing.T) {
	info, stats := toolArgv(t)
	run := connections.Run{Mode: connections.RunPlain, User: "ro", RBDUser: "ro-rbd", RGWUser: "ro-rgw", Cluster: "backup"}
	c := struct{ run connections.Run }{run}
	for _, tc := range []struct {
		run  connections.Run
		argv []string
		want string
	}{
		{c.run, info, "rbd --cluster backup --id ro-rbd " + strings.Join(info[1:], " ")},
		{c.run, stats, "radosgw-admin --cluster backup --id ro-rgw " + strings.Join(stats[1:], " ")},
		{connections.Run{Mode: connections.RunCephadm, RBDUser: "ro-rbd"}, info, "cephadm shell -- rbd --id ro-rbd " + strings.Join(info[1:], " ")},
	} {
		r := &Runner{run: tc.run}
		got, err := r.command(tc.argv)
		if err != nil || strings.Join(got, " ") != tc.want {
			t.Errorf("%v:\n got %q %v\nwant %q", tc.run, strings.Join(got, " "), err, tc.want)
		}
	}
	tb := &Toolbox{run: connections.Run{Mode: connections.RunRook, User: "ro", RGWUser: "ro-rgw"}, user: "ro"}
	if got, err := tb.command(stats); err != nil || strings.Join(got, " ") != "radosgw-admin --id ro-rgw "+strings.Join(stats[1:], " ") {
		t.Errorf("toolbox: %q %v", got, err)
	}
	// Without its own user a program never runs, not as the read user and not as client.admin.
	for _, run := range []connections.Run{{Mode: connections.RunPlain, User: "ro"}, {Mode: connections.RunPlain, RGWUser: "ro-rgw"}} {
		r := &Runner{run: run}
		if _, err := r.command(info); !errors.Is(err, ErrNoToolUser) || !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("%v: rbd ran without rbd_user: %v", run, err)
		}
		if _, err := (&Toolbox{run: run}).command(info); !errors.Is(err, ErrNoToolUser) {
			t.Errorf("%v: toolbox rbd ran without rbd_user: %v", run, err)
		}
	}
}

func TestEveryToolCommandIsAValidVector(t *testing.T) {
	for _, s := range cephcmd.ToolTable() {
		var argv []string
		head := s.Head()
		argv = append(argv, head...)
		for _, o := range s.Options {
			v := map[cephcmd.ParamKind]string{cephcmd.ParamPool: "rbd", cephcmd.ParamNamespace: "ns", cephcmd.ParamImage: "img",
				cephcmd.ParamBucketKey: "t/b", cephcmd.ParamTenant: "t", cephcmd.ParamUID: "u", cephcmd.ParamInstance: "bucket.instance:b:id.1"}[o.Kind]
			if !o.Positional {
				argv = append(argv, o.Flag)
			}
			argv = append(argv, v)
		}
		argv = append(argv, "--format", "json")
		if p, ok := toolVector(argv); !ok || p != s.Program {
			t.Errorf("%s: %q refused", s.Name, argv)
		}
		if validVector(argv) {
			t.Errorf("%s: taken as a ceph vector", s.Name)
		}
	}
}

// TestKeyReadersAreRefusedWhateverTheTable: the runner refuses every vector that prints, makes or changes an S3 key or
// writes, with its own list. A tool table or golden file that let one in does not change this test: it builds the
// vectors by hand, with the head of a real entry, as an edit of the table would.
func TestKeyReadersAreRefusedWhateverTheTable(t *testing.T) {
	spec, _ := cephcmd.LookupTool(cephcmd.CmdRGWUserList)
	rgw := spec.Head()[:len(spec.Head())-2]
	rspec, _ := cephcmd.LookupTool(cephcmd.CmdRBDLs)
	rbd := rspec.Head()[:len(rspec.Head())-1]
	hostile := [][]string{
		{"user", "info", "--uid", "alice"},
		{"user", "info"},
		{"metadata", "get", "user:alice"},
		{"metadata", "get", "user"},
		{"metadata", "list", "user"},
		{"metadata", "get", "bucket:photos"},
		{"key", "create", "--uid", "alice"},
		{"key", "rm"},
		{"caps", "add"},
		{"subuser", "create"},
		{"role", "list"},
		{"role", "get"},
		{"role-policy", "list"},
		{"user", "list", "--secret", "x"},
		{"user", "list", "--secret-key", "x"},
		{"user", "list", "--access-key", "x"},
		{"user", "list", "--gen-secret"},
		{"user", "stats", "--uid", "alice", "--sync-stats"},
		{"user", "create"},
		{"user", "modify"},
		{"bucket", "rm"},
		{"bucket", "link"},
		{"bucket", "sync", "run"},
		{"bucket", "check", "--fix"},
		{"reshard", "add"},
		{"zone", "get"},
		{"zone", "modify"},
		{"period", "update", "--commit"},
	}
	for _, words := range hostile {
		argv := append(append(slices.Clone(rgw), words...), "--format", "json")
		if !refusedToolVector(argv) {
			t.Errorf("not refused: radosgw-admin %v", words)
		}
		if _, ok := toolVector(argv); ok {
			t.Errorf("runs: radosgw-admin %v", words)
		}
	}
	for _, words := range [][]string{{"rm", "--pool", "rbd", "--image", "x"}, {"snap", "create"}, {"snap", "rm"}, {"trash", "mv"}, {"trash", "restore"},
		{"trash", "purge"}, {"flatten"}, {"resize"}, {"lock", "add"}, {"feature", "enable"}, {"config", "image", "set"}, {"image-meta", "set"},
		{"mirror", "image", "promote"}, {"mirror", "pool", "peer", "bootstrap", "create"}, {"ls", "-l"}, {"ls", "--long-format"}, {"map"}, {"device", "map"},
		{"export"}, {"import"}, {"clone"}, {"copy"}, {"deep", "copy"}, {"mv"}, {"rename"}, {"bench", "--io-type", "write"}, {"ls", "--keyring", "/tmp/k"}} {
		argv := append(append(slices.Clone(rbd), words...), "--format", "json")
		if _, ok := toolVector(argv); ok || !refusedToolVector(argv) {
			t.Errorf("rbd %v is not refused", words)
		}
	}
	// The one word of the list that a read of the table holds.
	lc, _ := cephcmd.LookupTool(cephcmd.CmdRGWBucketLimitCheck)
	if refusedToolVector(append(lc.Head(), "--format", "json")) {
		t.Error("bucket limit check is refused")
	}
	// A name that holds a word of the list is a name, not a command.
	if refusedToolVector(append(append(slices.Clone(rbd), "ls", "--pool", "keys"), "--format", "json")) {
		t.Error("a pool named keys is refused")
	}
}

// A slow or hanging rbd never takes the sessions of the health reads: the tools share one place, ceph reads pass.
func TestToolLaneLeavesTheHealthReads(t *testing.T) {
	info, stats := toolArgv(t)
	lane := make(chan struct{}, MaxToolSessions)
	release, err := toolLane(context.Background(), lane, info)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := toolLane(ctx, lane, stats); err == nil {
		t.Error("a second tool command ran beside the first")
	}
	if rel, err := toolLane(context.Background(), lane, statusArgv.Words()); err != nil {
		t.Errorf("a ceph read waited for the tool lane: %v", err)
	} else {
		rel()
	}
	release()
	if rel, err := toolLane(context.Background(), lane, stats); err != nil {
		t.Errorf("the lane was not released: %v", err)
	} else {
		rel()
	}
	if MaxToolSessions >= MaxSessions {
		t.Errorf("the tool lane (%d) can take every session (%d)", MaxToolSessions, MaxSessions)
	}
}
