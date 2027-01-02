package sshrunner

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
	"github.com/omniviewdev/systems-broker/pkg/sshshell"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// MaxProcesses is how many processes of ceph, rbd or radosgw-admin a runner has running on its node at once: the
// status read, one batch (which runs one command at a time) or one tool command, and a second batch of the first read.
// A write of the change gate is not counted: it never waits for a read.
const MaxProcesses = 3

// MaxBulk is how many batches and tool commands run at once. It is one less than MaxProcesses, so that a read of
// `status` never waits behind them.
const MaxBulk = MaxProcesses - 1

// killGrace is how long a slot stays taken after a session was closed with its command not known to have ended: the
// script of the node ends its command with TERM, and KILL three seconds later.
var killGrace = 6 * time.Second

// maxBatchBytes is the cut of the standard output of a command that is given no limit.
const maxBatchBytes = 64 << 20

// stallSlack is how long after the time limit of the item that runs the node may stay silent before the session is
// given up: the limit is enforced on the node, a silent node is one that cannot end its command or is gone. Bytes of
// answers that are on their way are progress and restart the wait: a large answer on a slow link takes as long as it
// takes.
var stallSlack = 10 * time.Second

// The batch script runs several commands one after the other in one session. It is fixed text: $1 is the nonce, then
// for each command its time limit in seconds on the node, the most standard output bytes it may give, the number of
// words of the command and the words. The words are passed as arguments and taken from the list by rotation: no shell
// text is made from data.
//
// The terminal is put in raw output mode first (a terminal turns \n into \r\n and would change the bytes), and the
// script says so and ends when it could not (no terminal, no `stty`): the runner then uses one session for each command
// as before. The nonce is the runner's, new for each session and not predictable, and the frames carry the index of the
// command, so a standard output that looks like a frame is only bytes: nothing in it can move on or end a command.
//
// A command's standard output goes through `head -c max+1` (so a huge answer is cut on the node and the client sees
// max+1 bytes: too large) and, when the node has gzip, through `gzip -1`, into a file; the command's exit status is
// written to a file and the standard error to another. All are opened and unlinked at once, so nothing is left on the
// node whatever happens, and the time the answer needs on the link is not time of the command (it is sent after the
// command has ended, while the next one already runs). The script prints for each command
//
//	\n<nonce> <index> S <gzip>\n   before it runs
//	<standard output, raw or gzip>   after it has ended
//	\n<nonce> <index> E <exit> <flags> <stderr length>\n<stderr>
//
// where flags is T when the watcher of the node fired at the limit (ALRM at the limit, KILL 5 s later), and N when the
// node could not keep the answer (no status line, a failed write of a temporary file: a full disk): both end the batch,
// so that a command that hangs delays the others by its limit at most once; the runner runs the rest in a new one.
// Cancel and hangup end the running command and the script as in the script of single commands.
const batchScript = `stty -opost -onlcr -echo 2>/dev/null && case $(stty -a 2>/dev/null) in *-opost*) ;; *) false;; esac || { printf '\n%s 0 N notty\n' "$1"; exit 126; }; ` +
	`ns() { [ "$r" = 0 ] && return 0; td=${TMPDIR:-/tmp}; df -Pk "$td" 2>/dev/null | tail -n 1 | { read -r _ _ _ fa _; case $fa in ''|*[!0-9]*) ;; *) [ "$fa" -lt 64 ] && printf 'omniview: the node has no free space in %s (ceph needs it for its own output and fails with exit 120 without it; the error text of a command is not kept while it is full)\n' "$td";; esac; }; return 0; }; ` +
	`n=$1; shift; g=; command -v gzip >/dev/null 2>&1 && g=1; c=; k=; d=; set -m 2>/dev/null; ` +
	`sg() { kill -"$1" "-$c" 2>/dev/null || { pkill -"$1" -P "$c" 2>/dev/null; kill -"$1" "$c" 2>/dev/null; }; }; ` +
	`end() { sg TERM; ( sleep 3; sg KILL ) </dev/null >/dev/null 2>&1 & w=$!; wait "$c" 2>/dev/null; kill "-$w" 2>/dev/null || kill "$w" 2>/dev/null; ` +
	`[ -n "$d" ] && { kill "-$d" 2>/dev/null || kill "$d" 2>/dev/null; }; sg KILL; exit 129; }; ` +
	`trap 'k=1; [ -n "$c" ] && end' HUP INT TERM; ` +
	`run() { q=$1; shift; j=0; while [ "$j" -lt "$q" ]; do set -- "$@" "$1"; shift; j=$((j+1)); done; shift $(($# - q)); ` +
	`if [ -n "$g" ]; then { "$@" 2>&5 </dev/null; echo "r $?" >&9; } | head -c "$m" | gzip -1cf >&3 || echo w >&9; ` +
	`else { "$@" 2>&5 </dev/null; echo "r $?" >&9; } | head -c "$m" >&3 || echo w >&9; fi; }; ` +
	`x=0; while [ "$#" -gt 0 ]; do l=$1; m=$(($2 + 1)); q=$3; shift 3; ` +
	`e=$(mktemp) && s=$(mktemp) && o=$(mktemp) || { printf '\n%s %d N 125 mktemp\n' "$n" "$x"; exit 126; }; ` +
	`exec 5>"$e" 6<"$e" 8<"$e" 9>"$s" 7<"$s" 3>"$o" 4<"$o"; rm -f "$e" "$s" "$o"; c=; d=; r=; ` +
	`printf '\n%s %d S %s\n' "$n" "$x" "${g:-0}"; ` +
	`run "$q" "$@" 4<&- 6<&- 7<&- 8<&- & c=$!; [ -n "$k" ] && end; ` +
	`if [ "$l" -gt 0 ]; then ( i=0; while [ "$i" -lt "$l" ] && kill -0 "$$" 2>/dev/null; do sleep 1; i=$((i+1)); done; ` +
	`echo t >&9; sg ALRM; sleep 5; sg KILL ) </dev/null >/dev/null 2>&1 & d=$!; fi; ` +
	`wait "$c"; [ -n "$d" ] && { kill "-$d" 2>/dev/null || kill "$d" 2>/dev/null; }; ` +
	`tm=; w=; while read -r a b <&7; do case $a in r) r=$b;; t) tm=1;; w) w=1;; esac; done; ` +
	`f=-; if [ -n "$tm" ]; then f=T; [ -n "$r" ] || r=137; elif [ -n "$w" ] || [ -z "$r" ]; then f=N; r=125; fi; ` +
	`t=$(wc -c <&6); t=$((t)); [ "$t" -gt 60000 ] && t=60000; nt=$(ns); u=$(printf %s "$nt" | wc -c); u=$((u)); ` +
	`cat <&4; printf '\n%s %d E %d %s %d\n' "$n" "$x" "$r" "$f" "$((t + u))"; printf %s "$nt"; head -c "$t" <&8; ` +
	`[ "$f" = - ] || { sg TERM; sleep 1; sg KILL; exit 0; }; shift "$q"; x=$((x+1)); done`

