package cephgate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// OffVariable is the kill switch: when it is set to anything but the empty string, the gate refuses every write, also
// on a connection whose cluster file says `changes: true`.
const OffVariable = "OMNIVIEW_CEPH_NO_CHANGES"

// Off says whether the kill switch is on.
func Off() bool { return os.Getenv(OffVariable) != "" }

// OSDsPerCommand is how many OSDs one command of an out or an in names: a change of more is sent one command at a time,
// each judged on a read of its own.
const OSDsPerCommand = 1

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
	// still are the checks of the caller of Send, asked again when the vector is taken.
	still func() error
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
	if Off() {
		// The kill switch was set after the gate judged: the ticket is spent, and nothing is sent.
		return nil, errors.Join(ErrNoTicket, cephcmd.ErrNotAllowed)
	}
	if t.still != nil {
		// The caller's checks (the plugin's opt-in) right before the vector leaves: the ticket is spent.
		if err := t.still(); err != nil {
			return nil, errors.Join(refuse(sentence(err.Error())), ErrNoTicket, cephcmd.ErrNotAllowed)
		}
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
	var src *source
	if len(ws) > 0 {
		src = newSource(r, release, firstReads(ws[0])...)
	} else {
		src = newSource(r, release)
	}
	defer src.close()
	_, err := approve(ctx, src, release, ws, nil, nil)
	return err
}

