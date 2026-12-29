package sshrunner

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// The toolbox reads pods and runs commands in them, and nothing else: only the core group, and only these two types.
var (
	kubeScheme = func() *runtime.Scheme {
		s := runtime.NewScheme()
		if err := corev1.AddToScheme(s); err != nil {
			panic(err)
		}
		return s
	}()
	kubeCodecs = serializer.NewCodecFactory(kubeScheme)
	kubeParams = runtime.NewParameterCodec(kubeScheme)
)

// ToolboxClass is the kind of a failure of the Kubernetes side of a Rook cluster.
type ToolboxClass string

const (
	// ClassKubeconfig: the kubeconfig cannot be read, is not one, or its context is incomplete.
	ClassKubeconfig ToolboxClass = "kubeconfig"
	// ClassContext: the kubeconfig has no context of that name.
	ClassContext ToolboxClass = "context"
	// ClassLogin: the API server refused the credentials (401), or the login program of the kubeconfig gave none.
	ClassLogin ToolboxClass = "login"
	// ClassCertificate: the API server's certificate is not trusted by the kubeconfig.
	ClassCertificate ToolboxClass = "certificate"
	// ClassForbidden: the user may not list or read the pods, or may not exec into them (403).
	ClassForbidden ToolboxClass = "forbidden"
	// ClassNoToolbox: no pod of the toolbox exists in the namespace, or it has no such container.
	ClassNoToolbox ToolboxClass = "no_toolbox"
	// ClassNotToolbox: the toolbox has ready pods, and none of them can run ceph for the connection: the command does
	// not start in it, it has no ceph, its ceph has no key, or it reaches another cluster.
	ClassNotToolbox ToolboxClass = "not_toolbox"
	// ClassNotReady: the toolbox has pods, and none of them is ready.
	ClassNotReady ToolboxClass = "not_ready"
	// ClassUnreachable: the API server did not answer.
	ClassUnreachable ToolboxClass = "unreachable"
	// ClassPodLost: the pod that ran the command was deleted, replaced or restarted meanwhile.
	ClassPodLost ToolboxClass = "pod_lost"
	// ClassAPI: any other refusal of the API server.
	ClassAPI ToolboxClass = "api"
)

// ToolboxError is a failure of the Kubernetes side, in words for a person: the names it holds are the ones of the
// cluster's entry and of the pods, and the scheme, host and port of the API server, never the output of a command or a
// credential. It wraps no error of client-go: their texts can hold the whole address of the server, with a user, a
// password or a token in it, and the headers of the answer.
type ToolboxError struct {
	Class   ToolboxClass
	Title   string
	Message string
	// Mismatch is set when the pod is no toolbox because it reaches another cluster.
	Mismatch *ClusterMismatchError
}

func (e *ToolboxError) Error() string { return e.Title + ": " + e.Message }

// Unwrap is the other cluster that a pod reached, which is the plugin's own error; nil otherwise.
func (e *ToolboxError) Unwrap() error {
	if e.Mismatch == nil {
		return nil
	}
	return e.Mismatch
}

func init() {
	// client-go reports some failures of its streams through klog, to the standard error of the plugin, where the host
	// logs them. The runner reads each failure from the error it is given; klog says nothing that it does not.
	klog.SetLogger(logr.Discard())
}

// kubeAPI is the API server of one kubeconfig context.
type kubeAPI struct {
	config *rest.Config
	client *rest.RESTClient
	// server is the scheme, host and port of the API server: what a message may name of its address.
	server string
	// insecure: the context does not check the certificate of the server.
	insecure bool
}

// where names the context and the namespace, for messages.
func where(r *connections.Rook) string {
	return "context " + r.Context + " of " + r.Kubeconfig
}