type plannedItem struct {
	index  int
	remote []string
	limits cephcmd.Limits
}

// RunBatch runs commands of the read table in one SSH session, one after the other, and delivers each result as soon as
// its command has ended. See cephcmd.BatchRunner. The vectors are those of Run: only reads of ceph of the table (a
// command of rbd or radosgw-admin, and a change, is refused), each checked by command before a connection is used. Where
// the node cannot run the script (no terminal, no mktemp, a full temporary directory), the commands run one at a time
// as Run does.
func (r *Runner) RunBatch(ctx context.Context, items []cephcmd.BatchItem, deliver func(i int, out cephcmd.Output, err error)) error {
	var plan []plannedItem
	for i, it := range items {
		argv := it.Vector.Words()
		if !validVector(argv) {
			deliver(i, cephcmd.Output{}, fmt.Errorf("sshrunner: only the reads of ceph of the table run in a batch: %w", cephcmd.ErrNotAllowed))
			continue
		}
		remote, err := r.command(argv)
		if err != nil {
			deliver(i, cephcmd.Output{}, err)
			continue
		}
		lim := it.Limits
		if lim.MaxBytes <= 0 {
			// the script cuts the answer of each command: no limit is the largest of the table
			lim.MaxBytes = maxBatchBytes
		}
		plan = append(plan, plannedItem{i, remote, lim})
	}
	if len(plan) == 0 {
		return nil
	}
	// what runs alone, after the batch and with none of its places: a command whose answer may hold a secret is never put
	// in a file on the node, and what the batch did not run when the node cannot run batches
	var alone []int
	var inBatch []int
	for k, p := range plan {
		if sensitiveVector(items[p.index].Vector.Words()) {
			alone = append(alone, k)
		} else {
			inBatch = append(inBatch, k)
		}
	}
	var notRun []int
	if len(inBatch) > 0 {
		if r.noBatch.Load() || r.noFile() {
			alone = append(alone, inBatch...)
		} else {
			var err error
			notRun, err = r.runPlanned(ctx, plan2(plan, inBatch), func(k int, out cephcmd.Output, err error) {
				if err == nil && noRoom(out) {
					// the disk of the node is full: by itself, where it is read without a file for its error output
					r.setNoFile(noFileFor)
					alone = append(alone, inBatch[k])
					return
				}
				deliver(plan[inBatch[k]].index, out, err)
			})
			if err != nil {
				return err
			}
			for i := range notRun {
				notRun[i] = inBatch[notRun[i]]
			}
		}
	}
	for _, k := range notRun {
		if r.noBatch.Load() && ctx.Err() == nil {
			// The node cannot run the script: the rest runs as it always did.
			alone = append(alone, k)
			continue
		}
		deliver(plan[k].index, cephcmd.Output{}, cephcmd.ErrNotRun)
	}
	for _, k := range alone {
		out, err := r.Run(ctx, items[plan[k].index].Vector, plan[k].limits)
		deliver(plan[k].index, out, err)
	}
	return nil
}

