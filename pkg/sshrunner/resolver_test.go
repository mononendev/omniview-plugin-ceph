//go:build !windows

package sshrunner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
	"github.com/omniviewdev/systems-broker/pkg/sshsection"

	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// sectionSpec is a cluster with the hosts and the ssh.nodes entries given, with the key and files of c, and extra
// added to the section as written.
func sectionSpec(t *testing.T, c *sshdtest.Cluster, hosts []string, nodes map[string]string, extra string) connections.Spec {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "user: tester\nagent: false\nidentity_files: [%s]\nssh_config: %s\nknown_hosts_files: [%s]\n%snodes:\n",
		filepath.Join(c.Dir, "id_ed25519"), filepath.Join(c.Dir, "config"), filepath.Join(c.Dir, "known_hosts"), extra)
	for _, name := range slices.Sorted(maps.Keys(nodes)) {
		fmt.Fprintf(&b, "  %s: %s\n", name, nodes[name])
	}
	section, err := sshsection.Parse([]byte(b.String()))
	if err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	return connections.Spec{ID: "lab", File: "clusters.yaml", Hosts: hosts, SSH: section, Run: connections.Run{Mode: connections.RunPlain}}
}

func runnerOf(t *testing.T, spec connections.Spec) *Runner {
	t.Helper()
	acc, err := NewAccess(spec)
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Access: acc, Run: spec.Run, FSID: fsidA, Backoff: Backoff{Min: 150 * time.Millisecond, Max: 600 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); acc.Close() })
	return r
}

func hostKeyOf(t *testing.T, n *sshdtest.Node) ssh.PublicKey {
	t.Helper()
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(n.PubLine()))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// A host of the list that is this computer is never dialled, whatever its name looks like: the next node serves, and
// each node that was passed over says its own reason. An address under ssh.nodes is the person's and is dialled.
func TestHostThatIsThisComputerIsPassedOverWithItsOwnReason(t *testing.T) {
	c := sshdtest.NewCluster(t)
	first := c.Add("n1", fsidA)
	second := c.Add("localhost", fsidA)
	third := c.Add("n3", fsidA)
	pins := "host_keys:\n"
	for name, n := range map[string]*sshdtest.Node{"n1": first, "localhost": second, "n3": third} {
		pins += fmt.Sprintf("  %s: [%q]\n", name, n.PubLine())
	}
	spec := sectionSpec(t, c, []string{"127.0.0.1", "localhost", "n3.test"}, map[string]string{
		"n1":        fmt.Sprintf("{port: %d}", first.Port),
		"localhost": fmt.Sprintf("{port: %d}", second.Port),
		"n3":        fmt.Sprintf("{address: 127.0.0.1, port: %d}", third.Port),
	}, pins)
	r := runnerOf(t, spec)
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || !bytes.Contains(out.Stdout, []byte(fsidA)) {
		t.Fatalf("%v", err)
	}
	if first.Conns.Load() != 0 || second.Conns.Load() != 0 {
		t.Fatalf("this computer was dialled as a node: %d, %d connections", first.Conns.Load(), second.Conns.Load())
	}
	info := r.Info()
	if info.Node != "n3" || info.State != "connected" || len(info.Passed) != 2 {
		t.Fatalf("%+v", info)
	}
	own := map[string][]string{
		"n1": {
			"n1 (tester@127.0.0.1:" + strconv.Itoa(first.Port) + ")",
			"The plugin did not connect to n1",
			"127.0.0.1:" + strconv.Itoa(first.Port) + " is a loopback address of this computer",
		},
		"localhost": {
			"localhost (tester@localhost:" + strconv.Itoa(second.Port) + ")",
			":" + strconv.Itoa(second.Port) + " is a loopback address of this computer",
		},
	}
	for i, p := range info.Passed {
		want := own[p.Node]
		if p.Node != []string{"n1", "localhost"}[i] || p.Title != "Address refused" {
			t.Fatalf("passed %d: %+v", i, p)
		}
		for _, w := range want {
			if !strings.Contains(p.Message, w) {
				t.Errorf("%s: the reason lacks %q: %s", p.Node, w, p.Message)
			}
		}
		for other := range own {
			if other != p.Node && strings.Contains(p.Message, other+" (") {
				t.Errorf("%s: the reason names %s: %s", p.Node, other, p.Message)
			}
		}
	}
}

