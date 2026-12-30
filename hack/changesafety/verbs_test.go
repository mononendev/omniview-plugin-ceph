package changesafety

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephgate"
)

// verbs is every command the plugin can send, and the limits of the writes, in a form a reviewer reads.
func verbs() string {
	var b strings.Builder
	b.WriteString("# Every command the plugin can send. A change of this file is a change of what the plugin may do to a\n")
	b.WriteString("# cluster: it is written by hand, and reviewed. TestTheCommandsAreTheGoldenOnes prints what the code says.\n\n")
	b.WriteString("## Reads (the read-only user)\n")
	for _, s := range cephcmd.Table() {
		words := append(append([]string{"ceph"}, s.Prefix...), s.Args...)
		for _, p := range s.Params {
			words = append(words, "<"+p+">")
		}
		fmt.Fprintf(&b, "%s  %s\n", s.Service, strings.Join(words, " "))
	}
	mon, mgr := cephcmd.Capabilities()
	fmt.Fprintf(&b, "\ncaps mon: %s\ncaps mgr: %s\n", mon, mgr)
	b.WriteString("\n## Reads of other programs (each its own read-only user; off without it)\n")
	for _, s := range cephcmd.ToolTable() {
		words := append(append([]string{string(s.Program)}, s.Prefix...), s.Args...)
		for _, o := range s.Options {
			v := "<" + string(o.Kind) + ">"
			if !o.Positional {
				v = o.Flag + " " + v
			}
			if o.Optional {
				v = "[" + v + "]"
			}
			words = append(words, v)
		}
		fmt.Fprintf(&b, "%s\n", strings.Join(words, " "))
	}
	mon, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRBD, []string{"<pool>"}, false, cephcmd.Squid)
	fmt.Fprintf(&b, "caps rbd mon: %s\ncaps rbd osd: %s\n", mon, osd)
	mon, _ = cephcmd.ToolCapabilities(cephcmd.ProgramRGW, []string{"<zone>"}, false, cephcmd.Squid)
	fmt.Fprintf(&b, "caps %s mon: %s\n", cephcmd.ProgramRGW, mon)
	for _, r := range []cephcmd.Release{cephcmd.Reef, cephcmd.Squid, cephcmd.Tentacle} {
		if why := cephcmd.RGWRelease(r); why != "" {
			fmt.Fprintf(&b, "%s on %s: not run\n", cephcmd.ProgramRGW, r)
			continue
		}
		_, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRGW, []string{"<zone>"}, false, r)
		fmt.Fprintf(&b, "caps %s osd on %s: %s\n", cephcmd.ProgramRGW, r, osd)
		_, osd = cephcmd.ToolCapabilities(cephcmd.ProgramRGW, []string{"<zone>"}, true, r)
		fmt.Fprintf(&b, "caps %s osd on %s with users (reads S3 keys): %s\n", cephcmd.ProgramRGW, r, osd)
		fmt.Fprintf(&b, "start options of %s on %s: %s\n", cephcmd.ProgramRGW, r, strings.Join(cephcmd.RGWServiceArgs(r), " "))
	}
	b.WriteString("\n## Writes (the change user, only through the change gate)\n")
	for _, s := range cephcmd.ChangeTable() {
		words := append([]string{"ceph"}, s.Prefix...)
		for _, p := range s.Params {
			words = append(words, "<"+p+">")
		}
		fmt.Fprintf(&b, "%s  %s\n", s.Service, strings.Join(words, " "))
	}
	flags := make([]string, len(cephcmd.ChangeFlags))
	for i, f := range cephcmd.ChangeFlags {
		flags[i] = string(f)
	}
	fmt.Fprintf(&b, "\nflags: %s\n", strings.Join(flags, " "))
	fmt.Fprintf(&b, "caps mon: %s\n", cephcmd.ChangeCapabilities())
	b.WriteString("\n## Limits of the gate\n")
	fmt.Fprintf(&b, "OSDs per out or in: %d\n", cephcmd.MaxChangeOSDs)
	fmt.Fprintf(&b, "OSDs per command, each judged on a read of its own: %d\n", cephgate.OSDsPerCommand)
	fmt.Fprintf(&b, "protections off at once: %d\n", cephgate.MaxProtectionsOff)
	fmt.Fprintf(&b, "wait after an OSD went in or out: %s\n", cephgate.Settle)
	fmt.Fprintf(&b, "share of OSDs that stays in: %g\n", cephgate.MinInFloor)
	fmt.Fprintf(&b, "kill switch: %s\n", cephgate.OffVariable)
	return b.String()
}

