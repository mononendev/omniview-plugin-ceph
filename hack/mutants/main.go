// Command mutants proves that the change-safety tests bite: it applies known bad changes, each to a throwaway copy of
// the source, and expects the named tests to fail on each. It exits non-zero when a bad change passes, or when a
// change no longer applies (the source moved and the mutant must be written again).
//
// Run it from the repository: go run ./hack/mutants [regexp], where the regular expression picks mutants by name.
package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// mutant is one bad change: in file, old becomes new (old must stand there exactly once), or file is written with add
// when it does not exist. pkgs and run are the tests that must fail.
type mutant struct {
	name     string
	file     string
	old, new string
	add      string
	pkgs     []string
	run      string
}

const bypass = `package plugin

import (
	"context"
	"os/exec"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// mutantBypass is a bad change: it sends a write around the gate.
func mutantBypass(ctx context.Context, r cephcmd.Runner) {
	_ = exec.CommandContext(ctx, "ceph", "osd", "out", "any").Run()
}
`

// The bypasses that GuardReader found past the static checks of 0.2.0 before they were judged by type. Each must fail.
const fieldsExec = `package sshrunner

import (
	"context"
	"strings"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// mutantFields is a bad change: a command cut from a string, sent on the session of the runner.
func (r *Runner) mutantFields(ctx context.Context, lease *sshaccess.Lease) {
	_, _ = r.exec(ctx, lease, strings.Fields("ceph osd out any --format json"), cephcmd.Limits{})
}
`

const windowsFile = `//go:build windows

package plugin

import "os/exec"

// mutantWindows is a bad change in a file that only the Windows build sees.
func mutantWindows() { _ = exec.Command("ceph", "osd", "out", "any").Run() }
`

const newCmd = `package plugin

import "os/exec"

// mutantNewCmd is a bad change: a command made with new, not exec.Command.
func mutantNewCmd() {
	c := new(exec.Cmd)
	c.Path, c.Args = "/usr/bin/ceph", []string{"ceph", "osd", "out", "any"}
	_ = c.Run()
}
`

const xsysExec = `//go:build linux

package plugin

import "golang.org/x/sys/unix"

// mutantXSys is a bad change: the process call of golang.org/x/sys.
func mutantXSys() { _ = unix.Exec("/usr/bin/ceph", []string{"ceph", "osd", "out", "any"}, nil) }
`

const ifaceSession = `package plugin

import "golang.org/x/crypto/ssh"

// sessioner is a bad change: NewSession through an interface of its own.
type sessioner interface{ NewSession() (*ssh.Session, error) }

func mutantSession(c sessioner) {
	if s, err := c.NewSession(); err == nil {
		_ = s.Run("ceph osd out any")
	}
}
`

const funcValueGate = `package cephgate

import (
	"context"
	"time"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// mutantSneak is a bad change: a write sent through a method value, with a ticket made by hand, without the judgement.
func mutantSneak(ctx context.Context, t Target, w Write) {
	send := t.Write
	argv, _ := agree(w)
	_, _ = send(ctx, &Ticket{argv: argv, until: time.Now().Add(time.Minute)}, cephcmd.Limits{})
}
`

const unsafeForge = `package plugin

import (
	"context"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
)

type forged struct {
	argv  []string
	until time.Time
	used  atomic.Bool
}

// mutantForge is a bad change: a ticket forged through unsafe, sent through a method value.
func mutantForge(ctx context.Context, t cephgate.Target) {
	f := &forged{argv: []string{"--connect-timeout", "15", "osd", "out", "0", "1", "2", "3", "--format", "json"}, until: time.Now().Add(time.Minute)}
	write := t.Write
	_, _ = write(ctx, (*cephgate.Ticket)(unsafe.Pointer(f)), cephcmd.Limits{})
}
`

const rawVector = `package cephcmd

// MutantRaw is a bad change: a vector made of strings, which a runner would take.
func MutantRaw(words []string) Vector { return Vector{words: words} }
`

const skipOnEnv = `package cephgate_test

import (
	"os"
	"testing"
)

// TestMutantSkip is a bad change: a check that a variable of the environment turns off.
func TestMutantSkip(t *testing.T) {
	if os.Getenv("NO_GATE_TESTS") != "" {
		t.Skip()
	}
}
`

