package changesafety

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"
)

const module = "github.com/mononendev/omniview-plugin-ceph"

// site is one call site: the package, the function it stands in (a method as Type.Method), and what it calls or
// builds.
type site struct {
	pkg, fn, what string
}

func (s site) String() string {
	return strings.TrimPrefix(s.pkg, module+"/") + " " + s.fn + ": " + s.what
}

// starters start a process, open an SSH session or an exec stream. Only the sites in allowedStarters call them.
var starters = map[string]bool{
	"os/exec.Command":        true,
	"os/exec.CommandContext": true,
	"os.StartProcess":        true,
	"syscall.Exec":           true,
	"syscall.ForkExec":       true,
	"syscall.StartProcess":   true,
	"github.com/omniviewdev/systems-broker/pkg/sshshell.Start":                   true,
	"(*golang.org/x/crypto/ssh.Client).NewSession":                               true,
	"k8s.io/client-go/tools/remotecommand.NewSPDYExecutor":                       true,
	"k8s.io/client-go/tools/remotecommand.NewWebSocketExecutor":                  true,
	"k8s.io/client-go/tools/remotecommand.NewFallbackExecutor":                   true,
	"(k8s.io/client-go/tools/remotecommand.Executor).StreamWithContext":          true,
	"(k8s.io/client-go/tools/remotecommand.Executor).Stream":                     true,
	"(*k8s.io/client-go/tools/remotecommand.FallbackExecutor).StreamWithContext": true,
}

// allowedStarters is every call site of a starter, with the reason it may stand there.
var allowedStarters = map[string]string{
	"pkg/sshrunner (*Runner).exec: sshshell.Start":                            "the one SSH session of the plain and cephadm runners; its vector comes only from command (reads) or changeCommand (a ticket of the gate)",
	"pkg/sshrunner (*kubeAPI).executor: remotecommand.NewSPDYExecutor":        "the exec stream of the toolbox runner; it is opened only by (*Toolbox).exec",
	"pkg/sshrunner (*kubeAPI).executor: remotecommand.NewWebSocketExecutor":   "the exec stream of the toolbox runner, as above",
	"pkg/sshrunner (*kubeAPI).executor: remotecommand.NewFallbackExecutor":    "the exec stream of the toolbox runner, as above",
	"pkg/sshrunner (*Toolbox).exec: remotecommand.Executor.StreamWithContext": "runs the vector of (*Toolbox).command or changeCommand in the pod",
	"pkg/sshrunner/sshdtest (*Kube).run: exec.Command":                        "test helper: runs the fake ceph program of a fake pod on this computer",
	"pkg/sshrunner/sshdtest (*Node).exec: exec.Command":                       "test helper: runs the fake ceph program of a fake node on this computer",
	"cmd/ceph-record (*cliRunner).Run: exec.CommandContext":                   "developer tool: records the read table from a cluster with the local ceph program; its Run takes only vectors of the read table",
	"hack/sandbox remote: sshshell.Start":                                     "sandbox driver, not in the plugin: a fixed command on the sandbox node",
	"hack/sandbox (*kube).ps: remotecommand.NewSPDYExecutor":                  "sandbox driver, not in the plugin: ps in the sandbox pod",
	"hack/sandbox (*kube).ps: remotecommand.Executor.StreamWithContext":       "sandbox driver, as above",
	"hack/sandbox ctl: exec.CommandContext":                                   "sandbox driver: the script that stops and starts sandbox pods",
	"hack/sandboxchanges node: exec.CommandContext":                           "sandbox driver: a shell on the sandbox node, for the attack runs",
	"hack/sandboxchanges main: exec.Command":                                  "sandbox driver: starts the plugin binary under test",
	"hack/sandboxchanges main: exec.CommandContext":                           "sandbox driver: kills sshd on the sandbox node during a write",
	"hack/sandboxhost main: exec.Command":                                     "sandbox driver: starts the plugin binary under test",
	"hack/sandboxhost daemons: exec.CommandContext":                           "sandbox driver: the sandbox control script",
	"hack/sandboxhost rookMain: exec.Command":                                 "sandbox driver: starts the plugin binary under test",
	"hack/sandboxhost podRestart: exec.CommandContext":                        "sandbox driver: deletes a sandbox pod",
	"hack/mutants run: exec.CommandContext":                                   "the mutation check: runs go test on a copy of the source",
}

