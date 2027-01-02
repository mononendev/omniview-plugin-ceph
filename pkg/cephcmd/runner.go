// Package cephcmd is the fixed, typed table of read-only Ceph commands the
// plugin may run, with strict decoders for their JSON output and a mapping of
// exit codes and error text to typed errors.
//
// A command is built only by the constructors of this package (Status,
// OSDDump, PGLsByState, ...). Parameters are typed (integers, enumerations,
// names checked against a strict character set); no constructor accepts free
// text. The argument vector excludes the program: a Runner adds the `ceph`
// program and its connection options.
//
// The table contains no command that can change state. Commands that Ceph
// declares as reads but that change state or reveal secrets (balancer
// execute, balancer optimize, config-key, auth, tell, daemon) are absent; a
// test compares the table with an explicit allowlist.
package cephcmd

import (
	"context"
	"errors"
	"time"
)

// Runner runs one command of the fixed table on one cluster. Implementations
// never accept free text.
//
// argv is the argument vector after the program name, for example
// ["osd", "dump", "--format", "json"]. Run returns an error only when the
// command could not be run to completion: a lost or refused connection
// (wrap ErrTransport), output over limits.MaxBytes (ErrOutputTooLarge), or
// the end of ctx (ctx.Err()). A command that ran and exited non-zero is not
// an error of Run: its exit code and standard error are in Output.
//
// Run must return within limits.Timeout; the caller also bounds ctx.
// Implementations must not log argv together with output, and must never
// log output.
type Runner interface {
	// Run runs a read of the table: the vector comes only from Command.Argv. A runner refuses the zero Vector and any
	// vector that is not a read of the table with ErrNotAllowed.
	Run(ctx context.Context, v Vector, limits Limits) (Output, error)
	Close() error
}

// Limits bound one run.
type Limits struct {
	// MaxBytes is the largest standard output accepted. A runner stops
	// reading and returns ErrOutputTooLarge when it is exceeded.
	MaxBytes int64
	// MaxStderrBytes bounds the standard error kept in Output.Stderr; the
	// rest is discarded without error.
	MaxStderrBytes int64
	// Timeout bounds the run.
	Timeout time.Duration
}

// Output is the result of a command that ran.
type Output struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// ErrTransport marks a runner failure that is not the command's: the
// connection is lost, refused or cannot be set up, or the command did not
// reach the node or its answer did not come back. Runners wrap it, also
// together with context.DeadlineExceeded when the time limit ran out while
// the node did not answer: Exec then reports a lost connection, not
// monitors that do not answer.
var ErrTransport = errors.New("cephcmd: transport failure")

// ErrUploading marks a command whose time ran out while the broker is being uploaded to a host of the cluster: the
// upload fills the link, so the answer is late. The connection is not lost: bytes arrive.
var ErrUploading = errors.New("cephcmd: the link is busy with the upload of the broker")

// ErrNotAllowed marks a command that the runner's own allowlist refuses: a fault of the plugin, which built a command
// that its runners do not run. The command did not leave this computer and the connection is not in doubt: Exec reports
// a failed command, never a lost connection.
var ErrNotAllowed = errors.New("cephcmd: the runner does not allow this command")

// ErrOutputTooLarge is returned by a runner when standard output exceeds
// Limits.MaxBytes.
var ErrOutputTooLarge = errors.New("cephcmd: output exceeds limit")

// BatchItem is one command of a batch with the limits of its own.
type BatchItem struct {
	Vector Vector
	Limits Limits
}

// ErrNotRun marks an item of a batch that was not run, or whose answer did not come: the batch ended before it (an
// earlier item hit its time limit, the batch was cancelled, or the node cannot run batches). Nothing is known of the
// command, and it is safe to run it again by itself. It is never a failure of the connection.
var ErrNotRun = errors.New("cephcmd: the command was not run in this batch")

type forChangeKey struct{}

// ForChange marks the reads of the gate of a change: a runner gives a batch of them the lane of one command, and not the
// places that refresh batches wait for, so that a change does not wait behind the refresh of a page.
func ForChange(ctx context.Context) context.Context {
	return context.WithValue(ctx, forChangeKey{}, true)
}

// IsForChange says whether ctx was marked by ForChange.
func IsForChange(ctx context.Context) bool { v, _ := ctx.Value(forChangeKey{}).(bool); return v }

// BatchRunner is a Runner that runs several commands of the read table in one go, so that they share one remote
// session. RunBatch calls deliver once for each item, in the order of the items, as soon as that item has ended: the
// result is as Run returns it. deliver is not called concurrently and must not block for long. An item that was not
// run gets ErrNotRun. RunBatch returns when the batch has ended, after the last deliver; its error is only a failure
// that no item can carry (ctx ended before anything ran).
type BatchRunner interface {
	Runner
	RunBatch(ctx context.Context, items []BatchItem, deliver func(i int, out Output, err error)) error
}
