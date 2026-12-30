package cephcmd

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Program is a program other than ceph that the plugin runs to read: rbd for the block images, radosgw-admin for the
// buckets and users of the object gateway. Each has its own table (toolTable), its own cephx user and its own
// capabilities (ToolCapabilities); none of them is ever run as the read user of ceph.
type Program string

// The programs of the tool table.
const (
	ProgramRBD Program = "rbd"
	ProgramRGW Program = "radosgw-admin"
)

// Programs are the programs of the tool table, in the order a person reads them.
var Programs = []Program{ProgramRBD, ProgramRGW}

// ParamKind is the type of a typed option of a tool command: the check its value passes before it is put in a vector.
type ParamKind string

// The kinds of typed options. A name read from the cluster passes the check of its kind or is never put in a command.
const (
	ParamPool      ParamKind = "pool"
	ParamNamespace ParamKind = "namespace"
	ParamImage     ParamKind = "image"
	ParamBucket    ParamKind = "bucket"
	// ParamBucketKey is a bucket as `--bucket` of bucket stats and policy takes it: "<bucket>" or "<tenant>/<bucket>".
	// Those commands refuse --tenant without --uid.
	ParamBucketKey ParamKind = "bucket key"
	ParamTenant    ParamKind = "tenant"
	ParamUID       ParamKind = "uid"
	// ParamInstance is a metadata key of the form bucket.instance:[<tenant>/]<bucket>:<instance id>, and nothing else.
	ParamInstance ParamKind = "bucket instance key"
)

// Option is one typed option of a tool command: the flag, then one value of the kind. Optional options are left out
// when they have no value; the options always stand in the order of the entry.
type Option struct {
	Flag     string
	Kind     ParamKind
	Optional bool
	// Positional: the value stands alone, without the flag (`metadata get <key>`).
	Positional bool
}

var (
	rePool      = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]{0,254}$`)
	reImage     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+=:-]{0,254}$`)
	reBucket    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	reBucketKey = regexp.MustCompile(`^(?:[A-Za-z0-9_]{1,64}/)?[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)
	reTenant    = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	reUID       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@+=-]{0,127}$`)
	reInstance  = regexp.MustCompile(`^bucket\.instance:(?:([A-Za-z0-9_]{1,64})/)?([A-Za-z0-9][A-Za-z0-9._-]{0,254}):([A-Za-z0-9][A-Za-z0-9_.-]{0,127})$`)
	reNamespace = reImage
)

// ValidParam says whether v is a value of the kind. It is the one check of a name from the cluster: the constructors
// use it, and the runners use it again on the vector they are given.
func ValidParam(k ParamKind, v string) bool {
	switch k {
	case ParamPool:
		return rePool.MatchString(v)
	case ParamNamespace:
		return reNamespace.MatchString(v)
	case ParamImage:
		return reImage.MatchString(v)
	case ParamBucket:
		return reBucket.MatchString(v)
	case ParamBucketKey:
		return reBucketKey.MatchString(v)
	case ParamTenant:
		return reTenant.MatchString(v)
	case ParamUID:
		return reUID.MatchString(v)
	case ParamInstance:
		return reInstance.MatchString(v)
	}
	return false
}

// The names of the tool table: the program and its words.
const (
	CmdRBDNamespaceLs      Name = "rbd namespace ls"
	CmdRBDLs               Name = "rbd ls"
	CmdRBDInfo             Name = "rbd info"
	CmdRBDSnapLs           Name = "rbd snap ls --all"
	CmdRBDChildren         Name = "rbd children --all"
	CmdRBDStatus           Name = "rbd status"
	CmdRBDTrashLs          Name = "rbd trash ls --all --long"
	CmdRBDDu               Name = "rbd du"
	CmdRBDMirrorPoolStatus Name = "rbd mirror pool status"

	CmdRGWRealmList        Name = "radosgw-admin realm list"
	CmdRGWZonegroupList    Name = "radosgw-admin zonegroup list"
	CmdRGWZoneList         Name = "radosgw-admin zone list"
	CmdRGWBucketList       Name = "radosgw-admin bucket list"
	CmdRGWBucketStats      Name = "radosgw-admin bucket stats"
	CmdRGWBucketLimitCheck Name = "radosgw-admin bucket limit check"
	CmdRGWReshardList      Name = "radosgw-admin reshard list"
	CmdRGWUserList         Name = "radosgw-admin user list"
	CmdRGWUserStats        Name = "radosgw-admin user stats"
	CmdRGWBucketInstance   Name = "radosgw-admin metadata get"
	CmdRGWBucketPolicy     Name = "radosgw-admin policy"
	CmdRGWVersion          Name = "radosgw-admin --version"
)

