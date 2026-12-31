package sshrunner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/remotecommand"
	utilexec "k8s.io/client-go/util/exec"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// ToolboxOptions configure a Toolbox.
type ToolboxOptions struct {
	// Spec is the cluster; its run section has mode rook.
	Spec connections.Spec
	// FSID is the fsid the cluster must have, when it is known. SetFSID gives it later.
	FSID    string
	Backoff Backoff
}

// ToolboxInfo is what a person sees about the toolbox.
type ToolboxInfo struct {
	// Pod is the pod that runs ceph: the last one that answered, or the one that failed.
	Pod string
	// State is "connected", "failed" or "lost"; empty before the first attempt.
	State string
	Since time.Time
	// Failure is why the pod or the API server could not be used.
	Failure *ToolboxError
	// Mismatch is set when the pod reached another cluster.
	Mismatch *ClusterMismatchError
	// Insecure: the kubeconfig does not check the certificate of the API server (insecure-skip-tls-verify).
	Insecure bool
}

// Toolbox is the cephcmd.Runner of a Rook cluster: it runs ceph in a pod of the toolbox through the exec API of
// Kubernetes, with the guarantees of the SSH runner: only the commands of the table, the same script on the pod with
// its limit and its end of the command, the same limits of the output, and one pod at a time that is checked for the
// fsid before it is used.
//
// A command is an exec request whose argument vector is the script and the command, word by word; no shell string is
// built from data. The exec has a terminal: ^C on it ends the command in the pod when the run is cancelled, times out
// or exceeds its output limit, and the watcher of the script ends it when the API server went away meanwhile.
type Toolbox struct {
	rook       connections.Rook
	user       string
	changeUser string
	changes    bool
	backoff    Backoff
	// run names the cephx users of rbd and radosgw-admin; tools is their lane (MaxToolSessions).
	run   connections.Run
	tools chan struct{}

	life   context.Context
	cancel context.CancelFunc
	// sessions bounds the commands that run at once, as on SSH: each is an exec, a process in the pod and a connection
	// to the API server.
	sessions chan struct{}
	nowFn    func() time.Time
	// spdy: the API server refused or did not understand an exec over WebSocket; see kubeAPI.executor.
	spdy atomic.Bool

	mu      sync.Mutex
	fsid    string
	api     *kubeAPI
	target  *toolboxPod
	dialing chan struct{}
	retryAt time.Time
	wait    time.Duration
	lastErr error
	closed  bool
	info    ToolboxInfo
}

// toolboxPod is the pod in use and the container in it that runs ceph.
type toolboxPod struct {
	api       *kubeAPI
	name      string
	uid       types.UID
	container string
	// containerID changes when the container restarts.
	containerID string
	// verified is set once the pod answered `status` with the fsid of the connection. A pod whose ceph has no quorum
	// cannot say it; it is used, and the first answer it gives that is not a failure waits for the check.
	verified atomic.Bool
}

var _ cephcmd.Runner = (*Toolbox)(nil)

// NewToolbox builds the runner of a Rook cluster. It reads nothing and connects to nothing until the first Run.
func NewToolbox(o ToolboxOptions) (*Toolbox, error) {
	if o.Spec.Run.Mode != connections.RunRook || o.Spec.Run.Rook == nil {
		return nil, errors.New("sshrunner: the cluster is not a Rook cluster")
	}
	if o.Backoff.Min <= 0 || o.Backoff.Max < o.Backoff.Min {
		o.Backoff = DefaultBackoff
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Toolbox{
		rook: *o.Spec.Run.Rook, user: o.Spec.Run.User, changeUser: o.Spec.Run.ChangeUser, changes: o.Spec.Changes, backoff: o.Backoff, fsid: o.FSID, life: ctx, cancel: cancel,
		sessions: make(chan struct{}, MaxSessions), nowFn: time.Now, run: o.Spec.Run, tools: make(chan struct{}, MaxToolSessions),
	}, nil
}

// SetFSID states the fsid the cluster must have. Every pod that is used afterwards is checked against it.
func (t *Toolbox) SetFSID(fsid string) {
	t.mu.Lock()
	t.fsid = fsid
	t.mu.Unlock()
}

// Info says which pod runs ceph and how the toolbox is.
func (t *Toolbox) Info() ToolboxInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	info := t.info
	info.Insecure = t.api != nil && t.api.insecure
	return info
}

