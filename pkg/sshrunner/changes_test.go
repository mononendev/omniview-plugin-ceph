package sshrunner

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

// gated is a target of the change gate that reads the cluster from a model and writes through write: a runner of this
// package, or a check of what it would run.
type gated struct {
	*gatetest.Model
	write func(ctx context.Context, t *cephgate.Ticket, l cephcmd.Limits) (cephcmd.Output, error)
}

func (g gated) Write(ctx context.Context, t *cephgate.Ticket, l cephcmd.Limits) (cephcmd.Output, error) {
	return g.write(ctx, t, l)
}

// model is a cluster on which the gate approves every write of changeWrites.
func model() *gatetest.Model {
	m := gatetest.Hosts(1, 4, 4)
	m.MaxOSD = 20
	m.Upmap = map[string][]int32{"1.0": {0, 19}}
	m.Items = map[string][][2]int32{"12.3ff": {{0, 19}}}
	m.Primaries = map[string]int32{"3.7": 19}
	m.Pools = append(m.Pools, gatetest.Pool{ID: 3, Name: "c", Size: 2, MinSize: 1, Rule: gatetest.RuleHost}, gatetest.Pool{ID: 12, Name: "d", Size: 2, MinSize: 1, Rule: gatetest.RuleHost})
	return m
}

// changeWrites is every verb of the change table, in a shape that the gate approves on model.
func changeWrites(t *testing.T) []cephgate.Write {
	t.Helper()
	var out []cephgate.Write
	add := func(w cephgate.Write, err error) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, w)
	}
	for _, f := range cephcmd.ChangeFlags {
		add(cephgate.SetFlag(f))
		add(cephgate.UnsetFlag(f))
	}
	add(cephgate.Out([]int32{2}))
	add(cephgate.Out([]int32{0, 1, 3}))
	add(cephgate.In([]int32{2}))
	add(cephgate.RmUpmap(cephgate.TableUpmap, 1, 0))
	add(cephgate.RmUpmap(cephgate.TableItems, 12, 0x3ff))
	add(cephgate.RmUpmap(cephgate.TablePrimaries, 3, 7))
	covered := map[cephcmd.Name]bool{}
	for _, w := range out {
		covered[w.Name()] = true
	}
	for _, s := range cephcmd.ChangeTable() {
		if !covered[s.Name] {
			t.Fatalf("%s: not checked here", s.Name)
		}
	}
	return out
}

// approved sends each write through the gate and gives its ticket to use, which stands for the runner.
func approved(t *testing.T, use func(w cephgate.Write, tk *cephgate.Ticket) (cephcmd.Output, error)) {
	t.Helper()
	for _, w := range changeWrites(t) {
		target := gated{Model: model(), write: func(_ context.Context, tk *cephgate.Ticket, _ cephcmd.Limits) (cephcmd.Output, error) {
			return use(w, tk)
		}}
		if _, err := cephgate.Send(context.Background(), target, cephcmd.Tentacle, w); err != nil {
			var r *cephgate.Refusal
			if errors.As(err, &r) {
				t.Fatalf("%s: the gate refused it on the model: %v", w.Words(), err)
			}
		}
	}
}

// rawWrite is the vector of a write as it would look if something built it by hand.
func rawWrite(words ...string) []string {
	return append(append([]string{"--connect-timeout", "15"}, words...), "--format", "json")
}

// A runner of a connection without `changes: true` refuses every change, whatever asks for it: nothing leaves the
// computer, and the refusal is the plugin's fault, never a lost connection.
func TestARunnerWithoutTheOptInRefusesEveryChange(t *testing.T) {
	runners := map[string]func(*cephgate.Ticket) ([]string, error){
		"plain":   (&Runner{run: connections.Run{Mode: connections.RunPlain, ChangeUser: "rw"}}).changeCommand,
		"cephadm": (&Runner{run: connections.Run{Mode: connections.RunCephadm}}).changeCommand,
		"toolbox": (&Toolbox{}).changeCommand,
	}
	for name, command := range runners {
		approved(t, func(w cephgate.Write, tk *cephgate.Ticket) (cephcmd.Output, error) {
			if _, err := command(tk); !errors.Is(err, cephcmd.ErrNotAllowed) || errors.Is(err, cephcmd.ErrTransport) {
				t.Errorf("%s runs %s without the opt-in: %v", name, w.Words(), err)
			}
			return cephcmd.Output{}, nil
		})
	}

	c := sshdtest.NewCluster(t)
	n := c.Add("n1", fsidA)
	r, _ := newRunner(t, c, connections.RunPlain, fsidA)
	approved(t, func(_ cephgate.Write, tk *cephgate.Ticket) (cephcmd.Output, error) {
		_, err := r.Write(context.Background(), tk, limits)
		if !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Fatalf("%v", err)
		}
		return cephcmd.Output{}, err
	})
	if n.OpenConns() != 0 || slices.ContainsFunc(n.Calls(), func(s string) bool { return s != "" }) {
		t.Fatalf("the node was contacted: %v", n.Calls())
	}
}

