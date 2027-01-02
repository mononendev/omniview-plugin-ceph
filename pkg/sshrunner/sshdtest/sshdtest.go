//go:build !windows

// Package sshdtest is an SSH server in the process of a test that runs the command it is asked for with the local sh,
// against a fake `ceph`: the real remote script and quoting, a cluster that the test controls. Kube is the same for the
// toolbox of a Rook cluster: a Kubernetes API server whose pods run the exec requests here. It is for tests only.
package sshdtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"

	"github.com/omniviewdev/systems-broker/pkg/sshsection"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// Node is an SSH server in this process that serves one account and runs the command it is asked for with the
// local sh, against a fake `ceph`: the real remote script, the real quoting, a controllable cluster. It has no
// terminal, so a hangup is what the server does when the client closes the session while the command runs: it signals
// the process group, which is what sshd does when the pty goes away.
type Node struct {
	fake
	replyDelay atomic.Int64
	// Requests counts the requests of the connection itself (keepalive), answered or not.
	Requests  atomic.Int64
	onCommand atomic.Pointer[func(command string) Fate]
	ln        net.Listener
	Port      int
	signer    ssh.Signer
	client    ssh.PublicKey

	Conns   atomic.Int64
	Started atomic.Int64
	// Channels, PtyReqs and ExecReqs count the session channels opened and the two requests that each wants a reply
	// before the command runs: each is one round trip of the client.
	Channels, PtyReqs, ExecReqs atomic.Int64
	// BytesOut counts what the commands printed that went to the client.
	BytesOut atomic.Int64
	link     atomic.Pointer[Link]
	open     atomic.Int64
	// RefusePTY answers a request for a terminal with a refusal, as a key with the no-pty option does.
	RefusePTY atomic.Bool
	vanished  atomic.Bool
	muted     atomic.Bool
	noTTY     atomic.Bool
	noGzip    atomic.Bool
	fileLimit atomic.Int64
	Hangups   atomic.Int64
	// SessionLimit, when positive, is MaxSessions of this sshd: the channel of a session beyond it on one connection is refused.
	SessionLimit atomic.Int64
	// DropAfter closes the TCP connection once a command printed this many bytes; zero is never.
	DropAfter atomic.Int64

	mu     sync.Mutex
	active map[net.Conn]bool
}

func Status(fsid string) string {
	return `{"fsid":"` + fsid + `","health":{"status":"HEALTH_OK","checks":{}},"election_epoch":3,"quorum":[0],"quorum_names":["a"],` +
		`"monmap":{"epoch":1,"num_mons":1,"min_mon_release_name":"squid"},` +
		`"osdmap":{"epoch":5,"num_osds":0,"num_up_osds":0,"num_in_osds":0,"num_remapped_pgs":0},` +
		`"pgmap":{"pgs_by_state":[],"num_pgs":0,"num_pools":0,"num_objects":0,"data_bytes":0,"bytes_used":0,"bytes_avail":0,"bytes_total":0}}`
}