// loadKube reads the kubeconfig of the section, only that file, and builds the client of its context. It contacts
// nothing: a login program of the kubeconfig runs at the first request.
func loadKube(r *connections.Rook) (*kubeAPI, error) {
	fail := func(class ToolboxClass, title, message string, _ error) (*kubeAPI, error) {
		return nil, &ToolboxError{Class: class, Title: title, Message: message}
	}
	path, err := r.KubeconfigFile()
	if err != nil {
		return fail(ClassKubeconfig, "Kubeconfig not found", "The home directory that "+r.Kubeconfig+" names is not known.", err)
	}
	// Only this file: not $KUBECONFIG, not ~/.kube/config, and no in-cluster configuration.
	file, err := clientcmd.LoadFromFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fail(ClassKubeconfig, "Kubeconfig not found", "The kubeconfig "+r.Kubeconfig+" does not exist.", err)
	case errors.Is(err, fs.ErrPermission):
		return fail(ClassKubeconfig, "Kubeconfig not readable", "The kubeconfig "+r.Kubeconfig+" cannot be read by the account that runs Omniview.", err)
	case err != nil:
		return fail(ClassKubeconfig, "Not a kubeconfig", "The file "+r.Kubeconfig+" cannot be read as a kubeconfig.", err)
	}
	if _, ok := file.Contexts[r.Context]; !ok {
		return fail(ClassContext, "No such context", "The kubeconfig "+r.Kubeconfig+" has no context "+r.Context+".", nil)
	}
	config, err := clientcmd.NewNonInteractiveClientConfig(*file, r.Context, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return fail(ClassKubeconfig, "Context not usable", "The "+where(r)+" "+contextProblem(err)+". "+loginCommand(r)+" in a terminal says what it is.", err)
	}
	config.UserAgent = "omniview-ceph"
	config.WarningHandler = rest.NoWarnings{}
	core := rest.CopyConfig(config)
	core.GroupVersion = &corev1.SchemeGroupVersion
	core.APIPath = "/api"
	core.NegotiatedSerializer = kubeCodecs.WithoutConversion()
	client, err := rest.RESTClientFor(core)
	if err != nil {
		// A certificate or key file that the kubeconfig names and that cannot be read.
		return fail(ClassKubeconfig, "Context not usable", "The credentials or certificates that the "+where(r)+" names cannot be used: a certificate or a key is not one, or they do not belong together. "+loginCommand(r)+" in a terminal says what it is.", err)
	}
	return &kubeAPI{config: config, client: client, server: serverName(config.Host), insecure: config.Insecure}, nil
}

// close drops the idle connections of the client. The transports of client-go are shared by every client with the
// same TLS settings; only idle connections go.
func (k *kubeAPI) close() {
	utilnet.CloseIdleConnectionsFor(k.client.Client.Transport)
}

func (k *kubeAPI) pods(ctx context.Context, namespace, selector string) (*corev1.PodList, error) {
	var list corev1.PodList
	err := k.client.Get().Namespace(namespace).Resource("pods").VersionedParams(&metav1.ListOptions{LabelSelector: selector}, kubeParams).Do(ctx).Into(&list)
	return &list, err
}

func (k *kubeAPI) pod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	var pod corev1.Pod
	err := k.client.Get().Namespace(namespace).Resource("pods").Name(name).Do(ctx).Into(&pod)
	return &pod, err
}

// executor runs argv in the container, with a terminal: over a WebSocket, or over SPDY when the API server does not
// offer WebSockets for exec or refuses them. argv is passed as the command of the exec request, word by word; the pod
// runs it without a shell in between.
//
// spdy is the choice of the connection: set once an exec over WebSocket was refused or not understood, so that the
// later ones, also with a new client, go over SPDY at once and the audit log of the cluster holds one refusal only.
func (k *kubeAPI) executor(namespace, pod, container string, argv []string, spdy *atomic.Bool) (remotecommand.Executor, error) {
	u := k.client.Post().Namespace(namespace).Resource("pods").Name(pod).SubResource("exec").VersionedParams(&corev1.PodExecOptions{
		Container: container, Command: argv, Stdin: true, Stdout: true, TTY: true,
	}, kubeParams).URL()
	overSPDY, err := remotecommand.NewSPDYExecutor(k.config, http.MethodPost, u)
	if err != nil || spdy.Load() {
		return overSPDY, err
	}
	ws, err := remotecommand.NewWebSocketExecutor(k.config, http.MethodGet, u.String())
	if err != nil {
		return nil, err
	}
	return remotecommand.NewFallbackExecutor(ws, overSPDY, func(err error) bool {
		if fallback(err) {
			spdy.Store(true)
			return true
		}
		return false
	})
}

// fallback says whether a failed WebSocket exec is tried again over SPDY: the server does not speak the protocol, or
// refused it. A refusal is tried again too: an API server authorizes an exec over WebSocket (a GET) as `get` on
// pods/exec (and also as `create` from Kubernetes 1.35 on), and one over SPDY (a POST) as `create`, which is the right
// the plugin asks for. Refused credentials and a pod that does not exist are the same over SPDY, and SPDY would lose
// the type of the answer.
func fallback(err error) bool {
	if httpstream.IsHTTPSProxyError(err) {
		return true
	}
	if !httpstream.IsUpgradeFailure(err) {
		return false
	}
	switch statusCode(err) {
	case http.StatusUnauthorized, http.StatusNotFound:
		return false
	}
	return true
}

// statusCode is the HTTP status of an answer of the API server in err, also as the cause of a failed upgrade, or 0.
func statusCode(err error) int32 {
	var upgrade *httpstream.UpgradeFailureError
	if errors.As(err, &upgrade) {
		// It has no Unwrap.
		err = upgrade.Cause
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		return status.Status().Code
	}
	return 0
}

