package cephcmd

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Kind classifies a failed command.
type Kind int

const (
	// KindFailed is any other failure (non-zero exit without a known cause).
	KindFailed Kind = iota
	// KindNotFound: the named object (OSD, profile) does not exist (ENOENT).
	KindNotFound
	// KindDenied: the credentials lack the capability (EACCES, EPERM), or
	// authentication failed.
	KindDenied
	// KindUnavailable: no monitor quorum, no active manager, a timeout, or
	// a temporary refusal (ETIMEDOUT, EAGAIN).
	KindUnavailable
	// KindUnsupported: the release does not know the command or argument,
	// or the manager module that serves it is not enabled (EINVAL for an
	// unknown command, EOPNOTSUPP).
	KindUnsupported
	// KindMalformed: the output does not decode; Error.Path names the
	// location.
	KindMalformed
	// KindTooLarge: the output exceeds the command's size limit.
	KindTooLarge
	// KindTransport: the runner lost or could not open its connection.
	KindTransport
	// KindCanceled: the caller's context ended.
	KindCanceled
	// KindMissing: the program (rbd, radosgw-admin) is not on the node or in the container that runs it.
	KindMissing
)

func (k Kind) String() string {
	switch k {
	case KindNotFound:
		return "not found"
	case KindDenied:
		return "denied"
	case KindUnavailable:
		return "unavailable"
	case KindUnsupported:
		return "unsupported"
	case KindMalformed:
		return "malformed"
	case KindTooLarge:
		return "too large"
	case KindTransport:
		return "transport"
	case KindCanceled:
		return "canceled"
	case KindMissing:
		return "program missing"
	}
	return "failed"
}

// Sentinels matched by errors.Is on an *Error of the same kind.
var (
	ErrFailed      = errors.New("cephcmd: command failed")
	ErrNotFound    = errors.New("cephcmd: not found")
	ErrDenied      = errors.New("cephcmd: access denied")
	ErrUnavailable = errors.New("cephcmd: cluster unavailable or timed out")
	ErrUnsupported = errors.New("cephcmd: unsupported by this cluster")
	ErrMalformed   = errors.New("cephcmd: malformed output")
	ErrTooLarge    = errors.New("cephcmd: output too large")
	ErrCanceled    = errors.New("cephcmd: canceled")
	ErrMissing     = errors.New("cephcmd: program missing")
)

func (k Kind) sentinel() error {
	switch k {
	case KindNotFound:
		return ErrNotFound
	case KindDenied:
		return ErrDenied
	case KindUnavailable:
		return ErrUnavailable
	case KindUnsupported:
		return ErrUnsupported
	case KindMalformed:
		return ErrMalformed
	case KindTooLarge:
		return ErrTooLarge
	case KindTransport:
		return ErrTransport
	case KindCanceled:
		return ErrCanceled
	case KindMissing:
		return ErrMissing
	}
	return ErrFailed
}

// Error is the typed failure of one command. It never contains command
// output; Detail is a bounded, sanitized first line of standard error or a
// decoder message.
type Error struct {
	Command  Name   // table entry
	Kind     Kind   //
	ExitCode int    // 0 when the command did not run to an exit
	Path     string // KindMalformed: location of the bad value, e.g. "osds[3].up"
	Detail   string
	// TimeLimit: the time limit of the command ended it (KindUnavailable).
	// Nothing then proves why: the cluster or the link may be slow. Without
	// it, a KindUnavailable is Ceph's own answer (no quorum, ETIMEDOUT).
	TimeLimit bool
	cause     error
}

func (e *Error) Error() string {
	var b strings.Builder
	if !isToolName(e.Command) {
		b.WriteString("ceph ")
	}
	b.WriteString(string(e.Command))
	b.WriteString(": ")
	b.WriteString(e.Kind.String())
	if e.ExitCode != 0 {
		fmt.Fprintf(&b, " (exit %d)", e.ExitCode)
	}
	if e.Path != "" {
		b.WriteString(" at ")
		b.WriteString(e.Path)
	}
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	return b.String()
}

