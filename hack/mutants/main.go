// Command mutants proves that the change-safety tests bite: it applies known bad changes, each to a throwaway copy of
// the source, and expects the named tests to fail on each. It exits non-zero when a bad change passes, or when a
// change no longer applies (the source moved and the mutant must be written again).
//
// Run it from the repository: go run ./hack/mutants
package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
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

const rawRun = `package plugin

import (
	"context"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// mutantRaw is a bad change: a vector built by hand, given to a runner.
func mutantRaw(ctx context.Context, r cephcmd.Runner, ids string) {
	_, _ = r.Run(ctx, []string{"--connect-timeout", "15", "osd", "out", ids, "--format", "json"}, cephcmd.Limits{})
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
	{name: "a raw vector to a runner", file: "pkg/plugin/mutant_raw.go", add: rawRun,
		pkgs: []string{"./hack/changesafety/"}, run: "RawVector"},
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
		pkgs: []string{"./pkg/plugin/"}, run: "PreviewSaysWhatTheGate"},
	{name: "an out does not wait for the last one", file: "pkg/cephgate/limits.go",
		old: `if unfinished && len(out) > 0 {`, new: `if false && unfinished && len(out) > 0 {`,
		pkgs: []string{"./pkg/cephgate/"}, run: "AddUp|Sequences|EveryShape"},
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
