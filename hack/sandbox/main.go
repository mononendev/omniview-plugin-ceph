// Command sandbox runs the SSH transport of the plugin against one real Ceph cluster: every command of the table, the
// analyses that the views' actions serve, the end of a remote command on cancel, timeout and limit (checked with ps on
// the node), failover, and one connection for the whole run. It changes nothing on the cluster: it runs only what the
// plugin runs, plus `ps` and `pgrep` for the check of the remote processes.
//
// It accepts only a loopback IP address. It reads no keyring, never prints output of ceph beyond sizes and counts, and
// uses no agent (SSH_AUTH_SOCK must be empty) and no file of the home directory: the identity file, the known-hosts
// file and the ssh_config are named below and live in a temporary directory.
//
//	SSH_AUTH_SOCK= SANDBOX_HOST=<host> SANDBOX_IDENTITY=<private key> go run ./hack/sandbox
//
// Environment:
//
//	SANDBOX_HOST      the node that runs ceph (required)
//	SANDBOX_HOST2     a second node of the same cluster, for the failover check (optional)
//	SANDBOX_PORT      the SSH port (default 22)
//	SANDBOX_USER      the SSH account (default root)
//	SANDBOX_IDENTITY  the private key file of the account (required: no agent is used)
//	SANDBOX_MODE      plain (default) or cephadm
//	SANDBOX_CEPHX     the cephx user, as `run.user` (default: client.admin)
//	SANDBOX_TRUST     the fingerprint to approve, after a first run printed the offered key
//
// SANDBOX_TRANSPORT=rook runs the checks in the toolbox of a Rook cluster instead: see rook.go.
//
// The exit status is 0 when every check passed, 1 when one failed, 3 when a host key waits for approval.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/omniviewdev/systems-broker/pkg/sshsection"
	"github.com/omniviewdev/systems-broker/pkg/sshshell"

	"github.com/mononendev/omniview-plugin-ceph/pkg/analysis"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

var failed bool

func check(name string, err error, detail ...any) {
	if err != nil {
		failed = true
		fmt.Printf("FAIL  %-34s %v\n", name, err)
		walk(err, 1)
		return
	}
	fmt.Printf("ok    %-34s %s\n", name, fmt.Sprint(detail...))
}

// walk prints the chain of causes of an error, one line each: a failure that says only "runner failed" is told apart by it.
func walk(err error, depth int) {
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		if e := u.Unwrap(); e != nil {
			fmt.Printf("      %*s%T: %v\n", depth*2, "", e, e)
			walk(e, depth+1)
		}
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			fmt.Printf("      %*s%T: %v\n", depth*2, "", e, e)
			walk(e, depth+1)
		}
	}
}

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func main() {
	start := run
	if os.Getenv("SANDBOX_TRANSPORT") == "rook" {
		start = runRook
	}
	if err := start(); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox:", err)
		os.Exit(2)
	}
	if failed {
		os.Exit(1)
	}
}

