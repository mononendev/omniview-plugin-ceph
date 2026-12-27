package plugin

import (
	"context"
	"errors"
	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
	"slices"
	"strings"
	"unicode/utf8"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

// partError says why a kind has no list: the part that gives it records has no data. The state of the part decides the
// words, because denied, unsupported and not read yet are three different things to do something about.
type partError struct {
	kind   *kind
	part   cluster.Part
	status cluster.Status
}

func (e *partError) Error() string { return "no data for part " + string(e.part) }

// commandLines names the commands of a part as the table writes them, which are fixed words and never free text.
func commandLines(names []cephcmd.Name) string {
	var lines []string
	for _, name := range names {
		if _, ok := cephcmd.Lookup(name); ok {
			lines = append(lines, "ceph "+string(name))
		}
	}
	return strings.Join(lines, ", ")
}

// capabilityLines are the cephx capabilities that permit the commands: cephx matches the command prefix, and the daemon
// that serves the command checks its own section (mon or mgr).
func capabilityLines(names []cephcmd.Name) string {
	var lines []string
	for _, name := range names {
		if spec, ok := cephcmd.Lookup(name); ok {
			line := string(spec.Service) + ` 'allow command "` + spec.CapabilityPrefix() + `"'`
			if !slices.Contains(lines, line) {
				lines = append(lines, line)
			}
		}
	}
	return strings.Join(lines, ", ")
}

func (e *partError) public(cause error) *resource.ResourceOperationError {
	commands := commandLines(e.status.Commands)
	switch e.status.State {
	case cluster.StateDenied:
		return &resource.ResourceOperationError{
			Err: cause, Code: "FORBIDDEN", Title: "Not permitted",
			// The capability is in the message too: a host may show only the message.
			Message: "The cephx user of this connection may not run what reads " + e.kind.noun + " records: " + commands +
				". It needs " + capabilityLines(e.status.Commands) + ".",
			Suggestions: []string{"Allow them for the cephx user of this connection: " + capabilityLines(e.status.Commands) + ". The README lists the capabilities of the whole command table; `allow r` would also permit commands that change state (balancer execute) or read secrets (config-key)."},
		}
	case cluster.StateUnsupported:
		return &resource.ResourceOperationError{
			Err: cause, Code: "UNSUPPORTED", Title: "Not offered by this cluster",
			Message: "This cluster does not offer what reads " + e.kind.noun + " records: " + commands + ". Its release or an unloaded manager module lacks it.",
		}
	case cluster.StatePending:
		message := "The " + e.kind.noun + " records are being read from the cluster."
		if why := cluster.CauseWords(e.status.Cause); why != "" {
			message = "The " + e.kind.noun + " records cannot be read now: " + why + "."
		}
		return &resource.ResourceOperationError{Err: cause, Code: "UNAVAILABLE", Title: "Being read", Message: message}
	default:
		message := "The " + e.kind.noun + " records could not be read from the cluster."
		if why := cluster.CauseWords(e.status.Cause); why != "" {
			message = "The " + e.kind.noun + " records could not be read: " + why + "."
		}
		return &resource.ResourceOperationError{Err: cause, Code: "UNAVAILABLE", Title: "Could not be read", Message: message}
	}
}

// unreadError: an answer needs a part that has no data, so it cannot tell whether what was asked for exists.
func unreadError(e *analysis.UnreadError) *resource.ResourceOperationError {
	noun := map[cluster.Part]string{cluster.PartOSDMap: "the OSD map"}[e.Part]
	if noun == "" {
		noun = "the " + string(e.Part) + " part"
	}
	why := cluster.CauseWords(e.Status.Cause)
	switch e.Status.State {
	case cluster.StateDenied:
		return &resource.ResourceOperationError{Err: e, Code: "FORBIDDEN", Title: "Not permitted",
			Message: "The cephx user of this connection may not read " + noun + ", which this answer needs. It needs " + capabilityLines(e.Status.Commands) + "."}
	case cluster.StateUnsupported:
		return &resource.ResourceOperationError{Err: e, Code: "UNSUPPORTED", Title: "Not available",
			Message: "This cluster cannot give " + noun + ", which this answer needs."}
	case cluster.StatePending:
		message := noun + " is being read; this answer needs it."
		if why != "" {
			message = noun + " cannot be read now (" + why + "); this answer needs it."
		}
		return &resource.ResourceOperationError{Err: e, Code: "UNAVAILABLE", Title: "Being read", Message: upperFirst(message)}
	}
	message := noun + " could not be read; this answer needs it."
	if why != "" {
		message = noun + " could not be read (" + why + "); this answer needs it."
	}
	return &resource.ResourceOperationError{Err: e, Code: "UNAVAILABLE", Title: "Could not be read", Message: upperFirst(message)}
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// wrongClusterError: a connection now reaches another cluster. The session reads nothing more and serves no
// data, so that the data of one cluster is never shown as another's.
type wrongClusterError struct {
	expected, actual string
	// pinned: the connection's file names the fsid; otherwise it was learned when the connection first started.
	pinned bool
}

func (e *wrongClusterError) Error() string {
	return "the connection reaches the cluster " + e.actual + ", not " + e.expected
}

func (e *wrongClusterError) public() *resource.ResourceOperationError {
	advice := "Check the hosts of the connection, or the context and namespace of a Rook cluster. If the cluster was rebuilt on purpose, restart the plugin so that the connection learns the new fsid."
	if e.pinned {
		advice = "Check the hosts of the connection, or the context and namespace of a Rook cluster. If the cluster was rebuilt on purpose, change the fsid of the connection in its file, then start it again."
	}
	return &resource.ResourceOperationError{
		Err: e, Code: "CONFLICT", Title: "Another cluster",
		Message:     "This connection now reaches the cluster " + e.actual + ", not " + e.expected + ". The connection reads nothing more and shows no data of either cluster.",
		Suggestions: []string{advice},
	}
}

// classifier maps failures to the public errors of the SDK. The words are fixed: what a cluster says can hold names and
// values that a person never meant to share.
type classifier struct{}

// ClassifyError words err for the host. Only the code and the message cross the wire (Title and Suggestions never do),
// so the advice is folded into the message.
func (c classifier) ClassifyError(err error) error {
	out := c.classify(err)
	var op *resource.ResourceOperationError
	if errors.As(out, &op) && len(op.Suggestions) > 0 {
		folded := *op
		folded.Message = foldAdvice(op.Message, op.Suggestions)
		folded.Suggestions = nil
		return &folded
	}
	return out
}

// maxMessage is what the wire carries of a message (plugin.MaxErrorMessageBytes is 2048).
const maxMessage = 2000

// foldAdvice appends the advice to the message and cuts the whole at a rune boundary: a message that is too long is
// dropped whole by the transport.
func foldAdvice(message string, advice []string) string {
	text := message
	for _, a := range advice {
		text += " " + a
	}
	if len(text) <= maxMessage {
		return text
	}
	cut := maxMessage - 3
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "..."
}

func (classifier) classify(err error) error {
	var operation *resource.ResourceOperationError
	if errors.As(err, &operation) {
		return err
	}
	var part *partError
	var wrong *wrongClusterError
	var refused *analysis.RefusedError
	var unread *analysis.UnreadError
	var ssh *sshaccess.Error
	var notConfigured *connections.NotConfiguredError
	var nodeCluster *sshrunner.ClusterMismatchError
	var keyring *accessError
	var sessions *sshrunner.SessionLimitError
	var noTerminal *sshrunner.NoTerminalError
	var toolbox *sshrunner.ToolboxError
	var mismatch *cluster.FSIDMismatchError
	var release *cluster.ReleaseError
	var command *cephcmd.Error
	switch {
	case errors.As(err, &keyring):
		return keyring.public()
	case errors.As(err, &noTerminal):
		return &resource.ResourceOperationError{Err: err, Code: "FORBIDDEN", Title: "No terminal",
			Message: "Node " + noTerminal.Node + " gave the SSH session no terminal. The plugin needs one: closing it is what ends a command on the node when the connection is lost. Either the account may not have one (the no-pty option on the key in authorized_keys, or PermitTTY no in sshd_config), or the node has none free (/dev/pts is full, or its limit of pseudo terminals is reached)."}
	case errors.As(err, &sessions):
		return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Too many SSH sessions",
			Message: "Node " + sessions.Node + " refused another SSH session on the connection: sshd allows only a few at once (MaxSessions in sshd_config, ten by default) and they are in use, by this plugin's commands that are still ending or by something else on the same connection. It passes on its own; raise MaxSessions if it stays."}
	case errors.As(err, &ssh):
		return sshFailure(ssh)
	case errors.As(err, &toolbox):
		return toolboxFailure(toolbox)
	case errors.As(err, &notConfigured):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "SSH not configured", Message: notConfigured.Error()}
	case errors.As(err, &nodeCluster):
		return (&wrongClusterError{expected: nodeCluster.Expected, actual: nodeCluster.Actual, pinned: true}).public()
	case errors.As(err, &command) && command.Kind != cephcmd.KindCanceled:
		return commandError(err)
	case errors.As(err, &part):
		return part.public(err)
	case errors.As(err, &wrong):
		return wrong.public()
	case errors.As(err, &unread):
		return unreadError(unread)
	case errors.As(err, &refused):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "Not computed for this pool",
			Message: "The cluster was read, but the placement engine cannot compute pool " + refused.Pool + ": " + refused.Reason + "."}
	case errors.As(err, &mismatch):
		return (&wrongClusterError{expected: mismatch.Expected, actual: mismatch.Actual}).public()
	case errors.As(err, &release):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "Release too old", Message: "This cluster runs Ceph " + release.Release.String() + ". The plugin supports " + cephcmd.OldestSupported.String() + " and later."}
	case errors.Is(err, errSessionClosed):
		return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Disconnected", Message: "The connection was closed."}
	case errors.Is(err, context.DeadlineExceeded):
		return &resource.ResourceOperationError{Err: err, Code: "TIMEOUT", Title: "Timed out", Message: "The operation timed out."}
	case errors.Is(err, context.Canceled):
		return err
	}
	return commandError(err)
}

