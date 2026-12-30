// Package rbdread reads the RBD images of a cluster for the storage explorer: which pools hold images, their
// namespaces, the names of the images, and for the images that a person looks at their header, snapshots, clones,
// watchers and used bytes. It only reads, with the commands of the rbd tool table (pkg/cephcmd), and it reads as little
// as it can:
//
//   - the names of one pool and namespace come from one `rbd ls`, never `rbd ls -l` (which opens every image);
//   - a header (`rbd info`) is read only for an image that a page shows, in rounds of bounded size and time;
//   - snapshots, clones, watchers and `rbd du` are read only for an image that is opened, and `rbd du` only when the
//     header shows a valid fast-diff (without it du reads every object of the image);
//   - the commands take the pace of the connection (cephcmd.Pace: one at a time, at most cephcmd.PaceRate a minute
//     together with radosgw-admin, an opened image before a list), and every answer is kept for CacheTTL.
//
// A name that the cluster lists but that the plugin does not put in a command is counted and told, never run.
package rbdread

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// The limits of the reader.
const (
	// CacheTTL is how long an answer is kept. After it the next page that needs the answer reads it again.
	CacheTTL = 60 * time.Second
	// FailureTTL is how long a failed command is not run again: a refused or hanging command is not repeated by every
	// page.
	FailureTTL = 10 * time.Second
	// roundCommands and roundWait bound one call of the reader: it starts no new command after that many, or when the
	// next one would have to wait longer. The call says what it did not read, and the next call goes on.
	roundCommands = 20
	roundWait     = 20 * time.Second
	// imageCommands is the most one opened image needs: info, snapshots, clones, watchers and du.
	imageCommands = 6

	// DefaultPage and MaxPage are the images of a page.
	DefaultPage = 50
	MaxPage     = 200
)

// Reader reads the images of one connection. It is safe for concurrent use; its commands run one at a time.
type Reader struct {
	runner  cephcmd.Runner
	release cephcmd.Release

	// pace is the pace of the connection's tool commands, shared with the reader of the object gateway.
	pace *cephcmd.Pace

	// The clock is replaced in tests; cmdTimeout, when positive, ends a command earlier than the table does.
	now        func() time.Time
	cmdTimeout time.Duration

	// life ends in Close: a command that waits or runs then ends with it.
	life   context.Context
	finish context.CancelFunc

	mu    sync.Mutex
	cache map[ckey]*entry
	// gone are the images that a command found deleted, by id and the time it found out.
	gone map[string]time.Time
	// unreadable are the images listed under an unreadable: id, by that id: where their raw name was listed, so that
	// Gone can tell when a later list of the pool no longer names them.
	unreadable map[storage.ImageID]ckey
}

// ckey names a cached command: what it reads and where. A struct key costs no allocation to look up.
type ckey struct {
	cmd             cephcmd.Name
	pool, ns, image string
}

// entry is one cached command: its value or its failure, and when it was read. While it runs, done is open.
type entry struct {
	val  any
	err  error
	at   time.Time
	done chan struct{}
}

// Option changes a Reader; the clock is for tests.
type Option func(*Reader)

// WithClock sets the clock of the caches.
func WithClock(now func() time.Time) Option { return func(rd *Reader) { rd.now = now } }

// New returns the reader of a connection. release is the Ceph release of the cluster, 0 when unknown; pace is the pace
// of the connection's tool commands.
func New(r cephcmd.Runner, release cephcmd.Release, pace *cephcmd.Pace, opts ...Option) *Reader {
	life, finish := context.WithCancel(context.Background())
	rd := &Reader{
		runner: r, release: release, pace: pace, now: time.Now, life: life, finish: finish,
		cache: map[ckey]*entry{}, gone: map[string]time.Time{}, unreadable: map[storage.ImageID]ckey{},
	}
	for _, o := range opts {
		o(rd)
	}
	return rd
}

// Close ends the commands that wait or run, and makes later ones fail as cancelled. It does not close the runner: the
// connection owns it.
func (rd *Reader) Close() error {
	rd.finish()
	return nil
}