const fakeCeph = `#!/bin/sh
echo "$$" > "$FAKE/pid"
echo "$@" >> "$FAKE/calls"
echo "$(date +%s%N) $*" >> "$FAKE/stamps"
echo "+ $$" >> "$FAKE/procs"
trap 'echo "- $$" >> "$FAKE/procs"' EXIT
if [ -f "$FAKE/sleep" ]; then sleep "$(cat "$FAKE/sleep")" & echo "$!" > "$FAKE/child"; wait "$!"; fi
if [ -f "$FAKE/rules" ]; then
  while IFS='	' read -r pat act arg; do
    case " $* " in
      *"$pat"*)
        case "$act" in
          sleep) sleep "$arg" ;;
          hang) sleep 100000 ;;
          exit) echo "Error: $pat failed" >&2; exit "$arg" ;;
          big) head -c "$arg" /dev/zero | tr '\0' 'x'; exit 0 ;;
          needsfile) if [ -f "/proc/$$/fd/2" ]; then echo x >&2; exit 120; fi; echo '{"ok":1}'; exit 0 ;;
          errbig) head -c 100000 /dev/zero | tr '\\0' e >&2; exit 1 ;;
          cat) cat "$arg"; exit 0 ;;
          out) printf '%b' "$arg"; exit 0 ;;
          rand) head -c "$arg" /dev/urandom | od -An -v -tx1 | tr -d ' \n'; exit 0 ;;
          ignore) trap '' TERM ALRM HUP INT; sleep 100000 ;;
        esac
        break ;;
    esac
  done < "$FAKE/rules"
fi
if [ -f "$FAKE/big" ]; then head -c "$(cat "$FAKE/big")" /dev/zero | tr '\0' 'x'; exit 0; fi
if [ -f "$FAKE/fail" ]; then echo "Error EACCES: access denied" >&2; exit 13; fi
if [ -f "$FAKE/exit" ]; then cat "$FAKE/stderr" >&2; exit "$(cat "$FAKE/exit")"; fi
case " $* " in
  *" status "*) f=status ;;
  *" osd dump "*) f=osd_dump ;;
  *" osd crush dump "*) f=osd_crush_dump ;;
  *" osd tree "*) f=osd_tree ;;
  *) f= ;;
esac
if [ -n "$f" ]; then
  n=$(cat "$FAKE/n_$f" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$FAKE/n_$f"
  if [ -f "$FAKE/$f.$n.json" ]; then cat "$FAKE/$f.$n.json"; exit 0; fi
fi
if [ -n "$f" ] && [ -f "$FAKE/$f.json" ]; then cat "$FAKE/$f.json"; else echo '{}'; fi
`

func NewNode(t *testing.T, fsid string, client ssh.PublicKey) *Node {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	dir := fakeDir(t, fsid)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	n := &Node{fake: fake{t: t, dir: dir}, ln: ln, Port: ln.Addr().(*net.TCPAddr).Port, signer: signer, client: client, active: map[net.Conn]bool{}}
	go n.accept()
	t.Cleanup(n.Stop)
	return n
}

// fake is the directory of a fake ceph and the test it belongs to.
type fake struct {
	t   *testing.T
	dir string
}

