package main

// The toolbox of a Rook cluster: SANDBOX_TRANSPORT=rook runs the same checks through the Kubernetes API, in a pod of
// the toolbox, and the end of the command in the pod, checked with ps in the pod.
//
//	SANDBOX_TRANSPORT=rook ROOK_KUBECONFIG=<file> ROOK_CONTEXT=<context> go run ./hack/sandbox
//
// Environment:
//
//	ROOK_KUBECONFIG   the kubeconfig (required); its server must be a loopback IP address
//	ROOK_CONTEXT      its context (required)
//	ROOK_NAMESPACE    the namespace of the toolbox (default rook-ceph)
//	ROOK_DEPLOYMENT   the toolbox deployment (default rook-ceph-tools), or ROOK_SELECTOR, a label selector of its pods
//	SANDBOX_CEPHX     the cephx user in the toolbox, as `run.user` (default: client.admin)
//	ROOK_CTL          a program run with one argument: `block-mgr` makes the managers unreachable from the pod, so
//	                  that a manager command runs until it is ended; `unblock-mgr` undoes it; `delete-pod <name>`
//	                  deletes a pod. Without it, the proofs of the end of a command and of a pod deleted in the middle
//	                  are not run.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

func runRook() error {
	rook := &connections.Rook{
		Kubeconfig: os.Getenv("ROOK_KUBECONFIG"), Context: os.Getenv("ROOK_CONTEXT"), Namespace: env("ROOK_NAMESPACE", "rook-ceph"),
		Selector: os.Getenv("ROOK_SELECTOR"),
	}
	if rook.Selector == "" {
		rook.Deployment = env("ROOK_DEPLOYMENT", "rook-ceph-tools")
	}
	if rook.Kubeconfig == "" || rook.Context == "" {
		return errors.New("ROOK_KUBECONFIG and ROOK_CONTEXT are required")
	}
	k, err := newKube(rook)
	if err != nil {
		return err
	}
	spec := connections.Spec{ID: "sandbox", File: "sandbox", Run: connections.Run{Mode: connections.RunRook, User: strings.TrimPrefix(os.Getenv("SANDBOX_CEPHX"), "client."), Rook: rook}}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	runner, err := sshrunner.NewToolbox(sshrunner.ToolboxOptions{Spec: spec})
	if err != nil {
		return err
	}
	defer func() { _ = runner.Close() }()
	probe, err := cluster.Probe(ctx, runner)
	check("probe: fsid and release", err, probe.FSID, " ", probe.Release)
	if err != nil {
		return nil
	}
	runner.SetFSID(probe.FSID)
	info := runner.Info()
	check("used pod", nilIf(info.State == "connected", "state "+info.State), info.Pod)
	commands(ctx, runner, probe.Release)
	views(ctx, runner, probe.FSID)
	if os.Getenv("ROOK_CTL") == "" {
		check("proofs of the end of a command and of a deleted pod", errors.New("ROOK_CTL is not set; they are not run"))
		return nil
	}
	endInThePod(ctx, k, runner, spec, probe.FSID)
	podDeleted(ctx, k, runner)
	return nil
}

// kube is what the checks read of the Kubernetes cluster, outside the runner: the pods of the toolbox and their
// processes.
type kube struct {
	rook   *connections.Rook
	config *rest.Config
	client *rest.RESTClient
	params runtime.ParameterCodec
}

func newKube(rook *connections.Rook) (*kube, error) {
	path, err := rook.KubeconfigFile()
	if err != nil {
		return nil, err
	}
	file, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, err
	}
	config, err := clientcmd.NewNonInteractiveClientConfig(*file, rook.Context, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(config.Host)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return nil, errors.New("the server of the context must be a loopback IP address: this run is for a local sandbox")
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	core := rest.CopyConfig(config)
	core.GroupVersion, core.APIPath = &corev1.SchemeGroupVersion, "/api"
	core.NegotiatedSerializer = serializer.NewCodecFactory(scheme).WithoutConversion()
	client, err := rest.RESTClientFor(core)
	if err != nil {
		return nil, err
	}
	return &kube{rook: rook, config: config, client: client, params: runtime.NewParameterCodec(scheme)}, nil
}

