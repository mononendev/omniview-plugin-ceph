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
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// every command of the change table, each in the form its constructor writes it.
func changeCommands(t *testing.T) []cephcmd.AnyCommand {
	t.Helper()
	var out []cephcmd.AnyCommand
	add := func(c cephcmd.Command[cephcmd.Said], err error) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	for _, f := range cephcmd.ChangeFlags {
		add(cephcmd.OSDSet(f))
		add(cephcmd.OSDUnset(f))
	}
	add(cephcmd.OSDOut([]int32{2}))
	add(cephcmd.OSDOut([]int32{0, 5, 63}))
	add(cephcmd.OSDIn([]int32{2}))
	add(cephcmd.RmPGUpmap(1, 0))
	add(cephcmd.RmPGUpmapItems(12, 0x3ff))
	add(cephcmd.RmPGUpmapPrimary(3, 7))
	covered := map[cephcmd.Name]bool{}
	for _, c := range out {
		covered[c.Name()] = true
	}
	for _, s := range cephcmd.ChangeTable() {
		if !covered[s.Name] {
			t.Fatalf("%s: not checked here", s.Name)
		}
	}
	return out
}

// A runner of a connection without `changes: true` refuses every change, whatever asks for it: nothing leaves the
// computer, and the refusal is the plugin's fault, never a lost connection.
func TestARunnerWithoutTheOptInRefusesEveryChange(t *testing.T) {
	runners := map[string]func([]string) ([]string, bool, error){
		"plain":   (&Runner{run: connections.Run{Mode: connections.RunPlain, ChangeUser: "rw"}}).commandFor,
		"cephadm": (&Runner{run: connections.Run{Mode: connections.RunCephadm}}).commandFor,
		"toolbox": (&Toolbox{}).commandFor,
	}
	for _, c := range changeCommands(t) {
		for name, command := range runners {
			if _, _, err := command(c.Argv()); !errors.Is(err, cephcmd.ErrNotAllowed) || errors.Is(err, cephcmd.ErrTransport) {
				t.Errorf("%s runs %v without the opt-in: %v", name, c.Argv(), err)
			}
		}
	}

	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	set, _ := cephcmd.OSDSet(cephcmd.FlagNoOut)
	if _, err := r.Run(context.Background(), set.Argv(), limits); !errors.Is(err, cephcmd.ErrNotAllowed) {
		t.Fatalf("%v", err)
	}
	if n.OpenConns() != 0 || slices.ContainsFunc(n.Calls(), func(s string) bool { return s != "" }) {
		t.Fatalf("the node was contacted: %v", n.Calls())
	}
}

func TestARunnerWithTheOptInRunsChangesAsTheChangeUser(t *testing.T) {
	plain := &Runner{run: connections.Run{Mode: connections.RunPlain, User: "ro", ChangeUser: "rw"}, changes: true}
	for _, c := range changeCommands(t) {
		remote, change, err := plain.commandFor(c.Argv())
		if err != nil || !change || !slices.Equal(remote[:3], []string{"ceph", "--id", "rw"}) {
			t.Errorf("%v: %v %v %v", c.Argv(), remote, change, err)
		}
	}
	// Reads stay with the read-only user.
	remote, change, err := plain.commandFor(statusArgv)
	if err != nil || change || !slices.Equal(remote[:3], []string{"ceph", "--id", "ro"}) {
		t.Errorf("status: %v %v %v", remote, change, err)
	}
	// Without a change user the changes run as the read user, and Ceph's capabilities decide.
	same := &Runner{run: connections.Run{Mode: connections.RunPlain, User: "ro"}, changes: true}
	if remote, _, _ := same.commandFor(changeCommands(t)[0].Argv()); remote[2] != "ro" {
		t.Errorf("%v", remote)
	}
	toolbox := &Toolbox{user: "ro", changeUser: "rw", changes: true}
	if remote, change, err := toolbox.commandFor(changeCommands(t)[0].Argv()); err != nil || !change || remote[2] != "rw" {
		t.Errorf("toolbox: %v %v %v", remote, change, err)
	}
	// What the change table never builds stays refused, also with the opt-in.
	for _, v := range [][]string{
		{"osd", "set", "pause"}, {"osd", "set", "nodown"}, {"osd", "unset", "noup"}, {"osd", "set", "noin"},
		{"osd", "set", "noout", "--yes-i-really-mean-it"}, {"osd", "out", "3", "1"}, {"osd", "out", "1", "1"}, {"osd", "out"},
		{"osd", "out", "any"}, {"osd", "out", "-1"}, {"osd", "in", "all"}, {"osd", "purge", "1"}, {"osd", "destroy", "1"},
		{"osd", "rm-pg-upmap-items", "1.zz"}, {"osd", "rm-pg-upmap-items", "1.0", "2.0"}, {"osd", "rm-pg-upmap-items", "x"},
		{"osd", "reweight", "1", "0"}, {"osd", "crush", "rm", "osd.1"}, {"config", "set", "global", "x", "y"},
	} {
		argv := append(append([]string{"--connect-timeout", "15"}, v...), "--format", "json")
		if _, _, err := plain.commandFor(argv); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("accepted %v", v)
		}
	}
}

// A change whose answer did not come back is never sent again: the plugin reads the state instead.
func TestAChangeIsSentOnce(t *testing.T) {
	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	acc, err := NewAccess(c.Spec(connections.RunPlain))
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Options{Access: acc, Run: connections.Run{Mode: connections.RunPlain}, FSID: fsidA, Changes: true,
		Backoff: Backoff{Min: 150 * time.Millisecond, Max: 600 * time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); acc.Close() })
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	out, _ := cephcmd.OSDOut([]int32{1})
	n.Set("sleep", "30")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { time.Sleep(700 * time.Millisecond); n.DropConns() }()
	if _, err := r.Run(ctx, out.Argv(), limits); err == nil {
		t.Fatal("a cut connection answered")
	}
	n.Unset("sleep")
	sent := 0
	for _, call := range n.Calls() {
		if strings.Contains(call, "osd out 1") {
			sent++
		}
	}
	if sent != 1 {
		t.Fatalf("osd out was sent %d times: %v", sent, n.Calls())
	}
}

// The keyrings are written under umask 077 in a subshell: under root's usual umask 022 they would be 0644, and any
// local account could use the key. The scope of the change user is said where its command is.
func TestTheKeyringsAreWrittenForRootOnly(t *testing.T) {
	for _, cmd := range []string{CreateUserCommand("omniview"), CreateChangeUserCommand("omniview-rw")} {
		if !strings.HasPrefix(cmd, "(umask 077; ceph auth get-or-create client.") || !strings.HasSuffix(cmd, ".keyring)") {
			t.Errorf("%s", cmd)
		}
	}
	if !strings.Contains(ChangeUserWarning, "can stop all I/O") || !strings.Contains(ChangeUserWarning, "osd out any") {
		t.Errorf("%s", ChangeUserWarning)
	}
}