var (
	optPool      = Option{Flag: "--pool", Kind: ParamPool}
	optNamespace = Option{Flag: "--namespace", Kind: ParamNamespace, Optional: true}
	optImage     = Option{Flag: "--image", Kind: ParamImage}
	optBucketKey = Option{Flag: "--bucket", Kind: ParamBucketKey}
	optTenant    = Option{Flag: "--tenant", Kind: ParamTenant, Optional: true}
	optUID       = Option{Flag: "--uid", Kind: ParamUID}
	optInstance  = Option{Kind: ParamInstance, Positional: true}

	poolOpts  = []Option{optPool, optNamespace}
	imageOpts = []Option{optPool, optNamespace, optImage}
)

// toolTable is the read table of rbd and radosgw-admin. Every entry only reads; none prints a key. The runners check a
// vector against it, and refuse on their own every word of a key or a write (sshrunner.refusedToolWord), whatever this
// table says.
var toolTable = []Spec{
	{Name: CmdRBDNamespaceLs, Program: ProgramRBD, Prefix: []string{"namespace", "ls"}, Options: []Option{optPool}, MaxBytes: 4 * mib, Timeout: 30 * time.Second},
	// Names only: `rbd ls -l` opens every image, one header read each, and is never run.
	{Name: CmdRBDLs, Program: ProgramRBD, Prefix: []string{"ls"}, Options: poolOpts, MaxBytes: 16 * mib, Timeout: 30 * time.Second},
	{Name: CmdRBDInfo, Program: ProgramRBD, Prefix: []string{"info"}, Options: imageOpts, MaxBytes: 1 * mib, Timeout: 30 * time.Second},
	{Name: CmdRBDSnapLs, Program: ProgramRBD, Prefix: []string{"snap", "ls"}, Args: []string{"--all"}, Options: imageOpts, MaxBytes: 4 * mib, Timeout: 30 * time.Second},
	{Name: CmdRBDChildren, Program: ProgramRBD, Prefix: []string{"children"}, Args: []string{"--all"}, Options: imageOpts, MaxBytes: 4 * mib, Timeout: 30 * time.Second},
	// The watchers' addresses are in the output: a record shows them only with the connection's `sensitive: true`.
	{Name: CmdRBDStatus, Program: ProgramRBD, Prefix: []string{"status"}, Options: imageOpts, MaxBytes: 1 * mib, Timeout: 30 * time.Second},
	{Name: CmdRBDTrashLs, Program: ProgramRBD, Prefix: []string{"trash", "ls"}, Args: []string{"--all", "--long"}, Options: poolOpts, MaxBytes: 16 * mib, Timeout: 30 * time.Second},
	// Only with fast-diff (RBDDu refuses otherwise): without it du reads every object of the image.
	{Name: CmdRBDDu, Program: ProgramRBD, Prefix: []string{"du"}, Options: imageOpts, MaxBytes: 4 * mib, Timeout: 60 * time.Second},
	{Name: CmdRBDMirrorPoolStatus, Program: ProgramRBD, Prefix: []string{"mirror", "pool", "status"}, Options: poolOpts, MaxBytes: 1 * mib, Timeout: 30 * time.Second},

	{Name: CmdRGWRealmList, Program: ProgramRGW, Prefix: []string{"realm", "list"}, MaxBytes: 1 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWZonegroupList, Program: ProgramRGW, Prefix: []string{"zonegroup", "list"}, MaxBytes: 1 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWZoneList, Program: ProgramRGW, Prefix: []string{"zone", "list"}, MaxBytes: 1 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWBucketList, Program: ProgramRGW, Prefix: []string{"bucket", "list"}, MaxBytes: 16 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWBucketStats, Program: ProgramRGW, Prefix: []string{"bucket", "stats"}, Options: []Option{optBucketKey}, MaxBytes: 1 * mib, Timeout: 60 * time.Second},
	// Without --uid it lists the users (the users.uid namespace): it needs the users right, and serves the users page.
	// 60 s like the others: the lane is one for rbd and radosgw-admin, and an opened image waits behind it.
	{Name: CmdRGWBucketLimitCheck, Program: ProgramRGW, Prefix: []string{"bucket", "limit", "check"}, MaxBytes: 16 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWReshardList, Program: ProgramRGW, Prefix: []string{"reshard", "list"}, MaxBytes: 4 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWUserList, Program: ProgramRGW, Prefix: []string{"user", "list"}, MaxBytes: 16 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWUserStats, Program: ProgramRGW, Prefix: []string{"user", "stats"}, Options: []Option{optUID, optTenant}, MaxBytes: 1 * mib, Timeout: 60 * time.Second},
	// Only the key of a bucket instance: `metadata get user:…` prints the S3 keys, and the runners refuse it.
	{Name: CmdRGWBucketInstance, Program: ProgramRGW, Prefix: []string{"metadata", "get"}, Options: []Option{optInstance}, MaxBytes: 4 * mib, Timeout: 60 * time.Second},
	{Name: CmdRGWBucketPolicy, Program: ProgramRGW, Prefix: []string{"policy"}, Options: []Option{optBucketKey}, MaxBytes: 1 * mib, Timeout: 60 * time.Second},
	// The release of the program on the node: printed before any key is loaded or a monitor asked (measured on 20.2,
	// with no keyring and no reachable monitor), so it reads nothing of the cluster.
	{Name: CmdRGWVersion, Program: ProgramRGW, Prefix: []string{"--version"}, MaxBytes: 64 * 1024, Timeout: 30 * time.Second},
}

