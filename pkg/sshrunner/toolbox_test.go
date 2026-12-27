//go:build !windows

package sshrunner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner/sshdtest"
)

func newToolbox(t *testing.T, k *sshdtest.Kube, o sshdtest.KubeconfigOptions, user, fsid string) *Toolbox {
	t.Helper()
	r, err := NewToolbox(ToolboxOptions{Spec: k.Spec(k.Kubeconfig(o), user), FSID: fsid, Backoff: Backoff{Min: time.Millisecond, Max: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func toolboxClass(err error) ToolboxClass {
	var te *ToolboxError
	if errors.As(err, &te) {
		return te.Class
	}
	return ""
}

func TestToolboxRunsTheCommandOfTheTableAsItsVector(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-b")
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "omniview-ro", fsidA)

	if _, err := r.Run(context.Background(), []string{"status", ";", "rm", "--format", "json"}, limits); !errors.Is(err, os.ErrInvalid) || k.Requests.Load() != 0 {
		t.Fatalf("a vector that is not of the table is refused before any request: %v, %d requests", err, k.Requests.Load())
	}
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || out.ExitCode != 0 || string(out.Stdout) != sshdtest.Status(fsidA) || len(out.Stderr) != 0 {
		t.Fatalf("%v exit %d stdout %q stderr %q", err, out.ExitCode, out.Stdout, out.Stderr)
	}
	commands := k.Commands()
	// The check of the fsid, then the command; each the script and the command, word by word.
	if len(commands) != 2 {
		t.Fatalf("%d execs", len(commands))
	}
	for _, argv := range commands {
		want := append([]string{"ceph", "--id", "omniview-ro"}, statusArgv...)
		if len(argv) != 6+len(want) || argv[0] != "sh" || argv[1] != "-c" || argv[2] != script || argv[3] != "omniview-ceph" || argv[5] != "30" || !slices.Equal(argv[6:], want) {
			t.Fatalf("exec vector %q", argv)
		}
	}
	if info := r.Info(); info.Pod != "rook-ceph-tools-5f7d8c9b6-a" || info.State != "connected" {
		t.Fatalf("the first ready pod by name is used: %+v", info)
	}
	if k.WebSocketExecs.Load() != 2 || k.SPDYExecs.Load() != 0 {
		t.Fatalf("exec over WebSocket: %d, SPDY %d", k.WebSocketExecs.Load(), k.SPDYExecs.Load())
	}
}

func TestToolboxFallsBackToSPDY(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	k.NoWebSocket.Store(true)
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || string(out.Stdout) != sshdtest.Status(fsidA) {
		t.Fatalf("%v %q", err, out.Stdout)
	}
	if k.SPDYExecs.Load() != 2 || k.WebSocketRefusals.Load() != 1 {
		t.Fatalf("SPDY execs %d after %d refused WebSockets: the refusal is remembered", k.SPDYExecs.Load(), k.WebSocketRefusals.Load())
	}
	k.Set("exit", "2")
	k.Set("stderr", "Error ENOENT: no such profile")
	out, err = r.Run(context.Background(), statusArgv, limits)
	if err != nil || out.ExitCode != 2 || !strings.Contains(string(out.Stderr), "ENOENT") {
		t.Fatalf("the exit code over SPDY: %v %+v", err, out)
	}
}

// Every failure of the Kubernetes side is a transport failure with its own class and words, and the runner says so.
func TestToolboxFailuresAreNamed(t *testing.T) {
	closed := sshdtest.NewKube(t, fsidA)
	closedURL := closed.Host()
	closed.Unreachable()
	for _, tc := range []struct {
		name  string
		setup func(k *sshdtest.Kube) sshdtest.KubeconfigOptions
		path  func(k *sshdtest.Kube, o sshdtest.KubeconfigOptions) string
		class ToolboxClass
		words string
	}{
		{name: "no kubeconfig", class: ClassKubeconfig, words: "does not exist",
			path: func(*sshdtest.Kube, sshdtest.KubeconfigOptions) string { return filepath.Join(t.TempDir(), "none") }},
		{name: "not a kubeconfig", class: ClassKubeconfig, words: "cannot be read as a kubeconfig",
			path: func(*sshdtest.Kube, sshdtest.KubeconfigOptions) string {
				p := filepath.Join(t.TempDir(), "k")
				_ = os.WriteFile(p, []byte("clusters: [1, 2"), 0o600)
				return p
			}},
		{name: "no context", class: ClassContext, words: "has no context test",
			path: func(k *sshdtest.Kube, o sshdtest.KubeconfigOptions) string {
				p := k.Kubeconfig(o)
				raw, _ := os.ReadFile(p)
				_ = os.WriteFile(p, []byte(strings.ReplaceAll(string(raw), "name: test\n  context", "name: other\n  context")), 0o600)
				return p
			}},
		{name: "login refused", class: ClassLogin, words: "401",
			setup: func(*sshdtest.Kube) sshdtest.KubeconfigOptions { return sshdtest.KubeconfigOptions{Token: "expired"} }},
		{name: "login program fails", class: ClassLogin, words: "login program",
			setup: func(*sshdtest.Kube) sshdtest.KubeconfigOptions {
				return sshdtest.KubeconfigOptions{Exec: filepath.Join(t.TempDir(), "no-such-login")}
			}},
		{name: "certificate not trusted", class: ClassCertificate, words: "does not trust",
			setup: func(*sshdtest.Kube) sshdtest.KubeconfigOptions { return sshdtest.KubeconfigOptions{NoCA: true} }},
		{name: "may not list pods", class: ClassForbidden, words: "may not list the pods in namespace rook-ceph",
			setup: func(k *sshdtest.Kube) sshdtest.KubeconfigOptions {
				k.ListCode.Store(403)
				return sshdtest.KubeconfigOptions{}
			}},
		{name: "may not exec", class: ClassForbidden, words: "create on pods/exec",
			setup: func(k *sshdtest.Kube) sshdtest.KubeconfigOptions {
				k.ExecCode.Store(403)
				return sshdtest.KubeconfigOptions{}
			}},
		{name: "may not exec over SPDY", class: ClassForbidden, words: "create on pods/exec",
			setup: func(k *sshdtest.Kube) sshdtest.KubeconfigOptions {
				k.ExecCode.Store(403)
				k.NoWebSocket.Store(true)
				return sshdtest.KubeconfigOptions{}
			}},
		{name: "no toolbox", class: ClassNoToolbox, words: "has no pod of the deployment rook-ceph-tools",
			setup: func(k *sshdtest.Kube) sshdtest.KubeconfigOptions {
				k.Delete("rook-ceph-tools-5f7d8c9b6-a")
				return sshdtest.KubeconfigOptions{}
			}},
		{name: "toolbox not ready", class: ClassNotReady, words: "is not ready",
			setup: func(k *sshdtest.Kube) sshdtest.KubeconfigOptions {
				k.SetReady("rook-ceph-tools-5f7d8c9b6-a", false)
				return sshdtest.KubeconfigOptions{}
			}},
		{name: "API not reachable", class: ClassUnreachable, words: "connection was refused",
			setup: func(*sshdtest.Kube) sshdtest.KubeconfigOptions { return sshdtest.KubeconfigOptions{Server: closedURL} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := sshdtest.NewKube(t, fsidA)
			k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
			var o sshdtest.KubeconfigOptions
			if tc.setup != nil {
				o = tc.setup(k)
			}
			path := k.Kubeconfig(o)
			if tc.path != nil {
				path = tc.path(k, o)
			}
			r, err := NewToolbox(ToolboxOptions{Spec: k.Spec(path, ""), FSID: fsidA})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = r.Close() }()
			_, err = r.Run(context.Background(), statusArgv, limits)
			if !errors.Is(err, cephcmd.ErrTransport) || toolboxClass(err) != tc.class || !strings.Contains(err.Error(), tc.words) {
				t.Fatalf("got %v (class %q), want class %q with %q", err, toolboxClass(err), tc.class, tc.words)
			}
			if strings.Contains(err.Error(), k.Token) {
				t.Fatal("the error holds the token")
			}
			if info := r.Info(); info.State != "failed" || info.Failure == nil || info.Failure.Class != tc.class {
				t.Fatalf("info %+v", info)
			}
			// The next attempt waits: the refusal is not asked again at once.
			before := k.Requests.Load()
			if _, err := r.Run(context.Background(), statusArgv, limits); toolboxClass(err) != tc.class || k.Requests.Load() != before {
				t.Fatalf("a second run within the wait: %v, %d requests", err, k.Requests.Load()-before)
			}
		})
	}
}

// Ceph without a quorum in a reachable pod is Ceph's answer, not a lost connection, and the answers of the pod wait for
// the check of its fsid.
func TestToolboxNoQuorumIsCephsAnswer(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
	k.Set("exit", "1")
	k.Set("stderr", "[errno 110] RADOS timed out (error connecting to the cluster)")
	_, _, err := cephcmd.Run(context.Background(), r, 0, cephcmd.Status())
	var ce *cephcmd.Error
	if !errors.As(err, &ce) || ce.Kind != cephcmd.KindUnavailable || ce.TimeLimit || errors.Is(err, cephcmd.ErrTransport) {
		t.Fatalf("no quorum: %v", err)
	}
	if info := r.Info(); info.State != "connected" {
		t.Fatalf("the pod answers: %+v", info)
	}
	// The quorum is back, in another cluster: the first answer is checked, and refused.
	k.Unset("exit")
	k.Set("status.json", sshdtest.Status(fsidB))
	_, err = r.Run(context.Background(), cephcmd.OSDDump().Argv(), limits)
	var mismatch *ClusterMismatchError
	if !errors.As(err, &mismatch) || mismatch.Actual != fsidB {
		t.Fatalf("an answer of another cluster: %v", err)
	}
	if info := r.Info(); info.Mismatch == nil || info.State != "failed" {
		t.Fatalf("info %+v", info)
	}
}

func TestToolboxRefusesAnotherCluster(t *testing.T) {
	k := sshdtest.NewKube(t, fsidB)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), limits)
	var mismatch *ClusterMismatchError
	if !errors.As(err, &mismatch) || mismatch.Node != "rook-ceph-tools-5f7d8c9b6-a" || len(k.Commands()) != 1 {
		t.Fatalf("%v after %d execs", err, len(k.Commands()))
	}
}

