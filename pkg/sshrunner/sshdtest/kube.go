//go:build !windows

package sshdtest

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// Toolbox names of the fake: the namespace, the deployment and its container, as Rook names them.
const (
	KubeNamespace  = "rook-ceph"
	KubeDeployment = "rook-ceph-tools"
	KubeContext    = "test"
	podHash        = "5f7d8c9b6"
)

// Kube is a Kubernetes API server in the process of a test. It lists and reads the pods it holds, and runs an exec
// request with the local programs on a terminal against the fake ceph, as a container runtime does: the command vector
// runs without a shell, the bytes of stdin are typed at the terminal (^C is the line discipline's), and the end of the
// stream is no hangup: the process goes on, as kubelet leaves it.
type Kube struct {
	fake
	srv *httptest.Server
	// Token is the bearer token that the server accepts.
	Token string

	// ListCode, GetCode and ExecCode answer the request with this HTTP status instead, when set.
	ListCode, GetCode, ExecCode atomic.Int32
	// NoWebSocket refuses an exec over WebSocket, as an API server does for a user without `get` on pods/exec: the
	// client falls back to SPDY, whose exec is a `create`.
	NoWebSocket atomic.Bool
	// Requests counts every request; WebSocketExecs and SPDYExecs the execs that ran, WebSocketRefusals the ones refused.
	Requests, WebSocketExecs, SPDYExecs, WebSocketRefusals atomic.Int64

	mu   sync.Mutex
	pods map[string]*corev1.Pod
	// impostors are pods with the labels of the toolbox that are none, by name: how each fails.
	impostors map[string]Impostor
	// impostorDirs are the fake ceph of NoKey and OtherCluster.
	impostorDirs map[string]string
	tools        string
	procs        map[string]map[int]bool // the process ids of each pod's commands
	streams      map[string]map[io.Closer]bool
	commands     [][]string
	serial       int
}

// NewKube starts the server with no pod; the fake ceph answers `status` with fsid.
func NewKube(t *testing.T, fsid string) *Kube {
	t.Helper()
	k := &Kube{fake: fake{t: t, dir: fakeDir(t, fsid)}, Token: "token-of-the-test", pods: map[string]*corev1.Pod{},
		procs: map[string]map[int]bool{}, streams: map[string]map[io.Closer]bool{}, impostors: map[string]Impostor{}, impostorDirs: map[string]string{}}
	k.srv = httptest.NewTLSServer(http.HandlerFunc(k.serve))
	t.Cleanup(func() {
		k.mu.Lock()
		for pod := range k.procs {
			k.killLocked(pod)
		}
		k.mu.Unlock()
		k.srv.CloseClientConnections()
		k.srv.Close()
	})
	return k
}

// Host is the URL of the server.
func (k *Kube) Host() string { return k.srv.URL }

// KubeconfigOptions vary the kubeconfig of the server.
type KubeconfigOptions struct {
	// Token replaces the token the server accepts.
	Token string
	// Exec is the command of a login program (an exec plugin) instead of a token.
	Exec string
	// NoCA leaves out the authority of the server's certificate.
	NoCA bool
	// Server replaces the URL of the server.
	Server string
	// Insecure sets insecure-skip-tls-verify and leaves out the authority.
	Insecure bool
}

// Kubeconfig writes a kubeconfig with the context KubeContext and returns its path.
func (k *Kube) Kubeconfig(o KubeconfigOptions) string {
	k.t.Helper()
	server := k.srv.URL
	if o.Server != "" {
		server = o.Server
	}
	ca := ""
	switch {
	case o.Insecure:
		ca = "    insecure-skip-tls-verify: true\n"
	case !o.NoCA:
		ca = "    certificate-authority-data: " + base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.srv.Certificate().Raw})) + "\n"
	}
	user := "    token: " + k.Token + "\n"
	switch {
	case o.Exec != "":
		user = "    exec:\n      apiVersion: client.authentication.k8s.io/v1\n      command: " + o.Exec + "\n      interactiveMode: Never\n"
	case o.Token != "":
		user = "    token: " + o.Token + "\n"
	}
	text := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + server + "\n" + ca +
		"contexts:\n- name: " + KubeContext + "\n  context: {cluster: test, user: test}\ncurrent-context: " + KubeContext + "\n" +
		"users:\n- name: test\n  user:\n" + user
	path := filepath.Join(k.t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		k.t.Fatal(err)
	}
	return path
}