// approve reads the cluster and judges each of ws on it: the view it judged, or a *Refusal. seq is the earlier part of
// an out or an in sent one OSD at a time, nil for the first OSD and for every other write. still are the checks of the
// caller that must pass before each command, as the kill switch does.
func approve(ctx context.Context, src *source, release cephcmd.Release, ws []Write, seq *sequence, still []func(context.Context) error) (*view, error) {
	if Off() {
		return nil, refuse("Changes are turned off on this computer (" + OffVariable + " is set).")
	}
	for _, check := range still {
		if err := check(ctx); err != nil {
			return nil, refuse(sentence(err.Error()))
		}
	}
	if len(ws) == 0 {
		return nil, refuse("This is not a change the plugin makes.")
	}
	for _, w := range ws {
		if _, ok := cephcmd.LookupChange(w.Name()); !ok || !w.valid() || readKind(w) != readKind(ws[0]) {
			return nil, refuse("This is not a change the plugin makes.")
		}
	}
	v, err := read(ctx, src, release, ws[0])
	if err != nil {
		return nil, refuse(sentence(err.Error()) + ", so it was not made.")
	}
	if seq != nil {
		// Since the first OSD, only this change's own OSDs may have changed in the OSD map: anything else is a change by
		// somebody else, and the rest is not sent.
		if mapFacts(v.dump, v.upmaps, seq.sent) != mapFacts(seq.first.dump, seq.first.upmaps, seq.sent) {
			return nil, refuse(fmt.Sprintf("The OSD map changed after %s went %s, besides this change (epoch %d, now %d): somebody else changed the cluster at the same moment.",
				osdNames(seq.sent), ws[0].verbWord(), seq.first.epoch, v.epoch))
		}
		v.own = seq.sent
		v.wasUnfinished = seq.first.unfinished()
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
//
// An out or an in of several OSDs is sent one OSD at a time, each with a read, a judgement and a ticket of its own.
// The OSDs this change already sent do not count as data that somebody else moves; any other change of the OSD map
// since the first OSD stops the rest. When the first OSD went and a later one did not, the error is a *Stopped.
//
// still are checks of the caller, run before each command as the kill switch is (the plugin reads its opt-in there):
// an error refuses that command and the rest, with its text as the reason.
func Send(ctx context.Context, t Target, release cephcmd.Release, w Write, still ...func(context.Context) error) (cephcmd.Output, error) {
	if w.verb != VerbOut && w.verb != VerbIn {
		return sendOne(ctx, t, release, w, w, nil, still)
	}
	if len(w.ids) <= OSDsPerCommand {
		out, err := sendOne(ctx, t, release, w, w, nil, still)
		if err != nil && !notSent(err) {
			return out, &Stopped{Unknown: slices.Clone(w.ids), Err: err}
		}
		return out, err
	}
	var said cephcmd.Output
	seq := &sequence{}
	for i, id := range w.ids {
		one, err := idsWrite(w.verb, []int32{id})
		if err != nil {
			return said, refuse("This is not a change the plugin makes.")
		}
		// The first OSD is sent on a judgement of the whole change, so that nothing goes when the whole would be refused.
		judged := one
		if i == 0 {
			judged = w
		}
		out, err := sendOne(ctx, t, release, judged, one, seq, still)
		said.Stdout = append(said.Stdout, out.Stdout...)
		said.Stderr = append(said.Stderr, out.Stderr...)
		said.ExitCode = out.ExitCode
		switch {
		case err != nil && i == 0 && notSent(err):
			return said, err
		case err != nil && notSent(err):
			return said, &Stopped{Sent: slices.Clone(w.ids[:i]), Rest: slices.Clone(w.ids[i:]), Err: err}
		case err != nil:
			return said, &Stopped{Sent: slices.Clone(w.ids[:i]), Unknown: []int32{id}, Rest: slices.Clone(w.ids[i+1:]), Err: err}
		}
		seq.sent = append(seq.sent, id)
	}
	return said, nil
}

// sequence is the part of an out or an in that was sent one OSD at a time so far.
type sequence struct {
	// first is the view the first OSD was judged on; sent are the OSDs sent since.
	first *view
	sent  []int32
}

// Stopped is the error of an out or an in of several OSDs that stopped after its first OSD: Sent went to the cluster
// and Ceph answered; Unknown was sent and its answer was lost, so it may have been made; Rest was not sent. Err is why:
// a *Refusal of the gate, a runner that refused the ticket or Ceph's refusal for the first of Rest, or the failure of
// the command of Unknown.
type Stopped struct {
	Sent, Unknown, Rest []int32
	Err                 error
}

func (s *Stopped) Error() string {
	var parts []string
	if len(s.Sent) > 0 {
		parts = append(parts, "sent for "+osdNames(s.Sent))
	}
	if len(s.Unknown) > 0 {
		parts = append(parts, osdNames(s.Unknown)+" was sent, but its answer was lost")
	}
	if len(s.Rest) > 0 {
		parts = append(parts, "not sent for "+osdNames(s.Rest))
	}
	return strings.Join(parts, "; ") + ": " + s.Err.Error()
}

// notSent says that err proves the command was not made: the gate refused it, the runner refused the ticket before
// anything left this computer, or Ceph answered with a refusal of its own. Any other failure (a lost connection, a
// time limit) may have reached the cluster.
func notSent(err error) bool {
	var no *Refusal
	if errors.As(err, &no) || errors.Is(err, cephcmd.ErrNotAllowed) {
		return true
	}
	var ce *cephcmd.Error
	if !errors.As(err, &ce) {
		return false
	}
	switch ce.Kind {
	case cephcmd.KindTransport, cephcmd.KindUnavailable, cephcmd.KindCanceled, cephcmd.KindTooLarge:
		return false
	}
	return ce.ExitCode != 0 && !ce.TimeLimit
}

// Unwrap is the error of the first OSD that was not sent.
func (s *Stopped) Unwrap() error { return s.Err }

// sendOne makes the single write w when judged is allowed on a read of its own, as part of seq when seq is not nil.
func sendOne(ctx context.Context, t Target, release cephcmd.Release, judged, w Write, seq *sequence, still []func(context.Context) error) (cephcmd.Output, error) {
	start := time.Now()
	until := start.Add(ticketLife)
	// The reads end with the 20 s of the judgement: after them the change is refused as too old anyway, and a read that is
	// asked again must not wait for its whole time limit again.
	rctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	tooOld := func(err error) error {
		if ctx.Err() == nil && rctx.Err() != nil {
			return refuse("Reading the cluster took longer than " + ticketLife.String() + ", so what was read is too old to write on.")
		}
		return err
	}
	var earlier *sequence
	if seq != nil && seq.first != nil {
		earlier = seq
	}
	// The reads of the judgement go in one batch where the runner has them.
	src := newSource(t, release, firstReads(judged)...)
	defer src.close()
	v, err := approve(rctx, src, release, []Write{judged}, earlier, still)
	if err != nil {
		return cephcmd.Output{}, tooOld(err)
	}
	src.close()
	if seq != nil && seq.first == nil {
		seq.first = v
	}
	spec, _ := cephcmd.LookupChange(w.Name())
	argv, err := agree(w)
	if err != nil {
		return cephcmd.Output{}, refuse("The command did not read back as it was written.")
	}
	// The reads right before the write, in a batch of their own that starts now: the window between the second read and the
	// write is not longer than with one read after the other.
	last := newSource(t, release, lastReads(judged)...)
	err = v.unchanged(rctx, last, release)
	last.close()
	if err != nil {
		return cephcmd.Output{}, tooOld(err)
	}
	if time.Now().After(until) {
		// The state that was judged is too old to write on: nothing is sent.
		return cephcmd.Output{}, refuse("Reading the cluster took longer than " + ticketLife.String() + ", so what was read is too old to write on.")
	}
	ticket := &Ticket{argv: argv, until: until, still: func() error {
		for _, check := range still {
			if err := check(ctx); err != nil {
				return err
			}
		}
		return nil
	}}
	return cephcmd.Call(ctx, spec, release, func(ctx context.Context, l cephcmd.Limits) (cephcmd.Output, error) {
		return t.Write(ctx, ticket, l)
	})
}

// sentence is text with a capital first letter, for a reason that begins with a text built elsewhere.
func sentence(text string) string {
	r, size := utf8.DecodeRuneInString(text)
	return string(unicode.ToUpper(r)) + text[size:]
}
