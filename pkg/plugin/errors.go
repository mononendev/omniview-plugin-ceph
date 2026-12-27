package plugin

import (
	"context"
	"errors"
	"slices"
	"strings"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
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

// wrongClusterError: the hosts of a connection now reach another cluster. The session reads nothing more and serves no
// data, so that the data of one cluster is never shown as another's.
type wrongClusterError struct {
	expected, actual string
	// pinned: the connection's file names the fsid; otherwise it was learned when the connection first started.
	pinned bool
}

func (e *wrongClusterError) Error() string {
	return "the hosts reach the cluster " + e.actual + ", not " + e.expected
}

func (e *wrongClusterError) public() *resource.ResourceOperationError {
	advice := "Check the hosts of the connection. If the cluster was rebuilt on purpose, restart the plugin so that the connection learns the new fsid."
	if e.pinned {
		advice = "Check the hosts of the connection. If the cluster was rebuilt on purpose, change the fsid of the connection in its file, then start it again."
	}
	return &resource.ResourceOperationError{
		Err: e, Code: "CONFLICT", Title: "Another cluster",
		Message:     "The hosts of this connection now reach the cluster " + e.actual + ", not " + e.expected + ". The connection reads nothing more and shows no data of either cluster.",
		Suggestions: []string{advice},
	}
}

// classifier maps failures to the public errors of the SDK. The words are fixed: what a cluster says can hold names and
// values that a person never meant to share.
type classifier struct{}

func (classifier) ClassifyError(err error) error {
	var operation *resource.ResourceOperationError
	if errors.As(err, &operation) {
		return err
	}
	var part *partError
	var wrong *wrongClusterError
	var refused *analysis.RefusedError
	var unread *analysis.UnreadError
	var transport *TransportUnavailableError
	var unsupported *connections.UnsupportedError
	var mismatch *cluster.FSIDMismatchError
	var release *cluster.ReleaseError
	var command *cephcmd.Error
	switch {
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
	case errors.As(err, &transport):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "No transport", Message: transport.Error()}
	case errors.As(err, &unsupported):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "Not supported", Message: unsupported.Error()}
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
		return &resource.ResourceOperationError{Code: "UNAVAILABLE", Title: "No quorum", Message: "The monitors did not answer in time: the cluster has no quorum, or its monitors are not reachable from its hosts."}
	case cephcmd.KindTransport:
		return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Connection lost", Message: "The connection to the hosts of the cluster failed."}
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