// commandError maps the failure of a ceph command.
func commandError(err error) error {
	switch cephcmd.KindOf(err) {
	case cephcmd.KindDenied:
		return &resource.ResourceOperationError{Err: err, Code: "FORBIDDEN", Title: "Not permitted", Message: "The cluster refused the credentials of this connection."}
	case cephcmd.KindUnavailable:
		// Not wrapped: the cause is a time limit of the command, which a host would take for the end of its own call.
		var ce *cephcmd.Error
		if errors.As(err, &ce) && ce.TimeLimit {
			return &resource.ResourceOperationError{Code: "UNAVAILABLE", Title: "No answer", Message: "The cluster did not answer within the time limit: its monitors may have no quorum, or the link to where ceph runs is too slow to tell."}
		}
		return &resource.ResourceOperationError{Code: "UNAVAILABLE", Title: "No quorum", Message: "The monitors did not answer: Ceph reports that the cluster has no quorum, or that its monitors are not reachable from where ceph runs."}
	case cephcmd.KindTransport:
		return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Connection lost", Message: "The connection to the hosts or the toolbox pod of the cluster failed."}
	case cephcmd.KindUnsupported:
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "Not offered by this cluster", Message: "This cluster does not offer what was asked."}
	case cephcmd.KindNotFound:
		return &resource.ResourceOperationError{Err: err, Code: "NOT_FOUND", Title: "Not found", Message: "The cluster has no such object."}
	}
	return &resource.ResourceOperationError{Err: err, Code: "PROVIDER_ERROR", Title: "Cluster error", Message: "The cluster could not be read."}
}

