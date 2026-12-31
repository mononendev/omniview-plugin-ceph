package sshrunner

import (
	"bytes"
	"errors"
	"strconv"
	"sync"
	"time"
)

// The remote script runs the command, keeps its standard error apart in a temporary file that is opened and unlinked before anything runs (so that no name is left on the node whatever happens to the script), and prints after the
// standard output a line with the nonce and the exit status, then the first bytes of the standard error. The nonce is
// new for each run and not predictable, so the output of ceph cannot hold it.
//
// The command is a background job in a process group of its own, and the script waits for it. The terminal is what
// ends it when the client goes away: closing the session hangs up on the shell, which is the only process that gets
// the hangup, and a shell that runs a command in the foreground does not run its trap until that command ends. Waiting
// for a background job lets the trap run at once; it sends TERM to the whole group (ceph, and the podman of cephadm
// below it), and KILL three seconds later, or at once for what is left of the group when its leader has ended. Where the shell has no job control (no terminal), the command is no group leader: the group kill fails, and the direct children of the command and then the command itself are signalled instead. A signal that arrives before the job's number is known is held (k) and acted
// on as soon as it is. A watcher in the script (with no terminal of its own, so that what it leaves behind cannot keep the terminal open and lose the last output; it counts the limit in seconds and also ends the command when the script itself is gone) does the same after the limit of the node ($2 seconds, a little above
// the client's own, 0 for none) when nothing hung up: a network that went away without a reset leaves sshd with a
// session for hours. The watcher is shell, not `timeout`: it needs no program of the node and no option that an old
// busybox lacks. `stty -onlcr` keeps the output byte for byte.
//
// The script is fixed text. The command is passed as arguments, which sshshell quotes one by one: no shell string is
// built from data. $1 is the nonce, $2 the limit on the node in seconds, $3 is 1 to keep no standard error (no
// temporary file) when, and only when, the node has no room for one at that moment: where the disk is full ceph itself
// fails when it cannot write its error output. With room, the error output is kept as ever.
const script = `stty -onlcr -echo 2>/dev/null; n=$1; l=$2; q=$3; shift 3; ` +
	`td=${TMPDIR:-/tmp}; lo() { fa=$(df -Pk "$td" 2>/dev/null | tail -n 1 | { read -r _ _ _ f _; echo "$f"; }); case $fa in ''|*[!0-9]*) return 1;; esac; [ "$fa" -lt 64 ]; }; ` +
	`ns() { [ "$r" = 0 ] && return 0; lo && printf 'omniview: the node has no free space in %s (ceph needs it for its own output and fails with exit 120 without it; the error text of a command is not kept while it is full)\n' "$td"; return 0; }; ` +
	`if [ "$q" = 1 ] && lo; then e=/dev/null; else e=$(mktemp) || { printf '\n%s 125\nno temporary file could be made on the node\n' "$n"; exit 125; }; fi; ` +
	`exec 3>"$e" 4<"$e"; [ "$e" = /dev/null ] || rm -f "$e"; c=; k=; set -m 2>/dev/null; ` +
	`sg() { kill -"$1" "-$c" 2>/dev/null || { pkill -"$1" -P "$c" 2>/dev/null; kill -"$1" "$c" 2>/dev/null; }; }; ` +
	`end() { sg TERM; ( sleep 3; sg KILL ) </dev/null >/dev/null 2>&1 & w=$!; wait "$c" 2>/dev/null; kill "-$w" 2>/dev/null || kill "$w" 2>/dev/null; ` +
	`[ -n "$d" ] && { kill "-$d" 2>/dev/null || kill "$d" 2>/dev/null; }; sg KILL; exit 129; }; ` +
	`trap 'k=1; [ -n "$c" ] && end' HUP INT TERM; ` +
	`"$@" 2>&3 3>&- 4<&- </dev/null & c=$!; [ -n "$k" ] && end; ` +
	`if [ "$l" -gt 0 ]; then ( i=0; while [ "$i" -lt "$l" ] && kill -0 "$$" 2>/dev/null; do sleep 1; i=$((i+1)); done; ` +
	`sg TERM; sleep 5; sg KILL ) </dev/null >/dev/null 2>&1 & d=$!; fi; ` +
	`wait "$c"; r=$?; [ -n "$d" ] && { kill "-$d" 2>/dev/null || kill "$d" 2>/dev/null; }; printf '\n%s %d\n' "$n" "$r"; ns; head -c 65536 <&4`