// Close ends the commands that run and refuses later runs.
func (t *Toolbox) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	api := t.api
	t.target, t.api = nil, nil
	t.mu.Unlock()
	t.cancel()
	if api != nil {
		api.close()
	}
	return nil
}

// command is the argument vector of ceph in the pod. argv must be the complete vector of a command of the table.
// A vector of the tool table runs rbd or radosgw-admin in the pod as its own cephx user: see Runner.command.
func (t *Toolbox) command(argv []string) ([]string, error) {
	if validVector(argv) {
		return t.remote(argv, false), nil
	}
	program, user, err := toolCommand(t.run, argv)
	if err != nil {
		return nil, err
	}
	out := remoteAs(string(program), user, argv[1:])
	if !identityOnce(out, len(argv)-1, user) {
		return nil, fmt.Errorf("sshrunner: the vector does not name its one cephx user once: %w", cephcmd.ErrNotAllowed)
	}
	return out, nil
}

// changeCommand is the vector of ceph in the pod for an approval of the change gate: see Runner.changeCommand.
func (t *Toolbox) changeCommand(ticket *cephgate.Ticket) ([]string, error) {
	argv, err := changeVector(t.changes, ticket)
	if err != nil {
		return nil, err
	}
	return t.remote(argv, true), nil
}

func (t *Toolbox) remote(argv []string, change bool) []string {
	return remoteAs("ceph", changeUser(connections.Run{User: t.user, ChangeUser: t.changeUser}, change), argv)
}

// remoteAs is the vector of program in the pod, as the cephx user.
func remoteAs(program, user string, argv []string) []string {
	out := []string{program}
	if user != "" {
		out = append(out, "--id", user)
	}
	return append(out, argv...)
}

// Run runs one command of the read table. See cephcmd.Runner. A change is refused here: see Write.
func (t *Toolbox) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	remote, err := t.command(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	release, err := toolLane(ctx, t.tools, argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	defer release()
	return t.send(ctx, remote, limits)
}

// Write runs the write that the change gate approved with ticket, once. See cephgate.Target.
// The approval is taken only once a pod of the right cluster is there: see changeVector.
func (t *Toolbox) Write(ctx context.Context, ticket *cephgate.Ticket, limits cephcmd.Limits) (cephcmd.Output, error) {
	if err := changeUsable(t.changes, ticket); err != nil {
		return cephcmd.Output{}, err
	}
	p, err := t.acquire(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			// The command never reached a pod: not connected within the time.
			return cephcmd.Output{}, transport(err)
		}
		return cephcmd.Output{}, err
	}
	if !p.verified.Load() {
		// A change goes only to a pod that answered with the fsid of the connection.
		if err := t.confirm(ctx, p); err != nil {
			return cephcmd.Output{}, err
		}
	}
	remote, err := t.changeCommand(ticket)
	if err != nil {
		return cephcmd.Output{}, err
	}
	// A change is never sent twice: its result is read from the cluster instead.
	return t.exec(ctx, p, remote, limits)
}

func (t *Toolbox) send(ctx context.Context, remote []string, limits cephcmd.Limits) (cephcmd.Output, error) {
	for attempt := 0; ; attempt++ {
		p, err := t.acquire(ctx)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				// The command never reached a pod: not connected within the time.
				return cephcmd.Output{}, transport(err)
			}
			return cephcmd.Output{}, err
		}
		out, err := t.exec(ctx, p, remote, limits)
		// A read that did not come back, or a pod that went away under it, is asked for once more, from the pod that is
		// there now.
		if attempt == 0 && ctx.Err() == nil && (errors.Is(err, errNoResult) || isPodLost(err) || isNotToolbox(err)) {
			continue
		}
		if err == nil && out.ExitCode == 0 && !p.verified.Load() {
			// A failure says nothing of the cluster; an answer is given only from a pod of the right cluster.
			if err := t.confirm(ctx, p); err != nil {
				return cephcmd.Output{}, err
			}
		}
		return out, err
	}
}

// confirm checks the fsid of a pod that could not be checked when it was found.
func (t *Toolbox) confirm(ctx context.Context, p *toolboxPod) error {
	verified, err := t.verify(ctx, p)
	switch {
	case err != nil:
		if isNotToolbox(err) && t.lost(p, err) {
			return t.fail(err)
		}
		return transport(err)
	case !verified:
		return transport(errors.New("ceph answered, and `status` in the same pod did not, so its fsid is not known"))
	}
	p.verified.Store(true)
	return nil
}