// pods are the names of the running pods of the toolbox, by the selector or the name prefix of the deployment.
func (k *kube) pods(ctx context.Context) ([]string, error) {
	var list corev1.PodList
	if err := k.client.Get().Namespace(k.rook.Namespace).Resource("pods").VersionedParams(&metav1.ListOptions{LabelSelector: k.rook.Selector}, k.params).Do(ctx).Into(&list); err != nil {
		return nil, err
	}
	var names []string
	for _, p := range list.Items {
		if p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning && (k.rook.Selector != "" || strings.HasPrefix(p.Name, k.rook.Deployment+"-")) {
			names = append(names, p.Name)
		}
	}
	return names, nil
}

// ps runs `ps -eo pid,args` in the pod, the one fixed command of the checks.
func (k *kube) ps(ctx context.Context, pod string) (string, error) {
	u := k.client.Post().Namespace(k.rook.Namespace).Resource("pods").Name(pod).SubResource("exec").VersionedParams(&corev1.PodExecOptions{
		Container: k.rook.Container, Command: []string{"env", "COLUMNS=10000", "ps", "-eo", "pid,args"}, Stdout: true, Stderr: true,
	}, k.params).URL()
	// Over SPDY: the role of the plugin has `create` on pods/exec, which an exec over WebSocket may not be enough for.
	e, err := remotecommand.NewSPDYExecutor(k.config, http.MethodPost, u)
	if err != nil {
		return "", err
	}
	var out, errOut bytes.Buffer
	if err := e.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Stderr: &errOut}); err != nil {
		return "", fmt.Errorf("%w: %s", err, errOut.String())
	}
	return out.String(), nil
}

// inPod counts the ceph commands of the checks, and the scripts that run them, in the pod.
func (k *kube) inPod(ctx context.Context, pod string) (int, error) {
	out, err := k.ps(ctx, pod)
	if err != nil {
		return 0, err
	}
	return len(cephProc.FindAllString(out, -1)), nil
}