func init() {
	for i := range toolTable {
		if toolTable[i].MinRelease == 0 {
			toolTable[i].MinRelease = OldestSupported
		}
	}
}

// isToolName says whether n names an entry of the tool table: its first word is a program.
func isToolName(n Name) bool {
	first, _, _ := strings.Cut(string(n), " ")
	return slices.Contains(Programs, Program(first))
}

// decodeObject decodes one JSON object into a new T; null is malformed.
func decodeObject[T any](b []byte) (*T, error) {
	var v *T
	if err := unmarshal(b, &v, ""); err != nil {
		return nil, err
	}
	if v == nil {
		return nil, perr("", "expected object, found null")
	}
	return v, nil
}

// decodeList decodes one JSON array into a slice; null is malformed, an empty array is an empty slice.
func decodeList[T any](b []byte) ([]T, error) {
	var v []T
	if err := unmarshal(b, &v, ""); err != nil {
		return nil, err
	}
	if v == nil {
		return nil, perr("", "expected array, found null")
	}
	return v, nil
}

// ToolTable returns a copy of every entry of the tool table, in table order.
func ToolTable() []Spec {
	out := make([]Spec, len(toolTable))
	for i, s := range toolTable {
		out[i] = s.clone()
	}
	return out
}

func (s Spec) clone() Spec {
	s.Prefix, s.Args, s.Params, s.Options = slices.Clone(s.Prefix), slices.Clone(s.Args), slices.Clone(s.Params), slices.Clone(s.Options)
	return s
}

// ToolArgs are the options that bound how long rbd and radosgw-admin wait: for the monitors at the start, and for one
// monitor or OSD operation. Without them a client waits for ever on a monitor or an OSD that does not answer; the time
// limit of the entry would end it, but proves nothing.
func (s Spec) ToolArgs() []string {
	mon := int(min(maxConnectWait, s.Timeout-connectMargin) / time.Second)
	osd := int((s.Timeout - connectMargin) / time.Second)
	return []string{
		"--client_mount_timeout", strconv.Itoa(mon),
		"--rados_mon_op_timeout", strconv.Itoa(mon),
		"--rados_osd_op_timeout", strconv.Itoa(osd),
	}
}

