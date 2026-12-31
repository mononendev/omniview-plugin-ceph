package cephcmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Name identifies an entry of the table. It is the command prefix as the
// ceph CLI spells it, without parameters.
type Name string

// The table.
const (
	CmdStatus       Name = "status"
	CmdHealthDetail Name = "health detail"
	CmdOSDDump      Name = "osd dump"
	CmdOSDCrushDump Name = "osd crush dump"
	CmdOSDTree      Name = "osd tree"
	CmdOSDDFTree    Name = "osd df tree"
	CmdPGDumpBrief  Name = "pg dump pgs_brief"
	// CmdPGDumpSummary gives the change gate the time of the cluster: the stamp of the managers' statistics.
	CmdPGDumpSummary Name = "pg dump summary"
	// CmdPGLsNotClean lists the PGs in one of pgLsStates, with where their objects are.
	CmdPGLsNotClean    Name = "pg ls degraded undersized remapped peered recovering recovery_wait recovery_toofull forced_recovery backfilling backfill_wait backfill_toofull forced_backfill recovery_unfound backfill_unfound"
	CmdPoolLsDetail    Name = "osd pool ls detail"
	CmdDFDetail        Name = "df detail"
	CmdPoolStats       Name = "osd pool stats"
	CmdECProfileLs     Name = "osd erasure-code-profile ls"
	CmdECProfileGet    Name = "osd erasure-code-profile get"
	CmdAutoscaleStatus Name = "osd pool autoscale-status"
	CmdBalancerStatus  Name = "balancer status"
	CmdProgress        Name = "progress json"
	CmdConfigDump      Name = "config dump"
	CmdOSDMetadata     Name = "osd metadata"
	CmdMonDump         Name = "mon dump"
	CmdMgrDump         Name = "mgr dump"
	CmdFSDump          Name = "fs dump"
	CmdVersions        Name = "versions"
	CmdDeviceLs        Name = "device ls"
	CmdCrashLs         Name = "crash ls"
	CmdLogLast         Name = "log last"
)

// Service is the daemon that serves a command; it decides the cephx
// capability section (mon or mgr) of the read-only user.
type Service string

const (
	ServiceMon Service = "mon"
	ServiceMgr Service = "mgr"
)

// Spec describes one entry of the table.
type Spec struct {
	Name Name
	// Prefix is the command as Ceph's command table names it. The cephx
	// capability `allow command "<prefix joined by spaces>"` of Service
	// permits it.
	Prefix []string
	// Args are fixed arguments that follow the prefix ("detail",
	// "pgs_brief"); cephx does not match them.
	Args []string
	// Params documents the typed parameters that follow the prefix.
	Params     []string
	Service    Service
	MinRelease Release
	MaxBytes   int64
	Timeout    time.Duration
	// Sensitive: the output holds configuration values or similar data that
	// stays off until the connection opts in.
	Sensitive bool
	// Change: the entry is of the change table (changes.go), never of the read table.
	Change bool
	// Program is set on an entry of the tool table (tools.go): rbd or radosgw-admin, never ceph. Service is then empty.
	Program Program
	// Options are the typed options of a tool entry, in the order of the vector.
	Options []Option
}

// Capabilities returns the cephx capability strings of a user that may run
// exactly the table: the mon and the mgr section. The mon section ends with
// `allow service mon r`, the read of the monitors' own maps: a user with only
// named commands cannot subscribe to them, and every manager command then
// waits for ever. It grants neither `config-key`, `auth` nor any command that
// changes state, but it does let the user run other monitor reads outside
// the table, among them `log last` of the audit channel (the table reads only
// the cluster channel), `report`, `mon metadata` and `node ls`.
func Capabilities() (mon, mgr string) {
	var m, g []string
	for _, s := range table {
		entry := `allow command "` + s.CapabilityPrefix() + `"`
		switch s.Service {
		case ServiceMon:
			if !slices.Contains(m, entry) {
				m = append(m, entry)
			}
		case ServiceMgr:
			if !slices.Contains(g, entry) {
				g = append(g, entry)
			}
		}
	}
	m = append(m, "allow service mon r")
	return strings.Join(m, ", "), strings.Join(g, ", ")
}