// fakeDir is the directory of a fake ceph: bin/ceph, the answer of `status` with the fsid, and the files that steer it.
func fakeDir(t *testing.T, fsid string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "ceph"), []byte(fakeCeph), 0o755); err != nil {
		t.Fatal(err)
	}
	// df answers from the file df of the node when there is one, as a node whose disk is full does
	if err := os.WriteFile(filepath.Join(bin, "df"), []byte("#!/bin/sh\nif [ -f \"$FAKE/df\" ]; then cat \"$FAKE/df\"; else exec /usr/bin/env -i /bin/df \"$@\"; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// `cephadm shell [--fsid F] -- ceph ...` runs the fake ceph
	if err := os.WriteFile(filepath.Join(bin, "cephadm"), []byte("#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done; shift; exec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(Status(fsid)), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (n *fake) Set(name, value string) {
	n.t.Helper()
	if err := os.WriteFile(filepath.Join(n.dir, name), []byte(value), 0o644); err != nil {
		n.t.Fatal(err)
	}
}

func (n *fake) Unset(name string) { _ = os.Remove(filepath.Join(n.dir, name)) }

func (n *fake) Calls() []string {
	raw, _ := os.ReadFile(filepath.Join(n.dir, "calls"))
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// Dir is the directory of the fake ceph: its bin, and the files that steer it.
func (n *fake) Dir() string { return n.dir }

// Stamps are the commands of the fake ceph with the time each started, in nanoseconds of the clock of this computer.
func (n *fake) Stamps() []string {
	raw, _ := os.ReadFile(filepath.Join(n.dir, "stamps"))
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// MaxConcurrent is the most fake ceph processes that ran at the same time, by the log they keep.
func (n *fake) MaxConcurrent() int {
	raw, _ := os.ReadFile(filepath.Join(n.dir, "procs"))
	cur, most := 0, 0
	for _, l := range strings.Split(string(raw), "\n") {
		switch {
		case strings.HasPrefix(l, "+"):
			cur++
			most = max(most, cur)
		case strings.HasPrefix(l, "-"):
			cur--
		}
	}
	return most
}

// Running is how many fake ceph processes are alive now, by the log they keep (a killed one never logs its end: use
// Alive on PID for those).
func (n *fake) Running() int {
	raw, _ := os.ReadFile(filepath.Join(n.dir, "procs"))
	live := map[string]bool{}
	for _, l := range strings.Split(string(raw), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		if f[0] == "+" {
			live[f[1]] = true
		} else {
			delete(live, f[1])
		}
	}
	c := 0
	for pid := range live {
		if p, err := strconv.Atoi(pid); err == nil && Alive(p) {
			c++
		}
	}
	return c
}

// pid is the process id of the last fake ceph; 0 when none ran.
func (n *fake) PID() int {
	raw, err := os.ReadFile(filepath.Join(n.dir, "pid"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid
}

// ChildPID is the process that the last fake ceph that slept started: it must end with its parent.
func (n *fake) ChildPID() int {
	b, err := os.ReadFile(filepath.Join(n.dir, "child"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// Vanish makes the node deaf to the client from now on, as a network that went away without a reset does: what the
// client sends does not reach the terminal, and the end of the connection is no hangup. Commands that start later are
// the ones affected.
func (n *Node) Vanish() { n.vanished.Store(true) }

// TmpDir is the temporary directory of the commands of the node.
func (n *Node) TmpDir() string {
	dir := filepath.Join(n.dir, "tmp")
	_ = os.MkdirAll(dir, 0o755)
	return dir
}

// TempFiles is how many files the commands left in the temporary directory.
func (n *Node) TempFiles() int {
	entries, _ := os.ReadDir(n.TmpDir())
	return len(entries)
}

// NoTempSpace makes the temporary directory refuse new files, as a full one does.
func (n *Node) NoTempSpace() { _ = os.Chmod(n.TmpDir(), 0o500) }

// NoGzip takes gzip away from the commands that start later, as on a node that has none.
func (n *Node) NoGzip() {
	dir := filepath.Join(n.dir, "tools")
	_ = os.MkdirAll(dir, 0o755)
	for _, from := range []string{"/usr/bin", "/bin"} {
		ents, _ := os.ReadDir(from)
		for _, e := range ents {
			switch e.Name() {
			case "gzip", "gunzip", "zcat", "pigz":
				continue
			}
			_ = os.Symlink(filepath.Join(from, e.Name()), filepath.Join(dir, e.Name()))
		}
	}
	n.noGzip.Store(true)
}

// FileLimit caps the size of the files that commands which start later write, in blocks of 512 bytes, as a disk that is
// nearly full does: a write beyond it fails with an error (the signal is ignored), the process goes on. Zero is none.
func (n *Node) FileLimit(blocks int) { n.fileLimit.Store(int64(blocks)) }

// Terminal gives the commands that start later a terminal again after NoTerminal.
func (n *Node) Terminal() { n.noTTY.Store(false) }

// NoTerminal makes the commands that start later run with no terminal at all, as on a node that gave the session no
// pty: the shell has no job control, and no ^C or hangup exists.
func (n *Node) NoTerminal() { n.noTTY.Store(true) }

func (n *Node) execWithoutTerminal(conn net.Conn, ch ssh.Channel, cmd *exec.Cmd) {
	w := &countingWriter{w: ch, n: n, conn: conn}
	cmd.Stdout, cmd.Stderr = w, w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// What the client sends is the command's standard input, bytes as they are: the broker is uploaded on it.
	if in, err := cmd.StdinPipe(); err == nil {
		go func() {
			_, _ = io.Copy(in, ch)
			_ = in.Close()
		}()
	}
	status := uint32(0)
	if err := cmd.Run(); err != nil {
		status = 127
		if exit, ok := err.(*exec.ExitError); ok {
			status = uint32(min(exit.ExitCode(), 255))
		}
	}
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ S uint32 }{status}))
	_ = ch.Close()
}

// SlowReplies delays the answers to the requests of the connection itself (keepalive) by d, as a full link does.
func (n *Node) SlowReplies(d time.Duration) { n.replyDelay.Store(int64(d)) }

// Mute stops the answers to the requests of the connection itself (keepalive), as a node that hangs does.
func (n *Node) Mute() { n.muted.Store(true) }

// ServeFixtures makes the fake ceph of the node answer every command of the read table from the recorded files of dir
// (see cephcmdtest): the answers of a whole cluster, over a real SSH connection.
func (n *Node) ServeFixtures(dir string) {
	n.t.Helper()
	type rule struct{ pattern, file string }
	var rs []rule
	for _, s := range cephcmd.Table() {
		if s.Program != "" || s.Change {
			continue
		}
		file := filepath.Join(dir, cephcmdtest.FileName(s, nil))
		if _, err := os.Stat(file); err != nil {
			continue
		}
		words := append(slices.Clone(s.Prefix), s.Args...)
		rs = append(rs, rule{" " + strings.Join(words, " ") + " ", file})
	}
	// the longest first: " status " is part of " balancer status "
	slices.SortStableFunc(rs, func(a, b rule) int { return len(b.pattern) - len(a.pattern) })
	var b strings.Builder
	for _, r := range rs {
		fmt.Fprintf(&b, "%s\tcat\t%s\n", r.pattern, r.file)
	}
	n.Set("rules", b.String())
}

// Link is a model of a slow link in front of the node: every reply that the client waits for is delayed by RTT, and
// what the commands print goes out no faster than BytesPerSecond (after RTT/2 for the first byte). Zero is none.
type Link struct {
	RTT            time.Duration
	BytesPerSecond int64
}

// SetLink puts the link in front of the replies and the output of the node.
func (n *Node) SetLink(l Link) { n.link.Store(&l) }

func (n *Node) wait() {
	if l := n.link.Load(); l != nil && l.RTT > 0 {
		time.Sleep(l.RTT)
	}
}

// Round trips counted: sessions are 3 each (channel, pty, exec).
func (n *Node) RoundTrips() int64 { return n.Channels.Load() + n.PtyReqs.Load() + n.ExecReqs.Load() }

// DropConns closes every SSH connection from the server side, as a network that goes away does.
func (n *Node) DropConns() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for c := range n.active {
		_ = c.Close()
	}
}

func Alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func (n *Node) PubLine() string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(n.signer.PublicKey())))
}

// stop closes the listener and every connection.
func (n *Node) Stop() {
	_ = n.ln.Close()
	n.mu.Lock()
	for c := range n.active {
		_ = c.Close()
	}
	n.mu.Unlock()
}

func (n *Node) accept() {
	for {
		c, err := n.ln.Accept()
		if err != nil {
			return
		}
		n.Conns.Add(1)
		n.mu.Lock()
		n.active[c] = true
		n.mu.Unlock()
		go n.serve(c)
	}
}

// Fate is what a command that arrives on the node comes to.
type Fate int

const (
	// FateRun runs the command with the shell.
	FateRun Fate = iota
	// FateFail answers with exit status 1 and no output, without running it.
	FateFail
	// FateHang never answers.
	FateHang
)

// OnCommand decides, for each later command, whether it runs, fails or hangs: a node whose one kind of command goes wrong.
func (n *Node) OnCommand(decide func(command string) Fate) { n.onCommand.Store(&decide) }

// OpenSessions is the number of commands that run now.
func (n *Node) OpenSessions() int { return int(n.open.Load()) }

// OpenConns is the number of SSH connections that are still open.
func (n *Node) OpenConns() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.active)
}

func (n *Node) serve(c net.Conn) {
	defer func() {
		n.mu.Lock()
		delete(n.active, c)
		n.mu.Unlock()
	}()
	config := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if string(key.Marshal()) == string(n.client.Marshal()) {
			return nil, nil
		}
		return nil, fmt.Errorf("unknown key")
	}}
	config.AddHostKey(n.signer)
	conn, chans, reqs, err := ssh.NewServerConn(c, config)
	if err != nil {
		_ = c.Close()
		return
	}
	defer func() { _ = conn.Close() }()
	go func() {
		for req := range reqs {
			n.Requests.Add(1)
			if req.WantReply && !n.muted.Load() {
				if d := time.Duration(n.replyDelay.Load()); d > 0 {
					time.Sleep(d)
				}
				_ = req.Reply(false, nil)
			}
		}
	}()
	var held atomic.Int64
	for newChannel := range chans {
		if limit := n.SessionLimit.Load(); limit > 0 && newChannel.ChannelType() == "session" && held.Load() >= limit {
			go func() { n.wait(); _ = newChannel.Reject(ssh.ResourceShortage, "open failed") }()
			continue
		}
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "no")
			continue
		}
		n.Channels.Add(1)
		n.wait()
		ch, requests, err := newChannel.Accept()
		if err != nil {
			return
		}
		held.Add(1)
		go func() { defer held.Add(-1); n.session(c, ch, requests) }()
	}
}