func isPodLost(err error) bool {
	var te *ToolboxError
	return errors.As(err, &te) && te.Class == ClassPodLost
}

func isNotToolbox(err error) bool {
	var te *ToolboxError
	return errors.As(err, &te) && te.Class == ClassNotToolbox
}

// notToolbox says that pod has the labels of the toolbox and cannot be one, and why, in fixed words.
func (t *Toolbox) notToolbox(pod, why string) *ToolboxError {
	return &ToolboxError{Class: ClassNotToolbox, Title: "Not a toolbox",
		Message: "Namespace " + t.rook.Namespace + " has no pod of " + t.rook.Toolbox() + " that can run ceph for this connection: pod " + pod + " is not a toolbox: " + why + "."}
}

// acquire returns the pod in use, finding and checking one when there is none.
func (t *Toolbox) acquire(ctx context.Context) (*toolboxPod, error) {
	for {
		t.mu.Lock()
		if t.closed {
			t.mu.Unlock()
			return nil, transport(ErrClosed)
		}
		if p := t.target; p != nil {
			t.mu.Unlock()
			return p, nil
		}
		if wait := t.nowFn().Sub(t.retryAt); wait < 0 && t.lastErr != nil {
			err := t.lastErr
			t.mu.Unlock()
			return nil, transport(err)
		}
		if t.dialing != nil {
			done := t.dialing
			t.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-t.life.Done():
				return nil, transport(ErrClosed)
			}
		}
		done := make(chan struct{})
		t.dialing = done
		t.mu.Unlock()

		p, err := t.find(ctx)

		t.mu.Lock()
		t.dialing = nil
		close(done)
		if err != nil {
			t.mu.Unlock()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, t.fail(err)
		}
		if t.closed {
			t.mu.Unlock()
			return nil, transport(ErrClosed)
		}
		t.target = p
		t.lastErr, t.wait, t.retryAt = nil, 0, time.Time{}
		t.info = ToolboxInfo{Pod: p.name, State: "connected", Since: t.nowFn()}
		t.mu.Unlock()
		return p, nil
	}
}

// fail records the failure of an attempt and sets the wait before the next one.
func (t *Toolbox) fail(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch t.wait {
	case 0:
		t.wait = t.backoff.Min
	default:
		t.wait = min(t.wait*2, t.backoff.Max)
	}
	t.retryAt, t.lastErr = t.nowFn().Add(t.wait), err
	info := ToolboxInfo{Pod: t.info.Pod, State: "failed", Since: t.nowFn()}
	var mismatch *ClusterMismatchError
	if errors.As(err, &mismatch) {
		info.Pod, info.Mismatch = mismatch.Node, mismatch
	}
	errors.As(err, &info.Failure)
	t.info = info
	return transport(err)
}

// lost drops the pod p after a failure that err says, unless it is not the pod in use (another replaced it already, or
// it is being checked). It says whether p was in use.
func (t *Toolbox) lost(p *toolboxPod, err error) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.target != p {
		return false
	}
	t.target = nil
	info := ToolboxInfo{Pod: p.name, State: "lost", Since: t.nowFn()}
	errors.As(err, &info.Failure)
	t.info = info
	return true
}

