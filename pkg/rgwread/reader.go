// Package rgwread reads the object gateway for the storage explorer: which buckets and S3 users exist, with owner,
// size, quota, versioning, index shards and whether a bucket is public. It runs radosgw-admin through a cephcmd.Runner
// with the commands of the tool table, and nothing else.
//
// It never holds an S3 key: no command it runs prints one, the decoders of cephcmd drop every field that could hold
// one, and the text of a failure is built from the kind of the failure, never from what radosgw-admin printed.
//
// Load: the commands take the pace of the connection (cephcmd.Pace: one at a time, at most 30 a minute together with
// rbd, an opened bucket before the details of a list), every list and every answer is cached for 60 seconds (a failure
// for 15 seconds), at most 2,000 buckets and 2,000 users.
package rgwread

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/storage"
)

// The limits of the reader.
const (
	// CacheTTL is how long an answer is kept; a failure is kept for FailureTTL.
	CacheTTL   = 60 * time.Second
	FailureTTL = 15 * time.Second
	// MaxBuckets and MaxUsers are the most records of a list.
	MaxBuckets = 2000
	MaxUsers   = 2000
	// Round is how many bucket or user details one call reads at most.
	Round = 4
)

// Failure is a command that did not give an answer. Its text holds the command, the kind and the exit code, never
// what the program printed.
type Failure struct {
	Command   cephcmd.Name
	Kind      cephcmd.Kind
	Exit      int
	TimeLimit bool
}

func (f *Failure) Error() string {
	s := string(f.Command) + ": " + f.Kind.String()
	if f.Exit != 0 {
		s += fmt.Sprintf(" (exit %d)", f.Exit)
	}
	return s
}

// Is matches the sentinels of cephcmd by kind (cephcmd.ErrDenied, ...).
func (f *Failure) Is(target error) bool { return (&cephcmd.Error{Kind: f.Kind}).Is(target) }

func failureOf(err error) error {
	var e *cephcmd.Error
	if errors.As(err, &e) {
		if e.Kind == cephcmd.KindCanceled && e.Unwrap() != nil {
			return e.Unwrap()
		}
		return &Failure{Command: e.Command, Kind: e.Kind, Exit: e.ExitCode, TimeLimit: e.TimeLimit}
	}
	return err
}

// Reader reads the gateway of one cluster. It is safe for concurrent use.
type Reader struct {
	runner  cephcmd.Runner
	release cephcmd.Release
	log     *slog.Logger
	now     func() time.Time
	// pace is the pace of the connection's tool commands, shared with the reader of the block images.
	pace *cephcmd.Pace

	mu    sync.Mutex
	cache map[string]*flight
	// gone are the buckets that a command found deleted, by id, and when.
	gone map[string]time.Time
}

type flight struct {
	done chan struct{}
	at   time.Time
	val  any
	err  error
}

// Option changes a Reader; the clock and the sleep are for tests.
type Option func(*Reader)

// WithClock sets the clock of the caches.
func WithClock(now func() time.Time) Option {
	return func(r *Reader) { r.now = now }
}

// WithLogger sets a logger for one debug line a command (its name, nothing of its output).
func WithLogger(l *slog.Logger) Option { return func(r *Reader) { r.log = l } }

// New returns a reader that runs its commands on r at pace, the pace of the connection's tool commands. release 0 is a
// release that is not known.
func New(r cephcmd.Runner, release cephcmd.Release, pace *cephcmd.Pace, opts ...Option) *Reader {
	rd := &Reader{runner: r, release: release, now: time.Now, pace: pace, cache: map[string]*flight{}, gone: map[string]time.Time{}}
	for _, o := range opts {
		o(rd)
	}
	return rd
}

type classKey struct{}

// Opened marks ctx as the read of an object that a person or an agent opened: its commands go before those of a list.
func Opened(ctx context.Context) context.Context {
	return context.WithValue(ctx, classKey{}, cephcmd.PaceOpened)
}

func classOf(ctx context.Context) cephcmd.PaceClass {
	c, _ := ctx.Value(classKey{}).(cephcmd.PaceClass)
	return c
}

// run runs one command when the pace of the connection lets it.
func run[T any](ctx context.Context, r *Reader, c cephcmd.Command[T]) (T, error) {
	var zero T
	done, err := r.pace.Take(ctx, classOf(ctx), time.Time{})
	if err != nil {
		return zero, err
	}
	defer done()
	began := r.now()
	out, err := cephcmd.Exec(ctx, r.runner, r.release, c)
	if err == nil {
		var v T
		if v, err = c.Decode(out.Stdout); err == nil {
			r.debug(c.Name(), began, nil)
			return v, nil
		}
	}
	err = failureOf(err)
	r.debug(c.Name(), began, err)
	return zero, err
}

func (r *Reader) debug(n cephcmd.Name, began time.Time, err error) {
	if r.log == nil {
		return
	}
	r.log.Debug("rgw command", "command", string(n), "ms", r.now().Sub(began).Milliseconds(), "failed", err != nil)
}