// round bounds one call: the commands it may still start and the time after which it starts none.
type round struct {
	deadline time.Time
	left     int
	class    cephcmd.PaceClass
	// stopped is the failure that ended the round early (a cluster that does not answer), nil otherwise; told is set
	// when a caller took it as a failure of its own, which is said once.
	stopped error
	told    bool
	// busy: a command of another caller held the lane until the deadline (not the minute used up).
	busy bool
}

func (rd *Reader) newRound(commands int, class cephcmd.PaceClass) *round {
	return &round{deadline: rd.now().Add(roundWait), left: commands, class: class}
}

// errRoundOver says that the round has no command left to start. It is not a failure of the cluster.
var errRoundOver = errors.New("rbdread: the round of commands is used up")

// take waits for the right to run one command of the round. It returns errRoundOver when the round has no command
// left or the pace of the connection gives none before the round's deadline.
func (rd *Reader) take(ctx context.Context, rn *round) (func(), error) {
	if rn.left <= 0 {
		return nil, errRoundOver
	}
	done, err := rd.pace.Take(ctx, rn.class, rn.deadline)
	if errors.Is(err, cephcmd.ErrPaceDeadline) {
		rn.busy = rn.busy || errors.Is(err, cephcmd.ErrPaceBusy)
		return nil, errRoundOver
	}
	if err != nil {
		return nil, err
	}
	rn.left--
	return done, nil
}

// stale says that a value is served although its time is past: the round had no command left to read it again.
type stale struct{ age time.Duration }

// read runs c once for the key, or serves what an earlier run kept. A value younger than CacheTTL is served as it is;
// an older one is read again when the round can afford it and otherwise served with its age; a failure younger than
// FailureTTL is served again. Callers that ask for the same key at the same time share one run.
func read[T any](ctx context.Context, rd *Reader, rn *round, key ckey, c cephcmd.Command[T]) (T, *stale, error) {
	var zero T
	for {
		rd.mu.Lock()
		e := rd.cache[key]
		switch {
		case e != nil && e.done != nil:
			done := e.done
			rd.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return zero, nil, ctx.Err()
			}
		case e != nil && e.err != nil && rd.now().Sub(e.at) < storage.TTL(ctx, FailureTTL):
			rd.mu.Unlock()
			return zero, nil, e.err
		case e != nil && e.err == nil && rd.now().Sub(e.at) < storage.TTL(ctx, CacheTTL):
			v := e.val.(T)
			rd.mu.Unlock()
			return v, nil, nil
		}
		old := e
		if rn.stopped != nil {
			// The cluster does not answer: serve what is kept rather than ask again.
			if old != nil && old.err == nil {
				v, age := old.val.(T), rd.now().Sub(old.at)
				rd.mu.Unlock()
				return v, &stale{age}, nil
			}
			rd.mu.Unlock()
			return zero, nil, rn.stopped
		}
		mine := &entry{done: make(chan struct{})}
		rd.cache[key] = mine
		rd.mu.Unlock()

		v, err := run(ctx, rd, rn, c)

		rd.mu.Lock()
		close(mine.done)
		mine.done = nil
		switch {
		case errors.Is(err, errRoundOver) || isCanceled(ctx, err):
			// Nothing was asked of the cluster, or the caller left: keep what was there before.
			if old != nil {
				rd.cache[key] = old
			} else {
				delete(rd.cache, key)
			}
			if old != nil && old.err == nil && errors.Is(err, errRoundOver) {
				v, age := old.val.(T), rd.now().Sub(old.at)
				rd.mu.Unlock()
				return v, &stale{age}, nil
			}
		default:
			mine.at = rd.now()
			if err != nil {
				mine.err = err
			} else {
				mine.val = v
			}
		}
		rd.mu.Unlock()
		return v, nil, err
	}
}

func isCanceled(ctx context.Context, err error) bool {
	return ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || cephcmd.KindOf(err) == cephcmd.KindCanceled)
}

