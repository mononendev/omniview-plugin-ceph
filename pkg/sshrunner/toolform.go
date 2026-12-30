package sshrunner

import (
	"regexp"
	"slices"
	"strings"
)

// The runner's own closed form of a vector of rbd or radosgw-admin. It knows nothing of cephcmd: an edit of the tool
// table, of its fixed head or of the golden list cannot widen it. A vector passes only when it is the program, then
// option flags of the short list below (each at most once, each value of its own form) and the words of one read of
// the list below, then `--format json`. The identity is not in the vector at all: the runner adds `--id <user>` once,
// at its fixed place (identityOnce).

// toolReads are the only reads, by program: the words of each, in order. "" is `radosgw-admin --version`, which has
// no words.
var toolReads = map[string][]string{
	"rbd": {"namespace ls", "ls", "info", "snap ls", "children", "status", "trash ls", "du", "mirror pool status"},
	"radosgw-admin": {"realm list", "zonegroup list", "zone list", "bucket list", "bucket stats", "bucket limit check",
		"reshard list", "user list", "user stats", "metadata get", "policy", ""},
}

// toolFlag is one option flag of the short list: the program that takes it, and the form of its value (nil: none).
type toolFlag struct {
	program string
	value   func(string) bool
}

var (
	seconds  = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)
	toolName = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.+=:@/-]{0,320}$`)
	instance = regexp.MustCompile(`^bucket\.instance:[A-Za-z0-9_][A-Za-z0-9_./:-]{0,450}$`)
)

func is(want string) func(string) bool { return func(v string) bool { return v == want } }

// toolFlags is the short list of option flags. Nothing else: no identity (--id, --name, --user, -n, -i), no other
// configuration or keyring (-c, --conf, -k, --keyring, --keyfile, -m), no other option of the daemon's configuration.
var toolFlags = map[string]toolFlag{
	"--client_mount_timeout": {value: seconds.MatchString},
	"--rados_mon_op_timeout": {value: seconds.MatchString},
	"--rados_osd_op_timeout": {value: seconds.MatchString},
	"--format":               {value: is("json")},
	"--rgw_cache_enabled":    {program: "radosgw-admin", value: is("false")},
	"--rgw_restore_max_objs": {program: "radosgw-admin", value: is("0")},
	"--version":              {program: "radosgw-admin"},
	"--bucket":               {program: "radosgw-admin", value: toolName.MatchString},
	"--tenant":               {program: "radosgw-admin", value: toolName.MatchString},
	"--uid":                  {program: "radosgw-admin", value: toolName.MatchString},
	"--pool":                 {program: "rbd", value: toolName.MatchString},
	"--namespace":            {program: "rbd", value: toolName.MatchString},
	"--image":                {program: "rbd", value: toolName.MatchString},
	"--all":                  {program: "rbd"},
	"--long":                 {program: "rbd"},
}

// closedToolForm says whether argv (program first) has the closed form above.
func closedToolForm(argv []string) bool {
	if len(argv) < 3 || argv[len(argv)-2] != "--format" || argv[len(argv)-1] != "json" {
		return false
	}
	program := argv[0]
	reads, ok := toolReads[program]
	if !ok {
		return false
	}
	seen := map[string]bool{}
	var words []string
	key := ""
	for i := 1; i < len(argv); i++ {
		w := argv[i]
		if strings.HasPrefix(w, "-") {
			f, listed := toolFlags[w]
			if !listed || seen[w] || (f.program != "" && f.program != program) {
				return false
			}
			seen[w] = true
			if f.value != nil {
				if i+1 >= len(argv) || !f.value(argv[i+1]) {
					return false
				}
				i++
			}
			continue
		}
		// The one positional value: the bucket instance key of `metadata get`.
		if program == "radosgw-admin" && key == "" && slices.Equal(words, []string{"metadata", "get"}) {
			if !instance.MatchString(w) {
				return false
			}
			key = w
			continue
		}
		words = append(words, w)
	}
	read := strings.Join(words, " ")
	if !slices.Contains(reads, read) || (read == "metadata get") != (key != "") {
		return false
	}
	// --version is a read of its own: no words with it, and no words without it means --version.
	return seen["--version"] == (read == "")
}

// identityOnce says whether out, the vector sent to a node, names exactly one identity: one `--id`, with the user of
// the program, right before the rest the runner was given (rest words at the end of out), and no other identity flag.
func identityOnce(out []string, rest int, user string) bool {
	at := len(out) - rest - 2
	if user == "" || at < 0 || out[at] != "--id" || out[at+1] != user {
		return false
	}
	n := 0
	for _, w := range out {
		if w == "--id" || w == "-i" || w == "--name" || w == "-n" || w == "--user" || strings.HasPrefix(w, "--id=") || strings.HasPrefix(w, "--name=") {
			n++
		}
	}
	return n == 1
}
