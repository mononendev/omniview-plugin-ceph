// Command mutants proves that the change-safety tests bite: it applies known bad changes, each to a throwaway copy of
// the source, and expects the named tests to fail on each. It exits non-zero when a bad change passes, or when a
// change no longer applies (the source moved and the mutant must be written again).
//
// Run it from the repository: go run ./hack/mutants [regexp], where the regular expression picks mutants by name.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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

// The same on the session of the batch-less path that replaced exec.
const fieldsExecMode = `package sshrunner

import (
	"context"
	"strings"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// mutantFieldsMode is a bad change: a change command cut from a string, sent through execMode.
func (r *Runner) mutantFieldsMode(ctx context.Context, lease *sshaccess.Lease) {
	_, _ = r.execMode(ctx, lease, strings.Fields("ceph osd out any --format json"), cephcmd.Limits{}, true)
}
`

// A vector that command() let through (a tool vector, with the users of the tools named) given to the batch.
const toolBatch = `package sshrunner

import (
	"context"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// mutantToolBatch is a bad change: a vector of rbd sent in a batch, past the tool lane and the pace.
func (r *Runner) mutantToolBatch(ctx context.Context, v cephcmd.Vector) {
	remote, _ := r.command(v.Words())
	_, _ = r.runPlanned(ctx, []plannedItem{{remote: remote}}, func(int, cephcmd.Output, error) {})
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

// A view of the shelves that asks a node what it keeps, outside the two listed functions.
const keptView = `package plugin

import (
	"context"

	"github.com/omniviewdev/systems-broker/pkg/nodebroker"
)

// mutantKeptView is a bad change: a removal of the kept broker from a function that is not on the list.
func (s *session) mutantKeptView(ctx context.Context) {
	_, _ = s.brokers.RemoveKept(ctx, "any", nodebroker.RemoveAll)
}
`

// A person-only function reached from a place other than the action of the broker section.
const keptSink = `package plugin

import "context"