// Is matches the sentinel of the error's kind.
func (e *Error) Is(target error) bool { return target == e.Kind.sentinel() }

// Unwrap returns the runner or context error, if any.
func (e *Error) Unwrap() error { return e.cause }

// KindOf returns the kind of err: the Kind of an *Error in its chain,
// KindCanceled for context errors, KindTransport for ErrTransport, and
// KindFailed otherwise.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return KindCanceled
	case errors.Is(err, ErrTransport):
		return KindTransport
	}
	return KindFailed
}

// errno values the ceph CLI uses as exit codes (Linux). EPERM and EACCES
// are not among them: those exits count only with the words of ceph.
const (
	eNOENT      = 2
	eAGAIN      = 11
	eBUSY       = 16
	eINVAL      = 22
	eNOTSUP     = 95
	eTIMEDOUT   = 110
	eCONNREFUSE = 111
)

// reRefused is how ceph says that the cephx user may not run a command:
// "Error EACCES: ..." or "Error EPERM: ...".
var reRefused = regexp.MustCompile(`\berror (eacces|eperm)\b`)

// classify maps a non-zero exit and its standard error to a Kind. A refusal
// (KindDenied) needs the words of ceph: the exit code 1 is also what any
// other failure gives (a tool that refuses an option, a Python traceback),
// and a shell's "Permission denied" is about a file, not cephx.
func classify(exit int, stderr []byte) Kind {
	s := strings.ToLower(string(stderr))
	// Connection setup failures carry the errno in the text; the exit code
	// is then 1 for all of them.
	if strings.Contains(s, "error connecting to the cluster") || strings.Contains(s, "monclient") {
		switch {
		case strings.Contains(s, "[errno 13]"), strings.Contains(s, "[errno 1]"),
			strings.Contains(s, "permission"), strings.Contains(s, "handle_auth_bad_method"),
			strings.Contains(s, "no keyring found"), strings.Contains(s, "unable to find a keyring"):
			return KindDenied
		}
		return KindUnavailable
	}
	switch {
	case strings.Contains(s, "no valid command found"), strings.Contains(s, "unrecognized command"),
		strings.Contains(s, "invalid command"), strings.Contains(s, "is not enabled"),
		strings.Contains(s, "not supported"), strings.Contains(s, "enotsup"), strings.Contains(s, "eopnotsupp"):
		return KindUnsupported
	case reRefused.MatchString(s):
		return KindDenied
	case strings.Contains(s, "etimedout"), strings.Contains(s, "timed out"), strings.Contains(s, "eagain"),
		strings.Contains(s, "no quorum"):
		return KindUnavailable
	case strings.Contains(s, "enoent"), strings.Contains(s, "does not exist"):
		return KindNotFound
	}
	switch exit {
	case eNOENT:
		return KindNotFound
	case eAGAIN, eTIMEDOUT, eCONNREFUSE:
		return KindUnavailable
	case eINVAL, eNOTSUP:
		return KindUnsupported
	}
	return KindFailed
}

const maxDetail = 240

var (
	// base64 runs of 20 or more characters (cephx keys are 40) and
	// "key = value" style secrets.
	reSecretB64 = regexp.MustCompile(`[A-Za-z0-9+/]{20,}={0,2}`)
	reSecretKV  = regexp.MustCompile(`(?i)\b(key|secret|password|passwd|token)\b\s*[=:]\s*\S+`)
	reKeyring   = regexp.MustCompile(`\S*keyring\S*`)
)

// sanitize returns the first non-empty line of stderr, without secrets,
// bounded to maxDetail bytes.
func sanitize(stderr []byte) string {
	var line string
	for _, l := range strings.Split(string(stderr), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			line = l
			break
		}
	}
	if !utf8.ValidString(line) {
		line = strings.ToValidUTF8(line, "?")
	}
	line = reSecretKV.ReplaceAllString(line, "$1=<redacted>")
	line = reKeyring.ReplaceAllString(line, "<keyring>")
	line = reSecretB64.ReplaceAllString(line, "<redacted>")
	if len(line) > maxDetail {
		cut := maxDetail
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		line = line[:cut] + "…"
	}
	return line
}