// allowedRawRuns are the calls of a runner's Run with a vector that is not the Argv of a built command.
var allowedRawRuns = map[string]string{
	"hack/sandbox endOfRemote: (*sshrunner.Runner).Run":      "sandbox driver: a read of the table that never ends, to see the command end on the node",
	"hack/sandbox endInThePod: (*sshrunner.Toolbox).Run":     "sandbox driver: the same in the toolbox pod",
	"pkg/sshrunner onLease.Run: (*sshrunner.Runner).command": "forwards the vector of cephcmd.Exec to the read check of the runner",
}

// the write path: who may call what.
var allowedWritePath = map[string]string{
	"pkg/cephgate Send: cephgate.Target.Write":                      "the gate hands its ticket to the runner",
	"pkg/cephgate Send: cephcmd.Call":                               "the gate runs the write under the limits of its entry",
	"pkg/cephcmd Exec: cephcmd.Call":                                "the read path",
	"pkg/sshrunner changeVector: (*cephgate.Ticket).Argv":           "the runners take the vector of a write only from a ticket",
	"pkg/cephgate/gatetest (*Model).Write: (*cephgate.Ticket).Argv": "test model: the fake ceph program of the gate's tests",
}

// A []string literal builds a command when it holds "ceph" with another word, "osd" with a verb that changes something, or a word that
// only a harmful command has.
var (
	osdVerbs    = map[string]bool{"out": true, "in": true, "set": true, "unset": true, "down": true, "crush": true, "pause": true, "rm": true, "reweight": true}
	strongWords = map[string]bool{"purge": true, "destroy": true, "lost": true, "reweight": true, "--yes-i-really-mean-it": true, "--force": true,
		"injectargs": true, "config-key": true, "tell": true, "daemon": true, "setcrushmap": true, "rm-pg-upmap": true, "rm-pg-upmap-items": true,
		"rm-pg-upmap-primary": true, "unset": true, "auth": true}
)

func commandWords(words []string) (string, bool) {
	if len(words) > 1 && slices.Contains(words, "ceph") {
		return "ceph", true
	}
	for _, w := range words {
		if strongWords[w] {
			return w, true
		}
	}
	if slices.Contains(words, "osd") {
		for _, w := range words {
			if osdVerbs[w] {
				return "osd " + w, true
			}
		}
	}
	return "", false
}

// commandText is a ceph command in a string.
var commandText = regexp.MustCompile(`(?i)(^|[^a-z_])(ceph|osd)\s+(out|in|set|unset|rm-pg-upmap[a-z-]*|purge|destroy|rm|lost|reweight|crush|pause|down|tell|daemon|auth|config)\b|(^|\s)ceph\s*$|(^|\s)osd\s*$`)

// allowedBuilders are the functions that build a command from words, or a text that names one.
var allowedBuilders = map[string]string{
	"pkg/cephcmd (package)":                       "the read and change tables: fixed words, typed parameters",
	"pkg/cephgate Write.Words":                    "the text of a typed write for a page, by the renderer; never sent",
	"pkg/sshrunner keyringCommand":                "a text for a person to run by hand on a node (CreateUserCommand, CreateChangeUserCommand), with a checked user name; the plugin never runs it",
	"pkg/plugin commandLines":                     "names the read commands of the table in an error text",
	"pkg/analysis unsetCommand":                   "a manual step for a person in a check's fix; never run",
	"pkg/analysis leftoverAction":                 "a manual step for a person; never run",
	"pkg/analysis hostLossActions":                "a manual read command for a person; never run",
	"pkg/analysis explainCheck":                   "a manual read command for a person; never run",
	"pkg/analysis (*PullJudge).Judge":             "a sentence, not a command",
	"pkg/analysis whyOSD":                         "a sentence, not a command",
	"pkg/connections (*NotConfiguredError).Error": "a sentence, not a command",
	"pkg/plugin checkConnection":                  "a sentence, not a command",
	"pkg/plugin classifier.classify":              "a sentence, not a command",
}

var (
	loadOnce sync.Once
	loaded   []*packages.Package
	loadErr  error
)

