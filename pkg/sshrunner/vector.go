package sshrunner

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

var (
	profileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	number      = regexp.MustCompile(`^(0|[1-9][0-9]{0,9})$`)
)

// validVector says whether argv is the complete vector of a command that the constructors of cephcmd build: the
// --connect-timeout of the entry, its prefix and fixed arguments, then the parameters of that entry in the form its
// constructor writes them, then `--format json`. Nothing else is run on a node, whatever it looks like.
func validVector(argv []string) bool {
	_, ok := specOf(argv)
	return ok
}

// specOf is the entry of the read table that argv is the complete vector of.
func specOf(argv []string) (cephcmd.Spec, bool) {
	if len(argv) < 3 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return cephcmd.Spec{}, false
	}
	body := argv[:len(argv)-2]
	for _, spec := range cephcmd.Table() {
		head := append(append(spec.ConnectArgs(), spec.Prefix...), spec.Args...)
		if len(body) < len(head) || !slices.Equal(body[:len(head)], head) {
			continue
		}
		// An entry whose words are a prefix of another's (`osd tree`, `osd tree …`) is told apart by its parameters.
		if validParams(spec.Name, body[len(head):]) {
			return spec, true
		}
	}
	return cephcmd.Spec{}, false
}

// pgid is a placement group id as cephcmd.PGIDText writes it.
var pgid = regexp.MustCompile(`^(0|[1-9][0-9]{0,18})\.(0|[1-9a-f][0-9a-f]{0,7})$`)

// validChangeVector says whether argv is the complete vector of a command that the change constructors of cephcmd
// build, in the form they write it: one of the six flags, 1 to 64 OSD ids in ascending order, or one pgid. Nothing
// else changes a cluster, whatever it looks like.
func validChangeVector(argv []string) bool {
	if len(argv) < 3 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return false
	}
	body := argv[:len(argv)-2]
	for _, spec := range cephcmd.ChangeTable() {
		head := append(spec.ConnectArgs(), spec.Prefix...)
		if len(body) <= len(head) || !slices.Equal(body[:len(head)], head) {
			continue
		}
		rest := body[len(head):]
		switch spec.Name {
		case cephcmd.CmdOSDSet, cephcmd.CmdOSDUnset:
			return len(rest) == 1 && slices.Contains(cephcmd.ChangeFlags, cephcmd.Flag(rest[0]))
		case cephcmd.CmdOSDOut, cephcmd.CmdOSDIn:
			if len(rest) > cephcmd.MaxChangeOSDs {
				return false
			}
			last := int64(-1)
			for _, w := range rest {
				id, err := strconv.ParseInt(w, 10, 32)
				if !number.MatchString(w) || err != nil || id <= last {
					return false
				}
				last = id
			}
			return true
		default:
			return len(rest) == 1 && pgid.MatchString(rest[0])
		}
	}
	return false
}

// toolVector says which program argv runs when it is the complete vector of a command that the tool constructors of
// cephcmd build: the program and its time bounds, the words and fixed arguments of the entry, its typed options in the
// order of the entry with values that pass their check, then `--format json`. A vector that does not have the runner's
// own closed form (closedToolForm), or that holds a word of refusedTool, is refused whatever the table says.
func toolVector(argv []string) (cephcmd.Program, bool) {
	if len(argv) < 3 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return "", false
	}
	// Three nets: the runner's closed form, its refused words, and the table of cephcmd.
	if !closedToolForm(argv) || refusedToolVector(argv) {
		return "", false
	}
	body := argv[:len(argv)-2]
	for _, spec := range cephcmd.ToolTable() {
		// The head of each release: radosgw-admin takes options of its release (cephcmd.RGWServiceArgs).
		for _, r := range []cephcmd.Release{0, cephcmd.Tentacle} {
			head := spec.HeadFor(r)
			if len(body) < len(head) || !slices.Equal(body[:len(head)], head) {
				continue
			}
			if validOptions(spec.Options, body[len(head):]) {
				return spec.Program, true
			}
		}
	}
	return "", false
}

// validOptions says whether rest is the options of an entry in its order: each a flag and a value of its kind (a
// positional one the value alone), an optional one perhaps left out.
func validOptions(opts []cephcmd.Option, rest []string) bool {
	for _, o := range opts {
		if o.Positional {
			if len(rest) == 0 || !cephcmd.ValidParam(o.Kind, rest[0]) {
				return false
			}
			rest = rest[1:]
			continue
		}
		if len(rest) == 0 || rest[0] != o.Flag {
			if o.Optional {
				continue
			}
			return false
		}
		if len(rest) < 2 || !cephcmd.ValidParam(o.Kind, rest[1]) {
			return false
		}
		rest = rest[2:]
	}
	return len(rest) == 0
}