// The read path carries no write: Run refuses every change vector, also with the opt-in.
func TestTheReadPathCarriesNoWrite(t *testing.T) {
	plain := &Runner{run: connections.Run{Mode: connections.RunPlain, User: "ro", ChangeUser: "rw"}, changes: true}
	toolbox := &Toolbox{user: "ro", changeUser: "rw", changes: true}
	for _, v := range [][]string{
		rawWrite("osd", "set", "noout"), rawWrite("osd", "out", "1"), rawWrite("osd", "in", "1"), rawWrite("osd", "rm-pg-upmap-items", "1.0"),
		rawWrite("osd", "out", "any"), rawWrite("osd", "set", "pause"), rawWrite("osd", "purge", "1"),
	} {
		if _, err := plain.command(v); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("plain reads %v", v)
		}
		if _, err := toolbox.command(v); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("toolbox reads %v", v)
		}
	}
	// A ticket that the gate did not give is refused before anything else.
	for _, tk := range []*cephgate.Ticket{nil, {}} {
		if _, err := plain.changeCommand(tk); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("plain takes a ticket that is none: %v", err)
		}
		if _, err := toolbox.changeCommand(tk); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("toolbox takes a ticket that is none: %v", err)
		}
	}
}

func TestARunnerWithTheOptInRunsChangesAsTheChangeUser(t *testing.T) {
	plain := &Runner{run: connections.Run{Mode: connections.RunPlain, User: "ro", ChangeUser: "rw"}, changes: true}
	approved(t, func(w cephgate.Write, tk *cephgate.Ticket) (cephcmd.Output, error) {
		remote, err := plain.changeCommand(tk)
		if err != nil || !slices.Equal(remote[:3], []string{"ceph", "--id", "rw"}) {
			t.Errorf("%s: %v %v", w.Words(), remote, err)
		}
		// The ticket is used: the same approval runs nothing twice.
		if _, err := plain.changeCommand(tk); !errors.Is(err, cephcmd.ErrNotAllowed) {
			t.Errorf("%s: a ticket ran twice", w.Words())
		}
		return cephcmd.Output{}, nil
	})
	// Reads stay with the read-only user.
	remote, err := plain.command(statusArgv.Words())
	if err != nil || !slices.Equal(remote[:3], []string{"ceph", "--id", "ro"}) {
		t.Errorf("status: %v %v", remote, err)
	}
	// Without a change user the changes run as the read user, and Ceph's capabilities decide.
	same := &Runner{run: connections.Run{Mode: connections.RunPlain, User: "ro"}, changes: true}
	toolbox := &Toolbox{user: "ro", changeUser: "rw", changes: true}
	approved(t, func(w cephgate.Write, tk *cephgate.Ticket) (cephcmd.Output, error) {
		if w.Verb() == cephgate.VerbOut {
			if remote, err := toolbox.changeCommand(tk); err != nil || remote[2] != "rw" {
				t.Errorf("toolbox: %v %v", remote, err)
			}
		} else if remote, err := same.changeCommand(tk); err != nil || remote[2] != "ro" {
			t.Errorf("%v %v", remote, err)
		}
		return cephcmd.Output{}, nil
	})
}

// Every write reaches the fake ceph program of a node in a form that the judge of the gate's tests reads and allows.
func TestWhatTheNodeGetsIsWhatTheJudgeAllows(t *testing.T) {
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
	sent := 0
	for _, w := range changeWrites(t) {
		m := model()
		judge := m.Copy()
		target := gated{Model: m, write: r.Write}
		if _, err := cephgate.Send(context.Background(), target, cephcmd.Tentacle, w); err != nil {
			t.Fatalf("%s: %v", w.Words(), err)
		}
		calls := n.Calls()
		last := strings.Fields(calls[len(calls)-1])
		if len(last) < 2 || last[0] != "--id" || last[1] != "rw" {
			t.Fatalf("%q", last)
		}
		cmd, ok := gatetest.Read(last[2:])
		if !ok {
			t.Fatalf("the judge cannot read %q", last)
		}
		if ok, why := judge.Permitted(cmd); !ok {
			t.Fatalf("%q: %s", last, why)
		}
		sent++
	}
	if sent != len(changeWrites(t)) {
		t.Fatal(sent)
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
	out, _ := cephgate.Out([]int32{1})
	n.Set("sleep", "30")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { time.Sleep(700 * time.Millisecond); n.DropConns() }()
	if _, err := cephgate.Send(ctx, gated{Model: model(), write: r.Write}, cephcmd.Tentacle, out); err == nil {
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

// The runner takes the approval of the gate only once it is connected, right before it sends: while it still dials (a
// failover, a slow node), the approval is untouched, so that its time limit counts up to the moment of the send.
func TestTheApprovalIsTakenOnceTheConnectionIsThere(t *testing.T) {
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
	// The check of the node when it connects takes 2 s.
	n.Set("sleep", "2")
	out, _ := cephgate.Out([]int32{1})
	write := func(ctx context.Context, tk *cephgate.Ticket, l cephcmd.Limits) (cephcmd.Output, error) {
		done := make(chan error, 1)
		go func() {
			_, err := r.Write(ctx, tk, l)
			done <- err
		}()
		time.Sleep(700 * time.Millisecond)
		if err := tk.Usable(); err != nil {
			t.Errorf("the approval was taken while the runner was still connecting: %v", err)
		}
		n.Unset("sleep")
		err := <-done
		if tk.Usable() == nil {
			t.Error("the approval was not taken")
		}
		return cephcmd.Output{}, err
	}
	if _, err := cephgate.Send(context.Background(), gated{Model: model(), write: write}, cephcmd.Tentacle, out); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(n.Calls(), func(s string) bool { return strings.Contains(s, "osd out 1") }) {
		t.Fatalf("not sent: %v", n.Calls())
	}
}
