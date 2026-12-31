package plugin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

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

// The words of the broker kept on a node and of its upload. They are the same in the Proxmox VE plugin; the tests that
// name them hold both to the same sentences.
const (
	wordsKept         = "Broker kept on the node"
	wordsNotKept      = "Not kept on the node"
	wordsOtherKept    = "Another version of the broker is on the node"
	wordsKeptUnknown  = "The node did not say whether the broker is kept on it"
	wordsRemove       = "Remove from the node"
	wordsUsedByOthers = "This plugin no longer uses the copy on the node. It stays, because another program or computer uses it."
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
			return wordsNotKept + ": " + notStoredWhy(k.Start.Reason), false
		}
		return wordsNotKept, false
	}
	return wordsKeptUnknown, false
}

// notStoredWhy is the node's own reason that the broker was not kept, in the words of the Proxmox VE plugin.
func notStoredWhy(r bootstrap.KeptReason) string {
	switch r {
	case bootstrap.KeptNoSpace:
		return "the file system of the SSH account's home directory has no space left for it"
	case bootstrap.KeptNoHome:
		return "the SSH account has no usable home directory on the node"
	case bootstrap.KeptUnsafe:
		return "the home directory of the SSH account, or the directory the broker is kept in, is not private to that account"
	case bootstrap.KeptPlatform:
		return "only Linux nodes keep the broker"
	case bootstrap.KeptWrite:
		return "the SSH account cannot write to its home directory on the node"
	case bootstrap.KeptNoRef:
		return "this computer could not make the reference file that the broker is kept under"
	}
	return "the node gave no reason"
}

// The time left of an upload is told only when it is a fair guess: the upload has gone on for minLeftAge, 5 % of it has
// arrived, and the library has an estimate. A first rate of a slow link says little.
const (
	minLeftAge      = 10 * time.Second
	minLeftFraction = 20 // one in 20: 5 %
)

// roundLeft rounds the seconds left: up to whole seconds below 30, to the nearest 10 s above.
func roundLeft(d time.Duration) int {
	s := int(math.Ceil(d.Seconds()))
	if s < 30 {
		return s
	}
	return (s + 5) / 10 * 10
}

// uploadOf is a start of the broker of host, from its status, or nil when no start runs. uploading is how long the
// status has said "uploading" without a break.
func uploadOf(st *nodebroker.Status, uploading time.Duration) *shelves.Upload {
	if st.State != nodebroker.Starting {
		return nil
	}
	phase := st.Phase
	if phase == "" {
		phase = nodebroker.PhaseConnecting
	}
	up := &shelves.Upload{Phase: string(phase), Sent: st.BytesSent, Total: st.BytesTotal}
	if phase == nodebroker.PhaseUploading && uploading >= minLeftAge && st.BytesSent*minLeftFraction >= st.BytesTotal {
		if left := st.Estimate(); left > 0 {
			up.SecondsLeft = roundLeft(left)
		}
	}
	return up
}

// uploadWords says what the start of the broker on a host is doing, in the words of the Proxmox VE plugin.
func uploadWords(up *shelves.Upload) string {
	switch nodebroker.Phase(up.Phase) {
	case nodebroker.PhaseUploading:
		if up.Total <= 0 {
			return "Uploading the broker…"
		}
		out := fmt.Sprintf("Uploading the broker: %s of %s MB", megabytes(min(up.Sent, up.Total)), megabytes(up.Total))
		switch {
		case up.SecondsLeft >= 90:
			out += fmt.Sprintf(", about %d min left", (up.SecondsLeft+30)/60)
		case up.SecondsLeft > 0:
			out += fmt.Sprintf(", about %d s left", up.SecondsLeft)
		}
		return out
	case nodebroker.PhaseWaiting:
		return "Waiting for its turn to upload the broker…"
	case nodebroker.PhaseVerifying:
		return "The node is unpacking and checking the broker…"
	case nodebroker.PhaseStarting:
		return "Starting the broker…"
	}
	return "Connecting to the node…"
}

// errStopped is why a start ended: a person stopped it.
var errStopped = errors.New("stopped by a person")

// errRemoved is why a start ended: a person removes the broker from the node.
var errRemoved = errors.New("removed by a person")
