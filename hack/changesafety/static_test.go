// The race detector finds a data race inside go/types (Named.unpack against Checker.isComplete) while go/packages
// type-checks packages in parallel: not in this code, which loads one platform after the other. The job "Change
// safety" runs these tests without it; the job "Go" with -race leaves them out.

//go:build !race

package changesafety

import (
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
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

// site is one use: the package, the function it stands in (a method as Type.Method, "(package)" for a declaration
// outside a function), and what it uses or builds. A use of a starter is judged by its file.
type site struct {
	pkg, fn, what string
}

func (s site) String() string {
	return strings.TrimPrefix(s.pkg, module+"/") + " " + s.fn + ": " + s.what
}

// starterPackages are packages each of whose objects starts a process, opens an SSH session or an exec stream, or makes
// one that can.
var starterPackages = map[string]bool{
	"os/exec":                              true,
	"k8s.io/client-go/tools/remotecommand": true,
	"github.com/omniviewdev/systems-broker/pkg/sshshell": true,
}

// keptStarters are the methods that check or remove the broker that stays on a node.
var keptStarters = map[string]bool{"CheckKept": true, "RemoveKept": true}

// starterNames are the objects of other packages that do: SSH clients, sessions and channels, and the process calls of
// the operating system.
var (
	sshStarters = map[string]bool{"Session": true, "Client": true, "Dial": true, "NewClient": true, "NewClientConn": true, "NewSession": true,
		"OpenChannel": true, "Channel": true, "NewChannel": true, "Conn": true}
	sysStarter = regexp.MustCompile(`Exec|Fork|StartProcess|CreateProcess|Syscall|Spawn|Ptrace|ShellExecute|ProcAttr`)
)

// starterObject says whether obj starts a process or a session, or is a type or value that can.
func starterObject(obj types.Object) bool {
	if obj == nil || obj.Pkg() == nil {
		return false
	}
	// CheckKept and RemoveKept of the brokers run a fixed script of the library on a node over its SSH connection. They take
	// a host name and a scope and no command, but they open a session, so they are a start by name: of the library's and of
	// the plugin's own interface that stands for it.
	if fn, ok := obj.(*types.Func); ok && keptStarters[fn.Name()] {
		return true
	}
	switch path := obj.Pkg().Path(); {
	case starterPackages[path]:
		// Its functions and types; its error values and LookPath start nothing.
		_, isVar := obj.(*types.Var)
		return !isVar && obj.Name() != "LookPath"
	case path == "golang.org/x/crypto/ssh":
		return sshStarters[obj.Name()]
	case path == "os":
		return obj.Name() == "StartProcess" || obj.Name() == "ProcAttr"
	case path == "syscall" || path == "golang.org/x/sys/unix" || path == "golang.org/x/sys/windows":
		return sysStarter.MatchString(obj.Name())
	}
	return false
}

// starterType says whether t is or holds a type of a starter: *exec.Cmd, *ssh.Session, a remotecommand.Executor, a
// function or an interface that gives or takes one.
func starterType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil || seen[t] {
		return false
	}
	seen[t] = true
	switch t := t.(type) {
	case *types.Named:
		if starterObject(t.Obj()) {
			return true
		}
		for i := range t.TypeArgs().Len() {
			if starterType(t.TypeArgs().At(i), seen) {
				return true
			}
		}
		// A named interface of this module that gives a starter, as a local interface of NewSession would.
		if iface, ok := t.Underlying().(*types.Interface); ok && t.Obj().Pkg() != nil && strings.HasPrefix(t.Obj().Pkg().Path(), module) {
			return starterType(iface, seen)
		}
	case *types.Alias:
		return starterType(types.Unalias(t), seen)
	case *types.Pointer:
		return starterType(t.Elem(), seen)
	case *types.Slice:
		return starterType(t.Elem(), seen)
	case *types.Array:
		return starterType(t.Elem(), seen)
	case *types.Map:
		return starterType(t.Key(), seen) || starterType(t.Elem(), seen)
	case *types.Chan:
		return starterType(t.Elem(), seen)
	case *types.Signature:
		return starterType(t.Params(), seen) || starterType(t.Results(), seen)
	case *types.Tuple:
		for i := range t.Len() {
			if starterType(t.At(i).Type(), seen) {
				return true
			}
		}
	case *types.Interface:
		for i := range t.NumMethods() {
			if starterType(t.Method(i).Type(), seen) {
				return true
			}
		}
	case *types.Struct:
		for i := range t.NumFields() {
			if starterType(t.Field(i).Type(), seen) {
				return true
			}
		}
	}
	return false
}

