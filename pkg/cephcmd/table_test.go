package cephcmd

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// allowlist is the complete, reviewed set of command prefixes. Adding a
// command to the table requires adding it here; every entry must only read.
var allowlist = []string{
	"status",
	"health detail",
	"osd dump",
	"osd crush dump",
	"osd tree",
	"osd df tree",
	"pg dump pgs_brief",
	"pg dump summary",
	"pg ls degraded undersized remapped peered recovering recovery_wait recovery_toofull forced_recovery backfilling backfill_wait backfill_toofull forced_backfill recovery_unfound backfill_unfound",
	"osd pool ls detail",
	"df detail",
	"osd pool stats",
	"osd erasure-code-profile ls",
	"osd erasure-code-profile get",
	"osd pool autoscale-status",
	"balancer status",
	"progress json",
	"config dump",
	"osd metadata",
	"mon dump",
	"mgr dump",
	"fs dump",
	"versions",
	"device ls",
	"crash ls",
	"log last",
}

// forbidden words never appear in a prefix: state-changing verbs, secret
// readers, and commands that Ceph marks as reads although they change
// state (balancer execute and optimize).
var forbidden = []string{"execute", "optimize", "config-key", "auth", "tell", "daemon", "set", "unset", "rm", "create",
	"delete", "purge", "destroy", "out", "in", "reweight", "mark", "repair", "scrub", "deep-scrub", "add", "move", "link",
	"unlink", "rename", "enable", "disable", "mute", "unmute", "archive", "prune", "on", "off", "mode", "eval", "reset",
	"injectargs", "getcrushmap", "setcrushmap", "lost", "down", "up", "new", "import", "export", "key", "keyring", "get-key"}

func TestTableMatchesAllowlist(t *testing.T) {
	var got []string
	seen := map[Name]bool{}
	for _, s := range Table() {
		if seen[s.Name] {
			t.Errorf("duplicate entry %q", s.Name)
		}
		seen[s.Name] = true
		words := append(slices.Clone(s.Prefix), s.Args...)
		got = append(got, string(s.Name))
		if string(s.Name) != strings.Join(words, " ") {
			t.Errorf("name %q differs from prefix and arguments %q", s.Name, words)
		}
		for _, w := range words {
			if slices.Contains(forbidden, w) {
				t.Errorf("%q contains forbidden word %q", s.Name, w)
			}
		}
		if s.MaxBytes <= 0 || s.Timeout <= 0 || s.MinRelease < OldestSupported {
			t.Errorf("%q: limits not set: %+v", s.Name, s)
		}
		if s.Service != ServiceMon && s.Service != ServiceMgr {
			t.Errorf("%q: unknown service %q", s.Name, s.Service)
		}
	}
	slices.Sort(got)
	want := slices.Clone(allowlist)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("table differs from the allowlist:\n got %v\nwant %v", got, want)
	}
}

func TestTableIsACopy(t *testing.T) {
	a := Table()
	a[0].Prefix[0] = "changed"
	if Table()[0].Prefix[0] == "changed" {
		t.Fatal("Table exposes the internal table")
	}
}

// allCommands builds one command of every entry.
func allCommands(t *testing.T) []AnyCommand {
	t.Helper()
	ecg, err := ECProfileGet("default")
	if err != nil {
		t.Fatal(err)
	}
	return []AnyCommand{Status(), HealthDetail(), OSDDump(), OSDCrushDump(), OSDTree(0), OSDTree(41), OSDDFTree(),
		PGDumpBrief(), PGDumpSummary(), PGLsNotClean(), PoolLsDetail(), DFDetail(), PoolStats(), ECProfileLs(), ecg, AutoscaleStatus(),
		BalancerStatus(), Progress(), ConfigDump(), OSDMetadata(), MonDump(), MgrDump(), FSDump(), Versions(),
		DeviceLs(), CrashLs(), LogLast(LogShort), LogLast(LogLong)}
}

func TestArgvShape(t *testing.T) {
	covered := map[Name]bool{}
	for _, c := range allCommands(t) {
		covered[c.Name()] = true
		argv := c.Argv().Words()
		s := c.Spec()
		fixed := append(append(s.ConnectArgs(), s.Prefix...), s.Args...)
		if !slices.Equal(argv[:len(fixed)], fixed) {
			t.Errorf("%s: argv %v does not start with the prefix", c.Name(), argv)
		}
		if n := len(argv); n < 2 || argv[n-2] != "--format" || argv[n-1] != "json" {
			t.Errorf("%s: argv %v does not end with --format json", c.Name(), argv)
		}
		for i, a := range argv[len(fixed) : len(argv)-2] {
			if a == "" || strings.ContainsAny(a, " \t\n\"'`$;|&<>()\\") {
				t.Errorf("%s: parameter %d %q is not a plain token", c.Name(), i, a)
			}
			if strings.HasPrefix(a, "-") && a != "--max" {
				t.Errorf("%s: parameter %q looks like an option", c.Name(), a)
			}
		}
	}
	for _, s := range Table() {
		if !covered[s.Name] {
			t.Errorf("no constructor exercised for %q", s.Name)
		}
	}
}