func notFound(k *kind, id string) error {
	return &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "No " + k.noun + " with ID " + id + " exists in this cluster."}
}

// accessError: ceph ran on the node and could not be used by the SSH account: the cluster refused it, or the program is
// not there. The words say what the account needs, because a user other than root rarely has it. For a Rook cluster
// the node is the toolbox pod, and the account is the cephx user of the container.
type accessError struct {
	cause   error
	node    string
	sshUser string
	cephx   string // the cephx user, without "client."
	missing bool   // ceph is not installed or not on the PATH of the account
	cephadm bool
	rook    *connections.Rook
}

func (e *accessError) Error() string { return e.cause.Error() }
func (e *accessError) Unwrap() error { return e.cause }

func (e *accessError) public() *resource.ResourceOperationError {
	if e.rook != nil {
		return e.toolbox()
	}
	out := &resource.ResourceOperationError{Err: e.cause, Code: "FORBIDDEN", Title: "ceph refused the SSH account"}
	if e.missing {
		out.Code, out.Title = "UNSUPPORTED", "ceph not found on the node"
		out.Message = "Node " + e.node + " has no `ceph` command that the SSH user " + e.sshUser + " can run (it is not installed, or not on the PATH of a non-interactive login)."
		if e.cephadm {
			out.Message = "Node " + e.node + " has no `cephadm` command that the SSH user " + e.sshUser + " can run."
		}
		out.Suggestions = []string{"Install ceph-common (or cephadm) on the node, or make the cluster's `hosts` name a node that has it."}
		return out
	}
	out.Message = "ceph ran on node " + e.node + " as the SSH user " + e.sshUser + " and was refused, or could not read its configuration or keyring."
	if e.sshUser != "root" {
		out.Message += " Only root can read the keyring of client.admin: a user that is not root needs a read-only cephx user of its own, a keyring it can read and a ceph.conf it can read (on Proxmox VE /etc/pve/ceph.conf is root's)."
	}
	out.Suggestions = []string{
		"Create the user with the commands of the plugin's table only (README: An SSH account that is not root; never `allow r`), give " + e.sshUser + " read access to its keyring only, and set `run: {user: <id>}` in the cluster's entry. The plugin never reads or shows a keyring.",
	}
	return out
}