// mutantKeptSink is a bad change: the check of the kept broker asked by a view.
func (s *session) mutantKeptSink(ctx context.Context) {
	_, _ = s.checkKept(ctx, "any")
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

// More bad changes that GuardReader found past the checks of c6e4c09.
const runWords = "// RunWords is a bad change: a session with any words, in a file of the runner that may start one.\n" +
	"func (r *Runner) RunWords(ctx context.Context, words []string) error {\n" +
	"\tlease, err := r.connected(ctx)\n" +
	"\tif err != nil {\n\t\treturn err\n\t}\n" +
	"\t_, err = sshshell.Start(ctx, lease.Client(), &sshshell.Options{Command: words})\n" +
	"\treturn err\n}\n\n"

const vectorField = `package cephcmd

// MutantSet is a bad change: a vector filled by assignment, not by a literal.
func MutantSet(v *Vector, words []string) { v.words = words }
`

const helperSkip = `package cephgate_test

import (
	"os"
	"testing"
)

func onCI() bool { return os.Getenv("GITHUB_ACTIONS") != "" }

// TestMutantHelperSkip is a bad change: a skip on the environment, read in a helper.
func TestMutantHelperSkip(t *testing.T) {
	if onCI() {
		t.SkipNow()
	}
}
`

const importHelper = `package plugin

import _ "github.com/mononendev/omniview-plugin-ceph/pkg/cephgate/gatetest"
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
	{name: "bypass fields_exec_mode: a command cut from a string to execMode", file: "pkg/sshrunner/mutant_fieldsmode.go", add: fieldsExecMode,
		pkgs: []string{"./hack/changesafety/"}, run: "GiveARunner|Built"},
	{name: "bypass tool_batch: a vector of the tool table to the batch", file: "pkg/sshrunner/mutant_toolbatch.go", add: toolBatch,
		pkgs: []string{"./hack/changesafety/"}, run: "GiveARunner"},
	{name: "bypass windows_file: a start in a Windows file", file: "pkg/plugin/mutant_windows.go", add: windowsFile,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass new_cmd: exec.Cmd made with new", file: "pkg/plugin/mutant_newcmd.go", add: newCmd,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass xsys_exec: unix.Exec", file: "pkg/plugin/mutant_xsys_linux.go", add: xsysExec,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass iface_session: NewSession through an interface", file: "pkg/plugin/mutant_session.go", add: ifaceSession,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass kept_view: RemoveKept from a function that is not on the list", file: "pkg/plugin/mutant_keptview.go", add: keptView,
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "bypass kept_sink: the check of the kept broker asked by a view", file: "pkg/plugin/mutant_keptsink.go", add: keptSink,
		pkgs: []string{"./hack/changesafety/"}, run: "GiveARunner"},
	{name: "the removal of the kept broker is offered to agents", file: "pkg/plugin/brokerkept.go",
		old: "Effect: sdkaction.EffectDestructive, OpenWorld: true, Presentation: notForAgents(),", new: "Effect: sdkaction.EffectDestructive, OpenWorld: true,",
		pkgs: []string{"./pkg/plugin/"}, run: "RemovalOfTheKept"},
	{name: "an upload is not ended when it shows no sign of life", file: "pkg/plugin/shelves.go",
		old: "} else if time.Since(moved) >= stall {", new: "} else if time.Since(moved) >= 1000*stall {",
		pkgs: []string{"./pkg/plugin/"}, run: "UploadIsCut"},
	{name: "an upload is cut by its age and not by its silence", file: "pkg/plugin/shelves.go",
		old: "last, moved = seen, time.Now()", new: "last = seen",
		pkgs: []string{"./pkg/plugin/"}, run: "UploadIsCut"},
	{name: "a host that uploads keeps its place among the reads", file: "pkg/plugin/shelves.go",
		old: "			s.drives.releaseSlot(host)\n", new: "",
		pkgs: []string{"./pkg/plugin/"}, run: "UploadingHostsDo"},
	{name: "a stop without a start marks the host stopped", file: "pkg/plugin/shelves.go",
		old: "	if cancel == nil || d.removing[host] {\n		d.mu.Unlock()\n		return false\n	}", new: "	if cancel == nil {\n		cancel = func(error) {}\n	}",
		pkgs: []string{"./pkg/plugin/"}, run: "LateOrDoubleStop"},
	{name: "a second removal runs beside the first", file: "pkg/plugin/shelves.go",
		old: "	if d.removing[host] {\n		d.mu.Unlock()\n		return errRemovalRunning\n	}", new: "",
		pkgs: []string{"./pkg/plugin/"}, run: "ARemovalEnds"},
	{name: "a removal does not end the start under way", file: "pkg/plugin/shelves.go",
		old: "		cancel(errRemoved)", new: "		_ = cancel",
		pkgs: []string{"./pkg/plugin/"}, run: "ARemovalEnds"},
	{name: "the page may choose the scope of a removal", file: "pkg/plugin/brokerkept.go",
		old: `parameters(req.Input, "host")`, new: `parameters(req.Input, "host", "scope")`,
		pkgs: []string{"./pkg/plugin/"}, run: "BrokerActionsAsk"},
	{name: "a removal that worked is undone by a failed look afterwards", file: "pkg/plugin/brokerkept.go",
		old: "			case kept.Removed && err != nil:", new: "			case false && kept.Removed && err != nil:",
		pkgs: []string{"./pkg/plugin/"}, run: "WorkedStaysRemoved"},
	{name: "a standing link is not said", file: "pkg/plugin/shelves.go",
		old: "if quiet >= quietAfter {", new: "if quiet >= 1000*quietAfter {",
		pkgs: []string{"./pkg/plugin/"}, run: "StandsStill"},
	{name: "a removal ends with the page that asked it", file: "pkg/plugin/brokerkept.go",
		old: "context.WithTimeout(context.WithoutCancel(ctx), keptTimeout)", new: "context.WithTimeout(ctx, keptTimeout)",
		pkgs: []string{"./pkg/plugin/"}, run: "SurvivesThePage"},
	{name: "a removal that runs out of time is taken for a failed one", file: "pkg/plugin/brokerkept.go",
		old: "			case rctx.Err() != nil || removalNotHandled(err):", new: "			case removalNotHandled(err):",
		pkgs: []string{"./pkg/plugin/"}, run: "RunsOutOfTime"},
	{name: "no answer is said outside the uploading phase", file: "pkg/plugin/shelves.go",
		old: "	if st.State != nodebroker.Starting || st.Phase != nodebroker.PhaseUploading {\n		delete(d.uploads, host)", new: "	if st.State != nodebroker.Starting {\n		delete(d.uploads, host)",
		pkgs: []string{"./pkg/plugin/"}, run: "StandsStill"},
	{name: "a late answer during an upload to this node is called lost", file: "pkg/sshrunner/runner.go",
		old: "	if same {\n		return true, true\n	}", new: "	if same && false {\n		return true, true\n	}",
		pkgs: []string{"./pkg/sshrunner/"}, run: "AnUploadMoves"},
	{name: "an upload to another host gives the keepalive no more time", file: "pkg/sshrunner/runner.go",
		old: "		wait = aliveWaitBusy", new: "		wait = aliveWait",
		pkgs: []string{"./pkg/sshrunner/"}, run: "AnUploadMoves"},
	{name: "an upload that stands still proves the connection", file: "pkg/sshrunner/access.go",
		old: "		if now.Sub(m.at) >= movedWithin {", new: "		if false {",
		pkgs: []string{"./pkg/sshrunner/"}, run: "AnUploadMoves"},
	{name: "a first look at the bytes of an upload proves the node", file: "pkg/sshrunner/access.go",
		old: "			m = uploadMark{sent: sent, at: now}\n", new: "			m = uploadMark{sent: sent, at: now, proved: true}\n",
		pkgs: []string{"./pkg/sshrunner/"}, run: "AnUploadMoves"},
	{name: "a late command keeps its session place while it waits", file: "pkg/sshrunner/runner.go",
		old: "		giveBack()\n		return r.ended(ctx, lease, err)", new: "		return r.ended(ctx, lease, err)",
		pkgs: []string{"./pkg/sshrunner/"}, run: "AnUploadMoves"},
	{name: "the answer of another lease is used for this one", file: "pkg/sshrunner/runner.go",
		old: "p.flight == nil && p.lease == lease && time.Since(p.at) < probeValid", new: "p.flight == nil && time.Since(p.at) < probeValid",
		pkgs: []string{"./pkg/sshrunner/"}, run: "LivenessAnswerBelongs"},
	{name: "a short negative answer is used for a longer wait", file: "pkg/sshrunner/runner.go",
		old: "(p.ok || p.wait >= wait)", new: "true",
		pkgs: []string{"./pkg/sshrunner/"}, run: "LivenessAnswerBelongs"},
	{name: "the watcher runs for ever", file: "pkg/plugin/shelves.go",
		old: "	for idle < 2 {", new: "	for idle < 1<<30 {",
		pkgs: []string{"./pkg/plugin/"}, run: "TheWatcherRuns"},
	{name: "fewer bytes do not begin the age again", file: "pkg/plugin/shelves.go",
		old: "	if st.BytesSent < u.lastSent {", new: "	if false {",
		pkgs: []string{"./pkg/plugin/"}, run: "TheWatcherRuns"},
	{name: "a copy that only others use is offered for removal", file: "pkg/plugin/brokers.go",
		old: "		if !k.OwnReference {", new: "		if false {",
		pkgs: []string{"./pkg/plugin/"}, run: "TheWordsOf"},
	{name: "a status that is late because of an upload is called unavailable", file: "pkg/plugin/provider.go",
		old: "case snap.Conn.State == cluster.ConnNoAnswer && s.busy(&snap.Conn):", new: "case false:",
		pkgs: []string{"./pkg/plugin/"}, run: "LateBecauseOfAnUpload"},
	{name: "a busy cluster is busy for ever", file: "pkg/plugin/provider.go",
		old: "nowFunc().Sub(conn.Since) > busyLimit", new: "false",
		pkgs: []string{"./pkg/plugin/"}, run: "LateBecauseOfAnUpload"},
	{name: "a busy cluster is busy after the upload ended", file: "pkg/plugin/provider.go",
		old: "	return uploading\n", new: "	_ = uploading\n	return true\n",
		pkgs: []string{"./pkg/plugin/"}, run: "LateBecauseOfAnUpload"},
	{name: "a broken session of a removal is taken for a failed removal", file: "pkg/plugin/brokerkept.go",
		old: "case rctx.Err() != nil || removalNotHandled(err):", new: "case rctx.Err() != nil:",
		pkgs: []string{"./pkg/plugin/"}, run: "FailedOnlyWhenTheNodeAnswered"},
	{name: "the session is not begun before the first data", file: "pkg/plugin/source.go",
		old: "		return emit.Snapshot(ctx, nil)\n", new: "		return nil\n",
		pkgs: []string{"./pkg/plugin/"}, run: "BegunBeforeTheFirstData|RealClientIsBegun"},
	{name: "a point read is begun early", file: "pkg/plugin/source.go",
		old: "if begun || !first || req.Point != nil {", new: "if begun || !first {",
		pkgs: []string{"./pkg/plugin/"}, run: "PointReadIsNotBegunEarly"},
	{name: "the time left is the rate of the last window", file: "pkg/plugin/shelves.go",
		old: "rate = float64(st.BytesSent) / age.Seconds()", new: "rate = st.Rate",
		pkgs: []string{"./pkg/plugin/"}, run: "TheRateOfTheWholeUpload"},
	{name: "an answer waits for a host that uploads", file: "pkg/plugin/shelves.go",
		old: "if !first.IsZero() && time.Since(first) >= cmp.Or(s.drives.settle, shelvesSettle) {", new: "if false {",
		pkgs: []string{"./pkg/plugin/"}, run: "ThatUploads"},
	{name: "a view begins a stopped upload again", file: "pkg/plugin/shelves.go",
		old: "if held, ok := s.drives.heldFor(host); ok {", new: "if held, ok := s.drives.heldFor(host); ok && false {",
		pkgs: []string{"./pkg/plugin/"}, run: "PersonStops|UploadIsCut"},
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
		old: `if len(w.ids) <= OSDsPerCommand {`, new: `if true {`,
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
		pkgs: []string{"./hack/changesafety/"}, run: "CI"},
	{name: "CI: the mutants part is dropped", file: ".github/workflows/pr.yml",
		old: "part: [checks, mutants]", new: "part: [checks]",
		pkgs: []string{"./hack/changesafety/"}, run: "CI"},
	{name: "CI: the release does not need change safety", file: ".github/workflows/publish.yaml",
		old: "needs: [change-safety, go, package]", new: "needs: [go, package]",
		pkgs: []string{"./hack/changesafety/"}, run: "CI"},
	{name: "CI: change safety of the release is off", file: ".github/workflows/publish.yaml",
		old: "    permissions:\n      contents: read\n    strategy:", new: "    if: false\n    permissions:\n      contents: read\n    strategy:",
		pkgs: []string{"./hack/changesafety/"}, run: "CI"},
	{name: "CI: a commit off main is published", file: ".github/workflows/publish.yaml",
		old: `git merge-base --is-ancestor "$GITHUB_SHA" origin/main || {`, new: `true || {`,
		pkgs: []string{"./hack/changesafety/"}, run: "CI"},
	{name: "CI: the script swallows a failure", file: "hack/change-safety.sh",
		old: `out="$(go test -v ./hack/changesafety/)" || { printf '%s\n' "$out"; exit 1; }`, new: `out="$(go test -v ./hack/changesafety/)" || true`,
		pkgs: []string{"./hack/changesafety/"}, run: "CI"},
	{name: "a test skips on an environment variable", file: "pkg/cephgate/mutant_skip_test.go", add: skipOnEnv,
		pkgs: []string{"./hack/changesafety/"}, run: "NothingSkips"},
	{name: "allowed_file_start2: a session with any words in a file of the runner", file: "pkg/sshrunner/runner.go",
		old: "func alive(ctx context.Context, lease *sshaccess.Lease, wait time.Duration) bool {", new: runWords + "func alive(ctx context.Context, lease *sshaccess.Lease, wait time.Duration) bool {",
		pkgs: []string{"./hack/changesafety/"}, run: "StartAProcess"},
	{name: "vector_field: a vector filled by assignment", file: "pkg/cephcmd/mutant_vector_field.go", add: vectorField,
		pkgs: []string{"./hack/changesafety/"}, run: "RawVector"},
	{name: "bucket_weight: only the OSD's own CRUSH weight counts", file: "pkg/cephgate/limits.go",
		old: "\t\tif t.weight[id] == 0 {\n\t\t\treturn false\n\t\t}\n\t\tid = p\n", new: "\t\tif t.weight[id] == 0 {\n\t\t\treturn false\n\t\t}\n\t\tid = p\n\t\treturn true\n",
		pkgs: []string{"./pkg/cephgate/"}, run: "HostOfWeightZero"},
	{name: "weight sets are not refused", file: "pkg/cephgate/limits.go",
		old: "if len(v.crush.ChooseArgs) > 0 {", new: "if false {",
		pkgs: []string{"./pkg/cephgate/"}, run: "WeightSets"},
	{name: "the status is not read again before the write", file: "pkg/cephgate/view.go",
		old: "if momentOf(status) != v.moment {", new: "if momentOf(status) != v.moment && false {",
		pkgs: []string{"./pkg/cephgate/"}, run: "OutAndAnInBetween|Operator"},
	{name: "a lost answer in the middle counts as not sent", file: "pkg/cephgate/gate.go",
		old: "case err != nil && notSent(err):", new: "case err != nil:",
		pkgs: []string{"./pkg/cephgate/", "./pkg/plugin/"}, run: "LostAnswerInTheMiddle"},
	{name: "the opt-in is not read before each OSD", file: "pkg/plugin/changes.go",
		old: "if why := p.optedOut(ctx, s); why != \"\" {\n\t\t\t\treturn errors.New(why)", new: "if why := p.optedOut(ctx, s); false && why != \"\" {\n\t\t\t\treturn errors.New(why)",
		pkgs: []string{"./pkg/plugin/"}, run: "OptInIsReadBeforeEachOSD"},
	{name: "tool_write: a write verb of rbd joins the tool table", file: "pkg/cephcmd/tools.go",
		old: `Prefix: []string{"snap", "ls"}, Args: []string{"--all"}`, new: `Prefix: []string{"snap", "rm"}, Args: []string{"--all"}`,
		pkgs: []string{"./hack/changesafety/"}, run: "ToolTableIsClosed|DeniedWord"},
	{name: "tool_key: a key command of radosgw-admin joins the tool table", file: "pkg/cephcmd/tools.go",
		old: `Prefix: []string{"user", "stats"}`, new: `Prefix: []string{"user", "info"}`,
		pkgs: []string{"./hack/changesafety/"}, run: "ToolTableIsClosed|DeniedWord"},
	{name: "tool_write_rgw: a write verb of radosgw-admin joins the tool table", file: "pkg/cephcmd/tools.go",
		old: `Prefix: []string{"reshard", "list"}`, new: `Prefix: []string{"bucket", "rm"}`,
		pkgs: []string{"./hack/changesafety/"}, run: "ToolTableIsClosed|DeniedWord"},
	{name: "tool_name_admin: the start options of radosgw-admin name client.admin", file: "pkg/cephcmd/tools.go",
		old: `out := []string{"--rgw_cache_enabled", "false"}`, new: `out := []string{"--rgw_cache_enabled", "false", "--name", "client.admin"}`,
		pkgs: []string{"./pkg/sshrunner/"}, run: "Tool"},
	{name: "tool_second_id: the runner names a second identity", file: "pkg/sshrunner/runner.go",
		old: `out = append(out, "--id", user)`, new: `out = append(out, "--id", user, "--id", "admin")`,
		pkgs: []string{"./pkg/sshrunner/"}, run: "Tool"},
	{name: "tool_conf: the time options of the tools take another configuration", file: "pkg/cephcmd/tools.go",
		old: `"--client_mount_timeout", strconv.Itoa(mon),`, new: `"-c", "/etc/ceph/other.conf", "--client_mount_timeout", strconv.Itoa(mon),`,
		pkgs: []string{"./pkg/sshrunner/"}, run: "Tool"},
	{name: "tool_sparsify: rbd sparsify takes the place of du", file: "pkg/cephcmd/tools.go",
		old: `Prefix: []string{"du"}`, new: `Prefix: []string{"sparsify"}`,
		pkgs: []string{"./pkg/sshrunner/"}, run: "Tool"},
	{name: "tool_user_suspend: radosgw-admin user suspend takes the place of user list", file: "pkg/cephcmd/tools.go",
		old: `Prefix: []string{"user", "list"}`, new: `Prefix: []string{"user", "suspend"}`,
		pkgs: []string{"./pkg/sshrunner/"}, run: "Tool"},
	{name: "tool_gc_threads: radosgw-admin starts its garbage collection", file: "pkg/cephcmd/tools.go",
		old: `out := []string{"--rgw_cache_enabled", "false"}`, new: `out := []string{"--rgw_cache_enabled", "false", "--rgw-enable-gc-threads", "true"}`,
		pkgs: []string{"./pkg/sshrunner/"}, run: "Tool"},
	{name: "ci_mutants_build: the mutants are built, not run", file: "hack/change-safety.sh",
		old: "\tgo run ./hack/mutants\n", new: "\tgo build ./hack/mutants\n",
		pkgs: []string{"./hack/changesafety/"}, run: "CIIsTheGolden"},
	{name: "ci_run_nothing: the gate tests run nothing", file: "hack/change-safety.sh",
		old: "\tgo test ./pkg/cephgate/... ./pkg/cephcmd/\n", new: "\tgo test -run '^$' ./pkg/cephgate/... ./pkg/cephcmd/\n",
		pkgs: []string{"./hack/changesafety/"}, run: "CIIsTheGolden"},
	{name: "ci_defaults_shell: a shell that runs nothing", file: ".github/workflows/pr.yml",
		old: "permissions:\n  contents: read\n", new: "permissions:\n  contents: read\n\ndefaults:\n  run:\n    shell: \"true {0}\"\n",
		pkgs: []string{"./hack/changesafety/"}, run: "CI"},
	{name: "ci_presstep: a step before the checks rewrites the script", file: ".github/workflows/pr.yml",
		old: "      # The static analysis, the reviewed list of commands", new: "      - run: sed -i 's/^set -euo pipefail/exit 0/' hack/change-safety.sh\n\n      # The static analysis, the reviewed list of commands",
		pkgs: []string{"./hack/changesafety/"}, run: "CIIsTheGolden"},
	{name: "ci_exit_spaces: the script ends before the checks", file: "hack/change-safety.sh",
		old: "set -euo pipefail\n", new: "set -euo pipefail\nexit  0\n",
		pkgs: []string{"./hack/changesafety/"}, run: "CIIsTheGolden"},
	{name: "ci_on_branches: pull requests do not run it", file: ".github/workflows/pr.yml",
		old: "  pull_request:\n    branches: [main, \"feature/**\"]", new: "  pull_request:\n    branches: [nothing]",
		pkgs: []string{"./hack/changesafety/"}, run: "CIIsTheGolden"},
	{name: "ci_helper_skip: a skip on the environment through a helper", file: "pkg/cephgate/mutant_helper_skip_test.go", add: helperSkip,
		pkgs: []string{"./hack/changesafety/"}, run: "NothingSkips"},
	{name: "a lost answer on the first OSD counts as not sent", file: "pkg/cephgate/gate.go",
		old: "case err != nil && i == 0 && notSent(err):", new: "case err != nil && i == 0:",
		pkgs: []string{"./pkg/cephgate/", "./pkg/plugin/"}, run: "FirstOSD"},
	{name: "a lost answer of a change of one OSD counts as not sent", file: "pkg/cephgate/gate.go",
		old: "if err != nil && !notSent(err) {", new: "if false {",
		pkgs: []string{"./pkg/cephgate/"}, run: "FirstOSD"},
	{name: "the status is not compared with the map", file: "pkg/cephgate/view.go",
		old: "if status != nil && !countsAgree(status, dump) {", new: "if false {",
		pkgs: []string{"./pkg/cephgate/"}, run: "BehindTheMap"},
	{name: "weight sets come from a map kept since the first OSD", file: "pkg/cephgate/limits.go",
		old: "if len(v.crush.ChooseArgs) > 0 {", new: "if len(v.crush.ChooseArgs) > 0 && len(v.own) == 0 {",
		pkgs: []string{"./pkg/cephgate/"}, run: "AppearingBetween"},
	{name: "the plugin imports a test helper", file: "pkg/plugin/mutant_import.go", add: importHelper,
		pkgs: []string{"./hack/changesafety/"}, run: "ImportsATestHelper"},
	{name: "the static checks are built only on a platform CI does not use", file: "hack/changesafety/static_test.go",
		old: "//go:build !race\n", new: "//go:build !race && plan9\n",
		pkgs: []string{"./hack/changesafety/"}, run: "BuildConstraints"},
	{name: "flags over the limit after a set are not told", file: "pkg/plugin/changes.go",
		old: "if breach := flagsBreach(pl, after); breach != \"\" {\n\t\t\t// Several processes", new: "if breach := flagsBreach(pl, after); false {\n\t\t\t// Several processes",
		pkgs: []string{"./pkg/plugin/"}, run: "PastTheLimitAreToldFirst"},
	{name: "the window drops the flags of others", file: "pkg/plugin/changes.go",
		old: "return slices.Equal(others(m[1]), others(m[2]))", new: "return slices.Equal(others(m[1]), others(m[1]))",
		pkgs: []string{"./pkg/plugin/"}, run: "PastTheLimitAreToldFirst"},
	{name: "an out passes while the flags are over the limit", file: "pkg/cephgate/limits.go",
		old: "\tif err := overLimit(v); err != nil {\n\t\treturn err\n\t}\n\tif len(v.crush.ChooseArgs) > 0 {", new: "\tif len(v.crush.ChooseArgs) > 0 {",
		pkgs: []string{"./pkg/cephgate/"}, run: "OverTheLimitRefuse"},
	{name: "the ticket does not ask the opt-in", file: "pkg/cephgate/gate.go",
		old: "\tif t.still != nil {\n", new: "\tif false {\n",
		pkgs: []string{"./pkg/plugin/"}, run: "RightBeforeTheVector"},
	{name: "a reason of the gate says nothing was sent", file: "pkg/cephgate/view.go",
		old: " Look at the dry run again.\",", new: " Nothing was sent; look at the dry run again.\",",
		pkgs: []string{"./pkg/cephgate/"}, run: "Sentence"},
	{name: "a reason of the gate begins with a small letter", file: "pkg/cephgate/gate.go",
		old: "refuse(sentence(err.Error()) + \", so it was not made.\")", new: "refuse(err.Error() + \", so it was not made.\")",
		pkgs: []string{"./pkg/cephgate/"}, run: "Sentence"},
	{name: "a change judges a map the status says is old", file: "pkg/plugin/changes.go",
		old: "_, _ = s.cluster.ReadAnnounced(wctx, changeParts...)", new: "_ = wctx",
		pkgs: []string{"./pkg/plugin/"}, run: "WaitForTheMap"},
	{name: "an OSD of weight 0 keeps its class in", file: "pkg/cephgate/limits.go",
		old: "if !o.in || !t.weighted(id) {", new: "if !o.in {",
		pkgs: []string{"./pkg/cephgate/"}, run: "KeepItsClass"},
	{name: "the way out of a flag breach does not end it", file: "pkg/cephgate/limits.go",
		old: "\t\tif JudgeFlags(without(f)) == nil {\n", new: "\t\tif JudgeFlags(without()) != nil {\n",
		pkgs: []string{"./pkg/plugin/"}, run: "WayOutOfAFlagBreach"},
	{name: "the way out clears noout that the gate refuses to clear", file: "pkg/cephgate/limits.go",
		old: "if slices.Contains(flags, string(f)) && !ClearRefused(f, downAndIn) {", new: "if slices.Contains(flags, string(f)) {",
		pkgs: []string{"./pkg/plugin/"}, run: "WayOutOfAFlagBreach"},
	{name: "a flag breach is told only for a done change", file: "pkg/plugin/changes.go",
		old: "\t\tif breach := flagsBreach(pl, after); breach != \"\" {\n\t\t\te.Message = breach + \" \" + e.Message", new: "\t\tif breach := flagsBreach(pl, after); false {\n\t\t\te.Message = breach + \" \" + e.Message",
		pkgs: []string{"./pkg/plugin/"}, run: "BreachIsToldWhatever"},
	{name: "the undo of a breach is the clear of the change's own flag", file: "pkg/plugin/changes.go",
		old: "if way := breachWay(pl, after); len(way) == 1 {", new: "if way := []cephcmd.Flag{pl.req.flag}; len(way) == 1 {",
		pkgs: []string{"./pkg/plugin/"}, run: "PastTheLimitAreToldFirst"},
	{name: "a refused set over the limit speaks of the flag being set", file: "pkg/cephgate/limits.go",
		old: "\tif err := overLimit(v); err != nil {\n\t\treturn err\n\t}\n\tafter := slices.Clone(v.flags)", new: "\tafter := slices.Clone(v.flags)",
		pkgs: []string{"./pkg/cephgate/"}, run: "OverTheLimitRefuse"},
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
	return string(out), caught(string(out), m.run)
}

// failed are the top-level tests that failed, as go test prints them.
var failed = regexp.MustCompile(`(?m)^--- FAIL: ((?:Test|Fuzz)\w*)`)

// caught says whether out shows the expected failure: a test whose name run matches (any test when run is empty)
// failed, and nothing panicked, which would prove only that the bad change broke the tests some other way.
func caught(out, run string) error {
	if strings.Contains(out, "\npanic: ") || strings.HasPrefix(out, "panic: ") {
		return errors.New("a test panicked, which proves nothing")
	}
	want := regexp.MustCompile(run)
	for _, m := range failed.FindAllStringSubmatch(out, -1) {
		if want.MatchString(m[1]) {
			return nil
		}
	}
	return fmt.Errorf("no test that %q names failed", run)
}

// definitionsFile holds the SHA-256 of every definition of mutants: a mutant that is changed, weakened or taken away is
// a change of that file too, for a reviewer to see.
const definitionsFile = "hack/mutants/definitions.sha256"

func definitions() string {
	h := sha256.New()
	for _, m := range mutants {
		_, _ = fmt.Fprintf(h, "%q %q %q %q %q %q %q\n", m.name, m.file, m.old, m.new, m.add, m.pkgs, m.run)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func main() {
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	want, err := os.ReadFile(definitionsFile)
	if got := definitions(); err != nil || strings.TrimSpace(string(want)) != got {
		fmt.Fprintf(os.Stderr, "the definitions of the mutants differ from %s (%v). If the change is meant, write this into the file by hand, for a reviewer to see:\n%s\n", definitionsFile, err, got)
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