// plan2 are the commands of plan at the indexes of keep, for runPlanned.
func plan2[T any](plan []T, keep []int) []T {
	out := make([]T, len(keep))
	for i, k := range keep {
		out[i] = plan[k]
	}
	return out
}

// runPlanned runs the commands in one batch, holding the places of a batch until it has ended, and returns the indexes
// (of its argument) of those that were not run.
func (r *Runner) runPlanned(ctx context.Context, plan []plannedItem, deliver func(k int, out cephcmd.Output, err error)) ([]int, error) {
	// The reads of the gate of a change have a lane of their own: the places of the batches and the processes may all be
	// taken by the refresh of a page, and a change has 20 s from its first read to its send.
	lane, free := r.bulkLane, r.bulkRelease
	if cephcmd.IsForChange(ctx) {
		lane, free = r.changeLane, func() { <-r.change }
	}
	if err := lane(ctx); err != nil {
		return nil, err
	}
	release := free
	defer func() { release() }()
	lease, err := r.connected(ctx)
	if err != nil {
		for k := range plan {
			deliver(k, cephcmd.Output{}, err)
		}
		return nil, nil
	}
	remotes := make([][]string, len(plan))
	limits := make([]cephcmd.Limits, len(plan))
	for k, p := range plan {
		remotes[k], limits[k] = p.remote, p.limits
	}
	notRun, forced := r.execBatch(ctx, lease, remotes, limits, deliver)
	if forced {
		// The session was closed with a command that may still run: its place stays taken until the script of the node
		// has had the time to end it.
		release = func() { time.AfterFunc(killGrace, free) }
	}
	return notRun, nil
}

// batchesOff records that this connection's node cannot run batches, and says so once (in the log and in Info).
func (r *Runner) batchesOff(why string) {
	if why == "" {
		why = "the node cannot run the batch script"
	}
	r.mu.Lock()
	first := r.batchOff == ""
	r.batchOff = why
	notice := r.notice
	r.mu.Unlock()
	r.noBatch.Store(true)
	if first && notice != nil {
		notice("batches of commands are off for this connection, every command runs in its own SSH session: " + why)
	}
}

// sensitiveVector says whether argv is a command of the table that is marked Sensitive: its answer may hold secrets.
func sensitiveVector(argv []string) bool {
	spec, ok := specOf(argv)
	return ok && spec.Sensitive
}