// ConnectArgs bound how long ceph waits for the monitors: 300 s by default,
// longer than the time limit of any command. Below the limit, a cluster
// without quorum answers with Ceph's own words ("error connecting to the
// cluster") before the limit ends the command, which proves nothing.
func (s Spec) ConnectArgs() []string {
	wait := min(maxConnectWait, s.Timeout-connectMargin)
	return []string{"--connect-timeout", strconv.Itoa(int(wait / time.Second))}
}

// maxConnectWait is the longest wait for the monitors; connectMargin leaves
// time after it for ceph to print its answer and end.
const (
	maxConnectWait = 15 * time.Second
	connectMargin  = 5 * time.Second
)

// CapabilityPrefix is the prefix as cephx `allow command` matches it.
func (s Spec) CapabilityPrefix() string {
	var b bytes.Buffer
	for i, w := range s.Prefix {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(w)
	}
	return b.String()
}

const (
	kib = 1 << 10
	mib = 1 << 20

	maxStderr = 64 * kib
)

var table = []Spec{
	{Name: CmdStatus, Prefix: []string{"status"}, Service: ServiceMon, MaxBytes: 4 * mib, Timeout: 20 * time.Second},
	{Name: CmdHealthDetail, Prefix: []string{"health"}, Args: []string{"detail"}, Service: ServiceMon, MaxBytes: 4 * mib, Timeout: 20 * time.Second},
	{Name: CmdOSDDump, Prefix: []string{"osd", "dump"}, Service: ServiceMon, MaxBytes: 32 * mib, Timeout: 60 * time.Second},
	{Name: CmdOSDCrushDump, Prefix: []string{"osd", "crush", "dump"}, Service: ServiceMon, MaxBytes: 16 * mib, Timeout: 60 * time.Second},
	{Name: CmdOSDTree, Prefix: []string{"osd", "tree"}, Params: []string{"epoch (optional, uint32 > 0)"}, Service: ServiceMon, MaxBytes: 8 * mib, Timeout: 30 * time.Second},
	{Name: CmdOSDDFTree, Prefix: []string{"osd", "df"}, Args: []string{"tree"}, Service: ServiceMgr, MaxBytes: 16 * mib, Timeout: 60 * time.Second},
	{Name: CmdPGDumpBrief, Prefix: []string{"pg", "dump"}, Args: []string{"pgs_brief"}, Service: ServiceMgr, MaxBytes: 64 * mib, Timeout: 120 * time.Second},
	{Name: CmdPGDumpSummary, Prefix: []string{"pg", "dump"}, Args: []string{"summary"}, Service: ServiceMgr, MaxBytes: 1 * mib, Timeout: 20 * time.Second},
	{Name: CmdPGLsNotClean, Prefix: []string{"pg", "ls"}, Args: pgLsStates, Service: ServiceMgr, MaxBytes: 64 * mib, Timeout: 120 * time.Second},
	{Name: CmdPoolLsDetail, Prefix: []string{"osd", "pool", "ls"}, Args: []string{"detail"}, Service: ServiceMon, MaxBytes: 8 * mib, Timeout: 30 * time.Second},
	{Name: CmdDFDetail, Prefix: []string{"df"}, Args: []string{"detail"}, Service: ServiceMgr, MaxBytes: 4 * mib, Timeout: 30 * time.Second},
	{Name: CmdPoolStats, Prefix: []string{"osd", "pool", "stats"}, Service: ServiceMgr, MaxBytes: 4 * mib, Timeout: 30 * time.Second},
	{Name: CmdECProfileLs, Prefix: []string{"osd", "erasure-code-profile", "ls"}, Service: ServiceMon, MaxBytes: 1 * mib, Timeout: 20 * time.Second},
	{Name: CmdECProfileGet, Prefix: []string{"osd", "erasure-code-profile", "get"}, Params: []string{"name (from ls; [A-Za-z0-9][A-Za-z0-9_.-]{0,127})"}, Service: ServiceMon, MaxBytes: 1 * mib, Timeout: 20 * time.Second},
	{Name: CmdAutoscaleStatus, Prefix: []string{"osd", "pool", "autoscale-status"}, Service: ServiceMgr, MaxBytes: 4 * mib, Timeout: 30 * time.Second},
	{Name: CmdBalancerStatus, Prefix: []string{"balancer", "status"}, Service: ServiceMgr, MaxBytes: 1 * mib, Timeout: 20 * time.Second},
	{Name: CmdProgress, Prefix: []string{"progress", "json"}, Service: ServiceMgr, MaxBytes: 8 * mib, Timeout: 20 * time.Second},
	{Name: CmdConfigDump, Prefix: []string{"config", "dump"}, Service: ServiceMon, MaxBytes: 16 * mib, Timeout: 30 * time.Second, Sensitive: true},
	{Name: CmdOSDMetadata, Prefix: []string{"osd", "metadata"}, Service: ServiceMon, MaxBytes: 32 * mib, Timeout: 60 * time.Second},
	{Name: CmdMonDump, Prefix: []string{"mon", "dump"}, Service: ServiceMon, MaxBytes: 1 * mib, Timeout: 20 * time.Second},
	{Name: CmdMgrDump, Prefix: []string{"mgr", "dump"}, Service: ServiceMon, MaxBytes: 16 * mib, Timeout: 30 * time.Second},
	{Name: CmdFSDump, Prefix: []string{"fs", "dump"}, Service: ServiceMon, MaxBytes: 8 * mib, Timeout: 30 * time.Second},
	{Name: CmdVersions, Prefix: []string{"versions"}, Service: ServiceMon, MaxBytes: 1 * mib, Timeout: 20 * time.Second},
	{Name: CmdDeviceLs, Prefix: []string{"device", "ls"}, Service: ServiceMgr, MaxBytes: 16 * mib, Timeout: 30 * time.Second},
	{Name: CmdCrashLs, Prefix: []string{"crash", "ls"}, Service: ServiceMgr, MaxBytes: 16 * mib, Timeout: 30 * time.Second},
	// The monitor filters the lines: an answer of the info level holds a few health lines, not the many of debug.
	{Name: CmdLogLast, Prefix: []string{"log", "last"}, Params: []string{"num (500 or 10000)", "level (info)", "channel (cluster)"}, Service: ServiceMon, MaxBytes: 4 * mib, Timeout: 30 * time.Second},
}

