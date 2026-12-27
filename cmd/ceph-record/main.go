// Command ceph-record runs the read-only command table of pkg/cephcmd
// against a cluster through the local `ceph` CLI and writes redacted
// fixtures in the layout of pkg/cephcmd/testdata/fixtures/<release>.
//
// It is a developer tool: run it on a host of a sandbox cluster where
// `ceph` works (or pass -conf, -name and -keyring). It never prints command
// output; it prints one status line per command.
//
//	ceph-record -out pkg/cephcmd/testdata/fixtures/squid-live
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd/cephcmdtest"
)

func main() {
	var (
		out     = flag.String("out", "", "output directory (required; created)")
		bin     = flag.String("ceph", "ceph", "path of the ceph CLI")
		conf    = flag.String("conf", "", "ceph.conf to use (optional)")
		name    = flag.String("name", "", "cephx user, e.g. client.omniview-ro (optional)")
		keyring = flag.String("keyring", "", "keyring of that user (optional)")
		fsid    = flag.String("fsid", "d6b2b6a4-5f3c-4c8e-9a51-2f0c1e7b9a10", "fsid written instead of the real one")
	)
	flag.Parse()
	if *out == "" || !cephcmd.ValidFSID(*fsid) {
		flag.Usage()
		os.Exit(2)
	}
	r := &cliRunner{bin: *bin}
	for _, kv := range [][2]string{{"--conf", *conf}, {"--name", *name}, {"--keyring", *keyring}} {
		if kv[1] != "" {
			r.opts = append(r.opts, kv[0], kv[1])
		}
	}
	if err := record(context.Background(), r, *out, *fsid, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "ceph-record:", err)
		os.Exit(1)
	}
}

// cliRunner runs the local ceph CLI. Only argv built by pkg/cephcmd reaches
// it; the connection options come from the developer's flags.
type cliRunner struct {
	bin  string
	opts []string
}

// limitWriter keeps at most max bytes and reports overflow.
type limitWriter struct {
	buf      bytes.Buffer
	max      int64
	overflow bool
}