func TestTheCommandsAreTheGoldenOnes(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "commands.golden"))
	if err != nil {
		t.Fatal(err)
	}
	if got := verbs(); got != string(want) {
		t.Fatalf("the commands or limits differ from testdata/commands.golden. If the change is meant, write this into the file by hand, for a reviewer to see:\n%s", got)
	}
}

// denied are words that no command of the plugin may hold, whatever the golden file says. The exceptions are written
// here, in the test, not in the golden file.
var denied = regexp.MustCompile(`^(purge|destroy|rm|delete|zap|lost|pause|pauserd|pausewr|reweight|reweight-by-utilization|crush|setcrushmap|auth|config-key|tell|daemon|injectargs|--yes-i-really-mean-it|--force|any|all|down|noup|nodown|noin|rm-.*|.*yes-i-really.*|-.*force.*|force)$`)

// exceptions are the only commands that hold a denied word.
var exceptions = map[string]bool{
	"ceph osd crush dump":          true, // a read of the CRUSH map
	"ceph osd rm-pg-upmap":         true, // removes one upmap entry
	"ceph osd rm-pg-upmap-items":   true,
	"ceph osd rm-pg-upmap-primary": true,
}

// commandsOf are the words of every command: the entries of both tables, and every write the gate renders.
func commandsOf(t *testing.T) [][]string {
	var out [][]string
	for _, s := range cephcmd.Table() {
		out = append(out, append(append([]string{"ceph"}, s.Prefix...), s.Args...))
	}
	for _, s := range cephcmd.ChangeTable() {
		out = append(out, append([]string{"ceph"}, s.Prefix...))
	}
	for _, s := range cephcmd.ToolTable() {
		out = append(out, append(append([]string{string(s.Program)}, s.Prefix...), s.Args...))
	}
	var writes []cephgate.Write
	add := func(w cephgate.Write, err error) {
		if err != nil {
			t.Fatal(err)
		}
		writes = append(writes, w)
	}
	for _, f := range cephcmd.ChangeFlags {
		add(cephgate.SetFlag(f))
		add(cephgate.UnsetFlag(f))
	}
	add(cephgate.Out([]int32{0, 1, 2, 3}))
	add(cephgate.In([]int32{7}))
	for _, tb := range []cephgate.UpmapTable{cephgate.TableUpmap, cephgate.TableItems, cephgate.TablePrimaries} {
		add(cephgate.RmUpmap(tb, 1, 0x1f))
	}
	for _, w := range writes {
		out = append(out, strings.Fields(w.Words()))
	}
	return out
}