func init() {
	for i := range table {
		if table[i].MinRelease == 0 {
			table[i].MinRelease = OldestSupported
		}
	}
}

// Table returns a copy of every entry, in table order.
func Table() []Spec {
	out := make([]Spec, len(table))
	for i, s := range table {
		s.Prefix = slices.Clone(s.Prefix)
		s.Args = slices.Clone(s.Args)
		s.Params = slices.Clone(s.Params)
		out[i] = s
	}
	return out
}

// Lookup returns the entry for a name.
func Lookup(n Name) (Spec, bool) {
	for _, s := range table {
		if s.Name == n {
			s.Prefix = slices.Clone(s.Prefix)
			s.Args = slices.Clone(s.Args)
			s.Params = slices.Clone(s.Params)
			return s, true
		}
	}
	return Spec{}, false
}

func spec(n Name) *Spec {
	for i := range table {
		if table[i].Name == n {
			return &table[i]
		}
	}
	panic("cephcmd: no table entry " + string(n))
}

// AnyCommand is a built command of any result type.
type AnyCommand interface {
	Name() Name
	Spec() Spec
	// Argv is the argument vector given to the Runner; ArgvFor that vector for a cluster of a release.
	Argv() Vector
	ArgvFor(r Release) Vector
	// DecodeAny decodes the output; the error is an *Error of KindMalformed.
	DecodeAny(stdout []byte) (any, error)
}

// Command is one built command with its decoder.
type Command[T any] struct {
	spec   *Spec
	args   []string
	decode func([]byte) (T, error)
}

func newCmd[T any](n Name, decode func([]byte) (T, error), args ...string) Command[T] {
	return Command[T]{spec: spec(n), args: args, decode: decode}
}

// Name returns the table entry name.
func (c Command[T]) Name() Name { return c.spec.Name }

// Spec returns the table entry.
func (c Command[T]) Spec() Spec { return c.spec.clone() }

// Argv returns the head of the entry (Spec.Head: --connect-timeout for ceph, the program and its time bounds for a
// tool), its typed parameters and "--format json".
func (c Command[T]) Argv() Vector { return c.ArgvFor(0) }