// allowedStarters are the functions that may use a starter (file and function), with the reason. Any use counts: a
// call, a method or function value, a type, an interface that gives one.
var allowedStarters = map[string]string{
	"pkg/sshrunner/runner.go (*Runner).execMode":                     "the one SSH session of the plain and cephadm runners; its vector comes only from command (reads of the table) or changeCommand (a ticket of the gate)",
	"pkg/sshrunner/batch.go (*Runner).execBatch":                     "the one SSH session of a batch of reads of the plain and cephadm runners; its vectors come only from command, for reads of ceph of the table (validVector), never from a change or a tool",
	"pkg/sshrunner/runner.go alive":                                  "a keepalive request on the SSH client of the lease; it opens no session",
	"pkg/plugin/brokerkept.go (*session).checkKept":                  "the one place that asks a host what it holds of the broker: a fixed check of the library on the host's shared SSH connection, for a host name of the connection; it takes no command, and only a person's press reaches it (runBrokerAction)",
	"pkg/plugin/brokerkept.go (*session).removeKept":                 "the one place that removes the broker a host keeps: a fixed removal of the library, with its own checks of owner and marker, for a host name of the connection and the scope own or all; it takes no command, and only a person's confirmed press reaches it (runBrokerAction)",
	"pkg/sshrunner/kube.go (*kubeAPI).executor":                      "makes the exec stream of the toolbox runner, for (*Toolbox).exec only",
	"pkg/sshrunner/toolbox.go (*Toolbox).exec":                       "runs the vector of (*Toolbox).command or changeCommand in the pod",
	"pkg/sshrunner/sshdtest/sshdtest.go (*Node).serve":               "test helper: the SSH server of a fake node on this computer",
	"pkg/sshrunner/sshdtest/sshdtest.go (*Node).session":             "test helper: a session of the fake node",
	"pkg/sshrunner/sshdtest/sshdtest.go (*Node).exec":                "test helper: runs the fake ceph program of a fake node",
	"pkg/sshrunner/sshdtest/sshdtest.go (*Node).execWithoutTerminal": "test helper: the same without a terminal",
	"pkg/sshrunner/sshdtest/sshdtest.go startOnTerminal":             "test helper: the same on a terminal",
	"pkg/sshrunner/sshdtest/jump.go (*Jump).serve":                   "test helper: the jump host of the fake nodes",
	"pkg/sshrunner/sshdtest/kube.go (*Kube).run":                     "test helper: runs the fake ceph program of a fake pod",
	"cmd/ceph-record/main.go (*cliRunner).Run":                       "developer tool: records the read table with the local ceph program; its Run takes only vectors of the read table",
	"hack/sandbox/main.go remote":                                    "sandbox driver, not in the plugin: fixed commands on the sandbox node",
	"hack/sandbox/main.go endOfRemote":                               "sandbox driver: sees a command end on the node",
	"hack/sandbox/rook.go (*kube).ps":                                "sandbox driver: ps in the sandbox pod",
	"hack/sandbox/rook.go ctl":                                       "sandbox driver: the script that stops and starts sandbox pods",
	"hack/sandboxchanges/main.go main":                               "sandbox driver: starts the plugin binary under test",
	"hack/sandboxchanges/main.go node":                               "sandbox driver: a shell on the sandbox node for the attack runs",
	"hack/sandboxhost/main.go main":                                  "sandbox driver: starts the plugin binary under test",
	"hack/sandboxhost/main.go daemons":                               "sandbox driver: the sandbox control script",
	"hack/sandboxhost/rook.go rookMain":                              "sandbox driver: starts the plugin binary under test",
	"hack/sandboxhost/rook.go podRestart":                            "sandbox driver: deletes a sandbox pod",
	"hack/mutants/main.go run":                                       "the mutation check: runs go test on a copy of the source",
}