func run() error {
	host := os.Getenv("SANDBOX_HOST")
	identity := os.Getenv("SANDBOX_IDENTITY")
	if host == "" || identity == "" {
		return errors.New("SANDBOX_HOST and SANDBOX_IDENTITY are required")
	}
	for _, h := range []string{host, os.Getenv("SANDBOX_HOST2")} {
		if h != "" && !net.ParseIP(h).IsLoopback() {
			return errors.New("only a loopback IP address is allowed: this run is for a local sandbox")
		}
	}
	if os.Getenv("SSH_AUTH_SOCK") != "" {
		return errors.New("SSH_AUTH_SOCK must be empty: the run uses the identity file only")
	}
	dir, err := os.MkdirTemp("", "ceph-sandbox-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	for _, f := range []string{"known_hosts", "config"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
			return err
		}
	}
	port := env("SANDBOX_PORT", "22")
	nodes := fmt.Sprintf("  s1: {address: %q, port: %s}\n", host, port)
	hosts := []string{"s1.sandbox"}
	if h2 := os.Getenv("SANDBOX_HOST2"); h2 != "" {
		// The first node of the run is a port that refuses, so that the failover has something to do.
		nodes = "  s0: {address: 127.0.0.1, port: 1}\n" + nodes + fmt.Sprintf("  s2: {address: %q, port: %s}\n", h2, port)
		hosts = []string{"s0.sandbox", "s1.sandbox", "s2.sandbox"}
	}
	text := fmt.Sprintf("user: %s\nagent: false\nidentity_files: [%q]\nssh_config: %q\nknown_hosts_files: [%q]\nnodes:\n%s",
		env("SANDBOX_USER", "root"), identity, filepath.Join(dir, "config"), filepath.Join(dir, "known_hosts"), nodes)
	section, err := sshsection.Parse([]byte(text))
	if err != nil {
		return err
	}
	mode := connections.RunMode(env("SANDBOX_MODE", "plain"))
	cephx := os.Getenv("SANDBOX_CEPHX")
	cephx = strings.TrimPrefix(cephx, "client.")
	spec := connections.Spec{ID: "sandbox", File: "sandbox", Hosts: hosts, SSH: section, Run: connections.Run{Mode: mode, User: cephx}}
	acc, err := sshrunner.NewAccess(spec)
	if err != nil {
		return err
	}
	defer acc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	// Host key: shown on the first run, approved on the second, by the fingerprint the person compared.
	for _, n := range acc.NodeNames() {
		if n == "s0" {
			continue
		}
		state, err := acc.Check(ctx, n)
		if err != nil {
			return err
		}
		if state.HostKey != nil {
			if os.Getenv("SANDBOX_TRUST") != state.HostKey.Fingerprint {
				fmt.Printf("host key of %s: %s %s\ncompare on the node: %s\nrun again with SANDBOX_TRUST=%s\n", n, state.HostKey.Algorithm, state.HostKey.Fingerprint, state.HostKey.Verify, state.HostKey.Fingerprint)
				os.Exit(3)
			}
			if _, err := acc.Trust(ctx, n, state.HostKey.Fingerprint); err != nil {
				return err
			}
		}
	}

	runner, err := sshrunner.New(sshrunner.Options{Access: acc, Run: spec.Run})
	if err != nil {
		return err
	}
	defer func() { _ = runner.Close() }()
	probe, err := cluster.Probe(ctx, runner)
	check("probe: fsid and release", err, probe.FSID, " ", probe.Release)
	if err != nil {
		return nil
	}
	runner.SetFSID(probe.FSID)
	info := runner.Info()
	check("used node", nilIf(info.State == "connected", "state "+info.State), info.Node)
	if len(hosts) > 1 {
		check("failover: the refused node is skipped", nilIf(info.Node != "s0", "still on s0"), "uses ", info.Node)
	}

	// SANDBOX_ONLY_END runs only the proof that commands end on the node: for a host whose `ceph` is a stand-in, as in a
	// container with each login shell.
	if os.Getenv("SANDBOX_ONLY_END") == "" {
		commands(ctx, runner, probe.Release)
		views(ctx, runner, probe.FSID)
	}
	endOfRemote(ctx, runner, acc, spec, probe.FSID)
	state, err := acc.State(ctx, info.Node)
	check("one connection, leases", err, "sessions=", state.Sessions, " state=", state.State)
	return nil
}

func nilIf(ok bool, why string) error {
	if ok {
		return nil
	}
	return errors.New(why)
}