// ArgvFor is Argv for a cluster of release r (0 when not known).
func (c Command[T]) ArgvFor(r Release) Vector {
	head := c.spec.HeadFor(r)
	out := make([]string, 0, len(head)+len(c.args)+2)
	out = append(out, head...)
	out = append(out, c.args...)
	return Vector{words: append(out, "--format", "json")}
}

// Vector is the argument vector of a built command of the read table. Only this package makes one (Command.Argv), so a
// runner cannot be given a vector built of strings; a write reaches a runner only as a ticket of the change gate. The
// zero Vector is no command, and every runner refuses it.
type Vector struct{ words []string }

// Words are the words of the vector, a copy. Empty for the zero Vector.
func (v Vector) Words() []string { return slices.Clone(v.words) }

// Decode decodes standard output. The error is an *Error of KindMalformed
// whose Path names the bad location.
func (c Command[T]) Decode(stdout []byte) (T, error) {
	v, err := c.decode(stdout)
	if err != nil {
		var z T
		return z, c.malformed(err)
	}
	return v, nil
}

// DecodeAny implements AnyCommand.
func (c Command[T]) DecodeAny(stdout []byte) (any, error) { return c.Decode(stdout) }

func (c Command[T]) malformed(err error) *Error {
	e := &Error{Command: c.spec.Name, Kind: KindMalformed}
	var pe *pathError
	if errors.As(err, &pe) {
		e.Path, e.Detail = bound(pe.Path, maxPath), bound(pe.Msg, maxDetail)
	} else {
		e.Detail = "invalid output"
	}
	return e
}

const maxPath = 200

// bound cuts s to at most n bytes of valid UTF-8, marking the cut.
func bound(s string, n int) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// Run runs the command, checks the release, and decodes the output.
// release 0 means unknown (no check). It also returns the raw output, which
// the caller must treat as sensitive.
func Run[T any](ctx context.Context, r Runner, release Release, c Command[T]) (T, []byte, error) {
	var z T
	out, err := Exec(ctx, r, release, c)
	if err != nil {
		return z, nil, err
	}
	v, err := c.Decode(out.Stdout)
	if err != nil {
		return z, nil, err
	}
	return v, out.Stdout, nil
}

// Exec runs a command of the read table without decoding. A non-zero exit is an *Error. A change is refused here: it
// goes only through the change gate (pkg/cephgate).
func Exec(ctx context.Context, r Runner, release Release, c AnyCommand) (Output, error) {
	s := c.Spec()
	if s.Change {
		return Output{}, &Error{Command: s.Name, Kind: KindFailed, Detail: "a change goes only through the change gate", cause: ErrNotAllowed}
	}
	return Call(ctx, s, release, func(ctx context.Context, l Limits) (Output, error) { return r.Run(ctx, c.ArgvFor(release), l) })
}

// Call runs one call of the entry s under its release, time and size limits, and maps its failure to an *Error as Exec
// does. call gets the bounded context and the limits; it never gets an argument vector from here. Exec and the change
// gate are its only callers (a static test in hack/changesafety holds that).
func Call(ctx context.Context, s Spec, release Release, call func(context.Context, Limits) (Output, error)) (Output, error) {
	if release != 0 && release < s.MinRelease {
		return Output{}, &Error{Command: s.Name, Kind: KindUnsupported,
			Detail: fmt.Sprintf("needs %s (%d) or later, cluster runs %s", s.MinRelease, int(s.MinRelease), release)}
	}
	if err := ctx.Err(); err != nil {
		return Output{}, &Error{Command: s.Name, Kind: KindCanceled, cause: err}
	}
	rctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	out, err := call(rctx, Limits{MaxBytes: s.MaxBytes, MaxStderrBytes: maxStderr, Timeout: s.Timeout})
	return settle(ctx, rctx, s, out, err)
}

