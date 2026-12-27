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
	CmdStatus           Name = "status"
	CmdHealthDetail     Name = "health detail"
	CmdOSDDump          Name = "osd dump"
	CmdOSDCrushDump     Name = "osd crush dump"
	CmdOSDTree          Name = "osd tree"
	CmdOSDDFTree        Name = "osd df tree"
	CmdPGDumpBrief      Name = "pg dump pgs_brief"
	CmdPGLs             Name = "pg ls"
	CmdPoolLsDetail     Name = "osd pool ls detail"
	CmdDFDetail         Name = "df detail"
	CmdPoolStats        Name = "osd pool stats"
	CmdECProfileLs      Name = "osd erasure-code-profile ls"
	CmdECProfileGet     Name = "osd erasure-code-profile get"
	CmdAutoscaleStatus  Name = "osd pool autoscale-status"
	CmdBalancerStatus   Name = "balancer status"
	CmdProgress         Name = "progress json"
	CmdConfigDump       Name = "config dump"
	CmdOSDMetadata      Name = "osd metadata"
	CmdMonDump          Name = "mon dump"
	CmdMgrDump          Name = "mgr dump"
	CmdFSDump           Name = "fs dump"
	CmdVersions         Name = "versions"
	CmdOSDOKToStop      Name = "osd ok-to-stop"
	CmdOSDSafeToDestroy Name = "osd safe-to-destroy"
	CmdDeviceLs         Name = "device ls"
	CmdCrashLs          Name = "crash ls"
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
}

// Capabilities returns the cephx capability strings of a user that may run
// exactly the table: the mon and the mgr section. The mon section ends with
// `allow service mon r`, the read of the monitors' own maps: a user with only
// named commands cannot subscribe to them, and every manager command then
// waits for ever. It grants neither `config-key`, `auth` nor any command that
// changes state, but it does let the user run other monitor reads outside
// the table, among them `log last` (also of the audit channel), `report`,
// `mon metadata` and `node ls`.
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
	{Name: CmdPGLs, Prefix: []string{"pg", "ls"}, Params: []string{"states (1..8 of PGState, problem states only)", "limit (rows kept, 1..10000)"}, Service: ServiceMgr, MaxBytes: 32 * mib, Timeout: 60 * time.Second},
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
	{Name: CmdOSDOKToStop, Prefix: []string{"osd", "ok-to-stop"}, Params: []string{"ids (1..1024 OSD ids)", "max (optional, 1..1024)"}, Service: ServiceMgr, MaxBytes: 8 * mib, Timeout: 60 * time.Second},
	{Name: CmdOSDSafeToDestroy, Prefix: []string{"osd", "safe-to-destroy"}, Params: []string{"ids (1..1024 OSD ids)"}, Service: ServiceMgr, MaxBytes: 8 * mib, Timeout: 60 * time.Second},
	{Name: CmdDeviceLs, Prefix: []string{"device", "ls"}, Service: ServiceMgr, MaxBytes: 16 * mib, Timeout: 30 * time.Second},
	{Name: CmdCrashLs, Prefix: []string{"crash", "ls"}, Service: ServiceMgr, MaxBytes: 16 * mib, Timeout: 30 * time.Second},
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
	// Argv is the argument vector given to the Runner.
	Argv() []string
	// DecodeAny decodes the output; the error is an *Error of KindMalformed.
	DecodeAny(stdout []byte) (any, error)
	acceptExit(code int) bool
}

// Command is one built command with its decoder.
type Command[T any] struct {
	spec   *Spec
	args   []string
	decode func([]byte) (T, error)
	accept []int // non-zero exit codes whose output is decoded
}

func newCmd[T any](n Name, decode func([]byte) (T, error), args ...string) Command[T] {
	return Command[T]{spec: spec(n), args: args, decode: decode}
}

// Name returns the table entry name.
func (c Command[T]) Name() Name { return c.spec.Name }