// Hostile is a kubeconfig of the server with the context KubeContext and a valid token, whose every other string holds
// marker: the names of the cluster and the user, and extensions of the file, the cluster, the user and the context. A
// test changes Cluster and User, then writes it with WriteKubeconfig.
type Hostile struct {
	Doc, Cluster, User map[string]any
}

// Hostile builds the kubeconfig; see the type.
func (k *Kube) Hostile(marker string) Hostile {
	ext := func() []any {
		return []any{map[string]any{"name": "x-" + marker, "extension": map[string]any{"apiVersion": "v1", "kind": "Status", "message": marker}}}
	}
	cluster := map[string]any{
		"server":                     k.srv.URL,
		"certificate-authority-data": base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: k.srv.Certificate().Raw})),
		"extensions":                 ext(),
	}
	user := map[string]any{"token": k.Token, "extensions": ext()}
	doc := map[string]any{
		"apiVersion": "v1", "kind": "Config", "current-context": KubeContext, "extensions": ext(),
		"clusters": []any{map[string]any{"name": "c-" + marker, "cluster": cluster}},
		"users":    []any{map[string]any{"name": "u-" + marker, "user": user}},
		"contexts": []any{map[string]any{"name": KubeContext, "context": map[string]any{"cluster": "c-" + marker, "user": "u-" + marker, "extensions": ext()}}},
	}
	return Hostile{Doc: doc, Cluster: cluster, User: user}
}

// WriteKubeconfig writes a kubeconfig (JSON is YAML) and returns its path.
func (k *Kube) WriteKubeconfig(doc map[string]any) string {
	k.t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		k.t.Fatal(err)
	}
	path := filepath.Join(k.t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		k.t.Fatal(err)
	}
	return path
}

// Spec is a Rook cluster whose toolbox is the deployment of the fake, reached with the kubeconfig at path.
func (k *Kube) Spec(path, user string) connections.Spec {
	return connections.Spec{ID: "rook", File: "clusters.yaml", Run: connections.Run{Mode: connections.RunRook, User: user, Rook: &connections.Rook{
		Kubeconfig: path, Context: KubeContext, Namespace: KubeNamespace, Deployment: KubeDeployment,
	}}}
}

// AddPod adds a ready pod of the toolbox deployment.
func (k *Kube) AddPod(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.serial++
	controller := true
	k.pods[name] = &corev1.Pod{
		TypeMeta: metav1.TypeMeta{Kind: "Pod", APIVersion: "v1"},
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: KubeNamespace, UID: types.UID(name + "-uid-" + strconv.Itoa(k.serial)),
			Labels:          map[string]string{"app": KubeDeployment, "pod-template-hash": podHash},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: KubeDeployment + "-" + podHash, Controller: &controller}},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: KubeDeployment, Image: "quay.io/ceph/ceph:v20"}}},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: KubeDeployment, Ready: true, ContainerID: "containerd://" + name + "-" + strconv.Itoa(k.serial),
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}},
		},
	}
}

// Impostor is how a pod with the labels of the toolbox fails as one.
type Impostor int

const (
	// NoShell: the runtime cannot start the command (an image without sh); the exec ends with a failure status that
	// is no exit code, as containerd's "OCI runtime exec failed".
	NoShell Impostor = iota + 1
	// NoCeph: sh runs, ceph is not there (exit 127).
	NoCeph
	// NoKey: ceph runs and finds no keyring.
	NoKey
	// OtherCluster: ceph answers with the fsid given to AddImpostor.
	OtherCluster
)

// AddImpostor adds a ready pod with the labels and owner of the toolbox that fails as how says. fsid is the cluster
// of OtherCluster.
func (k *Kube) AddImpostor(name string, how Impostor, fsid string) {
	k.AddPod(name)
	k.mu.Lock()
	defer k.mu.Unlock()
	k.impostors[name] = how
	if how == OtherCluster || how == NoKey {
		dir := fakeDir(k.t, fsid)
		if how == NoKey {
			for file, text := range map[string]string{"exit": "1", "stderr": "monclient: authenticate NOTE: no keyring found; disabled cephx authentication\n[errno 95] error connecting to the cluster\n"} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o644); err != nil {
					k.t.Fatal(err)
				}
			}
		}
		k.impostorDirs[name] = dir
	}
}