// A node behind a jump host is resolved by the jump host: its name needs no address here. Its host key is trusted by
// that name in known_hosts, and a changed key of that name is refused, not passed over.
func TestNodeBehindAJumpHostWhoseNameOnlyTheJumpResolves(t *testing.T) {
	const name = "n1.behind-the-jump.invalid"
	c := sshdtest.NewCluster(t)
	node := c.Add("n1", fsidA)
	jump := c.StartJump(map[string]string{name: "127.0.0.1"})
	spec := sectionSpec(t, c, []string{name}, map[string]string{
		"n1": fmt.Sprintf("{port: %d, jump: [%q]}", node.Port, jump.Address("tester")),
	}, "")
	byName := knownhosts.Normalize(name + ":" + strconv.Itoa(node.Port))
	knownHosts := filepath.Join(c.Dir, "known_hosts")
	write := func(key ssh.PublicKey) {
		t.Helper()
		lines := jump.KnownHostsLine() + "\n" + knownhosts.Line([]string{byName}, key) + "\n"
		if err := os.WriteFile(knownHosts, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write(hostKeyOf(t, node))
	r := runnerOf(t, spec)
	if out, err := r.Run(context.Background(), statusArgv, limits); err != nil || !bytes.Contains(out.Stdout, []byte(fsidA)) {
		t.Fatalf("%v", err)
	}
	if info := r.Info(); info.Node != "n1" || info.State != "connected" || node.Conns.Load() != 1 {
		t.Fatalf("%+v, %d connections", info, node.Conns.Load())
	}

	other := sshdtest.NewCluster(t).Add("n9", fsidA)
	write(hostKeyOf(t, other))
	r = runnerOf(t, spec)
	_, err := r.Run(context.Background(), statusArgv, limits)
	var failure *sshaccess.Error
	if !errors.As(err, &failure) || failure.Class != sshaccess.ClassHostKeyChanged {
		t.Fatalf("a changed key of the name: %v", err)
	}
	if info := r.Info(); info.Failure == nil || info.Failure.Class != sshaccess.ClassHostKeyChanged || len(info.Passed) != 0 {
		t.Fatalf("%+v", info)
	}
}

// A node that only ssh.nodes names, without an address, is dialled by its name, and its name is checked: a name of
// this computer is not dialled.
func TestNodeNamedWithoutAnAddressIsChecked(t *testing.T) {
	c := sshdtest.NewCluster(t)
	node := c.Add("localhost", fsidA)
	spec := sectionSpec(t, c, nil, map[string]string{"localhost": fmt.Sprintf("{port: %d}", node.Port)},
		fmt.Sprintf("host_keys:\n  localhost: [%q]\n", node.PubLine()))
	acc, err := NewAccess(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(acc.Close)
	_, err = acc.Acquire(context.Background(), "localhost")
	var failure *sshaccess.Error
	if !errors.As(err, &failure) || failure.Class != sshaccess.ClassAddressRefused {
		t.Fatalf("Acquire = %v", err)
	}
	if node.Conns.Load() != 0 {
		t.Fatalf("this computer was dialled as a node: %d connections", node.Conns.Load())
	}
}

// The note of a node that only ssh.nodes names, without an address, says how it is reached: by its name, resolved here.
func TestNoteOfANodeWithoutAnAddressIsTrue(t *testing.T) {
	dir, err := resolver{spec: connections.Spec{File: "clusters.yaml"}, nodes: []connections.Node{{Name: "pve1"}}}.Directory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if note := dir.Nodes["pve1"].Note; !strings.Contains(note, "its name is resolved by this computer") ||
		strings.Contains(note, "address comes from") {
		t.Fatalf("note %q", note)
	}
}