// commands runs every entry of the table once, with typed parameters taken from the cluster itself.
func commands(ctx context.Context, r cephcmd.Runner, release cephcmd.Release) {
	type step struct {
		name cephcmd.Name
		run  func() (int, error)
	}
	size := func(raw []byte) int { return len(raw) }
	decode := func(name cephcmd.Name, fn func() ([]byte, error)) step {
		return step{name, func() (int, error) { raw, err := fn(); return size(raw), err }}
	}
	steps := []step{
		decode(cephcmd.CmdStatus, func() ([]byte, error) { _, raw, err := cephcmd.Run(ctx, r, release, cephcmd.Status()); return raw, err }),
		decode(cephcmd.CmdHealthDetail, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.HealthDetail())
			return raw, err
		}),
		decode(cephcmd.CmdOSDDump, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.OSDDump())
			return raw, err
		}),
		decode(cephcmd.CmdOSDCrushDump, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.OSDCrushDump())
			return raw, err
		}),
		decode(cephcmd.CmdOSDTree, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.OSDTree(0))
			return raw, err
		}),
		decode(cephcmd.CmdOSDDFTree, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.OSDDFTree())
			return raw, err
		}),
		decode(cephcmd.CmdPGDumpBrief, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.PGDumpBrief())
			return raw, err
		}),
		decode(cephcmd.CmdPoolLsDetail, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.PoolLsDetail())
			return raw, err
		}),
		decode(cephcmd.CmdDFDetail, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.DFDetail())
			return raw, err
		}),
		decode(cephcmd.CmdPoolStats, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.PoolStats())
			return raw, err
		}),
		decode(cephcmd.CmdECProfileLs, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.ECProfileLs())
			return raw, err
		}),
		decode(cephcmd.CmdECProfileGet, func() ([]byte, error) {
			names, _, err := cephcmd.Run(ctx, r, release, cephcmd.ECProfileLs())
			if err != nil || len(names) == 0 {
				return nil, err
			}
			c, err := cephcmd.ECProfileGet(names[0])
			if err != nil {
				return nil, err
			}
			_, raw, err := cephcmd.Run(ctx, r, release, c)
			return raw, err
		}),
		decode(cephcmd.CmdAutoscaleStatus, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.AutoscaleStatus())
			return raw, err
		}),
		decode(cephcmd.CmdBalancerStatus, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.BalancerStatus())
			return raw, err
		}),
		decode(cephcmd.CmdProgress, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.Progress())
			return raw, err
		}),
		decode(cephcmd.CmdConfigDump, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.ConfigDump())
			return raw, err
		}),
		decode(cephcmd.CmdOSDMetadata, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.OSDMetadata())
			return raw, err
		}),
		decode(cephcmd.CmdMonDump, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.MonDump())
			return raw, err
		}),
		decode(cephcmd.CmdMgrDump, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.MgrDump())
			return raw, err
		}),
		decode(cephcmd.CmdFSDump, func() ([]byte, error) { _, raw, err := cephcmd.Run(ctx, r, release, cephcmd.FSDump()); return raw, err }),
		decode(cephcmd.CmdVersions, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.Versions())
			return raw, err
		}),
		decode(cephcmd.CmdDeviceLs, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.DeviceLs())
			return raw, err
		}),
		decode(cephcmd.CmdCrashLs, func() ([]byte, error) {
			_, raw, err := cephcmd.Run(ctx, r, release, cephcmd.CrashLs())
			return raw, err
		}),
	}
	covered := map[cephcmd.Name]bool{}
	for _, s := range steps {
		start := time.Now()
		n, err := s.run()
		covered[s.name] = true
		// A command that the release or a module lacks, or that the account may not run, is an answer, not a failure of the transport.
		switch cephcmd.KindOf(err) {
		case cephcmd.KindUnsupported, cephcmd.KindDenied, cephcmd.KindNotFound:
			fmt.Printf("ok    %-34s %s: %v (%s)\n", "table: "+string(s.name), cephcmd.KindOf(err), shorten(err), time.Since(start).Round(time.Millisecond))
		default:
			check("table: "+string(s.name), err, n, " bytes in ", time.Since(start).Round(time.Millisecond))
		}
	}
	for _, spec := range cephcmd.Table() {
		if !covered[spec.Name] {
			check("table: "+string(spec.Name), errors.New("not run by this program: add it"))
		}
	}
}

func shorten(err error) string {
	s := err.Error()
	if len(s) > 100 {
		s = s[:100]
	}
	return s
}