// A pod that is deleted, or whose container restarts, while ceph runs in it: the command is asked again in the pod
// that is ready then, and nothing of the old one runs on.
func TestToolboxPodGoesAwayInTheMiddle(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted", true: "restarted"}[restart], func(t *testing.T) {
			k := sshdtest.NewKube(t, fsidA)
			k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
			r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
			if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
				t.Fatal(err)
			}
			k.Set("sleep", "30")
			done := make(chan error, 1)
			go func() {
				out, err := r.Run(context.Background(), statusArgv, limits)
				if err == nil && string(out.Stdout) != sshdtest.Status(fsidA) {
					err = errors.New("wrong answer")
				}
				done <- err
			}()
			waitFor(t, "the command to start", func() bool { return sshdtest.Alive(k.ChildPID()) })
			pid, child := k.PID(), k.ChildPID()
			k.Unset("sleep")
			want := "rook-ceph-tools-5f7d8c9b6-a"
			if restart {
				k.Restart(want)
			} else {
				want = "rook-ceph-tools-5f7d8c9b6-b"
				k.AddPod(want)
				k.Delete("rook-ceph-tools-5f7d8c9b6-a")
			}
			if err := <-done; err != nil {
				t.Fatalf("the command in the pod that replaced it: %v", err)
			}
			if info := r.Info(); info.Pod != want || info.State != "connected" {
				t.Fatalf("info %+v", info)
			}
			waitFor(t, "nothing of the old container to run", func() bool { return !sshdtest.Alive(pid) && !sshdtest.Alive(child) })
		})
	}
}