func load(t *testing.T) []*packages.Package {
	t.Helper()
	loadOnce.Do(func() {
		cfg := &packages.Config{Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
			Dir: filepath.Join("..", "..")}
		loaded, loadErr = packages.Load(cfg, "./...")
	})
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	for _, p := range loaded {
		for _, e := range p.Errors {
			t.Fatalf("%s: %v", p.PkgPath, e)
		}
	}
	return loaded
}

// funcName is Func, Type.Method or (*Type).Method of a declaration.
func funcName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return d.Name.Name
	}
	typ := d.Recv.List[0].Type
	star := false
	if s, ok := typ.(*ast.StarExpr); ok {
		typ, star = s.X, true
	}
	if ix, ok := typ.(*ast.IndexExpr); ok {
		typ = ix.X
	}
	if ix, ok := typ.(*ast.IndexListExpr); ok {
		typ = ix.X
	}
	name := typ.(*ast.Ident).Name
	if star {
		return "(*" + name + ")." + d.Name.Name
	}
	return name + "." + d.Name.Name
}

// shortName is a function as the lists write it: pkg.Func, (*pkg.Type).Method, pkg.Interface.Method.
func shortName(f *types.Func) string {
	sig := f.Type().(*types.Signature)
	if sig.Recv() == nil {
		return f.Pkg().Name() + "." + f.Name()
	}
	rt := sig.Recv().Type()
	star := ""
	if p, ok := rt.(*types.Pointer); ok {
		rt, star = p.Elem(), "*"
	}
	named, ok := rt.(*types.Named)
	if !ok {
		return f.Name()
	}
	obj := named.Obj()
	if star != "" {
		return "(*" + obj.Pkg().Name() + "." + obj.Name() + ")." + f.Name()
	}
	return obj.Pkg().Name() + "." + obj.Name() + "." + f.Name()
}

func calleeOf(info *types.Info, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch f := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.IndexExpr:
		if s, ok := f.X.(*ast.SelectorExpr); ok {
			id = s.Sel
		} else if i, ok := f.X.(*ast.Ident); ok {
			id = i
		}
	}
	if id == nil {
		return nil
	}
	fn, _ := info.Uses[id].(*types.Func)
	if fn != nil {
		fn = fn.Origin()
	}
	return fn
}

// findings walks every declaration of the module's packages (tests excluded) and collects the call sites of each kind.
type findings struct {
	starters, rawRuns, writePath, builders []site
	fsets                                  map[site]token.Position
}

var (
	findOnce sync.Once
	found    findings
)

func find(t *testing.T) findings {
	t.Helper()
	pkgs := load(t)
	findOnce.Do(func() { found = walk(pkgs) })
	return found
}

func isLimits(t types.Type) bool {
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == module+"/pkg/cephcmd" && n.Obj().Name() == "Limits"
}