// Spec returns the table entry.
func (c Command[T]) Spec() Spec { s, _ := Lookup(c.spec.Name); return s }

// Argv returns prefix, typed parameters and "--format json".
func (c Command[T]) Argv() []string {
	out := make([]string, 0, len(c.spec.Prefix)+len(c.spec.Args)+len(c.args)+2)
	out = append(out, c.spec.Prefix...)
	out = append(out, c.spec.Args...)
	out = append(out, c.args...)
	return append(out, "--format", "json")
}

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

func (c Command[T]) acceptExit(code int) bool { return slices.Contains(c.accept, code) }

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
		e := err.(*Error)
		e.ExitCode = out.ExitCode
		return z, nil, e
	}
	return v, out.Stdout, nil
}

// Exec runs a command without decoding. A non-zero exit is an *Error unless
// the command decodes output for that exit code (ok-to-stop and
// safe-to-destroy answer "no" with EBUSY); the returned Output then carries
// the exit code.
func Exec(ctx context.Context, r Runner, release Release, c AnyCommand) (Output, error) {
	s := c.Spec()
	if release != 0 && release < s.MinRelease {
		return Output{}, &Error{Command: s.Name, Kind: KindUnsupported,
			Detail: fmt.Sprintf("needs %s (%d) or later, cluster runs %s", s.MinRelease, int(s.MinRelease), release)}
	}
	if err := ctx.Err(); err != nil {
		return Output{}, &Error{Command: s.Name, Kind: KindCanceled, cause: err}
	}
	rctx, cancel := context.WithTimeout(ctx, s.Timeout)
	defer cancel()
	out, err := r.Run(rctx, c.Argv(), Limits{MaxBytes: s.MaxBytes, MaxStderrBytes: maxStderr, Timeout: s.Timeout})
	if err != nil {
		e := &Error{Command: s.Name, cause: err}
		switch {
		case errors.Is(err, ErrOutputTooLarge):
			e.Kind = KindTooLarge
			e.Detail = "limit " + strconv.FormatInt(s.MaxBytes, 10) + " bytes"
		case ctx.Err() != nil:
			e.Kind = KindCanceled
		case rctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
			e.Kind = KindUnavailable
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
	if out.ExitCode != 0 && (!c.acceptExit(out.ExitCode) || len(bytes.TrimSpace(out.Stdout)) == 0) {
		return Output{}, &Error{Command: s.Name, Kind: classify(out.ExitCode, out.Stderr), ExitCode: out.ExitCode, Detail: sanitize(out.Stderr)}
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

// PGState is a state accepted by PGLsByState: problem states only, so that
// the output stays small on a healthy cluster.
type PGState string

// States accepted by PGLsByState.
const (
	PGDown            PGState = "down"
	PGDegraded        PGState = "degraded"
	PGInconsistent    PGState = "inconsistent"
	PGPeering         PGState = "peering"
	PGRepair          PGState = "repair"
	PGRecovering      PGState = "recovering"
	PGRecoveryWait    PGState = "recovery_wait"
	PGRecoveryToofull PGState = "recovery_toofull"
	PGBackfill        PGState = "backfill"
	PGBackfillWait    PGState = "backfill_wait"
	PGBackfillToofull PGState = "backfill_toofull"
	PGIncomplete      PGState = "incomplete"
	PGStale           PGState = "stale"
	PGRemapped        PGState = "remapped"
	PGUndersized      PGState = "undersized"
	PGActivating      PGState = "activating"
	PGPeered          PGState = "peered"
	PGUnknown         PGState = "unknown"
	PGFailedRepair    PGState = "failed_repair"
	PGLaggy           PGState = "laggy"
	PGSnaptrimError   PGState = "snaptrim_error"
)

var pgStates = []PGState{PGDown, PGDegraded, PGInconsistent, PGPeering, PGRepair, PGRecovering,
	PGRecoveryWait, PGRecoveryToofull, PGBackfill, PGBackfillWait, PGBackfillToofull, PGIncomplete,
	PGStale, PGRemapped, PGUndersized, PGActivating, PGPeered, PGUnknown, PGFailedRepair, PGLaggy,
	PGSnaptrimError}

// PGStates lists the states PGLsByState accepts.
func PGStates() []PGState { return slices.Clone(pgStates) }

// MaxPGLsLimit bounds the rows PGLsByState keeps.
const MaxPGLsLimit = 10000

// PGLsByState builds `ceph pg ls <states...>`: PGs in any of the states.
// The decoder keeps at most limit rows and reports the total.
func PGLsByState(states []PGState, limit int) (Command[*PGListReport], error) {
	if len(states) == 0 || len(states) > 8 {
		return Command[*PGListReport]{}, fmt.Errorf("cephcmd: pg ls needs 1 to 8 states")
	}
	if limit < 1 || limit > MaxPGLsLimit {
		return Command[*PGListReport]{}, fmt.Errorf("cephcmd: pg ls limit must be 1..%d", MaxPGLsLimit)
	}
	args := make([]string, 0, len(states))
	for _, s := range states {
		if !slices.Contains(pgStates, s) {
			return Command[*PGListReport]{}, fmt.Errorf("cephcmd: pg ls: state not allowed")
		}
		if !slices.Contains(args, string(s)) {
			args = append(args, string(s))
		}
	}
	return newCmd(CmdPGLs, func(b []byte) (*PGListReport, error) { return decodePGList(b, limit) }, args...), nil
}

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

// MaxQueryOSDs bounds the ids of OSDOKToStop and OSDSafeToDestroy.
const MaxQueryOSDs = 1024

func osdArgs(ids []int32) ([]string, error) {
	if len(ids) == 0 || len(ids) > MaxQueryOSDs {
		return nil, fmt.Errorf("cephcmd: 1 to %d OSD ids required", MaxQueryOSDs)
	}
	s := slices.Clone(ids)
	slices.Sort(s)
	s = slices.Compact(s)
	out := make([]string, len(s))
	for i, id := range s {
		if id < 0 || id >= maxOSDID {
			return nil, fmt.Errorf("cephcmd: OSD id out of range")
		}
		out[i] = strconv.Itoa(int(id))
	}
	return out, nil
}

// OSDOKToStop builds `ceph osd ok-to-stop <ids> [--max N]`. It only asks;
// it changes nothing. max 0 omits --max.
func OSDOKToStop(ids []int32, max int) (Command[*OKToStopReport], error) {
	args, err := osdArgs(ids)
	if err != nil {
		return Command[*OKToStopReport]{}, err
	}
	if max < 0 || max > MaxQueryOSDs {
		return Command[*OKToStopReport]{}, fmt.Errorf("cephcmd: ok-to-stop max out of range")
	}
	if max > 0 {
		args = append(args, "--max", strconv.Itoa(max))
	}
	c := newCmd(CmdOSDOKToStop, decodeOKToStop, args...)
	c.accept = []int{eBUSY}
	return c, nil
}

// OSDSafeToDestroy builds `ceph osd safe-to-destroy <ids>`. It only asks;
// it changes nothing.
func OSDSafeToDestroy(ids []int32) (Command[*SafeToDestroyReport], error) {
	args, err := osdArgs(ids)
	if err != nil {
		return Command[*SafeToDestroyReport]{}, err
	}
	c := newCmd(CmdOSDSafeToDestroy, decodeSafeToDestroy, args...)
	c.accept = []int{eBUSY}
	return c, nil
}

// DeviceLs builds `ceph device ls`.
func DeviceLs() Command[[]Device] { return newCmd(CmdDeviceLs, decodeDeviceLs) }

// CrashLs builds `ceph crash ls`.
func CrashLs() Command[[]Crash] { return newCmd(CmdCrashLs, decodeCrashLs) }