// find reads the kubeconfig again, lists the pods of the toolbox, and takes the first one, by name, that is ready and
// whose ceph answers for the cluster of the connection: a pod with the labels of the toolbox that is none is passed
// over.
func (t *Toolbox) find(ctx context.Context) (*toolboxPod, error) {
	api, err := loadKube(&t.rook)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	old := t.api
	t.api = api
	t.mu.Unlock()
	if old != nil {
		old.close()
	}
	list, err := api.pods(ctx, t.rook.Namespace, t.rook.Selector)
	if err != nil {
		return nil, kubeFailure(&t.rook, api.server, "list the pods in namespace "+t.rook.Namespace, err)
	}
	var matched []*corev1.Pod
	for i := range list.Items {
		pod := &list.Items[i]
		if t.rook.Selector == "" && !ownedByDeployment(pod, t.rook.Deployment) {
			continue
		}
		matched = append(matched, pod)
	}
	if len(matched) == 0 {
		return nil, &ToolboxError{Class: ClassNoToolbox, Title: "No toolbox",
			Message: "Namespace " + t.rook.Namespace + " in the " + where(&t.rook) + " has no pod of " + t.rook.Toolbox() + ". Deploy the toolbox (README: Rook), or correct run.rook of the cluster."}
	}
	slices.SortFunc(matched, func(a, b *corev1.Pod) int { return strings.Compare(a.Name, b.Name) })
	var why string
	// none is the first ready pod that turned out to be no toolbox: what is said when no pod is left.
	var none error
	for _, pod := range matched {
		container, problem := toolboxContainer(pod, t.rook.Container)
		if problem != "" {
			if why == "" {
				why = problem
			}
			continue
		}
		state := podProblem(pod, container)
		if state != "" {
			if why == "" {
				why = "pod " + pod.Name + " " + state
			}
			continue
		}
		p := &toolboxPod{api: api, name: pod.Name, uid: pod.UID, container: container, containerID: containerID(pod, container)}
		verified, err := t.verify(ctx, p)
		if isNotToolbox(err) {
			// A pod with the labels of the toolbox that cannot be one: the next ready pod may be.
			if none == nil {
				none = err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		p.verified.Store(verified)
		return p, nil
	}
	if none != nil {
		return nil, none
	}
	return nil, &ToolboxError{Class: ClassNotReady, Title: "Toolbox not ready",
		Message: "No pod of " + t.rook.Toolbox() + " in namespace " + t.rook.Namespace + " can run ceph now: " + why + "."}
}

// ownedByDeployment says whether the pod belongs to the deployment: its replica set is the deployment's name and the
// hash of the pod's template. Reading the deployment would need another right.
func ownedByDeployment(pod *corev1.Pod, deployment string) bool {
	hash := pod.Labels["pod-template-hash"]
	if hash == "" {
		return false
	}
	for _, ref := range pod.OwnerReferences {
		if ref.Kind == "ReplicaSet" && ref.Controller != nil && *ref.Controller && ref.Name == deployment+"-"+hash {
			return true
		}
	}
	return false
}

// toolboxContainer is the container that runs ceph: the one the section names, else the default container of the pod
// (kubectl's annotation), else its first.
func toolboxContainer(pod *corev1.Pod, name string) (string, string) {
	if name == "" {
		name = pod.Annotations["kubectl.kubernetes.io/default-container"]
	}
	if name == "" && len(pod.Spec.Containers) > 0 {
		return pod.Spec.Containers[0].Name, ""
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == name {
			return name, ""
		}
	}
	return "", "pod " + pod.Name + " has no container " + name
}

// podProblem says why a pod cannot run a command now, or nothing.
func podProblem(pod *corev1.Pod, container string) string {
	if pod.DeletionTimestamp != nil {
		return "is being deleted"
	}
	if pod.Status.Phase != corev1.PodRunning {
		reason := string(pod.Status.Phase)
		if s := containerStatus(pod, container); s != nil && s.State.Waiting != nil && isReason(s.State.Waiting.Reason) {
			reason += ", " + s.State.Waiting.Reason
		}
		return "is " + reason
	}
	s := containerStatus(pod, container)
	if s == nil || s.State.Running == nil {
		reason := "not running"
		if s != nil && s.State.Waiting != nil && isReason(s.State.Waiting.Reason) {
			reason = s.State.Waiting.Reason
		}
		return "has its container " + container + " " + reason
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			if c.Status == corev1.ConditionTrue {
				return ""
			}
			break
		}
	}
	return "is not ready"
}

// isReason says whether a reason of a waiting container is one word, as Kubernetes writes them (ImagePullBackOff,
// CrashLoopBackOff): only such a word is shown, never a free text of the cluster.
func isReason(s string) bool {
	if s == "" || len(s) > 64 || s[0] < 'A' || s[0] > 'Z' {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func containerStatus(pod *corev1.Pod, container string) *corev1.ContainerStatus {
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == container {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func containerID(pod *corev1.Pod, container string) string {
	if s := containerStatus(pod, container); s != nil {
		return s.ContainerID
	}
	return ""
}

// verify reads `status` in the pod: whether the pod can run ceph at all, and whether it reaches the cluster of the
// connection, so that the answers of a pod of another cluster are never used. A pod that cannot be a toolbox (the
// command does not start in it, it has no sh or no ceph, its ceph refuses the cephx user or has no key, it reaches
// another cluster) is a ClassNotToolbox error. It says false when ceph in the pod answered without the fsid for a reason
// that is not the pod's (the monitors have no quorum): the commands of the caller then give that answer in their own
// words, and the first one that succeeds waits for the check.
func (t *Toolbox) verify(ctx context.Context, p *toolboxPod) (bool, error) {
	t.mu.Lock()
	want := t.fsid
	t.mu.Unlock()
	status, _, err := cephcmd.Run(ctx, onPod{t: t, pod: p}, 0, cephcmd.Status())
	var cmd *cephcmd.Error
	errors.As(err, &cmd)
	switch {
	case err == nil && want != "" && status.FSID != want:
		e := t.notToolbox(p.name, "it reaches the cluster "+status.FSID+", not "+want)
		e.Mismatch = &ClusterMismatchError{Node: p.name, Expected: want, Actual: status.FSID}
		return false, e
	case err == nil:
		return true, nil
	case isNotToolbox(err):
		var te *ToolboxError
		errors.As(err, &te)
		return false, te
	case cmd != nil && (cmd.ExitCode == 126 || cmd.ExitCode == 127):
		return false, t.notToolbox(p.name, "it has no sh or no ceph (exit "+strconv.Itoa(cmd.ExitCode)+")")
	case cmd != nil && cmd.Kind == cephcmd.KindDenied:
		user := "client.admin"
		if t.user != "" {
			user = "client." + t.user
		}
		return false, t.notToolbox(p.name, "its ceph refused the cephx user "+user+" or found no keyring. Rook's own toolbox holds the key of client.admin only; for another user, run the toolbox of the README that mounts the key of its CephClient (README: Rook, least rights)")
	case cmd != nil && cmd.Kind != cephcmd.KindTransport && cmd.Kind != cephcmd.KindCanceled && !cmd.TimeLimit:
		// Without an fsid to compare there is nothing to confirm later.
		return want == "", nil
	}
	var te *ToolboxError
	if errors.As(err, &te) {
		return false, te
	}
	return false, err
}

// onPod runs commands in one pod, for the check of a new pod.
type onPod struct {
	t   *Toolbox
	pod *toolboxPod
}

func (o onPod) Close() error { return nil }

func (o onPod) Run(ctx context.Context, v cephcmd.Vector, limits cephcmd.Limits) (cephcmd.Output, error) {
	argv := v.Words()
	remote, err := o.t.command(argv)
	if err != nil {
		return cephcmd.Output{}, err
	}
	return o.t.exec(ctx, o.pod, remote, limits)
}

// exec runs the remote command in the pod and reads what it printed. Cancelling ctx, the timeout and the limit send ^C
// on the terminal of the exec, and the stream is closed when the command has ended in the pod or after the grace.
func (t *Toolbox) exec(ctx context.Context, p *toolboxPod, remote []string, limits cephcmd.Limits) (cephcmd.Output, error) {
	if limits.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limits.Timeout)
		defer cancel()
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		select {
		case <-t.life.Done():
			stop(ErrClosed)
		case <-ctx.Done():
		}
	}()
	select {
	case t.sessions <- struct{}{}:
		defer func() { <-t.sessions }()
	case <-ctx.Done():
		return cephcmd.Output{}, t.ended(ctx, p, context.Cause(ctx))
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return cephcmd.Output{}, err
	}
	out := newSink(hex.EncodeToString(nonce[:]), limits.MaxBytes, limits.MaxStderrBytes)
	out.onLimit = func() { stop(errTooLarge) }
	stdin, input := io.Pipe()
	defer func() { _ = input.Close() }()
	argv := append([]string{"sh", "-c", toolboxScript, "omniview-ceph", hex.EncodeToString(nonce[:]), nodeLimit(limits.Timeout)}, remote...)
	executor, err := p.api.executor(t.rook.Namespace, p.name, p.container, argv, &t.spdy)
	if err != nil {
		return cephcmd.Output{}, transport(&ToolboxError{Class: ClassKubeconfig, Title: "Context not usable", Message: "The exec client of the " + where(&t.rook) + " cannot be built."})
	}
	// The stream does not follow ctx: a command that is cancelled is interrupted first, and the stream is closed when
	// the command has ended in the pod or after the grace.
	sctx, closeStream := context.WithCancel(context.WithoutCancel(ctx))
	defer closeStream()
	done := make(chan error, 1)
	go func() {
		done <- executor.StreamWithContext(sctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: out, Tty: true})
	}()
	var serr error
	select {
	case serr = <-done:
	case <-ctx.Done():
		// ^C on the terminal is the interrupt: the shell of the script gets SIGINT, and ends the command and its group.
		go func() { _, _ = input.Write([]byte{3}) }()
		select {
		case err := <-done:
			// The end of an interrupted command is no answer, whatever the stream says.
			_ = err
		case <-time.After(interruptGrace):
		}
		closeStream()
		return cephcmd.Output{}, t.ended(ctx, p, context.Cause(ctx))
	}
	code := 0
	if serr != nil {
		var exit utilexec.ExitError
		if !errors.As(serr, &exit) {
			return cephcmd.Output{}, t.ended(ctx, p, serr)
		}
		code = exit.ExitStatus()
	}
	if ctx.Err() != nil {
		// The command ended while it was being ended, with the status of its interrupt: that is not an answer.
		return cephcmd.Output{}, t.ended(ctx, p, context.Cause(ctx))
	}
	if out.exceeded() {
		return cephcmd.Output{}, cephcmd.ErrOutputTooLarge
	}
	stdout, stderr, status, ok := out.result()
	if !ok {
		if code == 0 || code > 128 {
			// The stream ended without the marker: the pod or its container went away, or the last output was lost.
			if perr := t.podGone(ctx, p); perr != nil {
				t.lost(p, perr)
				return cephcmd.Output{}, transport(perr)
			}
			return cephcmd.Output{}, transport(errNoResult)
		}
		// The script did not start: no sh, no mktemp, or the exec of the runtime failed (126, 127).
		return cephcmd.Output{Stderr: stderr, ExitCode: code}, nil
	}
	return cephcmd.Output{Stdout: stdout, Stderr: stderr, ExitCode: status}, nil
}

// podGone says why the pod p cannot answer any more: deleted, replaced, its container restarted or not ready, or the
// API server is gone. It returns nil when the pod and the API server are as they were.
func (t *Toolbox) podGone(ctx context.Context, p *toolboxPod) error {
	pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), aliveWait)
	defer cancel()
	pod, err := p.api.pod(pctx, t.rook.Namespace, p.name)
	lost := func(what string) error {
		return &ToolboxError{Class: ClassPodLost, Title: "Toolbox pod gone",
			Message: "The toolbox pod " + p.name + " " + what + " while ceph ran in it. The next command uses the pod of " + t.rook.Toolbox() + " that is ready then."}
	}
	switch {
	case statusCode(err) == http.StatusNotFound:
		return lost("was deleted")
	case err != nil:
		return kubeFailure(&t.rook, p.api.server, "read pod "+p.name, err)
	case pod.UID != p.uid:
		return lost("was replaced")
	case containerID(pod, p.container) != p.containerID:
		return lost("restarted its container " + p.container)
	}
	if problem := podProblem(pod, p.container); problem != "" {
		return lost(problem)
	}
	return nil
}