// bulkLane takes the place of a batch or a tool command among the MaxBulk, and then one of the MaxProcesses. A place is
// kept until the processes of the work are known to have ended.
func (r *Runner) bulkLane(ctx context.Context) error {
	select {
	case r.bulk <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := r.procLane(ctx); err != nil {
		<-r.bulk
		return err
	}
	return nil
}

func (r *Runner) changeLane(ctx context.Context) error {
	select {
	case r.change <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runner) procLane(ctx context.Context) error {
	select {
	case r.procs <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runner) bulkRelease() {
	<-r.procs
	<-r.bulk
}

// frame states of the batch sink
const (
	seekStart = iota
	inBody
	inTrailer
	inStderr
)

// maxJunk is how much text that is no frame is put up with between two frames (the notes of a shell on the ends of
// jobs, mostly) before the session is taken for garbled.
const maxJunk = 64 << 10

type batchResult struct {
	k   int
	out cephcmd.Output
	err error
}

// batchSink splits what the batch script prints into the answers of the commands. A standard output is whatever lies
// between the start line and the end line of the same nonce and index, and nothing in it is taken for a frame: the
// runner's nonce is not known to the commands. Memory is bounded by the limits of each command.
type batchSink struct {
	marker  []byte // "\n<nonce> "
	items   int
	limits  []cephcmd.Limits
	results chan<- batchResult
	touch   func()

	mu     sync.Mutex
	next   int
	state  int
	buf    []byte // bytes not yet taken
	gzip   bool
	body   bytes.Buffer
	over   bool // the body went beyond its bound: not kept
	exit   int
	flags  string
	need   int // bytes of standard error still to come
	stderr bytes.Buffer
	junk   int
	// nobatch: the node said that it cannot run batches. broken: the stream is no valid frame sequence. seen: a start
	// line came.
	nobatch, broken, seen bool
	// refused: a frame said that the node could not keep an answer (flag N); reason says why, as the node told.
	refused bool
	reason  string
}

// unusable says that the node cannot run batches, and why.
func (s *batchSink) unusable() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nobatch || s.refused, s.reason
}

func (s *batchSink) failed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nobatch || s.broken
}

// Write never fails: a sink that fails would end the session with the write error instead of its cause.
func (s *batchSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nobatch || s.broken {
		return len(p), nil
	}
	s.buf = append(s.buf, p...)
	for s.step() {
	}
	if s.touch != nil {
		s.touch()
	}
	return len(p), nil
}

func (s *batchSink) mark(kind string) []byte {
	return append(append(bytes.Clone(s.marker), strconv.Itoa(s.next)+" "...), kind...)
}

// step takes one piece of s.buf; false when more bytes are needed.
func (s *batchSink) step() bool {
	switch s.state {
	case seekStart:
		if s.next >= s.items {
			s.junk += len(s.buf)
			s.buf = s.buf[:0]
			if s.junk > maxJunk {
				s.broken = true
			}
			return false
		}
		mark := s.mark("")
		i := bytes.Index(s.buf, mark)
		if i < 0 {
			keep := len(mark) + 8
			if len(s.buf) > keep {
				s.junk += len(s.buf) - keep
				s.buf = append(s.buf[:0], s.buf[len(s.buf)-keep:]...)
			}
			if s.junk > maxJunk {
				s.broken = true
			}
			return false
		}
		rest := s.buf[i+len(mark):]
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			if len(rest) > 64 {
				s.broken = true
			}
			s.buf = append(s.buf[:0], s.buf[i:]...)
			return false
		}
		switch line := string(rest[:nl]); {
		case line == "S 0" || line == "S 1":
			s.gzip = line == "S 1"
		case len(line) >= 1 && line[0] == 'N':
			s.nobatch = true
			switch {
			case strings.Contains(line, "mktemp"):
				s.reason = "the node could not make a temporary file"
			case strings.Contains(line, "notty"):
				s.reason = "the node gave the script no terminal whose output it could make raw"
			default:
				s.reason = reasonText(line)
			}
			return false
		default:
			s.broken = true
			return false
		}
		s.seen, s.state, s.over = true, inBody, false
		s.body.Reset()
		s.buf = append(s.buf[:0], rest[nl+1:]...)
		return true
	case inBody:
		end := s.mark("E ")
		if i := bytes.Index(s.buf, end); i >= 0 {
			s.takeBody(s.buf[:i])
			s.buf = append(s.buf[:0], s.buf[i+len(end):]...)
			s.state = inTrailer
			return true
		}
		// What may be the start of the end line stays; the rest is body.
		keep := len(end) - 1
		if cut := len(s.buf) - keep; cut > 0 {
			s.takeBody(s.buf[:cut])
			s.buf = append(s.buf[:0], s.buf[cut:]...)
		}
		return false
	case inTrailer:
		nl := bytes.IndexByte(s.buf, '\n')
		if nl < 0 {
			if len(s.buf) > 64 {
				s.broken = true
			}
			return false
		}
		var elen int
		if _, err := fmt.Sscanf(string(s.buf[:nl]), "%d %s %d", &s.exit, &s.flags, &elen); err != nil || elen < 0 || elen > 65536 {
			s.broken = true
			return false
		}
		s.buf = append(s.buf[:0], s.buf[nl+1:]...)
		s.need = elen
		s.stderr.Reset()
		s.state = inStderr
		return true
	default: // inStderr
		take := min(len(s.buf), s.need)
		if room := int(s.limits[s.next].MaxStderrBytes) - s.stderr.Len(); room > 0 {
			s.stderr.Write(s.buf[:min(take, room)])
		}
		s.need -= take
		s.buf = append(s.buf[:0], s.buf[take:]...)
		if s.need > 0 {
			return false
		}
		s.finish()
		return true
	}
}