// sinks are the functions of the runners that send a vector they are given: only the listed sites may give one.
var sinks = map[string]bool{
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner.Runner).exec":       true,
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner.Runner).send":       true,
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner.Runner).execBatch":  true,
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner.Runner).runPlanned": true,
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner.Runner).execMode":   true,
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner.Toolbox).exec":      true,
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner.Toolbox).send":      true,
	// The two places that open a session on a node to check or remove the kept broker: only a person's action reaches them.
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/plugin.session).checkKept":  true,
	"(*github.com/mononendev/omniview-plugin-ceph/pkg/plugin.session).removeKept": true,
}

// allowedSinks is every use of a sink, with the reason.
var allowedSinks = map[string]string{
	"pkg/sshrunner (*Runner).Run: (*sshrunner.Runner).send":               "a read: the vector of command",
	"pkg/sshrunner (*Runner).send: (*sshrunner.Runner).execMode":          "a read made again without a file for its standard error, on a node with a full disk",
	"pkg/sshrunner (*Runner).exec: (*sshrunner.Runner).execMode":          "exec is execMode with the usual standard error",
	"pkg/sshrunner (*Runner).RunBatch: (*sshrunner.Runner).runPlanned":    "a batch of reads: the vectors that RunBatch took from command, each checked by validVector and not sensitive",
	"pkg/sshrunner (*Runner).runPlanned: (*sshrunner.Runner).execBatch":   "a batch of reads: the vectors that RunBatch took from command, each a read of ceph of the table that is not sensitive",
	"pkg/sshrunner (*Runner).send: (*sshrunner.Runner).exec":              "send runs the vector it was given on a lease",
	"pkg/sshrunner (*Runner).Write: (*sshrunner.Runner).exec":             "a write: the vector of changeCommand, from a ticket of the gate",
	"pkg/sshrunner onLease.Run: (*sshrunner.Runner).exec":                 "a read on a lease: the vector of command",
	"pkg/sshrunner (*Toolbox).Run: (*sshrunner.Toolbox).send":             "a read: the vector of command",
	"pkg/sshrunner (*Toolbox).send: (*sshrunner.Toolbox).exec":            "send runs the vector it was given in a pod",
	"pkg/sshrunner (*Toolbox).Write: (*sshrunner.Toolbox).exec":           "a write: the vector of changeCommand, from a ticket of the gate",
	"pkg/sshrunner onPod.Run: (*sshrunner.Toolbox).exec":                  "a read in one pod: the vector of command",
	"pkg/plugin (*session).runBrokerAction: (*plugin.session).checkKept":  "the action of the broker section, which the descriptor keeps from agents and menus",
	"pkg/plugin (*session).runBrokerAction: (*plugin.session).removeKept": "the action of the broker section, which the descriptor confirms and keeps from agents and menus",
}

