package plugin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/omniviewdev/systems-broker/pkg/bootstrap"
	"github.com/omniviewdev/systems-broker/pkg/client"
	"github.com/omniviewdev/systems-broker/pkg/nodebroker"

	"github.com/mononendev/omniview-plugin-ceph/pkg/shelves"
)

// hostBrokers is what the session needs of the brokers of its hosts: nodebroker.Brokers, behind a seam that a test
// replaces with a host whose upload is slow, fails or is kept.
type hostBrokers interface {
	// Acquire starts the broker of host when none runs and shares it. ctx bounds the wait.
	Acquire(ctx context.Context, host string) (hostLease, error)
	Status(host string) nodebroker.Status
	// Retry lets the broker of host start again at once after a failed start.
	Retry(host string)
	// CheckKept asks host what it holds of the broker. It runs one fixed check of the library on the host's shared
	// SSH connection and changes nothing there.
	CheckKept(ctx context.Context, host string) (nodebroker.Kept, error)
	// RemoveKept removes what host keeps of the broker, after the library's own checks of its owner and marker.
	RemoveKept(ctx context.Context, host string, scope nodebroker.RemoveScope) (nodebroker.Kept, error)
	Close()
}

// hostLease is a share of the running broker of a host.
type hostLease interface {
	DriveTopology(ctx context.Context) (*client.DriveTopology, error)
	Release()
}

// liveBrokers are the brokers of a connection that reaches its hosts over SSH.
type liveBrokers struct{ *nodebroker.Brokers }

func (l liveBrokers) Acquire(ctx context.Context, host string) (hostLease, error) {
	lease, err := l.Brokers.Acquire(ctx, host)
	if err != nil {
		return nil, err
	}
	return liveLease{lease}, nil
}

type liveLease struct{ *nodebroker.Lease }

func (l liveLease) DriveTopology(ctx context.Context) (*client.DriveTopology, error) {
	return l.Client().DriveTopology(ctx)
}

// The words of the broker kept on a node and of its upload. They are the same in the Proxmox VE plugin, to the letter.
const (
	wordsKept        = "Broker kept on the node"
	wordsNotKept     = "Not kept on the node"
	wordsOtherKept   = "Another version of the broker is on the node"
	wordsKeptUnknown = "The node did not say whether the broker is kept on it"
	wordsRemove      = "Remove from the node"
)

// megabytes words a size as the upload does: decimal megabytes with one digit.
func megabytes(n int64) string { return fmt.Sprintf("%.1f", float64(n)/1e6) }

// keptWords is what a node holds of the broker, in words, and whether a person may remove it: from the check of the
// node, or from what the last start there did, whichever Kept holds.
func keptWords(k nodebroker.Kept) (text string, removable bool) {
	switch k.State {
	case nodebroker.KeptKept:
		return fmt.Sprintf("%s: %s, %s MB", wordsKept, k.Version, megabytes(k.Size)), true
	case nodebroker.KeptForeignVersion:
		return wordsOtherKept, true
	case nodebroker.KeptNone:
		if k.Start.Outcome == bootstrap.KeptNotStored {
			if why := notStoredWhy(k.Start.Reason); why != "" {
				return wordsNotKept + ": " + why, false
			}
		}
		return wordsNotKept, false
	}
	return wordsKeptUnknown, false
}

// notStoredWhy is why the node did not keep the copy, as the node said it.
func notStoredWhy(r bootstrap.KeptReason) string {
	switch r {
	case bootstrap.KeptNoSpace:
		return "the home directory of the SSH account has no space left"
	case bootstrap.KeptNoHome:
		return "the SSH account has no usable home directory"
	case bootstrap.KeptUnsafe:
		return "the directory for it is not private to the SSH account"
	case bootstrap.KeptPlatform:
		return "only Linux nodes keep the broker"
	case bootstrap.KeptWrite:
		return "the SSH account cannot write to its home directory"
	case bootstrap.KeptNoRef:
		return "this computer has no installation reference"
	}
	return ""
}

// uploadOf is a start of the broker of host, from its status, or nil when no start runs.
func uploadOf(st *nodebroker.Status) *shelves.Upload {
	if st.State != nodebroker.Starting {
		return nil
	}
	phase := st.Phase
	if phase == "" {
		phase = nodebroker.PhaseConnecting
	}
	up := &shelves.Upload{Phase: string(phase), Sent: st.BytesSent, Total: st.BytesTotal}
	if phase == nodebroker.PhaseUploading {
		if left := st.Estimate(); left > 0 {
			up.SecondsLeft = int(math.Ceil(left.Seconds()))
		}
	}
	return up
}

// uploadWords says what the start of the broker on host is doing.
func uploadWords(host string, up *shelves.Upload) string {
	switch nodebroker.Phase(up.Phase) {
	case nodebroker.PhaseUploading:
		if up.Total <= 0 {
			return "Uploading the broker"
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Uploading the broker: %s of %s MB", megabytes(up.Sent), megabytes(up.Total))
		if up.SecondsLeft > 0 {
			fmt.Fprintf(&b, ", about %d s left", up.SecondsLeft)
		}
		return b.String()
	case nodebroker.PhaseWaiting:
		return "Waiting for another upload of the broker to end before " + host + " gets it."
	case nodebroker.PhaseVerifying:
		return host + " is unpacking and checking the broker."
	case nodebroker.PhaseStarting:
		return "The broker on " + host + " is starting."
	}
	return "Connecting to " + host + "."
}

// errStopped is why a start ended: a person stopped it.
var errStopped = errors.New("stopped by a person")