// serverName is the scheme, host and port of the address of an API server, without a user, a password, a path or a
// query: those can hold credentials.
func serverName(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		// An address without a scheme, as client-go accepts it.
		if u, err = url.Parse("https://" + address); err != nil || u.Host == "" {
			return "(address not shown)"
		}
	}
	return u.Scheme + "://" + u.Host
}

// contextProblem says in fixed words what is wrong with a context that client-go refused. No text of client-go is
// quoted: its validation repeats values of the file, such as a proxy-url with a password.
func contextProblem(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fs.ErrPermission):
		return "names a certificate, key or token file that cannot be read"
	case errors.Is(err, clientcmd.ErrEmptyCluster):
		return "names no server"
	}
	return "is not valid: a field of its cluster or its user is missing, repeated or malformed (such as the server, the proxy-url, or more than one way to log in)"
}

// shellWord quotes s for a POSIX shell, so that a suggested command can be pasted as it is. A leading `~/` stays
// outside the quotes, where the shell expands it.
func shellWord(s string) string {
	if rest, ok := strings.CutPrefix(s, "~/"); ok {
		return "~/" + shellWord(rest)
	}
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./_-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// loginCommand is the kubectl command that logs in with the context of the section and reads what the plugin reads.
func loginCommand(r *connections.Rook) string {
	return "`kubectl --kubeconfig " + shellWord(r.Kubeconfig) + " --context " + shellWord(r.Context) + " -n " + shellWord(r.Namespace) + " get pods`"
}

// kubeFailure words a failed request of the API server. doing says what was asked, as "list the pods in namespace x".
func kubeFailure(r *connections.Rook, host, doing string, err error) *ToolboxError {
	var existing *ToolboxError
	if errors.As(err, &existing) {
		return existing
	}
	e := &ToolboxError{}
	text := err.Error()
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var verification *tls.CertificateVerificationError
	switch code := statusCode(err); {
	case code == http.StatusUnauthorized || (code == 0 && strings.Contains(text, "unable to upgrade") && strings.Contains(text, "Unauthorized")):
		// The second form is a refusal of an exec over SPDY, which keeps only the text of the status.
		e.Class, e.Title = ClassLogin, "Login refused"
		e.Message = "The API server " + host + " refused the credentials of the " + where(r) + " (401 Unauthorized). Log in again so that the kubeconfig holds valid credentials, for example with " + loginCommand(r) + " in a terminal, then connect again."
	case code == http.StatusForbidden || (code == 0 && strings.Contains(text, "forbidden") && strings.Contains(text, "unable to upgrade")):
		// The second form is a refusal of an exec over SPDY, which keeps only the text of the status.
		e.Class, e.Title = ClassForbidden, "Not permitted in Kubernetes"
		e.Message = "The user of the " + where(r) + " may not " + doing + ". The plugin needs get and list on pods and create on pods/exec in namespace " + r.Namespace + ", and nothing else (README: Rook, least rights)."
	case code != 0:
		e.Class, e.Title = ClassAPI, "Kubernetes API error"
		e.Message = "The API server " + host + " answered HTTP " + strconv.Itoa(int(code)) + " when the plugin tried to " + doing + ". " + loginCommand(r) + " in a terminal shows what it says."
	case strings.Contains(text, "getting credentials:"):
		// The login program (an exec plugin) of the kubeconfig failed; its output is not shown, it can hold anything.
		e.Class, e.Title = ClassLogin, "No login"
		e.Message = "The login program of the " + where(r) + " gave no credentials. Run it in a terminal to log in, for example with " + loginCommand(r) + ", then connect again."
	case errors.As(err, &unknownAuthority), errors.As(err, &hostname), errors.As(err, &invalid), errors.As(err, &verification):
		e.Class, e.Title = ClassCertificate, "Certificate not trusted"
		e.Message = "The API server " + host + " presented a certificate that the " + where(r) + " does not trust (unknown authority, wrong name or expired). The plugin does not connect."
	default:
		e.Class, e.Title = ClassUnreachable, "Kubernetes API not reachable"
		e.Message = "The API server " + host + " of the " + where(r) + " did not answer" + netReason(err) + ". " + loginCommand(r) + " in a terminal says why."
	}
	return e
}

// netReason is the short why of a network failure in fixed words, or nothing.
func netReason(err error) string {
	var dns *net.DNSError
	var u *url.Error
	var record tls.RecordHeaderError
	var alert tls.AlertError
	switch {
	case errors.As(err, &record), errors.As(err, &alert):
		return ": the TLS handshake failed"
	case errors.As(err, &dns):
		return ": its name does not resolve"
	case errors.Is(err, syscall.ECONNREFUSED):
		return ": the connection was refused"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &u) && u.Timeout():
		return " in time"
	case errors.Is(err, syscall.ECONNRESET):
		return ": the connection was reset"
	}
	return ""
}
