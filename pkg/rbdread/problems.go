package rbdread

import (
	"errors"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// problem is one thing that was not read, with the place and the reason in the plugin's words. What rbd said on its
// standard error is never repeated: it can hold names and values that a person did not mean to share.
type problem struct {
	scope string
	kind  cephcmd.Kind
	text  string
}

func (p problem) String() string { return p.scope + ": " + p.text }

func problemOf(scope string, err error) problem {
	k := cephcmd.KindOf(err)
	var e *cephcmd.Error
	timeLimit := errors.As(err, &e) && e.TimeLimit
	var text string
	switch k {
	case cephcmd.KindDenied:
		// A user that was removed, or whose key changed, is refused the same way as one without the right.
		text = "cephx refused the rbd user (it does not exist, its key changed, or it lacks the read-only rbd profile on the pool)"
	case cephcmd.KindMissing:
		text = "the rbd program is not on the node or in the toolbox"
	case cephcmd.KindUnsupported:
		text = "this release of Ceph does not know the command"
	case cephcmd.KindUnavailable:
		text = "the monitors did not answer"
		if timeLimit {
			text = "the command did not answer within its time limit"
		}
	case cephcmd.KindTransport:
		text = "the connection to the node was lost"
	case cephcmd.KindNotFound:
		text = "it does not exist (any more)"
	case cephcmd.KindTooLarge:
		text = "the answer is larger than the plugin reads"
	case cephcmd.KindMalformed:
		text = "rbd printed output the plugin does not understand"
		if e != nil && e.Path != "" {
			text += " (at " + e.Path + ")"
		}
	case cephcmd.KindCanceled:
		text = "the read was cancelled"
	default:
		text = "rbd failed"
	}
	return problem{scope: scope, kind: k, text: text}
}

// stateOf maps the kind of a failure to the state of a part: the states that a person acts on differently.
func stateOf(k cephcmd.Kind) storage.State {
	switch k {
	case cephcmd.KindDenied:
		return storage.StateDenied
	case cephcmd.KindMissing:
		return storage.StateMissing
	case cephcmd.KindUnsupported:
		return storage.StateUnsupported
	}
	return storage.StateFailed
}

// maxListed is how many problems a reason names; the rest are counted.
const maxListed = 4

// reason joins problems in one sentence, and says how many more there are.
func reason(ps []problem) string {
	var b strings.Builder
	for i, p := range ps {
		if i == maxListed {
			b.WriteString(" … and " + strconv.Itoa(len(ps)-maxListed) + " more.")
			break
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(p.String() + ".")
	}
	return b.String()
}

// partOf says how a read went from its problems. read is how many commands succeeded; when none did and all the
// failures are of one kind, that kind is the state, so that "denied", "missing" and "unsupported" stay apart from a
// partial list.
func partOf(read int, ps []problem, extra string) storage.Part {
	p := storage.Part{State: storage.StateOK}
	switch {
	case read == 0 && len(ps) > 0:
		p.State = stateOf(ps[0].kind)
		for _, q := range ps[1:] {
			if stateOf(q.kind) != p.State {
				p.State = storage.StateFailed
				break
			}
		}
	case len(ps) > 0 || extra != "":
		p.State = storage.StatePartial
	}
	p.Reason = strings.TrimSpace(reason(ps) + " " + extra)
	return p
}