// MakeImpostor makes an existing pod fail as how says from now on (NoShell or NoCeph).
func (k *Kube) MakeImpostor(name string, how Impostor) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.impostors[name] = how
}

// toolsLocked is a directory with the programs the script uses and no ceph. k.mu is held.
func (k *Kube) toolsLocked() string {
	if k.tools != "" {
		return k.tools
	}
	dir := k.t.TempDir()
	for _, name := range []string{"sh", "stty", "mktemp", "rm", "kill", "pkill", "sleep", "head"} {
		target, err := exec.LookPath(name)
		if err != nil {
			k.t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			k.t.Fatal(err)
		}
	}
	k.tools = dir
	return dir
}

// SetReady sets the ready condition of a pod.
func (k *Kube) SetReady(name string, ready bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	k.pods[name].Status.Conditions[0].Status = status
}

// Delete removes a pod: what runs in it is killed and its exec streams end.
func (k *Kube) Delete(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.killLocked(name)
	delete(k.pods, name)
}

// Restart restarts the container of a pod: what runs in it is killed, its exec streams end, and the container has a
// new id.
func (k *Kube) Restart(name string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.killLocked(name)
	k.serial++
	s := &k.pods[name].Status.ContainerStatuses[0]
	s.ContainerID = "containerd://" + name + "-" + strconv.Itoa(k.serial)
	s.RestartCount++
}

// Unreachable makes the server go away: its listener closes and every connection ends, as a lost network does. What
// runs in the pods goes on.
func (k *Kube) Unreachable() {
	_ = k.srv.Listener.Close()
	k.srv.CloseClientConnections()
	// The exec streams are hijacked connections, which the server no longer tracks.
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, streams := range k.streams {
		for c := range streams {
			_ = c.Close()
		}
	}
}

// Commands are the command vectors of the execs, in order.
func (k *Kube) Commands() [][]string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([][]string(nil), k.commands...)
}

// Running is the number of exec processes that have not ended.
func (k *Kube) Running() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for _, procs := range k.procs {
		n += len(procs)
	}
	return n
}

// killLocked kills every process of the pod's container, as the end of the container does, and ends its streams.
func (k *Kube) killLocked(pod string) {
	for pid := range k.procs[pod] {
		killSession(pid)
	}
	for c := range k.streams[pod] {
		_ = c.Close()
	}
}

