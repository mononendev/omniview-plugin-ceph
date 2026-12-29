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

// ErrTicketOld is the error of a ticket that ran out: the runner took longer than ticketLife after the gate began to
// read the cluster, for instance to connect after a failover. It wraps ErrNoTicket.
var ErrTicketOld = errors.New("cephgate: the approval of the gate ran out before the write was sent")

// Usable says whether the ticket can still be taken, without taking it: a runner asks it before it connects, and
// takes the vector with Argv only once the connection is there.
func (t *Ticket) Usable() error {
	switch {
	case t == nil || len(t.argv) == 0 || t.used.Load():
		return errors.Join(ErrNoTicket, cephcmd.ErrNotAllowed)
	case time.Now().After(t.until):
		return errors.Join(ErrTicketOld, ErrNoTicket, cephcmd.ErrNotAllowed)
	}
	return nil
}

// Argv returns the vector of the approved write, once, and only within ticketLife: a runner takes it right before it
// sends, after it has connected, so that a slow connection cannot carry an old judgement. The vector is parsed again
// here: a runner gets nothing that does not read back as a write of the gate.
func (t *Ticket) Argv() ([]string, error) {
	if t == nil || len(t.argv) == 0 || !t.used.CompareAndSwap(false, true) {
		return nil, errors.Join(ErrNoTicket, cephcmd.ErrNotAllowed)
	}
	if time.Now().After(t.until) {
		return nil, errors.Join(ErrTicketOld, ErrNoTicket, cephcmd.ErrNotAllowed)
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

// Check says whether the gate would make the writes ws, one after the other, on the cluster of r now: nil, or a
// *Refusal with the same words that Send would give. A dry run shows it, so that a person does not see a change
// offered that the gate then refuses. The cluster is read once for all of them, which must be of one kind (the writes
// of one dry run are), and nothing is sent.
func Check(ctx context.Context, r cephcmd.Runner, release cephcmd.Release, ws ...Write) error {
	_, err := approve(ctx, r, release, ws)
	return err
}

// approve reads the cluster and judges each of ws on it: the view it judged, or a *Refusal.
func approve(ctx context.Context, r cephcmd.Runner, release cephcmd.Release, ws []Write) (*view, error) {
	if Off() {
		return nil, refuse("Changes are turned off on this computer (" + OffVariable + " is set).")
	}
	if len(ws) == 0 {
		return nil, refuse("This is not a change the plugin makes.")
	}
	for _, w := range ws {
		if _, ok := cephcmd.LookupChange(w.Name()); !ok || !w.valid() || readKind(w) != readKind(ws[0]) {
			return nil, refuse("This is not a change the plugin makes.")
		}
	}
	v, err := read(ctx, r, release, ws[0])
	if err != nil {
		return nil, refuse(err.Error() + ", so it was not made.")
	}
	for _, w := range ws {
		if err := judge(v, w); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// readKind is what read reads for w: more for an out, the upmap tables for a removal.
func readKind(w Write) int {
	switch {
	case w.verb == VerbOut:
		return 1
	case w.Table() != "":
		return 2
	}
	return 0
}

// Send makes the write w on the cluster of t, when the state read right now allows it. A refused write returns a
// *Refusal and sends nothing. Otherwise the error is as cephcmd.Exec returns it.
//
// After the judgement the OSD map is read once more, and the write is sent only when what the judgement used of it
// is unchanged: a change by somebody else in the seconds of the full read is seen, and what is left is the time of
// one command. Ceph takes no condition with these commands, so that time cannot be closed.
func Send(ctx context.Context, t Target, release cephcmd.Release, w Write) (cephcmd.Output, error) {
	start := time.Now()
	v, err := approve(ctx, t, release, []Write{w})
	if err != nil {
		return cephcmd.Output{}, err
	}
	spec, _ := cephcmd.LookupChange(w.Name())
	argv, err := agree(w)
	if err != nil {
		return cephcmd.Output{}, refuse("The command did not read back as it was written.")
	}
	if err := v.unchanged(ctx, t, release); err != nil {
		return cephcmd.Output{}, err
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