// Cancel, the time limit, the output limit and Close end the command in the pod: ^C on the terminal of the exec.
func TestToolboxEndsTheCommandInThePod(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	ended := func(t *testing.T) {
		t.Helper()
		pid, child := k.PID(), k.ChildPID()
		waitFor(t, "the command and what it started to end in the pod", func() bool {
			return !sshdtest.Alive(pid) && !sshdtest.Alive(child) && k.Running() == 0
		})
	}

	k.Set("sleep", "30")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(ctx, cephcmd.OSDDump().Argv(), limits)
		done <- err
	}()
	waitFor(t, "the command to start", func() bool { return sshdtest.Alive(k.ChildPID()) })
	start := time.Now()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || time.Since(start) > 3*time.Second {
		t.Fatalf("cancel: %v after %v", err, time.Since(start))
	}
	ended(t)

	start = time.Now()
	_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 300 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, cephcmd.ErrTransport) || time.Since(start) > 3*time.Second {
		t.Fatalf("a slow command in a pod that answers is a time limit, not a lost connection: %v", err)
	}
	ended(t)

	k.Unset("sleep")
	k.Set("big", "3000000")
	if _, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 100000, MaxStderrBytes: 4096, Timeout: 20 * time.Second}); !errors.Is(err, cephcmd.ErrOutputTooLarge) {
		t.Fatalf("output limit: %v", err)
	}
	waitFor(t, "the command to end in the pod", func() bool { return k.Running() == 0 })
	k.Unset("big")

	k.Set("sleep", "30")
	go func() {
		_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), limits)
		done <- err
	}()
	waitFor(t, "the command to start", func() bool { return sshdtest.Alive(k.ChildPID()) })
	_ = r.Close()
	if err := <-done; !errors.Is(err, cephcmd.ErrTransport) {
		t.Fatalf("close: %v", err)
	}
	ended(t)
}

// The API server goes away while ceph runs: the run is a lost connection, and the watcher of the script ends the
// command in the pod after its limit, as nobody can send ^C any more.
func TestToolboxLostAPIServer(t *testing.T) {
	old := nodeSlack
	nodeSlack = time.Second
	t.Cleanup(func() { nodeSlack = old })
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	k.Set("sleep", "30")
	done := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), cephcmd.OSDDump().Argv(), cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 2 * time.Second})
		done <- err
	}()
	waitFor(t, "the command to start", func() bool { return sshdtest.Alive(k.ChildPID()) })
	pid, child := k.PID(), k.ChildPID()
	k.Unreachable()
	err := <-done
	if !errors.Is(err, cephcmd.ErrTransport) || toolboxClass(err) != ClassUnreachable {
		t.Fatalf("a lost API server: %v", err)
	}
	if info := r.Info(); info.State != "lost" || info.Failure == nil || info.Failure.Class != ClassUnreachable {
		t.Fatalf("info %+v", info)
	}
	waitFor(t, "the watcher to end the command", func() bool { return !sshdtest.Alive(pid) && !sshdtest.Alive(child) })
}