// views opens the cluster as the plugin does and runs what the views' actions run.
func views(ctx context.Context, r cephcmd.Runner, fsid string) {
	c, err := cluster.Open(ctx, r, cluster.Options{ExpectedFSID: fsid})
	check("cluster open", err)
	if err != nil {
		return
	}
	defer func() { _ = c.Close() }()
	snap, err := c.Snapshot(ctx)
	check("snapshot", err, len(snap.OSDs), " osds, ", len(snap.Pools), " pools, ", len(snap.Hosts), " hosts")
	if err != nil {
		return
	}
	var bad []string
	for _, p := range cluster.Parts() {
		if st := snap.Part(p); st.State != cluster.StateOK {
			bad = append(bad, fmt.Sprintf("%s=%s", p, st.State))
		}
	}
	fmt.Printf("note  parts that are not ok: %s\n", strings.Join(bad, " "))
	rep, err := analysis.Analyze(ctx, snap, analysis.Options{})
	check("analysis (survival, next actions)", err)
	if err != nil {
		return
	}
	check("placement check", nil, rep.Check.Reliability)
	check("survival table", nil, len(rep.Survival.Pools), " pools")
	check("next actions", nil, len(rep.Actions), " actions")
	if len(snap.OSDs) > 0 {
		_, err = analysis.ExplainOSD(ctx, snap, rep, snap.OSDs[0].ID)
		check("explain osd", err)
	}
	if len(snap.Pools) > 0 {
		loc, err := analysis.LocateObject(ctx, snap, rep.Check, snap.Pools[0].Name, "", "sandbox-object")
		check("locate object", err, func() string {
			if loc == nil {
				return ""
			}
			return "pg " + loc.PG
		}())
	}
}

// remote runs a fixed command on the node over the access, outside the runner: the check of the node's processes.
func remote(ctx context.Context, acc *sshrunner.Access, node string, command ...string) (string, error) {
	lease, err := acc.Acquire(ctx, node)
	if err != nil {
		return "", err
	}
	defer lease.Release()
	var out bytes.Buffer
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	session, err := sshshell.Start(ctx, lease.Client(), &sshshell.Options{Stdin: pr, Output: &out, Term: "dumb", Command: command, Rows: 24, Columns: 200})
	if err != nil {
		return "", err
	}
	defer func() { _ = session.Close() }()
	if _, err := session.Wait(); err != nil {
		return "", err
	}
	return out.String(), nil
}

// cephProc matches the ceph commands that the checks start and the scripts that run them, with what they left behind
// (the watcher of the limit is a copy of the script).
var cephProc = regexp.MustCompile(`(?m)^\s*\d+\s+.*(\bceph\b.*\b(osd dump|pg dump)\b|omniview-ceph)`)