func TestNoCommandHoldsADeniedWord(t *testing.T) {
	for _, words := range commandsOf(t) {
		line := strings.Join(words, " ")
		prefix := words
		if len(prefix) > 3 {
			prefix = prefix[:4]
		}
		exempt := exceptions[strings.Join(prefix, " ")] || exceptions[strings.Join(words[:min(len(words), 3)], " ")]
		for i, w := range words {
			switch {
			case denied.MatchString(w) && (!exempt || i >= 4):
				t.Errorf("%q holds the denied word %q", line, w)
			case w == "set" && i > 0 && words[i-1] == "config":
				t.Errorf("%q is a config set", line)
			}
		}
	}
	mon, mgr := cephcmd.Capabilities()
	caps := []string{mon, mgr, cephcmd.ChangeCapabilities()}
	for _, p := range cephcmd.Programs {
		for _, users := range []bool{false, true} {
			for _, r := range []cephcmd.Release{cephcmd.Reef, cephcmd.Squid, cephcmd.Tentacle, cephcmd.Tentacle + 1} {
				tm, to := cephcmd.ToolCapabilities(p, []string{"rbd"}, users, r)
				if p == cephcmd.ProgramRGW {
					to = withoutTheStartRights(to, "rbd", r)
				}
				caps = append(caps, tm, to)
			}
		}
	}
	for _, caps := range caps {
		for _, bad := range []string{"allow *", "auth", "config-key", "osd purge", "osd destroy", "osd crush rm", "osd lost", `"osd set" with key="pause"`, "injectargs"} {
			if strings.Contains(caps, bad) {
				t.Errorf("capabilities hold %q: %s", bad, caps)
			}
		}
		if writeRight.MatchString(caps) || wideProfile(caps) {
			t.Errorf("capabilities hold a write, an exec, a class write or a profile other than rbd-read-only: %s", caps)
		}
	}
	if slices.ContainsFunc(cephcmd.ChangeFlags, func(f cephcmd.Flag) bool { return denied.MatchString(string(f)) }) {
		t.Errorf("a denied flag: %v", cephcmd.ChangeFlags)
	}
}

// writeRight finds a right that writes or runs a class method that may write: w, x (any class method), class-write
// or *, in any order of the letters.
var writeRight = regexp.MustCompile(`allow\s+(\*|[rwx]*[wx][rwx]*\b|[^,]*\bclass-write\b)`)

var profileRight = regexp.MustCompile(`(?:^|,)\s*profile\s+(\S+?)(?:\s|,|$)`)

// wideProfile finds a profile other than rbd-read-only: every other profile of cephx (rbd, osd, mgr, admin ...) writes.
func wideProfile(caps string) bool {
	for _, m := range profileRight.FindAllStringSubmatch(caps, -1) {
		if m[1] != "rbd-read-only" {
			return true
		}
	}
	return false
}

// theStartRights are the only write-mode rights of all capabilities: what radosgw-admin of each release needs only to
// start, measured on 19.2 and 20.2 (cephcmd.RGWWriteRights); Ceph 18 runs no radosgw-admin at all. They are spelled here a second time, apart from
// cephcmd, so that a change of a constant there is a change of this test too.
var theStartRights = map[cephcmd.Release]string{
	cephcmd.Tentacle: `allow rw pool=%s.rgw.log namespace="" object_prefix data_loggenerations_metadata`,
}

// withoutTheStartRights takes the start right of release r out of the capabilities of the S3 user, exactly as
// spelled; anything else with a write stays in and is found.
func withoutTheStartRights(caps, zone string, r cephcmd.Release) string {
	if f, ok := theStartRights[r]; ok {
		return strings.Replace(caps, fmt.Sprintf(f, zone), "", 1)
	}
	return caps
}

