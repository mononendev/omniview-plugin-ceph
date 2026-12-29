package changesafety

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// workflow is what these tests read of a GitHub workflow.
type workflow struct {
	Env  map[string]string `yaml:"env"`
	Jobs map[string]job    `yaml:"jobs"`
}

type job struct {
	Name            string `yaml:"name"`
	Needs           any    `yaml:"needs"`
	If              any    `yaml:"if"`
	ContinueOnError any    `yaml:"continue-on-error"`
	Strategy        struct {
		Matrix map[string]any `yaml:"matrix"`
	} `yaml:"strategy"`
	Env   map[string]string `yaml:"env"`
	Steps []step            `yaml:"steps"`
}

type step struct {
	Name            string         `yaml:"name"`
	Uses            string         `yaml:"uses"`
	Run             string         `yaml:"run"`
	If              any            `yaml:"if"`
	ContinueOnError any            `yaml:"continue-on-error"`
	With            map[string]any `yaml:"with"`
	Env             map[string]any `yaml:"env"`
}

func readWorkflow(t *testing.T, name string) workflow {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	var w workflow
	if err := yaml.Unmarshal(raw, &w); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return w
}

func needs(j job) []string {
	switch n := j.Needs.(type) {
	case string:
		return []string{n}
	case []any:
		var out []string
		for _, x := range n {
			s, _ := x.(string)
			out = append(out, s)
		}
		return out
	}
	return nil
}

// checkChangeSafety says what is wrong with the job "Change safety" of a workflow: it must run both parts of
// hack/change-safety.sh, unconditionally, and fail the workflow when they fail.
func checkChangeSafety(t *testing.T, file string, w workflow) {
	t.Helper()
	j, ok := w.Jobs["change-safety"]
	if !ok {
		t.Errorf("%s: the job change-safety is missing", file)
		return
	}
	if !strings.HasPrefix(j.Name, "Change safety") {
		t.Errorf("%s: the job change-safety is named %q, not Change safety: branch protection requires it by that name", file, j.Name)
	}
	if j.If != nil || j.ContinueOnError != nil {
		t.Errorf("%s: the job change-safety has a condition (if: %v) or continue-on-error (%v)", file, j.If, j.ContinueOnError)
	}
	parts, _ := j.Strategy.Matrix["part"].([]any)
	if len(parts) != 2 || !slices.Contains(parts, any("checks")) || !slices.Contains(parts, any("mutants")) || len(j.Strategy.Matrix) != 1 {
		t.Errorf("%s: the job change-safety runs the parts %v, not checks and mutants", file, j.Strategy.Matrix)
	}
	if len(j.Env) > 0 || len(w.Env) > 0 && file != "publish.yaml" {
		t.Errorf("%s: the job change-safety sets environment variables %v %v: none may change what it checks", file, j.Env, w.Env)
	}
	ran := false
	for _, s := range j.Steps {
		if s.If != nil || s.ContinueOnError != nil || len(s.Env) > 0 {
			t.Errorf("%s: the step %q of change-safety has a condition, continue-on-error or an environment", file, cmp(s.Name, s.Uses))
		}
		if strings.TrimSpace(s.Run) == "hack/change-safety.sh ${{ matrix.part }}" {
			ran = true
		}
	}
	if !ran {
		t.Errorf("%s: no step of change-safety runs exactly `hack/change-safety.sh ${{ matrix.part }}`", file)
	}
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// The job "Change safety" runs both parts on every pull request and before every release, and a release needs it, the
// Go tests and the package, from a commit on main.
func TestCIRunsTheChangeSafetyChecks(t *testing.T) {
	pr := readWorkflow(t, "pr.yml")
	checkChangeSafety(t, "pr.yml", pr)
	for name, j := range pr.Jobs {
		if j.ContinueOnError != nil || j.If != nil {
			t.Errorf("pr.yml: the job %s has a condition or continue-on-error", name)
		}
	}
	pub := readWorkflow(t, "publish.yaml")
	checkChangeSafety(t, "publish.yaml", pub)
	p, ok := pub.Jobs["publish"]
	if !ok {
		t.Fatal("publish.yaml: no job publish")
	}
	for _, need := range []string{"change-safety", "go", "package"} {
		if !slices.Contains(needs(p), need) {
			t.Errorf("publish.yaml: the job publish does not need %s (needs %v)", need, needs(p))
		}
		if _, ok := pub.Jobs[need]; !ok {
			t.Errorf("publish.yaml: no job %s", need)
		}
	}
	if p.If != nil || p.ContinueOnError != nil {
		t.Errorf("publish.yaml: the job publish has a condition or continue-on-error")
	}
	// The commit of a tag or a dispatch is on main, before anything is built.
	onMain, build := -1, -1
	for i, s := range p.Steps {
		if strings.Contains(s.Run, `git merge-base --is-ancestor "$GITHUB_SHA" origin/main`) && s.If == nil && s.ContinueOnError == nil {
			onMain = i
		}
		if strings.Contains(s.Run, "make package") && build < 0 {
			build = i
		}
		if s.Uses != "" && strings.HasPrefix(s.Uses, "actions/checkout@") {
			if d, _ := s.With["fetch-depth"].(int); d != 0 || s.With["fetch-depth"] == nil {
				t.Errorf("publish.yaml: the checkout of publish fetches no history (fetch-depth %v), so main cannot be compared", s.With["fetch-depth"])
			}
		}
	}
	if onMain < 0 || build < 0 || onMain > build {
		t.Errorf("publish.yaml: no unconditional step refuses a commit that is not on main before the build (step %d, build %d)", onMain, build)
	}
	for _, name := range []string{"pr.yml", "publish.yaml", "feature-channel.yaml"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`(?m)^\s*continue-on-error:`).Match(raw) {
			t.Errorf("%s: continue-on-error", name)
		}
	}
}

// The script stops at the first failure, and nothing in it or in the tests it runs skips a check because of an
// environment variable.
func TestNothingSkipsTheChecks(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "change-safety.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	if !strings.Contains(script, "set -euo pipefail") {
		t.Error("change-safety.sh does not stop at the first failure")
	}
	for _, bad := range []string{"|| true", "|| :", "exit 0", "continue-on-error", "-short", "-skip"} {
		if strings.Contains(script, bad) {
			t.Errorf("change-safety.sh holds %q", bad)
		}
	}
	// The script reads no environment variable: only the part, from its argument.
	for _, v := range regexp.MustCompile(`\$\{?([A-Z_][A-Z0-9_]*)`).FindAllStringSubmatch(script, -1) {
		t.Errorf("change-safety.sh reads $%s", v[1])
	}
	// A test of the packages it runs that skips, and reads the environment in the same function.
	for _, dir := range []string{"hack/changesafety", "pkg/cephgate", "pkg/cephcmd", "pkg/sshrunner", "pkg/plugin"} {
		files, _ := filepath.Glob(filepath.Join("..", "..", dir, "*_test.go"))
		fset := token.NewFileSet()
		for _, name := range files {
			f, err := parser.ParseFile(fset, name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				skips, env := false, false
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok {
						switch sel.Sel.Name {
						case "Skip", "Skipf", "SkipNow":
							skips = true
						case "Getenv", "LookupEnv", "Environ", "Short":
							env = true
						}
					}
					return true
				})
				if skips && env {
					t.Errorf("%s: %s skips on the environment or -short", filepath.Base(name), fn.Name.Name)
				}
			}
		}
	}
}