// run takes the lane, waits for the pace and runs the command.
func run[T any](ctx context.Context, rd *Reader, rn *round, c cephcmd.Command[T]) (T, error) {
	var zero T
	if err := rd.life.Err(); err != nil {
		return zero, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(rd.life, cancel)()
	done, err := rd.take(ctx, rn)
	if err != nil {
		return zero, err
	}
	defer done()
	cctx := ctx
	if rd.cmdTimeout > 0 {
		var cancel context.CancelFunc
		cctx, cancel = context.WithTimeout(ctx, rd.cmdTimeout)
		defer cancel()
	}
	v, _, err := cephcmd.Run(cctx, rd.runner, rd.release, c)
	if err != nil && ctx.Err() == nil && cctx.Err() != nil {
		// Our own time limit ended it: the cluster did not answer.
		err = &cephcmd.Error{Command: c.Name(), Kind: cephcmd.KindUnavailable, TimeLimit: true, Detail: "timed out after " + rd.cmdTimeout.String()}
	}
	switch cephcmd.KindOf(err) {
	case cephcmd.KindUnavailable, cephcmd.KindTransport, cephcmd.KindMissing, cephcmd.KindUnsupported:
		// The cluster or the connection does not answer, or the tool is not there: the rest of the round would meet
		// the same.
		if rn.stopped == nil {
			rn.stopped = err
		}
	}
	return v, err
}

// held returns the value kept for the key, whatever its age, and whether it is still within CacheTTL.
func held[T any](ctx context.Context, rd *Reader, key ckey) (v T, ok, fresh bool) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	e := rd.cache[key]
	if e == nil || e.done != nil || e.err != nil {
		return v, false, false
	}
	return e.val.(T), true, rd.now().Sub(e.at) < storage.TTL(ctx, CacheTTL)
}

// readAt is when the key was last read successfully, the zero time when it was not.
func (rd *Reader) readAt(key ckey) time.Time {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	if e := rd.cache[key]; e != nil && e.done == nil && e.err == nil {
		return e.at
	}
	return time.Time{}
}

// forget notes that a command found the image deleted, so that the lists that were read before do not show it. A note
// older than two lifetimes of a list is dropped: every list that could name the image is read again by then.
func (rd *Reader) forget(id string) {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	now := rd.now()
	for k, at := range rd.gone {
		if now.Sub(at) > 2*CacheTTL {
			delete(rd.gone, k)
		}
	}
	rd.gone[id] = now
}

// goneNotes returns a copy of the images found deleted and when, nil when there are none.
func (rd *Reader) goneNotes() map[string]time.Time {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	if len(rd.gone) == 0 {
		return nil
	}
	return maps.Clone(rd.gone)
}

// Gone says which of ids the reader knows to be deleted: an image that a command found deleted after its list was
// read, or one that a list of its pool and namespace, read after the image's own header, does not name. An image whose
// list was not read, or was read before the image was, is not known to be gone.
func (rd *Reader) Gone(ids []storage.ImageID) []storage.ImageID {
	rd.mu.Lock()
	defer rd.mu.Unlock()
	var out []storage.ImageID
	names := map[ckey]map[string]struct{}{}
	for _, id := range ids {
		pool, ns, name, ok := splitID(string(id))
		if u, unreadable := rd.unreadable[id]; unreadable {
			// The id holds no name: the raw name of the list where it was seen does.
			pool, ns, name, ok = u.pool, u.ns, u.image, true
		}
		if !ok {
			continue
		}
		key := ckey{cmd: cephcmd.CmdRBDLs, pool: pool, ns: ns}
		var listedAt time.Time
		if e := rd.cache[key]; e != nil && e.done == nil && e.err == nil {
			listedAt = e.at
			set, built := names[key]
			if !built {
				list, _ := e.val.([]string)
				set = make(map[string]struct{}, len(list))
				for _, n := range list {
					set[n] = struct{}{}
				}
				names[key] = set
			}
			if _, listed := set[name]; !listed {
				info := rd.cache[ckey{cmd: cephcmd.CmdRBDInfo, pool: pool, ns: ns, image: name}]
				if info == nil || info.done != nil || info.at.Before(listedAt) {
					out = append(out, id)
					delete(rd.unreadable, id)
					continue
				}
			}
		}
		if at, found := rd.gone[string(id)]; found && !at.Before(listedAt) {
			out = append(out, id)
		}
	}
	return out
}

// splitID splits the id of an image (ID) into its pool, namespace and name; pools, namespaces and images hold no "/".
func splitID(id string) (pool, ns, name string, ok bool) {
	parts := strings.Split(id, "/")
	switch len(parts) {
	case 2:
		return parts[0], "", parts[1], true
	case 3:
		return parts[0], parts[1], parts[2], true
	}
	return "", "", "", false
}
