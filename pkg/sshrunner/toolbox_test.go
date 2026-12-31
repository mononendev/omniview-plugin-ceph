//go:build !windows

package sshrunner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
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

	if _, err := r.command([]string{"status", ";", "rm", "--format", "json"}); !errors.Is(err, cephcmd.ErrNotAllowed) {
		t.Fatalf("a vector that is not of the table: %v", err)
	}
	if _, err := r.Run(context.Background(), cephcmd.Vector{}, limits); !errors.Is(err, cephcmd.ErrNotAllowed) || k.Requests.Load() != 0 {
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
		want := append([]string{"ceph", "--id", "omniview-ro"}, statusArgv.Words()...)
		if len(argv) != 7+len(want) || argv[0] != "sh" || argv[1] != "-c" || argv[2] != script || argv[3] != "omniview-ceph" || argv[5] != "30" || argv[6] != "0" || !slices.Equal(argv[7:], want) {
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
	// A new search for a pod (another pod, a new API client) keeps the choice: no more refused requests in the audit
	// log of the cluster.
	k.AddPod("rook-ceph-tools-5f7d8c9b6-b")
	k.Delete("rook-ceph-tools-5f7d8c9b6-a")
	if out, err := r.Run(context.Background(), statusArgv, limits); err != nil || string(out.Stdout) != sshdtest.Status(fsidA) {
		t.Fatalf("%v %q", err, out.Stdout)
	}
	if k.WebSocketRefusals.Load() != 1 {
		t.Fatalf("%d refused WebSockets after a new pod", k.WebSocketRefusals.Load())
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

// The server address of a kubeconfig can hold a user, a password and a query: only its scheme, host and port may
// appear in a message, in the failure the runner keeps, or anywhere in the chain of the error.
func TestToolboxNamesTheServerWithoutCredentials(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	host := strings.TrimPrefix(k.Host(), "https://")
	closed := sshdtest.NewKube(t, fsidA)
	closedHost := strings.TrimPrefix(closed.Host(), "https://")
	closed.Unreachable()
	for name, o := range map[string]sshdtest.KubeconfigOptions{
		"unreachable":   {Server: "https://admin:SECRETPW@" + closedHost + "/?token=SECRETTOK"},
		"login refused": {Server: "https://admin:SECRETPW@" + host + "/?token=SECRETTOK", Token: "expired"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newToolbox(t, k, o, "", fsidA)
			_, err := r.Run(context.Background(), statusArgv, limits)
			if err == nil {
				t.Fatal("no error")
			}
			info := r.Info()
			if info.Failure == nil {
				t.Fatalf("no failure: %v", err)
			}
			texts := []string{info.Failure.Message, info.Failure.Title}
			for e := error(err); e != nil; e = errors.Unwrap(e) {
				texts = append(texts, e.Error())
			}
			for _, text := range texts {
				for _, secret := range []string{"SECRETPW", "SECRETTOK", "admin", "?"} {
					if strings.Contains(text, secret) {
						t.Fatalf("%q holds %q", text, secret)
					}
				}
			}
			if want := "https://" + strings.SplitN(strings.TrimPrefix(o.Server, "https://admin:SECRETPW@"), "/", 2)[0]; !strings.Contains(info.Failure.Message, want) {
				t.Fatalf("the server is named as %s: %q", want, info.Failure.Message)
			}
		})
	}
}

// The commands that a message suggests can be pasted into a POSIX shell as they are.
func TestToolboxSuggestsQuotedCommands(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	dir := filepath.Join(t.TempDir(), "a b")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(k.Kubeconfig(sshdtest.KubeconfigOptions{Token: "expired"}))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "it's")
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), "name: "+sshdtest.KubeContext+"\n  context", "name: 'x;y'\n  context", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := k.Spec(path, "")
	spec.Run.Rook.Context = "x;y"
	r, err := NewToolbox(ToolboxOptions{Spec: spec, FSID: fsidA})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	_, err = r.Run(context.Background(), statusArgv, limits)
	if toolboxClass(err) != ClassLogin {
		t.Fatalf("%v", err)
	}
	want := "kubectl --kubeconfig '" + dir + "/it'\\''s' --context 'x;y' -n rook-ceph get pods"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("want %s in %q", want, err.Error())
	}
}