// takeBody keeps what the bound of the command allows. The bound is its limit and one byte (the node cuts there), and for
// a gzip stream a little more.
func (s *batchSink) takeBody(b []byte) {
	bound := int(s.limits[s.next].MaxBytes) + 1
	if s.gzip {
		bound += 1 << 10
	}
	if s.over || s.body.Len()+len(b) > bound {
		s.over = true
		return
	}
	s.body.Write(b)
}

// reasonText is a line of what the node said, safe and short for a message.
func reasonText(line string) string {
	b := make([]byte, 0, 120)
	for i := 0; i < len(line) && len(b) < 120; i++ {
		if c := line[i]; c >= 0x20 && c < 0x7f {
			b = append(b, c)
		}
	}
	return string(b)
}

// finish turns the frame into the result of command s.next.
func (s *batchSink) finish() {
	k, lim := s.next, s.limits[s.next]
	s.next++
	s.state = seekStart
	res := batchResult{k: k}
	defer func() { s.results <- res }()
	if s.flags == "N" {
		s.refused = true
		s.reason = "the node could not keep the answer of a command in a temporary file"
		if line, _, _ := strings.Cut(s.stderr.String(), "\n"); line != "" {
			s.reason += ": " + reasonText(line)
		}
		res.err = cephcmd.ErrNotRun
		return
	}
	if s.flags == "T" {
		res.err = fmt.Errorf("the command hit its time limit on the node: %w", context.DeadlineExceeded)
		return
	}
	stdout := s.body.Bytes()
	if s.gzip && !s.over {
		zr, err := gzip.NewReader(bytes.NewReader(stdout))
		var plain []byte
		if err == nil {
			plain, err = io.ReadAll(io.LimitReader(zr, lim.MaxBytes+2))
		}
		if err != nil && int64(len(plain)) <= lim.MaxBytes {
			// The node's gzip failed on its own: nothing is known of the answer, and the command can run by itself.
			res.err = cephcmd.ErrNotRun
			return
		}
		stdout = plain
	}
	if s.over || int64(len(stdout)) > lim.MaxBytes {
		res.err = cephcmd.ErrOutputTooLarge
		return
	}
	res.out = cephcmd.Output{Stdout: bytes.Clone(stdout), Stderr: bytes.Clone(s.stderr.Bytes()), ExitCode: s.exit}
}