func ctl(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, os.Getenv("ROOK_CTL"), args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %v: %w: %s", os.Getenv("ROOK_CTL"), args, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// endInThePod checks that cancel, the time limit, the stop of the runner and the output limit end the command in the
// pod. The commands of the table end in a second, so the proof makes the managers unreachable from the pod: a manager
// command then runs until it is ended. It counts only when the command was seen running in the pod before it was ended,
// and when ps shows nothing of it afterwards.
func endInThePod(ctx context.Context, k *kube, r *sshrunner.Toolbox, spec connections.Spec, fsid string) {
	pod := r.Info().Pod
	base, err := k.inPod(ctx, pod)
	check("ps in the pod: no ceph command before", err, base)
	check("managers unreachable from the pod", ctl(ctx, "block-mgr"))
	defer func() { check("managers reachable again", ctl(context.Background(), "unblock-mgr")) }()
	forever := cephcmd.PGDumpBrief().Argv()
	for _, how := range []string{"cancel", "timeout", "stop"} {
		hr, err := sshrunner.NewToolbox(sshrunner.ToolboxOptions{Spec: spec, FSID: fsid})
		if err != nil {
			check("runner", err)
			continue
		}
		rctx, stop := context.WithCancel(ctx)
		limits := cephcmd.Limits{MaxBytes: 64 << 20, MaxStderrBytes: 4096, Timeout: time.Hour}
		if how == "timeout" {
			limits.Timeout = 6 * time.Second
		}
		done := make(chan error, 1)
		go func() {
			_, err := hr.Run(rctx, forever, limits)
			done <- err
		}()
		saw := false
		for range 100 {
			if n, err := k.inPod(ctx, pod); err == nil && n > base {
				saw = true
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		check("ps: "+how+": command seen running in the pod", nilIf(saw, "never seen in the pod; the proof below is void"))
		time.Sleep(2 * time.Second)
		n, _ := k.inPod(ctx, pod)
		check("ps: "+how+": still running after 2 s", nilIf(n > base || how == "timeout", "it ended on its own: the proof below is void"))
		started := time.Now()
		switch how {
		case "cancel":
			stop()
		case "stop":
			_ = hr.Close()
		}
		err = <-done
		want := map[string]error{"cancel": context.Canceled, "timeout": context.DeadlineExceeded, "stop": sshrunner.ErrClosed}[how]
		check(how+" returns", nilIf(errors.Is(err, want), fmt.Sprint(err)), " after ", time.Since(started).Round(time.Millisecond))
		settleInPod(ctx, k, pod, base, how+" ends the command in the pod")
		stop()
		_ = hr.Close()
	}
	hr, err := sshrunner.NewToolbox(sshrunner.ToolboxOptions{Spec: spec, FSID: fsid})
	if err == nil {
		for range 12 {
			_, _ = hr.Run(ctx, forever, cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 700 * time.Millisecond})
		}
		settleInPod(ctx, k, pod, base, "twelve timed out commands leave nothing")
		_ = hr.Close()
	}
	check("managers reachable again", ctl(ctx, "unblock-mgr"))
	_, err = r.Run(ctx, forever, cephcmd.Limits{MaxBytes: 64, MaxStderrBytes: 4096, Timeout: time.Minute})
	check("output limit returns", nilIf(errors.Is(err, cephcmd.ErrOutputTooLarge), fmt.Sprint(err)))
	settleInPod(ctx, k, pod, base, "output limit ends the command in the pod")
}

// podDeleted deletes the pod while a manager command runs in it: the command is asked again in the pod that the
// deployment starts instead, and the runner uses that one from then on.
func podDeleted(ctx context.Context, k *kube, r *sshrunner.Toolbox) {
	old := r.Info().Pod
	check("managers unreachable from the pod", ctl(ctx, "block-mgr"))
	done := make(chan error, 1)
	var size int
	go func() {
		raw, _, err := cephcmd.Run(ctx, r, 0, cephcmd.PGDumpBrief())
		if err == nil {
			size = len(raw.PGs)
		}
		done <- err
	}()
	saw := false
	for range 100 {
		if n, err := k.inPod(ctx, old); err == nil && n > 0 {
			saw = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	check("pod restart: command seen running in "+old, nilIf(saw, "never seen; the proof below is void"))
	started := time.Now()
	check("pod restart: delete "+old, ctl(ctx, "delete-pod", old))
	check("managers reachable again", ctl(ctx, "unblock-mgr"))
	err := <-done
	if err != nil {
		// The pod that replaces it may not be ready yet when the command is asked again: the run says so, and a later
		// one uses the new pod.
		fmt.Printf("note  the command in flight: %v\n", shorten(err))
		for range 60 {
			time.Sleep(2 * time.Second)
			raw, _, rerr := cephcmd.Run(ctx, r, 0, cephcmd.PGDumpBrief())
			if err = rerr; err == nil {
				size = len(raw.PGs)
				break
			}
		}
	}
	check("pod restart: a later command is answered by the new pod", err, size, " pgs after ", time.Since(started).Round(time.Second))
	info := r.Info()
	check("pod restart: the runner uses the new pod", nilIf(info.Pod != old && info.State == "connected", fmt.Sprintf("%+v", info)), info.Pod)
	pods, err := k.pods(ctx)
	check("pod restart: the old pod is gone", nilIf(err == nil && !slices.Contains(pods, old), fmt.Sprint(pods, err)), pods)
}

// settleInPod waits a few seconds for the count of ceph commands in the pod to return to base.
func settleInPod(ctx context.Context, k *kube, pod string, base int, name string) {
	var n int
	var err error
	for range 40 {
		if n, err = k.inPod(ctx, pod); err != nil || n <= base {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	check("ps: "+name, nilIf(err == nil && n <= base, fmt.Sprintf("%d ceph commands still run in the pod (err %v)", n, err)))
}
