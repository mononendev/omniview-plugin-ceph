package changesafety

import (
	"fmt"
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

// block is the lines of text from the line start up to the next line that is indented by indent spaces or less: a
// top-level key with indent -1... 0, a job with indent 2. "" when start is not there.
func block(text, start string, indent int) string {
	lines := strings.SplitAfter(text, "\n")
	i := slices.Index(lines, start+"\n")
	if i < 0 {
		return ""
	}
	end := i + 1
	for end < len(lines) {
		l := lines[end]
		if trimmed := strings.TrimLeft(l, " "); trimmed != "\n" && trimmed != "" && len(l)-len(trimmed) <= indent {
			break
		}
		end++
	}
	return strings.Join(lines[i:end], "")
}

// pinned is what of CI the golden file holds byte for byte: the triggers and the job "Change safety" of both workflows,
// the needs of the publication, and the script.
func pinned(t *testing.T) string {
	t.Helper()
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	var b strings.Builder
	for _, name := range []string{".github/workflows/pr.yml", ".github/workflows/publish.yaml"} {
		text := read(name)
		for _, part := range []struct {
			start  string
			indent int
		}{{"on:", 0}, {"  change-safety:", 2}} {
			got := block(text, part.start, part.indent)
			if got == "" {
				t.Errorf("%s: no %q", name, strings.TrimSpace(part.start))
			}
			fmt.Fprintf(&b, "## %s %s\n%s\n", name, strings.TrimSpace(part.start), got)
		}
	}
	publish := block(read(".github/workflows/publish.yaml"), "  publish:", 2)
	needs := regexp.MustCompile(`(?m)^    needs:.*$`).FindAllString(publish, -1)
	fmt.Fprintf(&b, "## .github/workflows/publish.yaml publish needs\n%s\n\n", strings.Join(needs, "\n"))
	fmt.Fprintf(&b, "## hack/change-safety.sh\n%s", read("hack/change-safety.sh"))
	return b.String()
}

// What CI runs of the change safety is pinned byte for byte in testdata/ci.golden: a change of the triggers, of the
// job, of the needs of the publication or of the script is a change of this file, by hand, for a reviewer to see.
func TestCIIsTheGoldenOne(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "ci.golden"))
	if err != nil {
		t.Fatal(err)
	}
	if got := pinned(t); got != string(want) {
		t.Fatalf("what CI runs of the change safety differs from testdata/ci.golden. If the change is meant, write this into the file by hand, for a reviewer to see:\n%s", got)
	}
}

// The release needs the change safety, the Go tests and the package, from a commit on main; no workflow has defaults
// (a shell of its own changes every step) or continue-on-error, and no variable of a workflow reaches the steps but
// the platforms of the release.
func TestCIRunsTheChangeSafetyChecks(t *testing.T) {
	pub := readWorkflow(t, "publish.yaml")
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
	for name, env := range map[string][]string{"pr.yml": nil, "publish.yaml": {"PLATFORMS"}} {
		for k := range readWorkflow(t, name).Env {
			if !slices.Contains(env, k) {
				t.Errorf("%s: the workflow sets %s for every step", name, k)
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*"))
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`(?m)^\s*(continue-on-error|defaults)\s*:`).Match(raw) {
			t.Errorf("%s: continue-on-error or defaults", filepath.Base(name))
		}
	}
}

// No test of the gate, the static checks or the mutants skips at all, and no test of the packages the script runs
// reads the environment (t.Setenv is how a test sets it) or -short: a check cannot be turned off from outside, also
// not through a helper.
func TestNothingSkipsTheChecks(t *testing.T) {
	noSkip := map[string]bool{"pkg/cephgate": true, "pkg/cephgate/gatetest": true, "hack/changesafety": true, "hack/mutants": true}
	for _, dir := range []string{"hack/changesafety", "hack/mutants", "pkg/cephgate", "pkg/cephgate/gatetest", "pkg/cephcmd", "pkg/sshrunner", "pkg/plugin"} {
		files, _ := filepath.Glob(filepath.Join("..", "..", dir, "*.go"))
		fset := token.NewFileSet()
		for _, name := range files {
			test := strings.HasSuffix(name, "_test.go")
			if !test && !noSkip[dir] {
				continue
			}
			f, err := parser.ParseFile(fset, name, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				x, _ := sel.X.(*ast.Ident)
				switch {
				case noSkip[dir] && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf" || sel.Sel.Name == "SkipNow"):
					t.Errorf("%s/%s: %s skips a check", dir, filepath.Base(name), sel.Sel.Name)
				case test && x != nil && x.Name == "os" && (sel.Sel.Name == "Getenv" || sel.Sel.Name == "LookupEnv"):
					t.Errorf("%s/%s: os.%s reads the environment", dir, filepath.Base(name), sel.Sel.Name)
				case test && x != nil && x.Name == "testing" && sel.Sel.Name == "Short":
					t.Errorf("%s/%s: testing.Short", dir, filepath.Base(name))
				}
				return true
			})
		}
	}
}

// constraints are the build constraints of the test files of this package: a new constraint, or one on a file that has
// none, can leave a check out of the platform CI uses. static_test.go is left out of the race run (see its head).
var constraints = map[string]string{"static_test.go": "!race"}

func TestTheBuildConstraintsOfTheChecks(t *testing.T) {
	files, _ := filepath.Glob("*_test.go")
	for _, name := range files {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		head, _, _ := strings.Cut(string(raw), "\npackage ")
		got := ""
		for _, l := range strings.Split(head, "\n") {
			if c, ok := strings.CutPrefix(l, "//go:build "); ok {
				got = strings.TrimSpace(c)
			}
		}
		// A file name that ends in a platform (_linux_test.go) is a build constraint too.
		if strings.Contains(strings.TrimSuffix(name, "_test.go"), "_") || got != constraints[name] {
			t.Errorf("%s has the build constraint %q, not %q", name, got, constraints[name])
		}
	}
}