// The exception is each start right exactly, for its release only: another prefix, no prefix, another pool, a wider
// right, the right of another release or a second copy is a write that the check of the capabilities finds, and the
// RBD user never has one.
func TestOnlyTheStartRightsAreWrites(t *testing.T) {
	for r, f := range theStartRights {
		if got := cephcmd.RGWWriteRights("default", r); len(got) != 1 || got[0] != fmt.Sprintf(f, "default") {
			t.Fatalf("%s: the start rights of radosgw-admin changed: %q", r, got)
		}
	}
	if got := cephcmd.RGWWriteRights("default", cephcmd.Squid); len(got) != 0 {
		t.Fatalf("squid needs no write right: %q", got)
	}
	writes := func(caps string, r cephcmd.Release) bool {
		caps = withoutTheStartRights(caps, "default", r)
		return writeRight.MatchString(caps) || wideProfile(caps)
	}
	for _, r := range []cephcmd.Release{cephcmd.Reef, cephcmd.Squid, cephcmd.Tentacle} {
		_, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRGW, []string{"default"}, true, r)
		if writes(osd, r) {
			t.Fatalf("%s: the S3 user writes more than its start right: %s", r, osd)
		}
		wider := map[string]string{
			"another prefix":            "allow rw pool=default.rgw.log object_prefix data_log",
			"no prefix":                 "allow rw pool=default.rgw.log",
			"control, no prefix":        "allow rw pool=default.rgw.control",
			"control notify":            "allow rw pool=default.rgw.control object_prefix notify",
			"another pool":              "allow rw pool=default.rgw.meta object_prefix data_loggenerations_metadata",
			"a wider right":             "allow rwx pool=default.rgw.log object_prefix data_loggenerations_metadata",
			"every namespace":           "allow rw pool=default.rgw.log object_prefix data_loggenerations_metadata",
			"another namespace":         `allow rw pool=default.rgw.log namespace=other object_prefix data_loggenerations_metadata`,
			"class-write":               "allow r class-write pool=default.rgw.log",
			"exec":                      "allow x pool=default.rgw.log",
			"read and exec":             "allow rx pool=default.rgw.meta",
			"profile rbd":               "profile rbd pool=default.rgw.log",
			"profile rbd-read-only-ish": "profile rbd-read-onlyx",
			"another zone":              fmt.Sprintf(theStartRights[cephcmd.Tentacle], "other"),
		}
		for other, f := range theStartRights {
			if other != r {
				wider["the right of "+other.String()] = fmt.Sprintf(f, "default")
			} else {
				wider["twice"] = fmt.Sprintf(f, "default")
			}
		}
		for name, w := range wider {
			if !writes(osd+", "+w, r) {
				t.Errorf("%s: %s passes the check: %s", r, name, w)
			}
		}
		for _, users := range []bool{false, true} {
			if _, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRBD, []string{"default"}, users, r); strings.Contains(osd, "rgw") || writes(osd, cephcmd.Squid) {
				t.Errorf("the RBD user writes: %s", osd)
			}
		}
	}
}

// The RBD user's rights are the read-only profile only: profile rbd (which writes) or any other profile is found.
func TestTheRBDProfileIsReadOnly(t *testing.T) {
	for _, users := range []bool{false, true} {
		_, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRBD, []string{"vms"}, users, cephcmd.Squid)
		if wideProfile(osd) {
			t.Fatalf("%s", osd)
		}
	}
	for _, bad := range []string{"profile rbd pool=vms", "profile rbd-read-only pool=vms, profile rbd", "profile osd", "profile rbd-read-only pool=a, profile rbd pool=b"} {
		if !wideProfile(bad) {
			t.Errorf("%q passes", bad)
		}
	}
}

// toolReads are the only commands of rbd and radosgw-admin, spelled here a second time, apart from cephcmd: as the
// table of ceph, the table of the storage tools is closed. A new entry is a change of this list too, for a reviewer to
// see.
var toolReads = map[string]bool{
	"rbd namespace ls":                 true,
	"rbd ls":                           true,
	"rbd info":                         true,
	"rbd snap ls --all":                true,
	"rbd children --all":               true,
	"rbd status":                       true,
	"rbd trash ls --all --long":        true,
	"rbd du":                           true,
	"rbd mirror pool status":           true,
	"radosgw-admin realm list":         true,
	"radosgw-admin zonegroup list":     true,
	"radosgw-admin zone list":          true,
	"radosgw-admin bucket list":        true,
	"radosgw-admin bucket stats":       true,
	"radosgw-admin bucket limit check": true,
	"radosgw-admin reshard list":       true,
	"radosgw-admin user list":          true,
	"radosgw-admin user stats":         true,
	"radosgw-admin metadata get":       true,
	"radosgw-admin policy":             true,
	"radosgw-admin --version":          true,
}