func isTicket(t types.Type) bool {
	p, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := p.Elem().(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == module+"/pkg/cephgate" && n.Obj().Name() == "Ticket"
}

func walk(pkgs []*packages.Package) findings {
	var f findings
	f.fsets = map[site]token.Position{}
	for _, p := range pkgs {
		for _, file := range p.Syntax {
			for _, decl := range file.Decls {
				d, ok := decl.(*ast.FuncDecl)
				if !ok || d.Body == nil {
					// Package-level literals belong to the package.
					if g, ok := decl.(*ast.GenDecl); ok {
						f.builders = append(f.builders, buildersIn(p, g, "(package)")...)
					}
					continue
				}
				name := funcName(d)
				f.builders = append(f.builders, buildersIn(p, d.Body, name)...)
				ast.Inspect(d.Body, func(n ast.Node) bool {
					if cl, ok := n.(*ast.CompositeLit); ok {
						if tv, ok := p.TypesInfo.Types[cl]; ok && tv.Type != nil && tv.Type.String() == "os/exec.Cmd" {
							s := site{p.PkgPath, name, "exec.Cmd{}"}
							f.starters = append(f.starters, s)
						}
					}
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					fn := calleeOf(p.TypesInfo, call)
					if fn == nil {
						return true
					}
					full := fn.FullName()
					if starters[full] {
						f.starters = append(f.starters, site{p.PkgPath, name, strings.ReplaceAll(shortName(fn), "(remotecommand.Executor)", "remotecommand.Executor")})
					}
					sig := fn.Type().(*types.Signature)
					params := sig.Params()
					switch {
					case fn.Name() == "Run" && sig.Recv() != nil && params.Len() == 3 && isLimits(params.At(2).Type()) && types.Identical(params.At(1).Type(), types.NewSlice(types.Typ[types.String])):
						if !isArgvCall(p.TypesInfo, call.Args[1]) {
							f.rawRuns = append(f.rawRuns, site{p.PkgPath, name, shortName(fn)})
						}
					case fn.Name() == "Write" && sig.Recv() != nil && params.Len() == 3 && isTicket(params.At(1).Type()):
						f.writePath = append(f.writePath, site{p.PkgPath, name, shortName(fn)})
					case fn.Name() == "Argv" && sig.Recv() != nil && isTicket(sig.Recv().Type()):
						f.writePath = append(f.writePath, site{p.PkgPath, name, shortName(fn)})
					case fn.Pkg() != nil && fn.Pkg().Path() == module+"/pkg/cephcmd" && fn.Name() == "Call" && sig.Recv() == nil:
						f.writePath = append(f.writePath, site{p.PkgPath, name, shortName(fn)})
					case fn.Name() == "command" && fn.Pkg() != nil && fn.Pkg().Path() == module+"/pkg/sshrunner" && name == "onLease.Run":
						f.rawRuns = append(f.rawRuns, site{p.PkgPath, name, shortName(fn)})
					}
					return true
				})
			}
		}
	}
	return f
}

// isArgvCall says whether e is X.Argv() or X.ArgvFor(release) of a built command of cephcmd.
func isArgvCall(info *types.Info, e ast.Expr) bool {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	fn := calleeOf(info, call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != module+"/pkg/cephcmd" {
		return false
	}
	return (fn.Name() == "Argv" && len(call.Args) == 0) || (fn.Name() == "ArgvFor" && len(call.Args) == 1)
}

// buildersIn are the []string literals with a command word, the fmt calls with a command in their text and a value
// put in, and the concatenations of a command text with a value, within n.
func buildersIn(p *packages.Package, n ast.Node, fn string) []site {
	var out []site
	add := func(what string) { out = append(out, site{p.PkgPath, fn, what}) }
	constText := func(e ast.Expr) (string, bool) {
		tv, ok := p.TypesInfo.Types[e]
		if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
			return "", false
		}
		return constant.StringVal(tv.Value), true
	}
	ast.Inspect(n, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			tv, ok := p.TypesInfo.Types[n]
			if !ok || tv.Type == nil {
				return true
			}
			if s, ok := tv.Type.Underlying().(*types.Slice); ok && types.Identical(s.Elem(), types.Typ[types.String]) {
				var words []string
				for _, el := range n.Elts {
					if v, ok := constText(el); ok {
						words = append(words, v)
					}
				}
				if w, ok := commandWords(words); ok {
					add(fmt.Sprintf("[]string with %q", w))
				}
			}
		case *ast.CallExpr:
			fn := calleeOf(p.TypesInfo, n)
			if fn == nil || fn.Pkg() == nil || (fn.Pkg().Path() != "fmt" && (fn.Pkg().Path() != "strings" || fn.Name() != "Join")) {
				return true
			}
			variable := false
			var text string
			for _, a := range n.Args {
				if v, ok := constText(a); ok {
					text += v + " "
				} else {
					variable = true
				}
			}
			if variable && commandText.MatchString(text) {
				add(fn.Pkg().Name() + "." + fn.Name() + " with " + fmt.Sprintf("%q", strings.TrimSpace(text)))
			}
		case *ast.BinaryExpr:
			if n.Op != token.ADD {
				return true
			}
			l, lok := constText(n.X)
			r, rok := constText(n.Y)
			if lok != rok {
				v := l + r
				if commandText.MatchString(v) {
					add(fmt.Sprintf("%q + a value", v))
				}
			}
		}
		return true
	})
	return out
}

