package cephgate

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// OffVariable is the kill switch: when it is set to anything but the empty string, the gate refuses every write, also
// on a connection whose cluster file says `changes: true`.
const OffVariable = "OMNIVIEW_CEPH_NO_CHANGES"

// Off says whether the kill switch is on.
func Off() bool { return os.Getenv(OffVariable) != "" }

// ticketLife is how long after the gate began to read the cluster its approval holds.
const ticketLife = 20 * time.Second

// Target is a runner that also takes writes, as a Ticket only.
type Target interface {
	cephcmd.Runner
	// Write runs the write of the ticket once: it gets the argument vector from Ticket.Argv and never any other.
	Write(ctx context.Context, t *Ticket, limits cephcmd.Limits) (cephcmd.Output, error)
}

// Ticket is the approval of one write. Only Send makes one; its vector can be taken once, within ticketLife.
type Ticket struct {
	argv  []string
	until time.Time
	used  atomic.Bool
}

// ErrNoTicket is the error of a ticket that the gate did not give, that was used, or that ran out. It wraps
// cephcmd.ErrNotAllowed: nothing left the computer.
var ErrNoTicket = errors.New("cephgate: the write has no valid approval of the gate")

// Argv returns the vector of the approved write, once. The vector is parsed again here: a runner gets nothing that
// does not read back as a write of the gate.
func (t *Ticket) Argv() ([]string, error) {
	if t == nil || len(t.argv) == 0 || !t.used.CompareAndSwap(false, true) || time.Now().After(t.until) {
		return nil, errors.Join(ErrNoTicket, cephcmd.ErrNotAllowed)
	}
	if _, err := parse(t.argv); err != nil {
		return nil, errors.Join(ErrNoTicket, cephcmd.ErrNotAllowed)
	}
	return slices.Clone(t.argv), nil
}

// Refusal is a write that the gate did not send, with the reason in plain words.
type Refusal struct {
	Reason string
}

func (r *Refusal) Error() string { return "Not made: " + r.Reason }

func refuse(reason string) *Refusal { return &Refusal{Reason: reason} }

// Send makes the write w on the cluster of t, when the state read right now allows it. A refused write returns a
// *Refusal and sends nothing. Otherwise the error is as cephcmd.Exec returns it.
func Send(ctx context.Context, t Target, release cephcmd.Release, w Write) (cephcmd.Output, error) {
	if Off() {
		return cephcmd.Output{}, refuse("Changes are turned off on this computer (" + OffVariable + " is set).")
	}
	if !w.valid() {
		return cephcmd.Output{}, refuse("This is not a change the plugin makes.")
	}
	spec, ok := cephcmd.LookupChange(w.Name())
	if !ok {
		return cephcmd.Output{}, refuse("This is not a change the plugin makes.")
	}
	start := time.Now()
	v, err := read(ctx, t, release, w)
	if err != nil {
		return cephcmd.Output{}, refuse(err.Error() + ", so it was not made.")
	}
	if err := judge(v, w, time.Now()); err != nil {
		return cephcmd.Output{}, err
	}
	argv, err := agree(w)
	if err != nil {
		return cephcmd.Output{}, refuse("The command did not read back as it was written.")
	}
	until := start.Add(ticketLife)
	if time.Now().After(until) {
		// The state that was judged is too old to write on: nothing is sent.
		return cephcmd.Output{}, refuse("Reading the cluster took longer than " + ticketLife.String() + ", so what was read is too old to write on.")
	}
	ticket := &Ticket{argv: argv, until: until}
	return cephcmd.Call(ctx, spec, release, func(ctx context.Context, l cephcmd.Limits) (cephcmd.Output, error) {
		return t.Write(ctx, ticket, l)
	})
}