// the write path: who may use what. A use is any: a call, a method value, a method expression.
var allowedWritePath = map[string]string{
	"pkg/cephgate sendOne: cephgate.Target.Write":                        "the gate hands its ticket to the runner",
	"pkg/cephgate sendOne: cephcmd.Call":                                 "the gate runs the write under the limits of its entry",
	"pkg/cephgate sendOne: cephgate.Ticket{}":                            "the one place a ticket is made",
	"pkg/cephgate sendOne: field Ticket.argv":                            "the one place a ticket is made",
	"pkg/cephgate sendOne: field Ticket.until":                           "the one place a ticket is made",
	"pkg/cephgate sendOne: field Ticket.still":                           "the one place a ticket is made",
	"pkg/cephgate (*Ticket).Usable: field Ticket.argv":                   "the ticket's own check",
	"pkg/cephgate (*Ticket).Usable: field Ticket.until":                  "the ticket's own check",
	"pkg/cephgate (*Ticket).Usable: field Ticket.used":                   "the ticket's own check",
	"pkg/cephgate (*Ticket).Argv: field Ticket.argv":                     "the ticket gives its vector once",
	"pkg/cephgate (*Ticket).Argv: field Ticket.until":                    "the ticket gives its vector once",
	"pkg/cephgate (*Ticket).Argv: field Ticket.still":                    "the caller's checks, right before the vector leaves",
	"pkg/cephgate (*Ticket).Argv: field Ticket.used":                     "the ticket gives its vector once",
	"pkg/cephcmd Exec: cephcmd.Call":                                     "the read path",
	"pkg/sshrunner changeVector: (*cephgate.Ticket).Argv":                "the runners take the vector of a write only from a ticket",
	"pkg/sshrunner (*Runner).Write: sshrunner.changeUsable":              "the runner checks the ticket before it connects",
	"pkg/sshrunner (*Runner).Write: (*sshrunner.Runner).changeCommand":   "the runner takes the vector once it is connected",
	"pkg/sshrunner (*Runner).changeCommand: sshrunner.changeVector":      "the vector of the ticket, checked again",
	"pkg/sshrunner (*Toolbox).Write: sshrunner.changeUsable":             "the runner checks the ticket before it connects",
	"pkg/sshrunner (*Toolbox).Write: (*sshrunner.Toolbox).changeCommand": "the runner takes the vector once a pod of the cluster is there",
	"pkg/sshrunner (*Toolbox).changeCommand: sshrunner.changeVector":     "the vector of the ticket, checked again",
	"pkg/cephgate/gatetest (*Model).Write: (*cephgate.Ticket).Argv":      "test model: the fake ceph program of the gate's tests",
}

// allowedVectors are the places that make a cephcmd.Vector with words.
var allowedVectors = map[string]string{
	"pkg/cephcmd Command.ArgvFor: cephcmd.Vector{...}": "the one place a vector is made: from an entry of the read table (ceph or a storage tool) and its typed parameters",
	"pkg/cephcmd Command.ArgvFor: field Vector.words":  "the same",
	"pkg/cephcmd Vector.Words: field Vector.words":     "gives a copy of the words to a runner",
}

// banned are uses that no file of the plugin (pkg/, cmd/) may have: unsafe, writes through reflect, and go:linkname
// in any file of the module. With them, a ticket or a vector could be forged past every check here.
var reflectWrites = regexp.MustCompile(`^(Set.*|NewAt|Copy|UnsafeAddr|UnsafePointer|Swapper)$`)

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

// releasePlatforms are the platforms of the release, as publish.yaml builds them: the source is read for each, so that a
// file for one of them (a _windows.go, a //go:build darwin) is judged as well.
func releasePlatforms(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "publish.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+PLATFORMS:\s*(.+)$`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("publish.yaml names no PLATFORMS")
	}
	platforms := strings.Fields(string(m[1]))
	if len(platforms) < 2 || !slices.Contains(platforms, "linux_amd64") || !slices.Contains(platforms, "windows_amd64") {
		t.Fatalf("publish.yaml names the platforms %v", platforms)
	}
	return platforms
}

var (
	loadOnce sync.Once
	loaded   map[string][]*packages.Package
	loadErr  error
)