// countingWriter drops the connection after DropAfter bytes.
type countingWriter struct {
	w    io.Writer
	n    *Node
	conn net.Conn
	sent int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	if l := c.n.link.Load(); l != nil {
		if c.sent == 0 {
			time.Sleep(l.RTT / 2)
		}
		if l.BytesPerSecond > 0 {
			time.Sleep(time.Duration(int64(len(p)) * int64(time.Second) / l.BytesPerSecond))
		}
	}
	k, err := c.w.Write(p)
	c.n.BytesOut.Add(int64(k))
	c.sent += int64(k)
	if limit := c.n.DropAfter.Load(); limit > 0 && c.sent >= limit {
		_ = c.conn.Close()
	}
	return k, err
}

func (n *Node) session(conn net.Conn, ch ssh.Channel, requests <-chan *ssh.Request) {
	defer func() { _ = ch.Close() }()
	for req := range requests {
		switch req.Type {
		case "pty-req":
			n.PtyReqs.Add(1)
			n.wait()
			_ = req.Reply(!n.RefusePTY.Load(), nil)
		case "env", "window-change":
			_ = req.Reply(true, nil)
		case "exec":
			var payload struct{ Command string }
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
				_ = req.Reply(false, nil)
				continue
			}
			n.ExecReqs.Add(1)
			n.wait()
			_ = req.Reply(true, nil)
			n.Started.Add(1)
			n.open.Add(1)
			go func() { defer n.open.Add(-1); n.exec(conn, ch, payload.Command) }()
		default:
			_ = req.Reply(false, nil)
		}
	}
}