// settle maps the end of one run of the entry s to the result Call returns: the failure of the runner by its kind, the
// size limit, and the exit status with its standard error. ctx is the caller's, rctx the one bounded by the time limit.
func settle(ctx, rctx context.Context, s Spec, out Output, err error) (Output, error) {
	if err != nil {
		e := &Error{Command: s.Name, cause: err}
		switch {
		case errors.Is(err, ErrOutputTooLarge):
			e.Kind = KindTooLarge
			e.Detail = "limit " + strconv.FormatInt(s.MaxBytes, 10) + " bytes"
		case ctx.Err() != nil:
			e.Kind = KindCanceled
		case errors.Is(err, ErrNotAllowed):
			// The command did not leave this computer: a fault of the plugin, not of the connection.
			e.Kind = KindFailed
			e.Detail = "the runner does not allow this command"
		case errors.Is(err, ErrUploading):
			e.Kind, e.TimeLimit = KindUnavailable, true
			e.Detail = "timed out after " + s.Timeout.String() + ": the link is busy with the upload of the broker"
		case errors.Is(err, ErrTransport):
			// The runner knows that the command did not reach the node (or its answer did not come back), also when
			// the time limit ran out meanwhile: the connection is lost, not the monitors.
			e.Kind = KindTransport
			e.Detail = "runner failed"
		case rctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
			e.Kind, e.TimeLimit = KindUnavailable, true
			e.Detail = "timed out after " + s.Timeout.String()
		default:
			e.Kind = KindTransport
			e.Detail = "runner failed"
		}
		return Output{}, e
	}
	if int64(len(out.Stdout)) > s.MaxBytes {
		return Output{}, &Error{Command: s.Name, Kind: KindTooLarge, Detail: "limit " + strconv.FormatInt(s.MaxBytes, 10) + " bytes"}
	}
	if out.ExitCode != 0 {
		kind := classify(out.ExitCode, out.Stderr)
		if s.Program != "" {
			kind = classifyTool(out.ExitCode, out.Stderr)
		}
		return Output{}, &Error{Command: s.Name, Kind: kind, ExitCode: out.ExitCode, Detail: sanitize(out.Stderr)}
	}
	return out, nil
}

// ---- constructors ------------------------------------------------------------

// Status builds `ceph status`.
func Status() Command[*StatusReport] { return newCmd(CmdStatus, decodeStatus) }

// HealthDetail builds `ceph health detail` (muted checks included, flagged).
func HealthDetail() Command[*HealthDetailReport] {
	return newCmd(CmdHealthDetail, decodeHealthDetail)
}

// OSDDump builds `ceph osd dump`.
func OSDDump() Command[*OSDDumpReport] { return newCmd(CmdOSDDump, decodeOSDDump) }

// OSDCrushDump builds `ceph osd crush dump`.
func OSDCrushDump() Command[*CrushDump] { return newCmd(CmdOSDCrushDump, decodeCrushDump) }

// OSDTree builds `ceph osd tree`, at an epoch when epoch > 0.
func OSDTree(epoch uint32) Command[*OSDTreeReport] {
	if epoch == 0 {
		return newCmd(CmdOSDTree, decodeOSDTree)
	}
	return newCmd(CmdOSDTree, decodeOSDTree, strconv.FormatUint(uint64(epoch), 10))
}

// OSDDFTree builds `ceph osd df tree`.
func OSDDFTree() Command[*OSDDFReport] { return newCmd(CmdOSDDFTree, decodeOSDDF) }

// PGDumpBrief builds `ceph pg dump pgs_brief`.
func PGDumpBrief() Command[*PGBriefReport] { return newCmd(CmdPGDumpBrief, decodePGBrief) }

// PGDumpSummary builds `ceph pg dump summary`; only its stamp is kept.
func PGDumpSummary() Command[*PGSummary] { return newCmd(CmdPGDumpSummary, decodePGSummary) }

// PoolLsDetail builds `ceph osd pool ls detail`.
func PoolLsDetail() Command[[]Pool] { return newCmd(CmdPoolLsDetail, decodePoolList) }

// DFDetail builds `ceph df detail`.
func DFDetail() Command[*DFReport] { return newCmd(CmdDFDetail, decodeDF) }

// PoolStats builds `ceph osd pool stats` (client and recovery rates of
// every pool).
func PoolStats() Command[[]PoolIO] { return newCmd(CmdPoolStats, decodePoolStats) }

// ECProfileLs builds `ceph osd erasure-code-profile ls`.
func ECProfileLs() Command[[]string] { return newCmd(CmdECProfileLs, decodeStringList) }

var reProfileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// ECProfileGet builds `ceph osd erasure-code-profile get <name>`. The name
// comes from ECProfileLs or the OSD map; it is checked against a strict
// character set.
func ECProfileGet(name string) (Command[map[string]string], error) {
	if !reProfileName.MatchString(name) {
		return Command[map[string]string]{}, fmt.Errorf("cephcmd: erasure-code profile name not allowed")
	}
	return newCmd(CmdECProfileGet, decodeStringMap, name), nil
}

// AutoscaleStatus builds `ceph osd pool autoscale-status`.
func AutoscaleStatus() Command[[]AutoscaleRow] {
	return newCmd(CmdAutoscaleStatus, decodeAutoscale)
}

// BalancerStatus builds `ceph balancer status`.
func BalancerStatus() Command[*BalancerReport] { return newCmd(CmdBalancerStatus, decodeBalancer) }

// Progress builds `ceph progress json`.
func Progress() Command[*ProgressReport] { return newCmd(CmdProgress, decodeProgress) }

// ConfigDump builds `ceph config dump`. Its output holds configuration
// values; see Spec.Sensitive.
func ConfigDump() Command[[]ConfigEntry] { return newCmd(CmdConfigDump, decodeConfigDump) }

// OSDMetadata builds `ceph osd metadata` (all OSDs, one call).
func OSDMetadata() Command[[]OSDMeta] { return newCmd(CmdOSDMetadata, decodeOSDMetadata) }

// MonDump builds `ceph mon dump`.
func MonDump() Command[*MonDumpReport] { return newCmd(CmdMonDump, decodeMonDump) }

// MgrDump builds `ceph mgr dump`; only the fields the plugin needs are kept.
func MgrDump() Command[*MgrDumpReport] { return newCmd(CmdMgrDump, decodeMgrDump) }

// FSDump builds `ceph fs dump`.
func FSDump() Command[*FSDumpReport] { return newCmd(CmdFSDump, decodeFSDump) }

// Versions builds `ceph versions`.
func Versions() Command[*VersionsReport] { return newCmd(CmdVersions, decodeVersions) }

// DeviceLs builds `ceph device ls`.
func DeviceLs() Command[[]Device] { return newCmd(CmdDeviceLs, decodeDeviceLs) }

// CrashLs builds `ceph crash ls`.
func CrashLs() Command[[]Crash] { return newCmd(CmdCrashLs, decodeCrashLs) }

// ExecBatch runs commands of the read table through a BatchRunner as one batch. For each command it does what Exec does
// (the release check, the limits and the error kinds of its entry) and calls deliver with the result as Exec returns it,
// as soon as that command has ended. A command that the batch did not run gets ErrNotRun itself. A change is refused
// here as in Exec.
func ExecBatch(ctx context.Context, r BatchRunner, release Release, cmds []AnyCommand, deliver func(i int, out Output, err error)) error {
	items := make([]BatchItem, 0, len(cmds))
	index := make([]int, 0, len(cmds))
	for i, c := range cmds {
		s := c.Spec()
		if s.Change {
			deliver(i, Output{}, &Error{Command: s.Name, Kind: KindFailed, Detail: "a change goes only through the change gate", cause: ErrNotAllowed})
			continue
		}
		if release != 0 && release < s.MinRelease {
			deliver(i, Output{}, &Error{Command: s.Name, Kind: KindUnsupported,
				Detail: fmt.Sprintf("needs %s (%d) or later, cluster runs %s", s.MinRelease, int(s.MinRelease), release)})
			continue
		}
		items = append(items, BatchItem{Vector: c.ArgvFor(release), Limits: Limits{MaxBytes: s.MaxBytes, MaxStderrBytes: maxStderr, Timeout: s.Timeout}})
		index = append(index, i)
	}
	if len(items) == 0 {
		return nil
	}
	return r.RunBatch(ctx, items, func(k int, out Output, err error) {
		i := index[k]
		s := cmds[i].Spec()
		if errors.Is(err, ErrNotRun) {
			deliver(i, Output{}, ErrNotRun)
			return
		}
		// The time limit of an item runs on the node: the context of the item has ended when the node said so.
		rctx := ctx
		if errors.Is(err, context.DeadlineExceeded) {
			var cancel context.CancelFunc
			rctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
			defer cancel()
		}
		out, err = settle(ctx, rctx, s, out, err)
		deliver(i, out, err)
	})
}