// refusedTool are the words that no vector of rbd or radosgw-admin holds, whatever the table says: every command that
// prints, makes or changes an S3 or Swift key or a capability, and every verb that writes. It is a list of its own,
// in the runner, so that an edit of the table or of the golden list cannot let one through.
var refusedTool = regexp.MustCompile(`^(key|keys|caps|subuser|role|role-policy|user-policy|account|oidc-provider|` +
	`create|add|rm|remove|delete|purge|modify|set|rename|link|unlink|enable|disable|sync|trim|run|process|init|` +
	`flatten|resize|lock|unlock|clone|copy|cp|deep|mv|move|protect|unprotect|rollback|revert|restore|promote|demote|resync|` +
	`peer|bootstrap|import|import-diff|export|export-diff|map|unmap|device|feature|config|image-meta|bench|write|put|` +
	`check|fix|reshard-process|stale-instances|chown|period|pull|update|commit|--commit|default|--sync-stats|--fix|--check-objects|--purge-data|--purge-objects|` +
	`--yes-i-really-mean-it|--force|-l|--long-format|--keyring|-k|--key|--secret.*|--access-key.*|--gen-.*|--key-type|.*secret.*|.*access.?key.*|` +
	`sparsify|encryption|watch|migration|prepare|execute|abort|clear|suspend|rewrite|mdlog|autotrim|` +
	`--id|--id=.*|-i|--name|--name=.*|-n|--user|-c|--conf|--conf=.*|--keyfile|-m|--mon-host|--mon_host|--admin-socket|--log-file|--log_file|` +
	`--rgw.enable.gc.threads|--rgw.*=.*|--setuser|--setgroup|--cluster)$`)

// refusedToolVector holds the rules of refusedTool and the two reads that print S3 keys: `user info` and `metadata
// get` of anything but a bucket instance. `bucket limit check` holds the word check, and is the only one let through.
// The value of a name option (--pool vms, --bucket keys) is a name, checked by its kind, and never read as a word.
func refusedToolVector(argv []string) bool {
	for i, w := range argv {
		if w == "check" && i >= 2 && argv[i-2] == "bucket" && argv[i-1] == "limit" {
			continue
		}
		if i > 0 && slices.Contains(nameFlags, argv[i-1]) {
			continue
		}
		// The bucket instance key of `metadata get` is a name too, with a form of its own (the closed form checks it):
		// a bucket called secret-photos is read like any other.
		if i > 1 && argv[i-2] == "metadata" && argv[i-1] == "get" && instance.MatchString(w) {
			continue
		}
		if refusedTool.MatchString(w) {
			return true
		}
		// `zone get` prints the system key of a multisite zone: get only reads a bucket instance through metadata.
		if w == "get" && (i == 0 || argv[i-1] != "metadata") {
			return true
		}
		if i > 0 && argv[i-1] == "user" && w == "info" {
			return true
		}
		if i > 0 && argv[i-1] == "metadata" && w != "get" {
			return true
		}
		if i > 1 && argv[i-2] == "metadata" && argv[i-1] == "get" && !strings.HasPrefix(w, "bucket.instance:") {
			return true
		}
	}
	return false
}

// nameFlags are the options whose value is a name from the cluster.
var nameFlags = []string{"--pool", "--namespace", "--image", "--bucket", "--tenant", "--uid"}

func validParams(name cephcmd.Name, rest []string) bool {
	switch name {
	case cephcmd.CmdOSDTree:
		return len(rest) == 0 || (len(rest) == 1 && number.MatchString(rest[0]))
	case cephcmd.CmdECProfileGet:
		return len(rest) == 1 && profileName.MatchString(rest[0])
	case cephcmd.CmdLogLast:
		// The two lengths of cephcmd.LogLast, the info level, the cluster channel: the vectors it builds, nothing else.
		return len(rest) == 3 && (rest[0] == strconv.Itoa(cephcmd.LogShort) || rest[0] == strconv.Itoa(cephcmd.LogLong)) &&
			rest[1] == "info" && rest[2] == "cluster"
	default:
		return len(rest) == 0
	}
}