// exec runs the command the way sshd does for a session with a terminal: the command is the leader of a session of
// its own with a pseudo terminal, the bytes that the client sends go to the terminal (so ^C is the line discipline's
// to turn into SIGINT for the foreground group), and when the client closes the channel while the command runs the
// terminal is closed, which makes the kernel send the hangup to the session leader and nobody else.
func (n *Node) exec(conn net.Conn, ch ssh.Channel, command string) {
	if hook := n.onCommand.Load(); hook != nil {
		switch (*hook)(command) {
		case FateFail:
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
			_ = ch.Close()
			return
		case FateHang:
			// Until the client closes the channel or the connection ends.
			_, _ = io.Copy(io.Discard, ch)
			return
		}
	}
	if blocks := n.fileLimit.Load(); blocks > 0 {
		command = "trap '' XFSZ; ulimit -f " + strconv.FormatInt(blocks, 10) + "; " + command
	}
	cmd := exec.Command("sh", "-c", command)
	path := filepath.Join(n.dir, "bin") + ":/usr/bin:/bin"
	if n.noGzip.Load() {
		path = filepath.Join(n.dir, "bin") + ":" + filepath.Join(n.dir, "tools")
	}
	cmd.Env = []string{"PATH=" + path, "FAKE=" + n.dir, "HOME=" + n.dir, "TMPDIR=" + n.TmpDir()}
	if n.noTTY.Load() {
		n.execWithoutTerminal(conn, ch, cmd)
		return
	}
	ptmx, err := startOnTerminal(cmd)
	if err != nil {
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ S uint32 }{127}))
		_ = ch.Close()
		return
	}
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(&countingWriter{w: ch, n: n, conn: conn}, ptmx)
	}()
	var finished atomic.Bool
	go func() {
		// What the client sends is typed at the terminal. The channel ending while the command runs is the hangup.
		if n.vanished.Load() {
			_, _ = io.Copy(io.Discard, ch)
			return
		}
		_, _ = io.Copy(ptmx, ch)
		if !finished.Load() {
			n.Hangups.Add(1)
			_ = ptmx.Close()
		}
	}()
	err = cmd.Wait()
	finished.Store(true)
	// A process left on the terminal keeps its master open: sshd drains what is there and stops.
	// On a slow link the drain takes as long as the link needs for what is still in the terminal.
	drain := 300 * time.Millisecond
	if l := n.link.Load(); l != nil {
		drain += l.RTT
		if l.BytesPerSecond > 0 {
			drain += time.Duration(int64(64<<10) * int64(time.Second) / l.BytesPerSecond)
		}
	}
	timer := time.AfterFunc(drain, func() { _ = ptmx.Close() })
	<-copied
	timer.Stop()
	_ = ptmx.Close()
	status := uint32(0)
	if exit, ok := err.(*exec.ExitError); ok {
		status = uint32(exit.ExitCode())
		if status > 255 {
			status = 255
		}
	}
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ S uint32 }{status}))
	_ = ch.Close()
}