// execBatch runs the commands in one session and delivers each as it ends. It returns the indexes of the commands that
// were not run, and whether the session was closed while a command may still have been running.
func (r *Runner) execBatch(ctx context.Context, lease *sshaccess.Lease, remotes [][]string, limits []cephcmd.Limits, deliver func(k int, out cephcmd.Output, err error)) (notRun []int, forced bool) {
	// A stop of the connection ends the run too.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go func() {
		select {
		case <-r.life.Done():
			stop(ErrClosed)
		case <-ctx.Done():
		}
	}()
	all := func(from int, err error) {
		for k := from; k < len(remotes); k++ {
			deliver(k, cephcmd.Output{}, err)
		}
	}
	// A command that ran out of time may have to wait for the liveness of the node: it gives its place back before.
	giveBack := func() {}
	end := func(ctx context.Context, lease *sshaccess.Lease, err error) error {
		giveBack()
		return r.ended(ctx, lease, err)
	}
	select {
	case r.sessions <- struct{}{}:
		giveBack = sync.OnceFunc(func() { <-r.sessions })
		defer giveBack()
	case <-ctx.Done():
		all(0, end(ctx, lease, context.Cause(ctx)))
		return nil, false
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		all(0, err)
		return nil, false
	}
	id := hex.EncodeToString(nonce[:])
	results := make(chan batchResult, len(remotes)+1)
	sink := &batchSink{marker: []byte("\n" + id + " "), items: len(remotes), limits: limits, results: results}
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	sink.touch = func() { last.Store(time.Now().UnixNano()) }
	stdin, input := io.Pipe()
	defer func() { _ = input.Close() }()
	argv := []string{"sh", "-c", batchScript, "omniview-ceph", id}
	for k, remote := range remotes {
		argv = append(argv, nodeSeconds(limits[k].Timeout), strconv.FormatInt(limits[k].MaxBytes, 10), strconv.Itoa(len(remote)))
		argv = append(argv, remote...)
	}
	sctx, closeSession := context.WithCancel(context.WithoutCancel(ctx))
	defer closeSession()
	session, err := sshshell.Start(sctx, lease.Client(), &sshshell.Options{Stdin: stdin, Output: sink, Term: "dumb", Command: argv, Rows: 24, Columns: 200})
	if err != nil {
		all(0, end(ctx, lease, err))
		return nil, false
	}
	defer func() { _ = session.Close() }()
	type result struct {
		exit sshshell.Exit
		err  error
	}
	done := make(chan result, 1)
	go func() {
		exit, err := session.Wait()
		done <- result{exit, err}
	}()
	delivered := 0
	take := func(res batchResult) {
		if errors.Is(res.err, cephcmd.ErrNotRun) {
			notRun = append(notRun, res.k)
		} else {
			deliver(res.k, res.out, res.err)
		}
		delivered++
	}
	drain := func() {
		for {
			select {
			case res := <-results:
				take(res)
			default:
				return
			}
		}
	}
	// the end of the session that is not a result: what the undelivered commands get
	rest := func(err error) {
		for k := delivered; k < len(remotes); k++ {
			if err == nil {
				notRun = append(notRun, k)
			} else {
				deliver(k, cephcmd.Output{}, err)
			}
		}
	}
	defer func() {
		if bad, why := sink.unusable(); bad {
			r.batchesOff(why)
		}
	}()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for delivered < len(remotes) {
		select {
		case res := <-results:
			take(res)
		case res := <-done:
			drain()
			switch {
			case delivered == len(remotes):
			case res.err != nil && !sink.failed():
				rest(end(ctx, lease, res.err))
				// The connection is gone: the node ends the command with the hangup, a moment later.
				return notRun, true
			case ctx.Err() != nil:
				rest(end(ctx, lease, context.Cause(ctx)))
			default:
				sink.mu.Lock()
				seen := sink.seen
				sink.mu.Unlock()
				if !seen {
					r.batchesOff("the batch script did not start on the node")
				}
				rest(nil)
			}
			return notRun, false
		case <-ctx.Done():
			// ^C on the terminal ends the running command and the script, as for a single command.
			go func() { _, _ = input.Write([]byte{3}) }()
			select {
			case <-done:
			case <-time.After(interruptGrace):
				forced = true
			}
			drain()
			rest(end(ctx, lease, context.Cause(ctx)))
			return nil, forced
		case <-tick.C:
			idle := time.Since(time.Unix(0, last.Load()))
			limit := 2 * time.Minute
			if t := limits[delivered].Timeout; t > 0 {
				limit = t
			}
			if idle <= limit+stallSlack {
				continue
			}
			// The node is silent beyond the limit of the running command: it is gone, or cannot end the command. A command
			// that cannot be ended must not hold the others for ever: the session ends and the rest runs by itself.
			go func() { _, _ = input.Write([]byte{3}) }()
			closeSession()
			_ = session.Close()
			giveBack()
			if answered, busy := r.lateAnswer(lease); answered {
				late := error(context.DeadlineExceeded)
				if busy {
					late = fmt.Errorf("%w: %w", cephcmd.ErrUploading, context.DeadlineExceeded)
				}
				deliver(delivered, cephcmd.Output{}, fmt.Errorf("the command did not end at its time limit: %w", late))
				delivered++
				rest(nil)
				return notRun, true
			}
			rest(transport(errors.New("the node did not answer within the time limit of the command")))
			return nil, true
		}
	}
	// every command has a result: the script ends by itself
	select {
	case <-done:
	case <-time.After(interruptGrace):
		forced = true
	}
	return nil, forced
}

func nodeSeconds(timeout time.Duration) string {
	if timeout <= 0 {
		return "0"
	}
	return strconv.Itoa(int((timeout + time.Second - 1) / time.Second))
}