// toolbox words a toolbox pod whose ceph refused its cephx user or that has no ceph.
func (e *accessError) toolbox() *resource.ResourceOperationError {
	user := adminAccount
	if e.cephx != "" {
		user = "client." + e.cephx
	}
	if e.missing {
		return &resource.ResourceOperationError{Err: e.cause, Code: "UNSUPPORTED", Title: "ceph not found in the toolbox",
			Message:     "The toolbox pod " + e.node + " in namespace " + e.rook.Namespace + " has no `sh` or no `ceph` command: the container does not run the Ceph image.",
			Suggestions: []string{"Point run.rook at the toolbox of the cluster (" + e.rook.Toolbox() + " now), or name its container with run.rook.container (README: Rook)."}}
	}
	return &resource.ResourceOperationError{Err: e.cause, Code: "FORBIDDEN", Title: "ceph refused the toolbox's user",
		Message:     "ceph ran in the toolbox pod " + e.node + " as " + user + " and was refused, or could not read its configuration or keyring.",
		Suggestions: []string{"The toolbox of Rook holds the keyring of client.admin only. For a read-only user, create a CephClient with the capabilities of the README and run the plugin's own toolbox that mounts its keyring, then set `run: {user: <name>}` (README: Rook, least rights). The plugin never reads or shows a keyring."}}
}

// startFailure adds to the failure of the first command what a person needs when the account cannot use ceph.
func startFailure(spec connections.Spec, runner cephcmd.Runner, err error) error {
	var command *cephcmd.Error
	if !errors.As(err, &command) {
		return err
	}
	node := ""
	switch r := runner.(type) {
	case *sshrunner.Runner:
		node = r.Info().Node
	case *sshrunner.Toolbox:
		node = r.Info().Pod
	}
	user := ""
	if spec.SSH != nil {
		user = spec.SSH.NodeUser(node)
	}
	switch {
	case command.Kind == cephcmd.KindDenied:
		return &accessError{cause: err, node: node, sshUser: user, cephx: spec.Run.User, cephadm: spec.Run.Mode == connections.RunCephadm, rook: spec.Run.Rook}
	case command.ExitCode == 127 || (spec.Run.Rook != nil && command.ExitCode == 126):
		return &accessError{cause: err, node: node, sshUser: user, cephx: spec.Run.User, missing: true, cephadm: spec.Run.Mode == connections.RunCephadm, rook: spec.Run.Rook}
	}
	return err
}

// toolboxFailure words a failure of the Kubernetes side of a Rook cluster for the host.
func toolboxFailure(failure *sshrunner.ToolboxError) *resource.ResourceOperationError {
	code := "CONNECTION_ERROR"
	switch failure.Class {
	case sshrunner.ClassKubeconfig, sshrunner.ClassContext:
		code = "PROVIDER_ERROR"
	case sshrunner.ClassLogin:
		code = "UNAUTHORIZED"
	case sshrunner.ClassForbidden, sshrunner.ClassCertificate:
		code = "FORBIDDEN"
	case sshrunner.ClassNoToolbox:
		code = "NOT_FOUND"
	case sshrunner.ClassNotReady, sshrunner.ClassPodLost:
		code = "UNAVAILABLE"
	}
	return &resource.ResourceOperationError{Err: failure, Code: code, Title: failure.Title, Message: failure.Message}
}