// cached returns the answer of fn for key, which one caller computes while the others wait. A canceled run is not kept.
func cached[T any](ctx context.Context, r *Reader, key string, fn func(context.Context) (T, error)) (T, time.Time, error) {
	var zero T
	for {
		r.mu.Lock()
		f := r.cache[key]
		if f != nil {
			select {
			case <-f.done:
				ttl := CacheTTL
				if f.err != nil {
					ttl = FailureTTL
				}
				ttl = storage.TTL(ctx, ttl)
				if r.now().Sub(f.at) < ttl {
					r.mu.Unlock()
					v, _ := f.val.(T)
					return v, f.at, f.err
				}
				f = nil
			default:
				r.mu.Unlock()
				select {
				case <-f.done:
					continue
				case <-ctx.Done():
					return zero, time.Time{}, ctx.Err()
				}
			}
		}
		f = &flight{done: make(chan struct{})}
		r.cache[key] = f
		r.mu.Unlock()
		var v T
		var err error
		func() {
			defer close(f.done)
			defer func() {
				f.val, f.err, f.at = v, err, r.now()
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					r.mu.Lock()
					delete(r.cache, key)
					r.mu.Unlock()
				}
			}()
			v, err = fn(ctx)
		}()
		return v, f.at, err
	}
}

// forget notes that a command found a bucket deleted. A note older than two lifetimes of a list is dropped: the list
// is read again by then.
func (r *Reader) forget(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for k, at := range r.gone {
		if now.Sub(at) > 2*CacheTTL {
			delete(r.gone, k)
		}
	}
	r.gone[id] = now
}

// goneSince says that a command found the bucket deleted after the time listed.
func (r *Reader) goneSince(id string, listed time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.gone[id]
	return ok && !at.Before(listed)
}

// prune drops the finished entries of a kind whose key is no longer listed: a bucket or user that is gone.
func (r *Reader) prune(prefix string, listed func(key string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, f := range r.cache {
		if !strings.HasPrefix(k, prefix) || listed(k) {
			continue
		}
		select {
		case <-f.done:
			delete(r.cache, k)
		default:
		}
	}
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// PartOf says in the plugin's words how a failed read stands. what names the read ("The bucket list"); users says
// that the read needs the right to read the user records.
func PartOf(err error, what string, users bool) storage.Part {
	var f *Failure
	if !errors.As(err, &f) {
		return storage.Part{State: storage.StateFailed, Reason: what + " was not read: the read was stopped."}
	}
	switch f.Kind {
	case cephcmd.KindDenied:
		// A user that was removed, or whose key changed, is refused the same way as one without the right.
		need := "The cephx user of the gateway (run.rgw_user) does not exist, its key changed, or it may not read it: see the README for its rights."
		if users {
			need = "The cephx user of the gateway (run.rgw_user) does not exist, its key changed, or it lacks the extra right to read the user records (pool <zone>.rgw.meta, namespace users.uid; default.rgw.meta in the zone default): see the README, which also says what that right allows."
		}
		return storage.Part{State: storage.StateDenied, Reason: what + " was refused by cephx. " + need}
	case cephcmd.KindMissing:
		return storage.Part{State: storage.StateMissing, Reason: "radosgw-admin is not on the node or in the toolbox container that runs the commands, so " + what + " cannot be read."}
	case cephcmd.KindUnsupported:
		return storage.Part{State: storage.StateUnsupported, Reason: "This release of radosgw-admin does not offer what reads " + what + "."}
	case cephcmd.KindNotFound:
		return storage.Part{State: storage.StateNone, Reason: "radosgw-admin found no zone or no such record: no object gateway is set up here, or it holds nothing of this kind."}
	case cephcmd.KindUnavailable:
		if f.TimeLimit {
			return storage.Part{State: storage.StateFailed, Reason: what + " was not read: radosgw-admin ran out of time (the cluster or the link is slow)."}
		}
		return storage.Part{State: storage.StateFailed, Reason: what + " was not read: the cluster did not answer."}
	case cephcmd.KindTransport:
		return storage.Part{State: storage.StateFailed, Reason: what + " was not read: the connection to the node was lost."}
	case cephcmd.KindTooLarge:
		return storage.Part{State: storage.StateFailed, Reason: what + " was not read: the answer is larger than the plugin accepts."}
	case cephcmd.KindMalformed:
		return storage.Part{State: storage.StateFailed, Reason: what + " was not read: the output of radosgw-admin was not understood (another release?)."}
	}
	reason := what + " was not read: radosgw-admin failed"
	if f.Exit != 0 {
		reason += fmt.Sprintf(" (exit %d)", f.Exit)
	}
	return storage.Part{State: storage.StateFailed, Reason: reason + "."}
}

// Close ends the reader. It holds no connection (the runner is the session's), so there is nothing to release.
func (r *Reader) Close() error { return nil }

// counted is n with the word for one or for many: "1 bucket", "2 buckets".
func counted(n int, one, many string) string { return strconv.Itoa(n) + " " + pick(n, one, many) }

func pick(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Binary is the release of the radosgw-admin that the commands run, from `radosgw-admin --version`, which reads
// nothing of the cluster. It is kept like every answer.
//
// The answer belongs to the node of the runner, when the runner names it (a runner over SSH moves to another node when
// one fails): another node is asked again.
func (r *Reader) Binary(ctx context.Context) (*cephcmd.RGWBinary, error) {
	key := "version"
	if n, ok := r.runner.(interface{ Node() string }); ok {
		key += "/" + n.Node()
	}
	v, _, err := cached(ctx, r, key, func(ctx context.Context) (*cephcmd.RGWBinary, error) {
		return run(ctx, r, cephcmd.RGWVersion())
	})
	return v, err
}