// A kubeconfig that does not check the certificate of the server works, and says so.
func TestToolboxSaysTheCertificateIsNotChecked(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{Insecure: true}, "", fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	if info := r.Info(); !info.Insecure || info.State != "connected" {
		t.Fatalf("info %+v", info)
	}
	checked := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
	if _, err := checked.Run(context.Background(), statusArgv, limits); err != nil || checked.Info().Insecure {
		t.Fatalf("%v %+v", err, checked.Info())
	}
}

// marker is written into every string of a hostile kubeconfig: it must appear in no message, no error of the chain, no
// state of the runner and nothing that the process writes to its standard error.
const marker = "MARKERq7Zx"

// stderrOf runs fn with the standard error of the process going to a pipe, and returns what was written to it.
func stderrOf(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	out := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(r)
		out <- string(raw)
	}()
	defer func() {
		os.Stderr = old
	}()
	fn()
	os.Stderr = old
	_ = w.Close()
	return <-out
}

func TestToolboxQuotesNothingOfAHostileKubeconfig(t *testing.T) {
	closed := sshdtest.NewKube(t, fsidA)
	closedHost := strings.TrimPrefix(closed.Host(), "https://")
	closed.Unreachable()
	m := marker
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	login := func(command string, args ...string) map[string]any {
		return map[string]any{"apiVersion": "client.authentication.k8s.io/v1", "command": command, "args": append(args, m),
			"env": []any{map[string]any{"name": "E" + m, "value": m}}, "interactiveMode": "Never", "provideClusterInfo": true}
	}
	for _, tc := range []struct {
		name  string
		edit  func(k *sshdtest.Kube, h sshdtest.Hostile)
		class ToolboxClass
	}{
		{"credentials in the address, refused", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			h.Cluster["server"] = "https://u" + m + ":p" + m + "@" + closedHost + "/" + m + "?token=" + m + "#" + m
		}, ClassUnreachable},
		{"credentials in the address, answered", func(k *sshdtest.Kube, h sshdtest.Hostile) {
			h.Cluster["server"] = k.Host() + "/?token=" + m
			h.User["token"] = m
		}, ClassLogin},
		{"token refused", func(_ *sshdtest.Kube, h sshdtest.Hostile) { h.User["token"] = m }, ClassLogin},
		{"user and password refused", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			delete(h.User, "token")
			h.User["username"], h.User["password"] = "u"+m, "p"+m
		}, ClassLogin},
		{"two ways to log in", func(_ *sshdtest.Kube, h sshdtest.Hostile) { h.User["username"], h.User["password"] = m, m }, ClassKubeconfig},
		{"proxy without a scheme", func(_ *sshdtest.Kube, h sshdtest.Hostile) { h.Cluster["proxy-url"] = "user:" + m + "@proxy:3128" }, ClassKubeconfig},
		{"proxy with a space in the password", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			h.Cluster["proxy-url"] = "http://user:" + m + " x@proxy:3128/" + m
		}, ClassKubeconfig},
		{"proxy that refuses", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			h.Cluster["proxy-url"] = "http://user:" + m + "@127.0.0.1:1"
		}, ClassUnreachable},
		{"proxy that does not resolve", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			h.Cluster["proxy-url"] = "socks5://user:" + m + "@" + strings.ToLower(m) + ".invalid:1080"
		}, ClassUnreachable},
		{"authority that is no certificate", func(_ *sshdtest.Kube, h sshdtest.Hostile) { h.Cluster["certificate-authority-data"] = b64(m) }, ClassKubeconfig},
		{"authority file that is missing", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			delete(h.Cluster, "certificate-authority-data")
			h.Cluster["certificate-authority"] = "/nonexistent/" + m
		}, ClassKubeconfig},
		{"client certificate that is none", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			delete(h.User, "token")
			h.User["client-certificate-data"], h.User["client-key-data"] = b64(m), b64(m)
		}, ClassKubeconfig},
		{"certificate of another name", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			h.Cluster["tls-server-name"] = strings.ToLower(m) + ".test"
		}, ClassCertificate},
		{"no authority", func(_ *sshdtest.Kube, h sshdtest.Hostile) { delete(h.Cluster, "certificate-authority-data") }, ClassCertificate},
		{"login program missing", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			delete(h.User, "token")
			h.User["exec"] = login("/nonexistent/" + m)
		}, ClassLogin},
		{"login program fails", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			delete(h.User, "token")
			h.User["exec"] = login("/bin/sh", "-c", "exit 3")
		}, ClassLogin},
		{"login program answers nonsense", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			delete(h.User, "token")
			h.User["exec"] = login("/bin/sh", "-c", `printf '{"kind":"%s"}' "$0"`)
		}, ClassLogin},
		{"may not list", func(k *sshdtest.Kube, _ sshdtest.Hostile) { k.ListCode.Store(403) }, ClassForbidden},
		{"may not exec", func(k *sshdtest.Kube, _ sshdtest.Hostile) { k.ExecCode.Store(403) }, ClassForbidden},
		{"no toolbox", func(k *sshdtest.Kube, _ sshdtest.Hostile) { k.Delete("rook-ceph-tools-5f7d8c9b6-a") }, ClassNoToolbox},
		{"toolbox not ready", func(k *sshdtest.Kube, _ sshdtest.Hostile) { k.SetReady("rook-ceph-tools-5f7d8c9b6-a", false) }, ClassNotReady},
		{"no certificate check, connected", func(_ *sshdtest.Kube, h sshdtest.Hostile) {
			delete(h.Cluster, "certificate-authority-data")
			h.Cluster["insecure-skip-tls-verify"] = true
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := sshdtest.NewKube(t, fsidA)
			k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
			h := k.Hostile(m)
			tc.edit(k, h)
			path := k.WriteKubeconfig(h.Doc)
			var err error
			var info ToolboxInfo
			logged := stderrOf(t, func() {
				r, nerr := NewToolbox(ToolboxOptions{Spec: k.Spec(path, ""), FSID: fsidA})
				if nerr != nil {
					t.Fatal(nerr)
				}
				_, err = r.Run(context.Background(), statusArgv, limits)
				info = r.Info()
				_ = r.Close()
			})
			if toolboxClass(err) != tc.class || (tc.class == "") != (err == nil) {
				t.Fatalf("class %q, want %q: %v", toolboxClass(err), tc.class, err)
			}
			texts := []string{logged, fmt.Sprintf("%+v", info)}
			if info.Failure != nil {
				texts = append(texts, fmt.Sprintf("%+v", *info.Failure))
			}
			for e := err; e != nil; e = errors.Unwrap(e) {
				texts = append(texts, e.Error(), fmt.Sprintf("%+v", e))
			}
			for _, text := range texts {
				if strings.Contains(strings.ToLower(text), strings.ToLower(m)) {
					t.Fatalf("the marker is in %q", text)
				}
			}
		})
	}
}