// toolboxScript is the script of 0.3.1, byte for byte, which the runner of a Rook toolbox runs in its pod: it takes no mode
// argument and does not look at the free space of a disk. See script for what it does.
const toolboxScript = `stty -onlcr -echo 2>/dev/null; n=$1; l=$2; shift 2; ` +
	`e=$(mktemp) || { printf '\n%s 125\nno temporary file could be made on the node\n' "$n"; exit 125; }; ` +
	`exec 3>"$e" 4<"$e"; rm -f "$e"; c=; k=; set -m 2>/dev/null; ` +
	`sg() { kill -"$1" "-$c" 2>/dev/null || { pkill -"$1" -P "$c" 2>/dev/null; kill -"$1" "$c" 2>/dev/null; }; }; ` +
	`end() { sg TERM; ( sleep 3; sg KILL ) </dev/null >/dev/null 2>&1 & w=$!; wait "$c" 2>/dev/null; kill "-$w" 2>/dev/null || kill "$w" 2>/dev/null; ` +
	`[ -n "$d" ] && { kill "-$d" 2>/dev/null || kill "$d" 2>/dev/null; }; sg KILL; exit 129; }; ` +
	`trap 'k=1; [ -n "$c" ] && end' HUP INT TERM; ` +
	`"$@" 2>&3 3>&- 4<&- </dev/null & c=$!; [ -n "$k" ] && end; ` +
	`if [ "$l" -gt 0 ]; then ( i=0; while [ "$i" -lt "$l" ] && kill -0 "$$" 2>/dev/null; do sleep 1; i=$((i+1)); done; ` +
	`sg TERM; sleep 5; sg KILL ) </dev/null >/dev/null 2>&1 & d=$!; fi; ` +
	`wait "$c"; r=$?; [ -n "$d" ] && { kill "-$d" 2>/dev/null || kill "$d" 2>/dev/null; }; printf '\n%s %d\n' "$n" "$r"; head -c 65536 <&4`

// nodeLimit is the limit the script puts on the command on the node: a little above the client's own, so that the
// client ends the command first and the node only does it when the connection is gone.
func nodeLimit(timeout time.Duration) string {
	if timeout <= 0 {
		return "0"
	}
	return strconv.Itoa(int((timeout + nodeSlack + time.Second - 1) / time.Second))
}

// nodeSlack is how much longer than the client's own the limit on the node is.
var nodeSlack = 10 * time.Second

var errTooLarge = errors.New("sshrunner: output exceeds the limit")

// sink receives what the session prints and splits it: standard output up to the marker, then the exit status, then
// standard error. It enforces the limits while the bytes stream in.
type sink struct {
	marker         []byte
	maxOut, maxErr int64

	// onLimit is called once when the output exceeds maxOut. Write then discards everything: it never fails, because a
	// failing Output would end the session with the write error instead of the limit.
	onLimit func()
	over    bool

	mu     sync.Mutex
	stdout bytes.Buffer
	hold   []byte
	found  bool
	code   []byte
	coded  bool
	stderr bytes.Buffer
	// raw is what was printed when no marker came: the text of a session that ended before the script finished.
	raw bytes.Buffer
}

func newSink(nonce string, maxOut, maxErr int64) *sink {
	return &sink{marker: []byte("\n" + nonce + " "), maxOut: maxOut, maxErr: maxErr}
}

// Write never fails except on the output limit, which ends the session.
func (s *sink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(p)
	if s.over {
		return n, nil
	}
	switch {
	case !s.found:
		if int64(s.raw.Len()) < maxRaw {
			s.raw.Write(p[:min(len(p), maxRaw-s.raw.Len())])
		}
		s.hold = append(s.hold, p...)
		if i := bytes.Index(s.hold, s.marker); i >= 0 {
			s.stdout.Write(s.hold[:i])
			rest := s.hold[i+len(s.marker):]
			s.hold, s.found = nil, true
			if s.limit() {
				return n, nil
			}
			s.afterMarker(rest)
			return n, nil
		}
		if keep := len(s.marker) - 1; len(s.hold) > keep {
			s.stdout.Write(s.hold[:len(s.hold)-keep])
			s.hold = append(s.hold[:0], s.hold[len(s.hold)-keep:]...)
		}
		s.limit()
	default:
		s.afterMarker(p)
	}
	return n, nil
}

const maxRaw = 4096

// limit reports whether the output is over the limit, and says so to onLimit the first time.
func (s *sink) limit() bool {
	if s.maxOut > 0 && int64(s.stdout.Len()) > s.maxOut {
		s.over = true
		if s.onLimit != nil {
			s.onLimit()
		}
		return true
	}
	return false
}

func (s *sink) exceeded() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.over
}

// afterMarker reads the exit status up to its newline, then keeps the first maxErr bytes of standard error.
func (s *sink) afterMarker(p []byte) {
	if !s.coded {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			if len(s.code)+len(p) <= 16 {
				s.code = append(s.code, p...)
			}
			return
		}
		s.code = append(s.code, p[:i]...)
		s.coded = true
		p = p[i+1:]
	}
	if room := s.maxErr - int64(s.stderr.Len()); room > 0 {
		s.stderr.Write(p[:min(int64(len(p)), room)])
	}
}

// result is what the run printed: ok is false when the script did not get to its marker.
func (s *sink) result() (stdout, stderr []byte, exit int, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.found || !s.coded {
		return nil, bytes.Clone(s.raw.Bytes()), 0, false
	}
	code, err := strconv.Atoi(string(bytes.TrimSpace(s.code)))
	if err != nil {
		return nil, bytes.Clone(s.raw.Bytes()), 0, false
	}
	return bytes.Clone(s.stdout.Bytes()), bytes.Clone(s.stderr.Bytes()), code, true
}