// toolWrite finds a word of rbd or radosgw-admin that writes, and toolKey one that prints or makes a key: neither is
// in any entry, whatever the list above says.
var (
	toolWrite = regexp.MustCompile(`^(create|rm|remove|delete|purge|resize|rollback|protect|unprotect|flatten|import|import-diff|export|export-diff|mv|rename|restore|map|unmap|device|enable|disable|add|modify|set|put|link|unlink|chown|commit|update|process|suspend|sync|trim|fix|check-fix|lock|feature|config|migration|deep-copy|copy|cp|clone|bench|reshard)$`)
	toolKey   = regexp.MustCompile(`^(key|keys|caps|secret|access-key|secret-key|gen-secret|gen-access-key|info|auth)$`)
)

// The tool table is closed: only the listed reads, no word of a write, and no command of radosgw-admin that prints a
// key (user info, key ...). `rbd info` is the one info: rbd keeps no key.
func TestTheToolTableIsClosed(t *testing.T) {
	seen := map[string]bool{}
	for _, s := range cephcmd.ToolTable() {
		words := append(append([]string{string(s.Program)}, s.Prefix...), s.Args...)
		line := strings.Join(words, " ")
		seen[line] = true
		if !toolReads[line] {
			t.Errorf("%q is not a listed read of the storage tools", line)
		}
		for i, w := range words[1:] {
			if toolWrite.MatchString(w) && line != "radosgw-admin reshard list" {
				t.Errorf("%q holds the write word %q", line, w)
			}
			if toolKey.MatchString(w) && (s.Program != cephcmd.ProgramRBD || w != "info" || i != 0) {
				t.Errorf("%q holds the key word %q", line, w)
			}
		}
		for _, o := range s.Options {
			if o.Flag != "" && !slices.Contains([]string{"--pool", "--namespace", "--image", "--bucket", "--tenant", "--uid"}, o.Flag) {
				t.Errorf("%q takes the option %q", line, o.Flag)
			}
		}
	}
	for line := range toolReads {
		if !seen[line] {
			t.Errorf("%q is listed but not in the table", line)
		}
	}
	// Every word of the fixed head, for every release: the program, then only the listed options of the head with
	// their fixed values (the time bounds a number), each once, then the words and fixed arguments of the entry.
	for _, s := range cephcmd.ToolTable() {
		for _, r := range []cephcmd.Release{0, cephcmd.Reef, cephcmd.Squid, cephcmd.Tentacle, cephcmd.Tentacle + 1} {
			head := s.HeadFor(r)
			words := append(append([]string{}, s.Prefix...), s.Args...)
			if len(head) < 1+len(words) || head[0] != string(s.Program) || !slices.Equal(head[len(head)-len(words):], words) {
				t.Errorf("%s, release %d: the head %q is not the program, options and the entry's words", s.Name, r, head)
				continue
			}
			opts := head[1 : len(head)-len(words)]
			seenOpt := map[string]bool{}
			for i := 0; i < len(opts); i += 2 {
				want, ok := headOptions[opts[i]]
				switch {
				case !ok || i+1 >= len(opts) || seenOpt[opts[i]]:
					t.Errorf("%s, release %d: the head holds %q: %q", s.Name, r, opts[i], head)
				case want == "" && !headSeconds.MatchString(opts[i+1]), want != "" && opts[i+1] != want:
					t.Errorf("%s, release %d: %s %q", s.Name, r, opts[i], opts[i+1])
				}
				seenOpt[opts[i]] = true
			}
		}
	}
}

// headOptions are the only options of the fixed head of a tool vector, with their value ("" for a number of seconds).
var headOptions = map[string]string{
	"--client_mount_timeout": "",
	"--rados_mon_op_timeout": "",
	"--rados_osd_op_timeout": "",
	"--rgw_cache_enabled":    "false",
	"--rgw_restore_max_objs": "0",
}

var headSeconds = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)