func TestConstructorsRejectBadParameters(t *testing.T) {
	for _, name := range []string{"", "-x", "a b", "a;b", "--format", "x\n", strings.Repeat("a", 200), "../etc", "$(id)"} {
		if _, err := ECProfileGet(name); err == nil {
			t.Errorf("ECProfileGet(%q) accepted", name)
		}
	}
}

// TestCapabilityPrefixes: cephx `allow command` matches the command prefix
// only; arguments such as "detail" or "pgs_brief" are not part of it. Each
// entry names its real prefix and the daemon that serves it.
func TestCapabilityPrefixes(t *testing.T) {
	want := map[Name]struct {
		prefix  string
		service Service
	}{
		CmdStatus: {"status", ServiceMon}, CmdHealthDetail: {"health", ServiceMon}, CmdOSDDump: {"osd dump", ServiceMon},
		CmdOSDCrushDump: {"osd crush dump", ServiceMon}, CmdOSDTree: {"osd tree", ServiceMon}, CmdOSDDFTree: {"osd df", ServiceMgr},
		CmdPGDumpBrief: {"pg dump", ServiceMgr}, CmdPGDumpSummary: {"pg dump", ServiceMgr}, CmdPGLsNotClean: {"pg ls", ServiceMgr}, CmdPoolLsDetail: {"osd pool ls", ServiceMon},
		CmdDFDetail: {"df", ServiceMgr}, CmdPoolStats: {"osd pool stats", ServiceMgr},
		CmdECProfileLs: {"osd erasure-code-profile ls", ServiceMon}, CmdECProfileGet: {"osd erasure-code-profile get", ServiceMon},
		CmdAutoscaleStatus: {"osd pool autoscale-status", ServiceMgr}, CmdBalancerStatus: {"balancer status", ServiceMgr},
		CmdProgress: {"progress json", ServiceMgr}, CmdConfigDump: {"config dump", ServiceMon}, CmdOSDMetadata: {"osd metadata", ServiceMon},
		CmdMonDump: {"mon dump", ServiceMon}, CmdMgrDump: {"mgr dump", ServiceMon}, CmdFSDump: {"fs dump", ServiceMon},
		CmdVersions: {"versions", ServiceMon},
		CmdDeviceLs: {"device ls", ServiceMgr}, CmdCrashLs: {"crash ls", ServiceMgr}, CmdLogLast: {"log last", ServiceMon},
	}
	for _, s := range Table() {
		w, ok := want[s.Name]
		if !ok {
			t.Errorf("%s: no expectation", s.Name)
			continue
		}
		if s.CapabilityPrefix() != w.prefix || s.Service != w.service {
			t.Errorf("%s: prefix %q service %s, want %q %s", s.Name, s.CapabilityPrefix(), s.Service, w.prefix, w.service)
		}
	}
	if got := strings.Join(DFDetail().Argv().Words(), " "); got != "--connect-timeout 15 df detail --format json" {
		t.Errorf("df detail argv %q", got)
	}
	mon, mgr := Capabilities()
	// A user with only commands cannot subscribe to the monitors' maps, and every manager command then hangs (seen on
	// Tentacle): `allow service mon r` is part of the mon caps. It is not `allow r`.
	if !strings.Contains(mon, `allow command "health"`) || strings.Contains(mon, `"health detail"`) || strings.Contains(mon, `"pg dump"`) ||
		!strings.HasSuffix(mon, `, allow service mon r`) || strings.Contains(mon, "allow r") {
		t.Errorf("mon caps %s", mon)
	}
	if !strings.Contains(mgr, `allow command "pg dump"`) || !strings.Contains(mgr, `allow command "pg ls"`) || !strings.Contains(mgr, `allow command "osd df"`) || strings.Contains(mgr, `"status"`) {
		t.Errorf("mgr caps %s", mgr)
	}
}

// TestArgvBoundsTheMonitorWait: ceph waits 300 s for the monitors by
// default, longer than the time limit of any command. Every command gives
// --connect-timeout below its own limit, so that a cluster without quorum
// answers with Ceph's own words before the limit ends the command.
func TestArgvBoundsTheMonitorWait(t *testing.T) {
	for _, c := range allCommands(t) {
		argv := c.Argv().Words()
		spec, _ := Lookup(c.Name())
		if len(argv) < 2 || argv[0] != "--connect-timeout" {
			t.Errorf("%s: argv %q", c.Name(), argv)
			continue
		}
		secs, err := strconv.Atoi(argv[1])
		if err != nil || secs < 1 || time.Duration(secs)*time.Second >= spec.Timeout-4*time.Second {
			t.Errorf("%s: connect timeout %q for a limit of %s", c.Name(), argv[1], spec.Timeout)
		}
	}
}