// load loads every package of the module, without tests, once for each platform of the release.
func load(t *testing.T) map[string][]*packages.Package {
	t.Helper()
	platforms := releasePlatforms(t)
	loadOnce.Do(func() {
		// One platform after the other: loads at the same time race inside go/packages (seen with -race).
		loaded = map[string][]*packages.Package{}
		for _, pl := range platforms {
			goos, goarch, _ := strings.Cut(pl, "_")
			cfg := &packages.Config{Mode: packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
				Dir: filepath.Join("..", ".."), Env: append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")}
			pkgs, err := packages.Load(cfg, "./...")
			loaded[pl] = pkgs
			loadErr = errors.Join(loadErr, err)
		}
	})
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	for pl, pkgs := range loaded {
		if len(pkgs) == 0 {
			t.Fatalf("%s: no package loaded", pl)
		}
		for _, p := range pkgs {
			for _, e := range p.Errors {
				t.Fatalf("%s: %s: %v", pl, p.PkgPath, e)
			}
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

// findings are the uses of each kind in the module's packages (tests excluded), over every platform of the release.
type findings struct {
	starters, sinks, writePath, vectors, builders, banned []site
	// runnerVector is the type of the vector parameter of cephcmd.Runner.Run.
	runnerVector []string
}

var (
	findOnce sync.Once
	found    findings
)

func find(t *testing.T) findings {
	t.Helper()
	byPlatform := load(t)
	findOnce.Do(func() {
		for _, pkgs := range byPlatform {
			f := walk(pkgs)
			found.starters = append(found.starters, f.starters...)
			found.sinks = append(found.sinks, f.sinks...)
			found.writePath = append(found.writePath, f.writePath...)
			found.vectors = append(found.vectors, f.vectors...)
			found.builders = append(found.builders, f.builders...)
			found.banned = append(found.banned, f.banned...)
			found.runnerVector = append(found.runnerVector, f.runnerVector...)
		}
	})
	return found
}

func isNamed(t types.Type, pkg, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == module+"/"+pkg && n.Obj().Name() == name
}

func isTicket(t types.Type) bool {
	p, ok := types.Unalias(t).(*types.Pointer)
	return ok && isNamed(p.Elem(), "pkg/cephgate", "Ticket")
}

// takesTicket says whether the function has a *cephgate.Ticket parameter.
func takesTicket(sig *types.Signature) bool {
	for i := range sig.Params().Len() {
		if isTicket(sig.Params().At(i).Type()) {
			return true
		}
	}
	return false
}

// fieldsOf are the fields of the struct type name of the package pkg (a path in the module) in pkgs.
func fieldsOf(pkgs []*packages.Package, pkg, name string) map[*types.Var]bool {
	out := map[*types.Var]bool{}
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		if p.PkgPath != module+"/"+pkg || p.Types == nil {
			return
		}
		if tn, ok := p.Types.Scope().Lookup(name).(*types.TypeName); ok {
			if st, ok := tn.Type().Underlying().(*types.Struct); ok {
				for i := range st.NumFields() {
					out[st.Field(i)] = true
				}
			}
		}
	})
	return out
}

// plugin says whether the file is of the plugin or its tools (pkg/, cmd/), where unsafe and writes through reflect are
// banned.
func plugin(rel string) bool { return strings.HasPrefix(rel, "pkg/") || strings.HasPrefix(rel, "cmd/") }

func walk(pkgs []*packages.Package) findings {
	var f findings
	fields, vectorFields := fieldsOf(pkgs, "pkg/cephgate", "Ticket"), fieldsOf(pkgs, "pkg/cephcmd", "Vector")
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	for _, p := range pkgs {
		info := p.TypesInfo
		if p.PkgPath == module+"/pkg/cephcmd" {
			if tn, ok := p.Types.Scope().Lookup("Runner").(*types.TypeName); ok {
				iface := tn.Type().Underlying().(*types.Interface)
				for i := range iface.NumMethods() {
					if m := iface.Method(i); m.Name() == "Run" {
						f.runnerVector = append(f.runnerVector, m.Type().(*types.Signature).Params().At(1).Type().String())
					}
				}
			}
		}
		for _, file := range p.Syntax {
			name := p.Fset.Position(file.Pos()).Filename
			rel, err := filepath.Rel(root, name)
			if err != nil {
				rel = name
			}
			rel = filepath.ToSlash(rel)
			for _, cg := range file.Comments {
				for _, c := range cg.List {
					if strings.HasPrefix(c.Text, "//go:linkname") {
						f.banned = append(f.banned, site{p.PkgPath, rel, "//go:linkname"})
					}
				}
			}
			for _, decl := range file.Decls {
				fn := "(package)"
				var body ast.Node = decl
				if d, ok := decl.(*ast.FuncDecl); ok {
					fn = funcName(d)
					if d.Body == nil {
						continue
					}
				}
				if g, ok := decl.(*ast.GenDecl); ok {
					f.builders = append(f.builders, buildersIn(p, g, fn)...)
				} else {
					f.builders = append(f.builders, buildersIn(p, decl.(*ast.FuncDecl).Body, fn)...)
				}
				add := func(list *[]site, what string) { *list = append(*list, site{p.PkgPath, fn, what}) }
				ast.Inspect(body, func(n ast.Node) bool {
					if e, ok := n.(ast.Expr); ok {
						if tv, ok := info.Types[e]; ok && starterType(tv.Type, map[types.Type]bool{}) {
							f.starters = append(f.starters, site{rel, fn, "a value of type " + tv.Type.String()})
						}
					}
					switch n := n.(type) {
					case *ast.CompositeLit:
						tv, ok := info.Types[n]
						if !ok {
							return true
						}
						switch {
						case isNamed(tv.Type, "pkg/cephgate", "Ticket"):
							add(&f.writePath, "cephgate.Ticket{}")
						case isNamed(tv.Type, "pkg/cephcmd", "Vector") && len(n.Elts) > 0:
							add(&f.vectors, "cephcmd.Vector{...}")
						}
					case *ast.Ident:
						obj := info.Uses[n]
						if obj == nil {
							return true
						}
						if starterObject(obj) {
							f.starters = append(f.starters, site{rel, fn, obj.Pkg().Path() + "." + obj.Name()})
						}
						if plugin(rel) && obj.Pkg() != nil {
							switch {
							case obj.Pkg().Path() == "unsafe":
								f.banned = append(f.banned, site{p.PkgPath, rel, "unsafe." + obj.Name()})
							case obj.Pkg().Path() == "reflect" && reflectWrites.MatchString(obj.Name()):
								if _, isFunc := obj.(*types.Func); isFunc {
									f.banned = append(f.banned, site{p.PkgPath, rel, "reflect " + obj.Name()})
								}
							}
						}
						if v, ok := obj.(*types.Var); ok && fields[v] {
							add(&f.writePath, "field Ticket."+v.Name())
						}
						if v, ok := obj.(*types.Var); ok && vectorFields[v] {
							// Any use: a literal, an assignment, a read.
							add(&f.vectors, "field Vector."+v.Name())
						}
						fun, ok := obj.(*types.Func)
						if !ok {
							return true
						}
						fun = fun.Origin()
						sig := fun.Type().(*types.Signature)
						switch {
						case sinks[fun.FullName()]:
							add(&f.sinks, shortName(fun))
						case takesTicket(sig):
							add(&f.writePath, strings.ReplaceAll(shortName(fun), "(cephgate.Target)", "cephgate.Target"))
						case fun.Name() == "Argv" && sig.Recv() != nil && isTicket(sig.Recv().Type()):
							add(&f.writePath, shortName(fun))
						case fun.Pkg() != nil && fun.Pkg().Path() == module+"/pkg/cephcmd" && fun.Name() == "Call" && sig.Recv() == nil:
							add(&f.writePath, shortName(fun))
						}
					}
					return true
				})
			}
		}
	}
	return f
}

// splitters cut a text into words.
var splitters = map[string]bool{"Fields": true, "FieldsFunc": true, "Split": true, "SplitN": true, "SplitAfter": true, "SplitAfterN": true, "FieldsSeq": true, "SplitSeq": true}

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
			if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "strings" && splitters[fn.Name()] && len(n.Args) > 0 {
				// A command text cut into words: a vector built from a string.
				if v, ok := constText(n.Args[0]); ok && commandText.MatchString(v) {
					add("strings." + fn.Name() + " of " + fmt.Sprintf("%q", v))
				}
				return true
			}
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

// Every use of what starts a process, an SSH session or an exec stream stands in a listed function, on every platform
// of the release.
func TestOnlyTheListedFunctionsStartAProcessOrSession(t *testing.T) {
	var bad []string
	used := map[string]bool{}
	for _, st := range find(t).starters {
		key := st.pkg + " " + st.fn
		if allowedStarters[key] == "" {
			bad = append(bad, key+": "+st.what)
		}
		used[key] = true
	}
	slices.Sort(bad)
	for _, b := range slices.Compact(bad) {
		t.Errorf("a start of a process, SSH session or exec stream in a function not on the list: %s", b)
	}
	for fn := range allowedStarters {
		if !used[fn] {
			t.Errorf("the list names %s, which no longer starts anything: take it off", fn)
		}
	}
}

// Only the listed sites give a vector to the functions of the runners that send it.
func TestOnlyTheListedSitesGiveARunnerItsVector(t *testing.T) {
	check(t, "a use of a sending function of a runner", find(t).sinks, allowedSinks, false)
}

// A runner takes a read only as a cephcmd.Vector, which only the read table makes: a plain []string cannot be given to
// it. (A write reaches it only as a ticket: TestOnlyTheGateSendsAWrite.)
func TestNoRawVectorReachesARunner(t *testing.T) {
	f := find(t)
	if len(f.runnerVector) == 0 {
		t.Fatal("no cephcmd.Runner.Run found")
	}
	for _, v := range f.runnerVector {
		if v != module+"/pkg/cephcmd.Vector" {
			t.Errorf("cephcmd.Runner.Run takes a %s, not a cephcmd.Vector", v)
		}
	}
	for _, p := range load(t)["linux_amd64"] {
		if p.PkgPath != module+"/pkg/cephcmd" {
			continue
		}
		st := p.Types.Scope().Lookup("Vector").Type().Underlying().(*types.Struct)
		for i := range st.NumFields() {
			if st.Field(i).Exported() {
				t.Errorf("cephcmd.Vector has the exported field %s: a vector could be made of strings", st.Field(i).Name())
			}
		}
	}
	check(t, "a cephcmd.Vector made", f.vectors, allowedVectors, false)
}

func TestOnlyTheGateSendsAWrite(t *testing.T) {
	check(t, "a step of the write path", find(t).writePath, allowedWritePath, false)
}

func TestNoCommandIsBuiltFromStrings(t *testing.T) {
	check(t, "a command built from strings", find(t).builders, allowedBuilders, true)
}

// No file of the plugin uses unsafe or writes through reflect, and no file of the module links a name: with them a
// ticket or a vector could be forged past every check here.
func TestNoUnsafeReflectWritesOrLinkname(t *testing.T) {
	var bad []string
	for _, b := range find(t).banned {
		bad = append(bad, b.fn+": "+b.what)
	}
	slices.Sort(bad)
	for _, b := range slices.Compact(bad) {
		t.Errorf("banned: %s", b)
	}
}

// calls are the names of the functions that the declaration fn of package pkg calls, in source order.
func calls(t *testing.T, pkg, fn string) []string {
	t.Helper()
	for _, p := range load(t)["linux_amd64"] {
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
	send := calls(t, "pkg/cephgate", "sendOne")
	agree, call := slices.Index(send, "agree"), slices.Index(send, "Call")
	if agree < 0 || call < 0 || agree > call || slices.Contains(send, "render") {
		t.Errorf("sendOne must take its vector from agree, before Call, and never render on its own: %v", send)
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
	for _, fn := range []string{"sendOne", "Check"} {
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
	if send := calls(t, "pkg/cephgate", "sendOne"); !slices.Contains(send, "unchanged") || slices.Index(send, "unchanged") > slices.Index(send, "Call") {
		t.Errorf("sendOne must read the OSD map once more before it sends: %v", send)
	}
	if !slices.Contains(calls(t, "pkg/sshrunner", "changeVector"), "validChangeVector") {
		t.Error("the runners no longer check a change vector of their own")
	}
	for _, fn := range []string{"(*Runner).Run", "(*Toolbox).Run", "(*Runner).RunBatch"} {
		if !slices.Contains(calls(t, "pkg/sshrunner", fn), "command") || slices.Contains(calls(t, "pkg/sshrunner", fn), "changeCommand") {
			t.Errorf("%s must take only reads", fn)
		}
	}
	// A batch takes only reads of ceph: a tool command (rbd, radosgw-admin) and a change never go in one.
	if rb := calls(t, "pkg/sshrunner", "(*Runner).RunBatch"); !slices.Contains(rb, "validVector") || slices.Contains(rb, "Write") || slices.Contains(rb, "changeVector") {
		t.Errorf("(*Runner).RunBatch must take only the reads of ceph of the table: %v", rb)
	}
}

// testHelpers are the packages that only tests and the tools of cmd/ and hack/ may import: a fake cluster, a fake ceph or a model with a
// fake runner has no place in the plugin.
var testHelpers = []string{module + "/pkg/sshrunner/sshdtest", module + "/pkg/cephgate/gatetest", module + "/pkg/cephcmd/cephcmdtest"}

// No package of the plugin (its code without the tests) imports a test helper, on any platform of the
// release.
func TestNoPackageOfThePluginImportsATestHelper(t *testing.T) {
	for pl, pkgs := range load(t) {
		for _, p := range pkgs {
			// The plugin is pkg/ (its main is pkg/main.go); cmd/ and hack/ are tools that are not released.
			if !strings.HasPrefix(p.PkgPath, module+"/pkg") || slices.Contains(testHelpers, p.PkgPath) {
				continue
			}
			for path := range p.Imports {
				if slices.Contains(testHelpers, path) {
					t.Errorf("%s: %s imports %s", pl, p.PkgPath, path)
				}
			}
		}
	}
}

// The runners take a vector of rbd or radosgw-admin only through toolCommand, which checks it against the tool table
// and against the runner's own list of refused words (keys and writes): dropping either fails here.
func TestTheRunnersCheckToolVectors(t *testing.T) {
	for _, fn := range []string{"(*Runner).command", "(*Toolbox).command"} {
		if !slices.Contains(calls(t, "pkg/sshrunner", fn), "toolCommand") {
			t.Errorf("%s does not check tool vectors with toolCommand", fn)
		}
	}
	if !slices.Contains(calls(t, "pkg/sshrunner", "toolCommand"), "toolVector") {
		t.Error("toolCommand does not call toolVector")
	}
	if !slices.Contains(calls(t, "pkg/sshrunner", "toolVector"), "refusedToolVector") {
		t.Error("toolVector does not refuse the words of keys and writes")
	}
	for _, fn := range []string{"(*Runner).Run", "(*Toolbox).Run"} {
		if !slices.Contains(calls(t, "pkg/sshrunner", fn), "toolLane") {
			t.Errorf("%s does not keep the tools in their lane", fn)
		}
	}
}