// RGWDataLogWatch is the write-mode right that radosgw-admin of Ceph 20 needs to start: the watch on the data log's
// generation record of the zone (see RGWWriteRights).
//
// cephx has no grant of one object: object_prefix also lets the holder create and write any object whose name begins
// so, of any size; namespace="" (measured on 20.2) keeps that to the default namespace of the log pool.
func RGWDataLogWatch(zone string) string {
	return "allow rw pool=" + zone + `.rgw.log namespace="" object_prefix data_loggenerations_metadata`
}

// RGWWriteRights are the write-mode rights that radosgw-admin of release r needs only to start, measured on 19.2 and
// 20.2 with the options of RGWServiceArgs:
//
//   - Ceph 19 needs none: its start tries the data log watch, logs the refusal and goes on.
//   - Ceph 20 fails without the data log watch (exit 5).
//
// A watch is a write-mode operation, and the right lets its holder write that object; the README says what that can
// break. A full read round was compared object by object before and after: nothing is created or rewritten; only the
// modification time of the watched object changes. Ceph 18 is not run at all (RGWRelease): its start re-creates the
// notify objects of the control pool, which changes their version.
func RGWWriteRights(zone string, r Release) []string {
	if r == Tentacle {
		return []string{RGWDataLogWatch(zone)}
	}
	return nil
}

// RGWRelease says why radosgw-admin of release r is not run, "" when it is. Its start was measured to change nothing
// with the vector and the rights of the plugin on Ceph 19.2 and 20.2 only.
func RGWRelease(r Release) string {
	switch {
	case r == 0:
		return "The Ceph release of the cluster is not known yet, and radosgw-admin is run only on a release where it was measured."
	case r == Reef:
		return "The S3 part is not supported on Ceph 18: every start of its radosgw-admin re-creates the notify objects of the gateway's control pool, which is a write, so the plugin does not run it."
	case r < Squid || r > Tentacle:
		return "This Ceph release (" + strconv.Itoa(int(r)) + ") is not supported for the S3 part yet: radosgw-admin is run only on Ceph 19 and 20, where its start was measured to change nothing."
	}
	return ""
}

// RGWServiceArgs are the options that keep radosgw-admin from writing at its start, measured on 19.2 and 20.2: without
// its cache it makes no notify objects in the control pool (Ceph 18 makes them anyway, so it is not run), and without
// restore shards (Ceph 20 and later, which other
// releases refuse as an unknown flag) it makes no restore queue in the log pool. Neither changes what a read shows.
func RGWServiceArgs(r Release) []string {
	out := []string{"--rgw_cache_enabled", "false"}
	if r >= Tentacle {
		out = append(out, "--rgw_restore_max_objs", "0")
	}
	return out
}

// Head is the fixed start of a vector of the entry: for ceph the --connect-timeout, the prefix and the fixed
// arguments; for a tool the program, its time bounds, the prefix and the fixed arguments.
func (s Spec) Head() []string { return s.HeadFor(0) }

// HeadFor is Head for a cluster of release r (0 when not known): radosgw-admin takes RGWServiceArgs of its release.
func (s Spec) HeadFor(r Release) []string {
	var out []string
	if s.Program != "" {
		out = append([]string{string(s.Program)}, s.ToolArgs()...)
		if s.Program == ProgramRGW {
			out = append(out, RGWServiceArgs(r)...)
		}
	} else {
		out = s.ConnectArgs()
	}
	out = append(out, s.Prefix...)
	return append(out, s.Args...)
}

func newToolCmd[T any](n Name, decode func([]byte) (T, error), args ...string) Command[T] {
	return Command[T]{spec: toolSpec(n), args: args, decode: decode}
}

func toolSpec(n Name) *Spec {
	for i := range toolTable {
		if toolTable[i].Name == n {
			return &toolTable[i]
		}
	}
	panic("cephcmd: no tool table entry " + string(n))
}

// LookupTool returns the entry of the tool table for a name.
func LookupTool(n Name) (Spec, bool) {
	for _, s := range toolTable {
		if s.Name == n {
			return s.clone(), true
		}
	}
	return Spec{}, false
}