// A ready pod with the labels of the toolbox that cannot be one is passed over for the next ready pod, and when none is
// left the error names it and why: a command that fails in a pod is never an API server that does not answer.
func TestToolboxPassesOverPodsThatAreNone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		how   sshdtest.Impostor
		words string
	}{
		{"image without sh", sshdtest.NoShell, "the command did not start in it"},
		{"no ceph", sshdtest.NoCeph, "has no sh or no ceph"},
		{"no keyring", sshdtest.NoKey, "refused the cephx user client.admin or found no keyring"},
		{"another cluster", sshdtest.OtherCluster, "reaches the cluster " + fsidB},
	} {
		for _, run := range []struct {
			selector bool
			fsid     string
		}{{true, fsidA}, {false, fsidA}, {true, ""}} {
			selector, fsid := run.selector, run.fsid
			if fsid == "" && tc.how == sshdtest.OtherCluster {
				continue
			}
			t.Run(fmt.Sprintf("%s, selector %v, fsid %q", tc.name, selector, fsid), func(t *testing.T) {
				k := sshdtest.NewKube(t, fsidA)
				k.AddImpostor("aaa-impostor", tc.how, fsidB)
				spec := k.Spec(k.Kubeconfig(sshdtest.KubeconfigOptions{}), "")
				if selector {
					spec.Run.Rook.Deployment, spec.Run.Rook.Selector = "", "app="+sshdtest.KubeDeployment
				}
				r, err := NewToolbox(ToolboxOptions{Spec: spec, FSID: fsid, Backoff: Backoff{Min: time.Millisecond, Max: time.Millisecond}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = r.Close() }()

				_, err = r.Run(context.Background(), statusArgv, limits)
				if !errors.Is(err, cephcmd.ErrTransport) || toolboxClass(err) != ClassNotToolbox || !strings.Contains(err.Error(), "pod aaa-impostor is not a toolbox: ") ||
					!strings.Contains(err.Error(), tc.words) || strings.Contains(err.Error(), "did not answer") {
					t.Fatalf("alone, the impostor is named: %v (class %q)", err, toolboxClass(err))
				}
				if info := r.Info(); info.State != "failed" || info.Failure == nil || info.Failure.Class != ClassNotToolbox {
					t.Fatalf("info %+v", info)
				}

				k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
				time.Sleep(2 * time.Millisecond)
				out, err := r.Run(context.Background(), statusArgv, limits)
				if err != nil || string(out.Stdout) != sshdtest.Status(fsidA) {
					t.Fatalf("the toolbox after the impostor: %v %q", err, out.Stdout)
				}
				if info := r.Info(); info.Pod != "rook-ceph-tools-5f7d8c9b6-a" || info.State != "connected" {
					t.Fatalf("info %+v", info)
				}
			})
		}
	}
}