var mutants = []mutant{
	{name: "the renderer adds any", file: "pkg/cephgate/write.go",
		old: `out = append(out, strconv.FormatInt(int64(id), 10))`, new: `out = append(out, strconv.FormatInt(int64(id), 10), "any")`,
		pkgs: []string{"./pkg/cephgate/"}},
	{name: "the hostile-word check lets any through", file: "pkg/cephgate/parse.go",
		old: `case word == "any" || word == "all" ||`, new: `case word == "all" ||`,
		pkgs: []string{"./pkg/cephgate/"}, run: "Hostile"},
	{name: "N lifted to 1000", file: "pkg/cephcmd/changes.go",
		old: `const MaxChangeOSDs = 4`, new: `const MaxChangeOSDs = 1000`,
		pkgs: []string{"./pkg/cephgate/", "./hack/changesafety/"}, run: "ReadsBack|Golden|Constructors"},
	{name: "the parser limit lifted with N", file: "pkg/cephgate/parse.go",
		old: `const parseMaxIDs = 4`, new: `const parseMaxIDs = 1000`,
		pkgs: []string{"./pkg/cephgate/"}, run: "ReadsBack"},
	{name: "the gate drops the read-back", file: "pkg/cephgate/gate.go",
		old: `argv, err := agree(w)`, new: `argv, err := render(w), error(nil)`,
		pkgs: []string{"./hack/changesafety/"}, run: "ReadsBack"},
	{name: "the ticket drops the read-back", file: "pkg/cephgate/gate.go",
		old: `	if _, err := parse(t.argv); err != nil {`, new: `	if false {`,
		pkgs: []string{"./pkg/cephgate/", "./hack/changesafety/"}, run: "Ticket|ReadsBack"},
	{name: "a write goes around the gate", file: "pkg/plugin/mutant_bypass.go", add: bypass,
		pkgs: []string{"./hack/changesafety/"}, run: "Start|Built"},
	{name: "a vector made of strings", file: "pkg/cephcmd/mutant_vector.go", add: rawVector,
		pkgs: []string{"./hack/changesafety/"}, run: "RawVector"},
	{name: "bypass fields_exec: a command cut from a string to the session", file: "pkg/sshrunner/mutant_fields.go", add: fieldsExec,
		pkgs: []string{"./hack/changesafety/"}, run: "GiveARunner|Built"},
	{name: "bypass windows_file: a start in a Windows file", file: "pkg/plugin/mutant_windows.go", add: windowsFile,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass new_cmd: exec.Cmd made with new", file: "pkg/plugin/mutant_newcmd.go", add: newCmd,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass xsys_exec: unix.Exec", file: "pkg/plugin/mutant_xsys_linux.go", add: xsysExec,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass iface_session: NewSession through an interface", file: "pkg/plugin/mutant_session.go", add: ifaceSession,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass funcvalue_gate: a method value of Target.Write", file: "pkg/cephgate/mutant_sneak.go", add: funcValueGate,
		pkgs: []string{"./hack/changesafety/"}, run: "OnlyTheGateSends"},
	{name: "bypass unsafe_forge: a ticket forged through unsafe", file: "pkg/plugin/mutant_forge.go", add: unsafeForge,
		pkgs: []string{"./hack/changesafety/"}, run: "Unsafe"},
	{name: "the read path carries a write", file: "pkg/sshrunner/runner.go",
		old:  "func (r *Runner) command(argv []string) ([]string, error) {\n\tif !validVector(argv) {",
		new:  "func (r *Runner) command(argv []string) ([]string, error) {\n\tif !validVector(argv) && !validChangeVector(argv) {",
		pkgs: []string{"./pkg/sshrunner/"}, run: "ReadPath"},
	{name: "the runner takes a change without the opt-in", file: "pkg/sshrunner/runner.go",
		old: "	if !changes {\n\t\treturn fmt.Errorf(\"sshrunner: this connection makes no changes: %w\", cephcmd.ErrNotAllowed)\n\t}", new: "",
		pkgs: []string{"./pkg/sshrunner/"}, run: "WithoutTheOptIn"},
	{name: "the runner takes the approval before it connects", file: "pkg/sshrunner/runner.go",
		old: `	if err := changeUsable(r.changes, t); err != nil {`, new: `	if _, err := r.changeCommand(t); err != nil {`,
		pkgs: []string{"./pkg/sshrunner/"}, run: "OnceTheConnectionIsThere"},
	{name: "the gate drops the read right before the write", file: "pkg/cephgate/gate.go",
		old: `	if err := v.unchanged(ctx, t, release); err != nil {`, new: `	if err := v.unchanged(ctx, t, release); false && err != nil {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "WhileTheGateJudges"},
	{name: "the wait after an out uses this computer's clock", file: "pkg/cephgate/limits.go",
		old: `switch age := v.now.Sub(v.changed); {`, new: `switch age := time.Now().Sub(v.changed); {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "ClusterClock"},
	{name: "the dry run does not ask the gate", file: "pkg/plugin/changes.go",
		old: `		if err := cephgate.Check(ctx, s.runner, release, pl.writes...); err != nil {`, new: `		if err := cephgate.Check(ctx, s.runner, release, pl.writes...); false && err != nil {`,
		pkgs: []string{"./pkg/plugin/"}, run: "PreviewSays"},
	{name: "an out does not wait for the last one", file: "pkg/cephgate/limits.go",
		old: `if unfinished && (len(out) > 0 || !allDown) {`, new: `if false && unfinished && (len(out) > 0 || !allDown) {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "AddUp|Sequences|EveryShape|Unclean"},
	{name: "unclean data with no OSD out lets an out through", file: "pkg/cephgate/limits.go",
		old: `if unfinished && (len(out) > 0 || !allDown) {`, new: `if unfinished && len(out) > 0 && (allDown || true) {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "Unclean|NewRefusals"},
	{name: "the exception for down OSDs lets an up one through", file: "pkg/cephgate/limits.go",
		old: `allDown := !slices.ContainsFunc(take, func(id int32) bool { return v.osds[id].up })`, new: `allDown := len(take) > 0`,
		pkgs: []string{"./pkg/cephgate/"}, run: "DownOSDs"},
	{name: "inconsistent counts as clean", file: "pkg/cephgate/view.go",
		old: `case "active", "clean", "scrubbing",`, new: `case "active", "clean", "inconsistent", "scrubbing",`,
		pkgs: []string{"./pkg/cephgate/"}, run: "Unclean|NewRefusals"},
	{name: "an OSD of CRUSH weight 0 counts as a place", file: "pkg/cephgate/limits.go",
		old: `(s.class == "" || t.class[id] == s.class) && t.weighted(id)`, new: `(s.class == "" || t.class[id] == s.class)`,
		pkgs: []string{"./pkg/cephgate/"}, run: "WeightZero|NewRefusals"},
	{name: "clearing noout is not judged", file: "pkg/cephgate/limits.go",
		old: `if w.flag == cephcmd.FlagNoOut {`, new: `if false {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "Noout|NewRefusals"},
	{name: "the floor gives way to a lower ratio", file: "pkg/cephgate/limits.go",
		old: `ratio := max(v.minIn, MinInFloor)`, new: `ratio := v.minIn`,
		pkgs: []string{"./pkg/cephgate/"}, run: "Floor"},
	{name: "stretch mode is computed as any other", file: "pkg/cephgate/limits.go",
		old: `if v.stretch {`, new: `if false {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "Stretch"},
	{name: "the approval holds 20 hours", file: "pkg/cephgate/gate.go",
		old: `const ticketLife = 20 * time.Second`, new: `const ticketLife = 20 * time.Hour`,
		pkgs: []string{"./pkg/cephgate/"}, run: "TwentySeconds"},
	{name: "several OSDs go in one command", file: "pkg/cephgate/gate.go",
		old: `if (w.verb != VerbOut && w.verb != VerbIn) || len(w.ids) <= OSDsPerCommand {`, new: `if true {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "OneAtATime|Several"},
	{name: "a change by somebody else does not stop the rest", file: "pkg/cephgate/gate.go",
		old: `if mapFacts(v.dump, v.upmaps, seq.sent) != mapFacts(seq.first.dump, seq.first.upmaps, seq.sent) {`, new: `if false {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "OneAtATime|Several"},
	{name: "the first OSD is judged without the rest", file: "pkg/cephgate/gate.go",
		old: "\t\t\tjudged = w\n", new: "\t\t\tjudged = one\n",
		pkgs: []string{"./pkg/cephgate/"}, run: "FailureDomain|MinSize|EveryShape"},
	{name: "a CRUSH change while the gate judges is not seen", file: "pkg/cephgate/view.go",
		old: `fmt.Fprintf(&b, "crush %d;", *d.CrushVersion)`, new: `_ = d.CrushVersion`,
		pkgs: []string{"./pkg/cephgate/"}, run: "WhileTheGateJudges"},
	{name: "a ticket ignores the kill switch", file: "pkg/cephgate/gate.go",
		old: "\tif Off() {\n\t\t// The kill switch was set after the gate judged", new: "\tif false {\n\t\t// The kill switch was set after the gate judged",
		pkgs: []string{"./pkg/cephgate/"}, run: "TicketAlreadyGiven"},
	{name: "the status may be older than the OSD map", file: "pkg/cephgate/view.go",
		old: `*status.OSDMap.NumInOSDs != in:`, new: `*status.OSDMap.NumInOSDs != in && false:`,
		pkgs: []string{"./pkg/cephgate/"}, run: "FailClosed"},
	{name: "the toolbox writes to a pod it did not check", file: "pkg/sshrunner/toolbox.go",
		old: "\tif !p.verified.Load() {\n\t\t// A change goes only to a pod", new: "\tif false {\n\t\t// A change goes only to a pod",
		pkgs: []string{"./pkg/sshrunner/"}, run: "OnlyToAPodOfItsCluster"},
	{name: "the opt-in is not read again before a change", file: "pkg/plugin/changes.go",
		old: "\tcase !now.Changes:\n", new: "\tcase false:\n",
		pkgs: []string{"./pkg/plugin/"}, run: "NoLongerOptsIn"},
	{name: "the failure domains are not counted", file: "pkg/cephgate/limits.go",
		old: `if len(domains) > 1 {`, new: `if len(domains) > 1000 {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "FailureDomain|EveryShape|Sequences"},
	{name: "the in floor is dropped", file: "pkg/cephgate/limits.go",
		old: `MinInFloor = 0.75`, new: `MinInFloor = 0.0`,
		pkgs: []string{"./pkg/cephgate/", "./hack/changesafety/"}, run: "AddUp|Golden"},
	{name: "more protections may be off", file: "pkg/cephgate/limits.go",
		old: `MaxProtectionsOff = 2`, new: `MaxProtectionsOff = 4`,
		pkgs: []string{"./pkg/cephgate/"}, run: "Protection"},
	{name: "the kill switch is ignored", file: "pkg/cephgate/gate.go",
		old: `func Off() bool { return os.Getenv(OffVariable) != "" }`, new: `func Off() bool { return os.Getenv(OffVariable) == "never" }`,
		pkgs: []string{"./pkg/cephgate/"}, run: "KillSwitch"},
	{name: "a pause flag is added", file: "pkg/cephcmd/changes.go",
		old: `var ChangeFlags = []Flag{FlagNoOut,`, new: `var ChangeFlags = []Flag{"pause", FlagNoOut,`,
		pkgs: []string{"./hack/changesafety/"}, run: "Denied|Golden"},
	{name: "CI: change safety may fail", file: ".github/workflows/pr.yml",
		old: "    timeout-minutes: 15\n    strategy:\n      fail-fast: false", new: "    timeout-minutes: 15\n    continue-on-error: true\n    strategy:\n      fail-fast: false",
		pkgs: []string{"./hack/changesafety/"}, run: "CIRuns"},
	{name: "CI: the mutants part is dropped", file: ".github/workflows/pr.yml",
		old: "part: [checks, mutants]", new: "part: [checks]",
		pkgs: []string{"./hack/changesafety/"}, run: "CIRuns"},
	{name: "CI: the release does not need change safety", file: ".github/workflows/publish.yaml",
		old: "needs: [change-safety, go, package]", new: "needs: [go, package]",
		pkgs: []string{"./hack/changesafety/"}, run: "CIRuns"},
	{name: "CI: change safety of the release is off", file: ".github/workflows/publish.yaml",
		old: "    permissions:\n      contents: read\n    strategy:", new: "    if: false\n    permissions:\n      contents: read\n    strategy:",
		pkgs: []string{"./hack/changesafety/"}, run: "CIRuns"},
	{name: "CI: a commit off main is published", file: ".github/workflows/publish.yaml",
		old: `git merge-base --is-ancestor "$GITHUB_SHA" origin/main || {`, new: `true || {`,
		pkgs: []string{"./hack/changesafety/"}, run: "CIRuns"},
	{name: "CI: the script swallows a failure", file: "hack/change-safety.sh",
		old: "\tgo test ./hack/changesafety/\n", new: "\tgo test ./hack/changesafety/ || true\n",
		pkgs: []string{"./hack/changesafety/"}, run: "NothingSkips"},
	{name: "a test skips on an environment variable", file: "pkg/cephgate/mutant_skip_test.go", add: skipOnEnv,
		pkgs: []string{"./hack/changesafety/"}, run: "NothingSkips"},
	{name: "a warning is removed from the docs", file: "docs/checks/osd-down.md",
		old:  "> **Warning:** `ceph osd destroy` and `ceph osd purge` remove the OSD. Run them only after `safe-to-destroy` says it is safe.",
		new:  "`ceph osd destroy` and `ceph osd purge` remove the OSD.",
		pkgs: []string{"./hack/changesafety/"}, run: "Harmful"},
}

// skip are the parts of the repository that no mutant needs.
var skip = map[string]bool{".git": true, "ui": true, "dist": true, "build": true, ".tools": true, "tools": true}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		if d.IsDir() {
			if skip[rel] {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), raw, 0o644)
	})
}

func apply(dir string, m mutant) error {
	path := filepath.Join(dir, m.file)
	if m.add != "" {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%s exists already", m.file)
		}
		return os.WriteFile(path, []byte(m.add), 0o644)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if n := strings.Count(string(raw), m.old); n != 1 {
		return fmt.Errorf("%s holds the text to change %d times, not once: write the mutant again", m.file, n)
	}
	return os.WriteFile(path, []byte(strings.Replace(string(raw), m.old, m.new, 1)), 0o644)
}

// run applies m to a copy of root and runs its tests: nil when they fail, as they must.
func run(ctx context.Context, root string, m mutant) (string, error) {
	dir, err := os.MkdirTemp("", "ceph-mutant-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := copyTree(root, dir); err != nil {
		return "", err
	}
	if err := apply(dir, m); err != nil {
		return "", err
	}
	args := append([]string{"test", "-trimpath"}, m.pkgs...)
	if m.run != "" {
		args = append(args, "-run", m.run)
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(out), fmt.Errorf("the tests did not end in time")
	}
	if err == nil {
		return string(out), fmt.Errorf("the tests pass with the bad change")
	}
	if strings.Contains(string(out), "[build failed]") || strings.Contains(string(out), "[setup failed]") {
		return string(out), fmt.Errorf("the mutant does not build, which proves nothing")
	}
	return string(out), nil
}

func main() {
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if len(os.Args) > 1 {
		pick, err := regexp.Compile(os.Args[1])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		mutants = slices.DeleteFunc(mutants, func(m mutant) bool { return !pick.MatchString(m.name) })
	}
	start := time.Now()
	type result struct {
		err error
		out string
		dur time.Duration
	}
	results := make([]result, len(mutants))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, m := range mutants {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t := time.Now()
			out, err := run(context.Background(), root, m)
			results[i] = result{err: err, out: out, dur: time.Since(t)}
		}()
	}
	wg.Wait()
	bad := 0
	for i, m := range mutants {
		r := results[i]
		if r.err != nil {
			bad++
			fmt.Printf("FAIL  %-48s %s (%s)\n%s\n", m.name, r.err, r.dur.Round(time.Second), r.out)
			continue
		}
		fmt.Printf("ok    %-48s caught (%s)\n", m.name, r.dur.Round(time.Second))
	}
	fmt.Printf("%d mutants, %d not caught, %s\n", len(mutants), bad, time.Since(start).Round(time.Second))
	if bad > 0 {
		os.Exit(1)
	}
}