// running counts the ceph commands that the checks start on the node.
func running(ctx context.Context, acc *sshrunner.Access, node string) (int, error) {
	// A connection that was cut a moment ago may still be handed out once: the check asks again.
	var out string
	var err error
	for range 5 {
		if out, err = remote(ctx, acc, node, "env", "COLUMNS=10000", "ps", "-eo", "pid,args"); err == nil {
			return len(cephProc.FindAllString(out, -1)), nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return 0, err
}

// endOfRemote checks that cancel, timeout, the output limit and the stop of the connection end the command on the node:
// a remote process that outlives its session would keep loading the monitors, and ten of them make sshd refuse new
// sessions.
//
// The commands of the table end in a second, so the proof needs one that runs for ever. A cephx user whose monitor caps
// lack `allow service mon r` cannot subscribe to the maps, and its manager commands never end: SANDBOX_HANG names such
// a user (client.<id>; for instance `ceph auth get-or-create client.hang mon 'allow command "status"' mgr 'allow
// command "pg dump"'`, removed after the run). The proof counts only when the command was seen running on the node
// before it was ended and was still there after a pause, and when `ps` shows nothing of it afterwards.
func endOfRemote(ctx context.Context, r *sshrunner.Runner, acc *sshrunner.Access, spec connections.Spec, fsid string) {
	node := r.Info().Node
	base, err := running(ctx, acc, node)
	check("ps: no ceph command before", err, base)
	// The runner of a connection holds its SSH connection for as long as it lives; the runners of this proof come and
	// go, so one lease keeps the connection from closing between two of them.
	if keep, err := acc.Acquire(ctx, node); err == nil {
		defer keep.Release()
	}
	hang := strings.TrimPrefix(os.Getenv("SANDBOX_HANG"), "client.")
	if hang == "" {
		check("proof with a command that never ends", errors.New("SANDBOX_HANG is not set; cancel, timeout and stop are not proven"))
	} else {
		hangSpec := spec
		hangSpec.Run.User = hang
		forever := cephcmd.PGDumpBrief().Argv()
		for _, how := range []string{"cancel", "timeout", "stop", "lost connection"} {
			hr, err := sshrunner.New(sshrunner.Options{Access: acc, Run: hangSpec.Run, FSID: fsid})
			if err != nil {
				check("hanging runner", err)
				continue
			}
			rctx, stop := context.WithCancel(ctx)
			limits := cephcmd.Limits{MaxBytes: 64 << 20, MaxStderrBytes: 4096, Timeout: time.Hour}
			if how == "timeout" {
				limits.Timeout = 3 * time.Second
			}
			done := make(chan error, 1)
			go func() {
				_, err := hr.Run(rctx, forever, limits)
				done <- err
			}()
			saw := false
			for range 100 {
				if n, err := running(ctx, acc, node); err == nil && n > base {
					saw = true
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
			check("ps: "+how+": command seen running", nilIf(saw, "never seen on the node; the proof below is void"))
			if how == "timeout" {
				time.Sleep(time.Second)
			} else {
				time.Sleep(2 * time.Second)
				n, _ := running(ctx, acc, node)
				check("ps: "+how+": still running after 2 s", nilIf(n > base, "it ended on its own: the proof below is void"))
			}
			started := time.Now()
			switch how {
			case "cancel":
				stop()
			case "stop":
				_ = hr.Close()
			case "lost connection":
				// The TCP connection is closed under the run, so that no interrupt and no close reaches the node: only
				// the hangup of the terminal and the limit on the node are left to end the command.
				lease, err := acc.Acquire(ctx, node)
				check("connection reached", err)
				if err != nil {
					stop()
					break
				}
				_ = lease.Client().Close()
				lease.Release()
			}
			err = <-done
			want := map[string]error{"cancel": context.Canceled, "timeout": context.DeadlineExceeded, "stop": sshrunner.ErrClosed}[how]
			if how == "lost connection" {
				check(how+" returns an error", nilIf(err != nil, "it reports success"))
			} else {
				check(how+" returns", nilIf(errors.Is(err, want), fmt.Sprint(err)), " after ", time.Since(started).Round(time.Millisecond))
			}
			settle(ctx, acc, node, base, how+" ends the remote command")
			stop()
			_ = hr.Close()
		}
		// Ten of them did not pile up: the connection still takes a command.
		hr, err := sshrunner.New(sshrunner.Options{Access: acc, Run: hangSpec.Run})
		if err == nil {
			for range 12 {
				_, _ = hr.Run(ctx, forever, cephcmd.Limits{MaxBytes: 1 << 20, MaxStderrBytes: 4096, Timeout: 700 * time.Millisecond})
			}
			settle(ctx, acc, node, base, "twelve timed out commands leave nothing")
			_ = hr.Close()
		}
	}
	if os.Getenv("SANDBOX_ONLY_END") == "" {
		pgDump := cephcmd.PGDumpBrief().Argv()
		_, err = r.Run(ctx, pgDump, cephcmd.Limits{MaxBytes: 64, MaxStderrBytes: 4096, Timeout: time.Minute})
		check("limit returns", nilIf(errors.Is(err, cephcmd.ErrOutputTooLarge), fmt.Sprint(err)))
		settle(ctx, acc, node, base, "limit ends the remote command")
	}

	// The connection of the main runner was cut on purpose with the lost-connection proof: the command in flight when a
	// connection ends fails, and the next one dials again.
	statusCmd := cephcmd.Status().Argv()
	statusLimits := cephcmd.Limits{MaxBytes: 4 << 20, MaxStderrBytes: 4096, Timeout: 30 * time.Second}
	if _, err = r.Run(ctx, statusCmd, statusLimits); err != nil {
		fmt.Printf("note  the first run after the cut failed, as a command in flight does: %v\n", err)
		time.Sleep(1500 * time.Millisecond)
		_, err = r.Run(ctx, statusCmd, statusLimits)
	}
	check("a run after the stops", err)
}

// settle waits a few seconds for the count of ceph commands on the node to return to base.
func settle(ctx context.Context, acc *sshrunner.Access, node string, base int, name string) {
	var n int
	var err error
	for range 30 {
		if n, err = running(ctx, acc, node); err != nil || n <= base {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	check("ps: "+name, nilIf(err == nil && n <= base, fmt.Sprintf("%d ceph commands still run (err %v)", n, err)))
}