func (w *limitWriter) Write(p []byte) (int, error) {
	room := w.max - int64(w.buf.Len())
	if int64(len(p)) > room {
		w.overflow = true
		if room > 0 {
			w.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return w.buf.Write(p)
}

func (r *cliRunner) Run(ctx context.Context, argv []string, l cephcmd.Limits) (cephcmd.Output, error) {
	ctx, cancel := context.WithTimeout(ctx, l.Timeout)
	defer cancel()
	args := append(append(append([]string{}, r.opts...), "--connect-timeout", "15"), argv...)
	cmd := exec.CommandContext(ctx, r.bin, args...)
	stdout := &limitWriter{max: l.MaxBytes}
	stderr := &limitWriter{max: l.MaxStderrBytes}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if stdout.overflow {
		return cephcmd.Output{}, cephcmd.ErrOutputTooLarge
	}
	var ee *exec.ExitError
	switch {
	case ctx.Err() != nil:
		return cephcmd.Output{}, ctx.Err()
	case errors.As(err, &ee):
		return cephcmd.Output{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes(), ExitCode: ee.ExitCode()}, nil
	case err != nil:
		return cephcmd.Output{}, fmt.Errorf("%w: %v", cephcmd.ErrTransport, err)
	}
	return cephcmd.Output{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes()}, nil
}

func (r *cliRunner) Close() error { return nil }

// result is one command's raw output.
type result struct {
	cmd  cephcmd.AnyCommand
	file string
	out  cephcmd.Output
	err  error
}

// problemStates are recorded by `pg ls` (at most 10,000 rows).
var problemStates = []cephcmd.PGState{cephcmd.PGDegraded, cephcmd.PGUndersized, cephcmd.PGPeering, cephcmd.PGDown,
	cephcmd.PGInconsistent, cephcmd.PGRemapped, cephcmd.PGBackfillWait, cephcmd.PGRecoveryWait}

func record(ctx context.Context, r cephcmd.Runner, dir, fakeFSID string, log io.Writer) error {
	run := func(c cephcmd.AnyCommand) result {
		spec, params, err := cephcmdtest.Resolve(c.Argv())
		if err != nil {
			return result{cmd: c, err: err}
		}
		out, err := cephcmd.Exec(ctx, r, 0, c)
		res := result{cmd: c, file: cephcmdtest.FileName(spec, params), out: out, err: err}
		if err == nil {
			if _, derr := c.DecodeAny(out.Stdout); derr != nil {
				res.err = derr
			}
		}
		status := "ok"
		if res.err != nil {
			status = res.err.Error()
		}
		_, _ = fmt.Fprintf(log, "%-32s %8d bytes  %s\n", c.Name(), len(out.Stdout), status)
		return res
	}
	var results []result
	add := func(c cephcmd.AnyCommand) result {
		res := run(c)
		results = append(results, res)
		return res
	}

	versions := add(cephcmd.Versions())
	add(cephcmd.Status())
	add(cephcmd.HealthDetail())
	dump := add(cephcmd.OSDDump())
	add(cephcmd.OSDCrushDump())
	var epoch uint32
	var firstOSD int32 = -1
	var profiles []string
	if dump.err == nil {
		d, _ := cephcmd.OSDDump().Decode(dump.out.Stdout)
		epoch = d.Epoch
		if len(d.OSDs) > 0 {
			firstOSD = d.OSDs[0].ID
		}
		for n := range d.ECProfiles {
			profiles = append(profiles, n)
		}
	}
	add(cephcmd.OSDTree(epoch))
	add(cephcmd.OSDDFTree())
	add(cephcmd.PGDumpBrief())
	if c, err := cephcmd.PGLsByState(problemStates, cephcmd.MaxPGLsLimit); err == nil {
		add(c)
	}
	add(cephcmd.PoolLsDetail())
	add(cephcmd.DFDetail())
	add(cephcmd.PoolStats())
	add(cephcmd.ECProfileLs())
	for _, p := range profiles {
		if c, err := cephcmd.ECProfileGet(p); err == nil {
			add(c)
		}
	}
	add(cephcmd.AutoscaleStatus())
	add(cephcmd.BalancerStatus())
	add(cephcmd.Progress())
	add(cephcmd.ConfigDump())
	add(cephcmd.OSDMetadata())
	add(cephcmd.MonDump())
	add(cephcmd.MgrDump())
	add(cephcmd.FSDump())
	if firstOSD >= 0 {
		if c, err := cephcmd.OSDOKToStop([]int32{firstOSD}, 0); err == nil {
			add(c)
		}
		if c, err := cephcmd.OSDSafeToDestroy([]int32{firstOSD}); err == nil {
			add(c)
		}
	}
	add(cephcmd.DeviceLs())
	add(cephcmd.CrashLs())

	red := newRedactor(fakeFSID)
	for _, res := range results {
		if res.err == nil {
			if err := red.learn(res.cmd.Name(), res.out.Stdout); err != nil {
				return fmt.Errorf("%s: %w", res.cmd.Name(), err)
			}
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	meta := cephcmdtest.Meta{Exit: map[string]int{}, Errors: map[string]string{}}
	if versions.err == nil {
		v, _ := cephcmd.Versions().Decode(versions.out.Stdout)
		if rs := v.Releases(); len(rs) > 0 {
			meta.Release = rs[0].String()
		}
		for line := range v.ByType["overall"] {
			meta.Version = line
		}
	}
	unconf := map[string]any{}
	for _, res := range results {
		name := string(res.cmd.Name())
		if res.err != nil {
			meta.Errors[name] = cephcmd.KindOf(res.err).String()
			continue
		}
		b, err := red.apply(res.cmd.Name(), res.out.Stdout)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if reKey.Match(b) {
			return fmt.Errorf("%s: output still holds something that looks like a cephx key; nothing written for it", name)
		}
		if _, err := res.cmd.DecodeAny(b); err != nil {
			return fmt.Errorf("%s: redacted output no longer decodes: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, res.file), append(b, '\n'), 0o644); err != nil {
			return err
		}
		if res.out.ExitCode != 0 {
			meta.Exit[res.file] = res.out.ExitCode
		}
		unconf[name] = map[string]any{"source": "recorded by cmd/ceph-record " + time.Now().UTC().Format(time.RFC3339) + ", redacted", "edited": red.notes(), "unconfirmed": []string{}}
	}
	for _, w := range []struct {
		file string
		v    any
	}{
		{"record.json", meta},
		{"unconfirmed.json", map[string]any{"release": meta.Release, "version": meta.Version, "fsid": fakeFSID,
			"note": "Recorded from a live cluster and redacted by cmd/ceph-record.", "commands": unconf}},
	} {
		b, err := json.MarshalIndent(w.v, "", " ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, w.file), append(b, '\n'), 0o644); err != nil {
			return err
		}
	}
	if len(meta.Errors) > 0 {
		_, _ = fmt.Fprintf(log, "%d commands failed; see record.json\n", len(meta.Errors))
	}
	return nil
}

// reKey matches a cephx secret (40 characters of base64 starting with AQ).
var reKey = regexp.MustCompile(`AQ[A-Za-z0-9+/]{36}==`)