func check(t *testing.T, kind string, sites []site, allowed map[string]string, byPackage bool) {
	t.Helper()
	var bad []string
	used := map[string]bool{}
	for _, s := range sites {
		key := strings.TrimPrefix(s.pkg, module+"/") + " " + s.fn + ": " + s.what
		pkgKey := strings.TrimPrefix(s.pkg, module+"/") + " (package)"
		fnKey := strings.TrimPrefix(s.pkg, module+"/") + " " + s.fn
		switch {
		case allowed[key] != "":
			used[key] = true
		case byPackage && allowed[pkgKey] != "":
			used[pkgKey] = true
		case byPackage && allowed[fnKey] != "":
			used[fnKey] = true
		default:
			bad = append(bad, key)
		}
	}
	sort.Strings(bad)
	bad = slices.Compact(bad)
	for _, b := range bad {
		t.Errorf("%s not on the list: %s", kind, b)
	}
	for k := range allowed {
		if !used[k] {
			t.Errorf("%s: the list names %q, which is no longer in the source: take it off", kind, k)
		}
	}
}

func TestOnlyTheListedSitesStartAProcessOrSession(t *testing.T) {
	check(t, "a start of a process, SSH session or exec stream", find(t).starters, allowedStarters, false)
}

func TestNoRawVectorReachesARunner(t *testing.T) {
	check(t, "a vector given to a runner that is not the Argv of a built command", find(t).rawRuns, allowedRawRuns, false)
}

func TestOnlyTheGateSendsAWrite(t *testing.T) {
	check(t, "a step of the write path", find(t).writePath, allowedWritePath, false)
}

func TestNoCommandIsBuiltFromStrings(t *testing.T) {
	check(t, "a command built from strings", find(t).builders, allowedBuilders, true)
}

// calls are the names of the functions that the declaration fn of package pkg calls, in source order.
func calls(t *testing.T, pkg, fn string) []string {
	t.Helper()
	for _, p := range load(t) {
		if p.PkgPath != module+"/"+pkg {
			continue
		}
		for _, file := range p.Syntax {
			for _, decl := range file.Decls {
				d, ok := decl.(*ast.FuncDecl)
				if !ok || d.Body == nil || funcName(d) != fn {
					continue
				}
				var out []string
				ast.Inspect(d.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok {
						if f := calleeOf(p.TypesInfo, call); f != nil {
							out = append(out, f.Name())
						}
					}
					return true
				})
				return out
			}
		}
	}
	t.Fatalf("no %s in %s", fn, pkg)
	return nil
}

// The gate renders a write and reads it back before it sends it, and a ticket is read back once more when a runner
// takes it: dropping either read fails here.
func TestTheGateReadsBackBeforeItSends(t *testing.T) {
	send := calls(t, "pkg/cephgate", "Send")
	agree, call := slices.Index(send, "agree"), slices.Index(send, "Call")
	if agree < 0 || call < 0 || agree > call || slices.Contains(send, "render") {
		t.Errorf("Send must take its vector from agree, before Call, and never render on its own: %v", send)
	}
	for _, fn := range []string{"agree", "(*Ticket).Argv"} {
		if !slices.Contains(calls(t, "pkg/cephgate", fn), "parse") {
			t.Errorf("%s does not read the vector back with parse", fn)
		}
	}
	if !slices.Contains(calls(t, "pkg/cephgate", "agree"), "render") {
		t.Error("agree does not render")
	}
	// Send and the dry run's Check judge with the same function, approve: a preview says what the gate would refuse.
	for _, fn := range []string{"Send", "Check"} {
		if !slices.Contains(calls(t, "pkg/cephgate", fn), "approve") {
			t.Errorf("%s does not judge with approve", fn)
		}
	}
	approve := calls(t, "pkg/cephgate", "approve")
	for _, need := range []string{"Off", "valid", "read", "judge"} {
		if !slices.Contains(approve, need) {
			t.Errorf("approve does not call %s: %v", need, approve)
		}
	}
	if send := calls(t, "pkg/cephgate", "Send"); !slices.Contains(send, "unchanged") || slices.Index(send, "unchanged") > slices.Index(send, "Call") {
		t.Errorf("Send must read the OSD map once more before it sends: %v", send)
	}
	if !slices.Contains(calls(t, "pkg/sshrunner", "changeVector"), "validChangeVector") {
		t.Error("the runners no longer check a change vector of their own")
	}
	for _, fn := range []string{"(*Runner).Run", "(*Toolbox).Run"} {
		if !slices.Contains(calls(t, "pkg/sshrunner", fn), "command") || slices.Contains(calls(t, "pkg/sshrunner", fn), "changeCommand") {
			t.Errorf("%s must take only reads", fn)
		}
	}
}