// Cluster is the client side of a test: a key, the files of the ssh section, and the nodes.
type Cluster struct {
	t     *testing.T
	key   ssh.Signer
	Nodes []*Node
	// Pins replaces the pinned key of a node, by node name: a line of an authorized_keys file.
	Pins map[string]string
	// Extra is added to the ssh section as written.
	Extra string
	Hosts []string
	// Unpinned leaves the keys of the nodes out of host_keys: they are unknown until approved.
	Unpinned bool
	Dir      string
}

func NewCluster(t *testing.T) *Cluster {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "known_hosts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return &Cluster{t: t, key: signer, Pins: map[string]string{}, Dir: dir}
}

// add starts a node named name (a host name "<name>.test") of the cluster with the given fsid.
func (c *Cluster) Add(name, fsid string) *Node {
	n := NewNode(c.t, fsid, c.key.PublicKey())
	c.Nodes = append(c.Nodes, n)
	c.Hosts = append(c.Hosts, name+".test")
	return n
}

// Spec is the cluster as the plugin reads it from a file.
func (c *Cluster) Spec(mode connections.RunMode) connections.Spec {
	c.t.Helper()
	text := c.SectionYAML()
	section, err := sshsection.Parse([]byte(text))
	if err != nil {
		c.t.Fatalf("%v\n%s", err, text)
	}
	return connections.Spec{ID: "lab", File: "clusters.yaml", Hosts: c.Hosts, SSH: section, Run: connections.Run{Mode: mode}}
}

// SectionYAML is the ssh section of the cluster, as a cluster file holds it (without the key `ssh:`).
func (c *Cluster) SectionYAML() string {
	var nodes, pins strings.Builder
	for i, n := range c.Nodes {
		name := strings.TrimSuffix(c.Hosts[i], ".test")
		fmt.Fprintf(&nodes, "  %s: {address: 127.0.0.1, port: %d}\n", name, n.Port)
		line := n.PubLine()
		if pin, ok := c.Pins[name]; ok {
			line = pin
		}
		fmt.Fprintf(&pins, "  %s: [\"%s\"]\n", name, line)
	}
	text := fmt.Sprintf("user: tester\nagent: false\nidentity_files: [%s]\nssh_config: %s\nknown_hosts_files: [%s]\n%s",
		filepath.Join(c.Dir, "id_ed25519"), filepath.Join(c.Dir, "config"), filepath.Join(c.Dir, "known_hosts"), c.Extra)
	if !c.Unpinned {
		text += "host_keys:\n" + pins.String()
	}
	return text + "nodes:\n" + nodes.String()
}

// ClientKey is the public key the nodes accept.
func (c *Cluster) ClientKey() ssh.PublicKey { return c.key.PublicKey() }

// startOnTerminal starts cmd as the leader of a new session with a new pseudo terminal as its controlling terminal,
// and returns the master. The master is non-blocking, so that closing it while a read is waiting really closes it:
// that is the hangup.
func startOnTerminal(cmd *exec.Cmd) (*os.File, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = slave.Close() }()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	fd, err := unix.FcntlInt(master.Fd(), unix.F_DUPFD_CLOEXEC, 3)
	_ = master.Close()
	if err != nil {
		return nil, err
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	ptmx := os.NewFile(uintptr(fd), "ptmx")
	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	return ptmx, nil
}