// ended maps the end of a stream that did not finish to the error a Runner returns.
func (t *Toolbox) ended(ctx context.Context, p *toolboxPod, err error) error {
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, errTooLarge) || errors.Is(err, errTooLarge):
		return cephcmd.ErrOutputTooLarge
	case cause != nil && errors.Is(cause, ErrClosed):
		return transport(ErrClosed)
	case errors.Is(ctx.Err(), context.Canceled):
		return ctx.Err()
	}
	doing := "run commands in pod " + p.name + " (create on pods/exec)"
	if code := statusCode(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
		return t.refused(p, kubeFailure(&t.rook, p.api.server, doing, err))
	}
	// The stream broke, or the time ran out: the pod and the API server say which.
	if perr := t.podGone(ctx, p); perr != nil {
		t.lost(p, perr)
		return transport(perr)
	}
	if ctx.Err() != nil {
		// The pod and the API server answer: the command was too slow there.
		return ctx.Err()
	}
	failure := kubeFailure(&t.rook, p.api.server, doing, err)
	switch failure.Class {
	case ClassForbidden, ClassLogin:
		return t.refused(p, failure)
	case ClassUnreachable:
		// The API server answered the read of the pod just now: the exec ended inside the pod, with a failure that is
		// no exit status of the command (the runtime could not start it).
		failure = t.notToolbox(p.name, "the command did not start in it, although the API server answers (an image without sh?)")
		t.lost(p, failure)
	}
	return transport(failure)
}

// refused drops the pod p after the API server refused the exec. The refusal is the same for every pod: the next
// attempt waits, as after a failed search. A pod that is being checked leaves that to the search.
func (t *Toolbox) refused(p *toolboxPod, failure *ToolboxError) error {
	if t.lost(p, failure) {
		return t.fail(failure)
	}
	return transport(failure)
}