// The pod in use whose exec stops working, while the API server answers, is given up for the next ready pod.
func TestToolboxLeavesAPodWhoseExecFails(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "", fsidA)
	if _, err := r.Run(context.Background(), statusArgv, limits); err != nil {
		t.Fatal(err)
	}
	k.AddPod("rook-ceph-tools-5f7d8c9b6-b")
	k.MakeImpostor("rook-ceph-tools-5f7d8c9b6-a", sshdtest.NoShell)
	out, err := r.Run(context.Background(), statusArgv, limits)
	if err != nil || string(out.Stdout) != sshdtest.Status(fsidA) || r.Info().Pod != "rook-ceph-tools-5f7d8c9b6-b" {
		t.Fatalf("%v %q %+v", err, out.Stdout, r.Info())
	}
}

// Every write reaches ceph in the toolbox pod as the change user, in a form that the judge of the gate's tests reads and
// allows, after the check of the pod's cluster.
func TestToolboxWritesWhatTheJudgeAllows(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "omniview-ro", fsidA)
	r.changes, r.changeUser = true, "omniview-rw"
	for _, w := range changeWrites(t) {
		m := model()
		judge := m.Copy()
		if _, err := cephgate.Send(context.Background(), gated{Model: m, write: r.Write}, cephcmd.Tentacle, w); err != nil {
			t.Fatalf("%s: %v", w.Words(), err)
		}
		commands := k.Commands()
		argv := commands[len(commands)-1]
		if len(argv) < 10 || !slices.Equal(argv[7:10], []string{"ceph", "--id", "omniview-rw"}) {
			t.Fatalf("exec vector %q", argv)
		}
		cmd, ok := gatetest.Read(argv[10:])
		if !ok {
			t.Fatalf("the judge cannot read %q", argv)
		}
		if ok, why := judge.Permitted(cmd); !ok {
			t.Fatalf("%q: %s", argv, why)
		}
	}
}

// A change goes only to a pod whose fsid was checked. A pod found while the monitors had no quorum answered without
// one; when the quorum is back in another cluster, the write is refused before it reaches the pod.
func TestToolboxWritesOnlyToAPodOfItsCluster(t *testing.T) {
	k := sshdtest.NewKube(t, fsidA)
	k.AddPod("rook-ceph-tools-5f7d8c9b6-a")
	r := newToolbox(t, k, sshdtest.KubeconfigOptions{}, "omniview-ro", fsidA)
	r.changes, r.changeUser = true, "omniview-rw"
	k.Set("exit", "1")
	k.Set("stderr", "[errno 110] RADOS timed out (error connecting to the cluster)")
	if _, _, err := cephcmd.Run(context.Background(), r, 0, cephcmd.Status()); err == nil {
		t.Fatal("no quorum, and status answered")
	}
	k.Unset("exit")
	k.Unset("stderr")
	k.Set("status.json", sshdtest.Status(fsidB))
	w, err := cephgate.SetFlag(cephcmd.FlagNoScrub)
	if err != nil {
		t.Fatal(err)
	}
	_, err = cephgate.Send(context.Background(), gated{Model: model(), write: r.Write}, cephcmd.Tentacle, w)
	var mismatch *ClusterMismatchError
	if !errors.As(err, &mismatch) || mismatch.Actual != fsidB {
		t.Fatalf("a write to a pod of another cluster: %v", err)
	}
	for _, argv := range k.Commands() {
		if slices.Contains(argv, "set") {
			t.Fatalf("the write reached the pod: %q", argv)
		}
	}
}
