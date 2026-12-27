package plugin

import (
	"context"
	"errors"
	"strings"

	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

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
		if spec, ok := cephcmd.Lookup(name); ok {
			lines = append(lines, "ceph "+strings.Join(spec.Prefix, " "))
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
			Message:     "The cephx user of this connection may not run what reads " + e.kind.noun + " records: " + commands + ".",
			Suggestions: []string{"Allow the commands of the plugin's command table for the cephx user of this connection (allow command \"...\"); `allow r` is not enough and allows too much."},
		}
	case cluster.StateUnsupported:
		return &resource.ResourceOperationError{
			Err: cause, Code: "UNSUPPORTED", Title: "Not offered by this cluster",
			Message: "This cluster does not offer what reads " + e.kind.noun + " records: " + commands + ". Its release or an unloaded manager module lacks it.",
		}
	default:
		return &resource.ResourceOperationError{
			Err: cause, Code: "UNAVAILABLE", Title: "Not read yet",
			Message: "The " + e.kind.noun + " records have not been read from the cluster yet.",
		}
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
	var transport *TransportUnavailableError
	var unsupported *connections.UnsupportedError
	var mismatch *cluster.FSIDMismatchError
	var release *cluster.ReleaseError
	switch {
	case errors.As(err, &part):
		return part.public(err)
	case errors.As(err, &transport):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "No transport", Message: transport.Error()}
	case errors.As(err, &unsupported):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "Not supported", Message: unsupported.Error()}
	case errors.As(err, &mismatch):
		return &resource.ResourceOperationError{
			Err: err, Code: "CONFLICT", Title: "Another cluster",
			Message:     "The hosts of this connection now reach the cluster " + mismatch.Actual + ", not " + mismatch.Expected + ".",
			Suggestions: []string{"Check the hosts of the connection. If the cluster was rebuilt, restart the plugin so that the connection learns the new fsid."},
		}
	case errors.As(err, &release):
		return &resource.ResourceOperationError{Err: err, Code: "UNSUPPORTED", Title: "Release too old", Message: "This cluster runs Ceph " + release.Release.String() + ". The plugin supports " + cephcmd.OldestSupported.String() + " and later."}
	case errors.Is(err, errSessionClosed):
		return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Disconnected", Message: "The connection was closed."}
	case errors.Is(err, context.DeadlineExceeded):
		return &resource.ResourceOperationError{Err: err, Code: "TIMEOUT", Title: "Timed out", Message: "The operation timed out."}
	case errors.Is(err, context.Canceled):
		return err
	}
	switch cephcmd.KindOf(err) {
	case cephcmd.KindDenied:
		return &resource.ResourceOperationError{Err: err, Code: "FORBIDDEN", Title: "Not permitted", Message: "The cluster refused the credentials of this connection."}
	case cephcmd.KindUnavailable:
		return &resource.ResourceOperationError{Err: err, Code: "UNAVAILABLE", Title: "Cluster unavailable", Message: "The cluster has no quorum or did not answer in time."}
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
