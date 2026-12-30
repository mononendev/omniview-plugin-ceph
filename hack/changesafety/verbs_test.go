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
	for _, p := range cephcmd.Programs {
		place := "<pool>"
		if p == cephcmd.ProgramRGW {
			place = "<zone>"
		}
		mon, osd := cephcmd.ToolCapabilities(p, []string{place}, false)
		fmt.Fprintf(&b, "caps %s mon: %s\ncaps %s osd: %s\n", p, mon, p, osd)
	}
	_, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRGW, []string{"<zone>"}, true)
	fmt.Fprintf(&b, "caps %s osd with users (reads S3 keys): %s\n", cephcmd.ProgramRGW, osd)
	for _, r := range []cephcmd.Release{cephcmd.Reef, cephcmd.Squid, cephcmd.Tentacle} {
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
			tm, to := cephcmd.ToolCapabilities(p, []string{"rbd"}, users)
			if p == cephcmd.ProgramRGW {
				to = withoutTheWatch(to, "rbd")
			}
			caps = append(caps, tm, to)
		}
	}
	for _, caps := range caps {
		for _, bad := range []string{"allow *", "allow rw", "allow w", "auth", "config-key", "osd purge", "osd destroy", "osd crush rm", "osd lost", `"osd set" with key="pause"`, "injectargs"} {
			if strings.Contains(caps, bad) {
				t.Errorf("capabilities hold %q: %s", bad, caps)
			}
		}
	}
	if slices.ContainsFunc(cephcmd.ChangeFlags, func(f cephcmd.Flag) bool { return denied.MatchString(string(f)) }) {
		t.Errorf("a denied flag: %v", cephcmd.ChangeFlags)
	}
}

// theWatch is the one write-mode right of all capabilities: the watch that every start of radosgw-admin sets on the
// data log's generation record of the zone, measured on 20.2 (cephcmd.ToolCapabilities). It is spelled here a second
// time, apart from cephcmd, so that a change of the constant there is a change of this test too.
const theWatch = "allow rw pool=%s.rgw.log object_prefix data_loggenerations_metadata"

// withoutTheWatch takes the watch out of the capabilities of the S3 user, exactly as spelled; anything else with a
// write stays in and is found.
func withoutTheWatch(caps, zone string) string {
	return strings.Replace(caps, fmt.Sprintf(theWatch, zone), "", 1)
}

// The exception is the watch exactly: another prefix, no prefix, another pool or a wider right is a write that the
// check of the capabilities finds, and the RBD user never has it.
func TestOnlyTheDataLogWatchIsAWrite(t *testing.T) {
	if got := cephcmd.RGWDataLogWatch("default"); got != fmt.Sprintf(theWatch, "default") {
		t.Fatalf("the watch of radosgw-admin changed: %q", got)
	}
	writes := func(caps string) bool {
		caps = withoutTheWatch(caps, "default")
		return strings.Contains(caps, "allow rw") || strings.Contains(caps, "allow w") || strings.Contains(caps, "allow *") || strings.Contains(caps, " x")
	}
	_, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRGW, []string{"default"}, true)
	if writes(osd) {
		t.Fatalf("the S3 user writes more than the watch: %s", osd)
	}
	for name, wider := range map[string]string{
		"another prefix": "allow rw pool=default.rgw.log object_prefix data_log",
		"no prefix":      "allow rw pool=default.rgw.log",
		"another pool":   "allow rw pool=default.rgw.meta object_prefix data_loggenerations_metadata",
		"a wider right":  "allow rwx pool=default.rgw.log object_prefix data_loggenerations_metadata",
		"twice":          fmt.Sprintf(theWatch, "default") + ", " + fmt.Sprintf(theWatch, "default"),
		"another zone":   fmt.Sprintf(theWatch, "other"),
	} {
		if !writes(osd + ", " + wider) {
			t.Errorf("%s passes the check: %s", name, wider)
		}
	}
	for _, users := range []bool{false, true} {
		if _, osd := cephcmd.ToolCapabilities(cephcmd.ProgramRBD, []string{"default"}, users); strings.Contains(osd, "data_loggenerations") || writes(osd) {
			t.Errorf("the RBD user writes: %s", osd)
		}
	}
}