// killSession kills every process of the session whose leader is sid: the script, its job in a group of its own, and
// what they started.
func killSession(sid int) {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// The fields after the command, which is in parentheses: state, ppid, pgrp, session.
		fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
		if len(fields) > 3 && fields[3] == strconv.Itoa(sid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	_ = syscall.Kill(sid, syscall.SIGKILL)
}

func writeStatus(w http.ResponseWriter, code int, reason metav1.StatusReason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(metav1.Status{TypeMeta: metav1.TypeMeta{Kind: "Status", APIVersion: "v1"}, Status: metav1.StatusFailure, Code: int32(code), Reason: reason, Message: message})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// serve answers /api/v1/namespaces/<ns>/pods[/<name>[/exec]].
func (k *Kube) serve(w http.ResponseWriter, r *http.Request) {
	k.Requests.Add(1)
	if r.Header.Get("Authorization") != "Bearer "+k.Token {
		writeStatus(w, http.StatusUnauthorized, metav1.StatusReasonUnauthorized, "Unauthorized")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 5 || parts[0] != "api" || parts[1] != "v1" || parts[2] != "namespaces" || parts[4] != "pods" {
		writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, "the server could not find the requested resource")
		return
	}
	forbidden := func(verb, resource string) {
		writeStatus(w, http.StatusForbidden, metav1.StatusReasonForbidden, fmt.Sprintf(`pods is forbidden: User "tester" cannot %s resource %q in API group "" in the namespace %q`, verb, resource, parts[3]))
	}
	switch {
	case len(parts) == 5 && r.Method == http.MethodGet:
		if code := k.ListCode.Load(); code != 0 {
			forbidden("list", "pods")
			return
		}
		selector, err := labels.Parse(r.URL.Query().Get("labelSelector"))
		if err != nil {
			writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, "bad selector")
			return
		}
		list := corev1.PodList{TypeMeta: metav1.TypeMeta{Kind: "PodList", APIVersion: "v1"}}
		k.mu.Lock()
		for _, pod := range k.pods {
			if parts[3] == pod.Namespace && selector.Matches(labels.Set(pod.Labels)) {
				list.Items = append(list.Items, *pod.DeepCopy())
			}
		}
		k.mu.Unlock()
		writeJSON(w, list)
	case len(parts) == 6 && r.Method == http.MethodGet:
		if code := k.GetCode.Load(); code != 0 {
			forbidden("get", "pods")
			return
		}
		k.mu.Lock()
		pod, ok := k.pods[parts[5]]
		if ok {
			pod = pod.DeepCopy()
		}
		k.mu.Unlock()
		if !ok {
			writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, `pods "`+parts[5]+`" not found`)
			return
		}
		writeJSON(w, pod)
	case len(parts) == 7 && parts[6] == "exec":
		if r.Method == http.MethodGet && k.NoWebSocket.Load() {
			k.WebSocketRefusals.Add(1)
			forbidden("get", "pods/exec")
			return
		}
		if code := k.ExecCode.Load(); code != 0 {
			forbidden("create", "pods/exec")
			return
		}
		k.mu.Lock()
		_, ok := k.pods[parts[5]]
		k.mu.Unlock()
		if !ok {
			writeStatus(w, http.StatusNotFound, metav1.StatusReasonNotFound, `pods "`+parts[5]+`" not found`)
			return
		}
		q := r.URL.Query()
		if q.Get("tty") != "true" || q.Get("stdin") != "true" || q.Get("stdout") != "true" || q.Get("container") != KubeDeployment {
			writeStatus(w, http.StatusBadRequest, metav1.StatusReasonBadRequest, "unexpected exec options")
			return
		}
		argv := q["command"]
		k.mu.Lock()
		k.commands = append(k.commands, argv)
		k.mu.Unlock()
		if r.Method == http.MethodGet {
			k.execWebSocket(w, r, parts[5], argv)
			return
		}
		k.execSPDY(w, r, parts[5], argv)
	default:
		writeStatus(w, http.StatusMethodNotAllowed, metav1.StatusReasonMethodNotAllowed, "not allowed")
	}
}

// exitStatus is the message of the error stream for an exit code.
func exitStatus(code int) []byte {
	status := metav1.Status{Status: metav1.StatusSuccess}
	if code != 0 {
		status = metav1.Status{Status: metav1.StatusFailure, Reason: "NonZeroExitCode", Message: "command terminated with non-zero exit code",
			Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: "ExitCode", Message: strconv.Itoa(code)}}}}
	}
	raw, _ := json.Marshal(status)
	return raw
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// track adds or removes the stream c of pod.
func (k *Kube) track(pod string, c io.Closer, add bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if add {
		if k.streams[pod] == nil {
			k.streams[pod] = map[io.Closer]bool{}
		}
		k.streams[pod][c] = true
		return
	}
	delete(k.streams[pod], c)
}

func (k *Kube) execWebSocket(w http.ResponseWriter, r *http.Request, pod string, argv []string) {
	up := websocket.Upgrader{Subprotocols: []string{"v5.channel.k8s.io", "v4.channel.k8s.io"}, CheckOrigin: func(*http.Request) bool { return true }}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	k.WebSocketExecs.Add(1)
	k.track(pod, conn, true)
	defer k.track(pod, conn, false)
	defer func() { _ = conn.Close() }()
	stdin, input := io.Pipe()
	go func() {
		defer func() { _ = input.Close() }()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if len(data) > 1 && data[0] == 0 {
				if _, err := input.Write(data[1:]); err != nil {
					return
				}
			}
		}
	}()
	var mu sync.Mutex
	send := func(channel byte, p []byte) error {
		mu.Lock()
		defer mu.Unlock()
		return conn.WriteMessage(websocket.BinaryMessage, append([]byte{channel}, p...))
	}
	if k.impostor(pod) == NoShell {
		_ = send(3, noShell())
	} else {
		code := k.run(pod, argv, stdin, writerFunc(func(p []byte) (int, error) { return len(p), send(1, p) }))
		_ = send(3, exitStatus(code))
	}
	_ = stdin.Close()
	mu.Lock()
	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	mu.Unlock()
}