// optionArgs checks the values against the options of the entry and writes them in its order. values holds one value
// for each option; an empty value of an optional option leaves it out.
func optionArgs(n Name, values ...string) ([]string, error) {
	s := toolSpec(n)
	if len(values) != len(s.Options) {
		return nil, &Error{Command: n, Kind: KindFailed, Detail: "wrong number of parameters"}
	}
	var out []string
	for i, o := range s.Options {
		v := values[i]
		if v == "" && o.Optional {
			continue
		}
		if !ValidParam(o.Kind, v) {
			return nil, &Error{Command: n, Kind: KindFailed, Detail: "the " + string(o.Kind) + " name is not one the plugin puts in a command"}
		}
		if !o.Positional {
			out = append(out, o.Flag)
		}
		out = append(out, v)
	}
	return out, nil
}

// ToolCapabilities returns the cephx capabilities of the user of a program: the mon section and the osd section for
// the pools given (for radosgw-admin: the zone prefix, such as "default"). Neither holds a write, `config-key`, `auth`
// or a manager command. For radosgw-admin, users adds the namespace of the meta pool that holds the user records: the
// holder of that key can read every S3 key with `rados`. Without users the buckets are read and the users are not:
// `user list`, `user stats` and `bucket limit check` (which lists the users) need it.
//
// radosgw-admin of release r also gets RGWWriteRights(zone, r): what it needs only to start. The other writes of its
// start are turned off in the vector (RGWServiceArgs), not granted.
func ToolCapabilities(p Program, pools []string, users bool, r Release) (mon, osd string) {
	switch p {
	case ProgramRBD:
		mon = "allow service mon r, allow service osd r, allow service pg r"
		if len(pools) == 0 {
			return mon, "profile rbd-read-only"
		}
		parts := make([]string, len(pools))
		for i, pool := range pools {
			parts[i] = "profile rbd-read-only pool=" + pool
		}
		return mon, strings.Join(parts, ", ")
	case ProgramRGW:
		mon = "allow service mon r, allow service osd r"
		zone := "default"
		if len(pools) > 0 {
			zone = pools[0]
		}
		parts := []string{
			// The zone and zone group are read through cls_version: class-read.
			"allow r class-read pool=.rgw.root",
			"allow r class-read pool=" + zone + ".rgw.meta namespace=root",
			"allow r class-read pool=" + zone + ".rgw.buckets.index",
			"allow r class-read pool=" + zone + ".rgw.log",
		}
		parts = append(parts, RGWWriteRights(zone, r)...)
		if users {
			parts = append(parts, "allow r class-read pool="+zone+".rgw.meta namespace=users.uid")
		}
		return mon, strings.Join(parts, ", ")
	}
	return "", ""
}

// classifyTool maps a failed rbd or radosgw-admin to a Kind. Both write the errno of the failure in their own words,
// "(13) Permission denied", and exit 1 or with the negative errno; a program that is not there exits 127.
func classifyTool(exit int, stderr []byte) Kind {
	s := strings.ToLower(string(stderr))
	switch {
	case exit == 127, strings.Contains(s, "command not found"), strings.Contains(s, "executable file not found"):
		return KindMissing
	case strings.Contains(s, "(1) operation not permitted"), strings.Contains(s, "(13) permission denied"),
		// radosgw-admin 20.2 says a refused listing of a pool so, and exits 5 (EIO).
		strings.Contains(s, "list_next2: operation not permitted"),
		strings.Contains(s, "handle_auth_bad_method"), strings.Contains(s, "unable to find a keyring"), strings.Contains(s, "no keyring found"):
		return KindDenied
	case strings.Contains(s, "(110) connection timed out"), strings.Contains(s, "(11) resource temporarily unavailable"),
		strings.Contains(s, "error connecting to the cluster"), strings.Contains(s, "failed to initialize"):
		return KindUnavailable
	// (2002) is ERR_NO_SUCH_BUCKET of the gateway, which radosgw-admin prints as "Unknown error 2002".
	case strings.Contains(s, "(2) no such file or directory"), strings.Contains(s, "does not exist"), strings.Contains(s, "(2002)"):
		return KindNotFound
	case strings.Contains(s, "(95) operation not supported"), strings.Contains(s, "unrecognised option"),
		strings.Contains(s, "unrecognized option"), strings.Contains(s, "unknown command"), strings.Contains(s, "invalid command"):
		return KindUnsupported
	}
	return KindFailed
}
