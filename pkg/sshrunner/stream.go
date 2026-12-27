package sshrunner

import (
	"bytes"
	"errors"
	"strconv"
	"sync"
)

// The remote script runs the command, keeps its standard error apart in a temporary file, and prints after the
// standard output a line with the nonce and the exit status, then the first bytes of the standard error. The nonce is
// new for each run and not predictable, so the output of ceph cannot hold it. The session has a terminal, because the
// hangup that closing it sends is what ends the command on the node; `stty -onlcr` keeps the output byte for byte.
//
// The script is fixed text. The command is passed as arguments, which sshshell quotes one by one: no shell string is
// built from data.
const script = `stty -onlcr -echo 2>/dev/null; n=$1; shift; e=$(mktemp) || exit 125; trap 'rm -f "$e"' EXIT; ` +
	`trap 'rm -f "$e"; exit 129' HUP INT TERM; "$@" 2>"$e"; r=$?; printf '\n%s %d\n' "$n" "$r"; head -c 65536 "$e"`

var errTooLarge = errors.New("sshrunner: output exceeds the limit")

// sink receives what the session prints and splits it: standard output up to the marker, then the exit status, then
// standard error. It enforces the limits while the bytes stream in.
type sink struct {
	marker         []byte
	maxOut, maxErr int64

	// onLimit is called once when the output exceeds maxOut. Write then discards everything: it never fails, because a
	// failing Output of a session ends the session in a way that races with its start.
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