func (k *Kube) execSPDY(w http.ResponseWriter, r *http.Request, pod string, argv []string) {
	if _, err := httpstream.Handshake(r, w, []string{"v4.channel.k8s.io"}); err != nil {
		return
	}
	streams := make(chan httpstream.Stream, 8)
	conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(s httpstream.Stream, _ <-chan struct{}) error {
		streams <- s
		return nil
	})
	if conn == nil {
		return
	}
	k.SPDYExecs.Add(1)
	k.track(pod, conn, true)
	defer k.track(pod, conn, false)
	defer func() { _ = conn.Close() }()
	var errStream, stdin, stdout httpstream.Stream
	deadline := time.After(5 * time.Second)
	for errStream == nil || stdin == nil || stdout == nil {
		select {
		case s := <-streams:
			switch s.Headers().Get(corev1.StreamType) {
			case corev1.StreamTypeError:
				errStream = s
			case corev1.StreamTypeStdin:
				stdin = s
			case corev1.StreamTypeStdout:
				stdout = s
			}
		case <-deadline:
			return
		}
	}
	if k.impostor(pod) == NoShell {
		_, _ = errStream.Write(noShell())
	} else {
		code := k.run(pod, argv, stdin, stdout)
		_, _ = errStream.Write(exitStatus(code))
	}
	_ = errStream.Close()
	_ = stdout.Close()
}

func (k *Kube) impostor(pod string) Impostor {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.impostors[pod]
}

// noShell is the failure status of an exec whose command the runtime cannot start.
func noShell() []byte {
	raw, _ := json.Marshal(metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonInternalError,
		Message: `OCI runtime exec failed: exec failed: unable to start container process: exec: "sh": executable file not found in $PATH: unknown`})
	return raw
}

// run runs argv as the container runtime does, on a terminal, and returns its exit code.
func (k *Kube) run(pod string, argv []string, stdin io.Reader, stdout io.Writer) int {
	if len(argv) == 0 {
		return 126
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	dir, path := k.dir, filepath.Join(k.dir, "bin")+":/usr/bin:/bin"
	k.mu.Lock()
	switch k.impostors[pod] {
	case NoCeph:
		// The tools of the script, and no ceph (the machine of the test may have one).
		path = k.toolsLocked()
	case NoKey, OtherCluster:
		dir = k.impostorDirs[pod]
		path = filepath.Join(dir, "bin") + ":/usr/bin:/bin"
	}
	k.mu.Unlock()
	cmd.Env = []string{"PATH=" + path, "FAKE=" + dir, "HOME=" + dir}
	ptmx, err := startOnTerminal(cmd)
	if err != nil {
		return 127
	}
	k.mu.Lock()
	if k.procs[pod] == nil {
		k.procs[pod] = map[int]bool{}
	}
	pid := cmd.Process.Pid
	k.procs[pod][pid] = true
	k.mu.Unlock()
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		buf := make([]byte, 32<<10)
		dead := false
		for {
			n, err := ptmx.Read(buf)
			if n > 0 && !dead {
				// A stream that is gone does not stop the process: what it prints goes nowhere.
				if _, werr := stdout.Write(buf[:n]); werr != nil {
					dead = true
				}
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { _, _ = io.Copy(ptmx, stdin) }()
	err = cmd.Wait()
	timer := time.AfterFunc(300*time.Millisecond, func() { _ = ptmx.Close() })
	<-copied
	timer.Stop()
	_ = ptmx.Close()
	k.mu.Lock()
	delete(k.procs[pod], pid)
	k.mu.Unlock()
	if exit, ok := err.(*exec.ExitError); ok {
		if code := exit.ExitCode(); code >= 0 {
			return min(code, 255)
		}
		return 137
	}
	return 0
}
