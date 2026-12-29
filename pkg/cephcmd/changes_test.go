package cephcmd

import (
	"slices"
	"strings"
	"testing"
)

// changeAllowlist is the complete, reviewed set of the commands that change the cluster. Adding one requires adding it
// here, and to the review of what it can do.
var changeAllowlist = []string{
	"osd set",
	"osd unset",
	"osd out",
	"osd in",
	"osd rm-pg-upmap",
	"osd rm-pg-upmap-items",
	"osd rm-pg-upmap-primary",
}

// readCapsMon and readCapsMgr are the capabilities of the read-only user as they were before changes existed: the
// change table must not widen them by one word.
const (
	readCapsMon = `allow command "status", allow command "health", allow command "osd dump", allow command "osd crush dump", allow command "osd tree", allow command "osd pool ls", allow command "osd erasure-code-profile ls", allow command "osd erasure-code-profile get", allow command "config dump", allow command "osd metadata", allow command "mon dump", allow command "mgr dump", allow command "fs dump", allow command "versions", allow command "log last", allow service mon r`
	readCapsMgr = `allow command "osd df", allow command "pg dump", allow command "pg ls", allow command "df", allow command "osd pool stats", allow command "osd pool autoscale-status", allow command "balancer status", allow command "progress json", allow command "device ls", allow command "crash ls"`
)

func TestReadTableStaysReadOnly(t *testing.T) {
	mon, mgr := Capabilities()
	if mon != readCapsMon || mgr != readCapsMgr {
		t.Fatalf("the read-only capabilities changed:\nmon %s\nmgr %s", mon, mgr)
	}
	for _, s := range Table() {
		if s.Change {
			t.Errorf("%s: a change in the read table", s.Name)
		}
		if _, ok := LookupChange(s.Name); ok {
			t.Errorf("%s: in both tables", s.Name)
		}
	}
	for _, s := range ChangeTable() {
		if _, ok := Lookup(s.Name); ok {
			t.Errorf("%s: a change is found in the read table", s.Name)
		}
	}
}

func TestChangeTableMatchesAllowlist(t *testing.T) {
	var got []string
	for _, s := range ChangeTable() {
		got = append(got, string(s.Name))
		if !s.Change || s.Service != ServiceMon || s.MaxBytes <= 0 || s.Timeout <= 0 || s.MinRelease < OldestSupported {
			t.Errorf("%s: %+v", s.Name, s)
		}
		if strings.Join(s.Prefix, " ") != string(s.Name) || len(s.Args) != 0 {
			t.Errorf("%s: prefix %v args %v", s.Name, s.Prefix, s.Args)
		}
	}
	slices.Sort(got)
	want := slices.Clone(changeAllowlist)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("change table differs from its allowlist:\n got %v\nwant %v", got, want)
	}
}

// Flags that stop client I/O or hide failures are never set or cleared by the plugin.
func TestOnlyTheSixFlags(t *testing.T) {
	want := []Flag{"noout", "norebalance", "nobackfill", "norecover", "noscrub", "nodeep-scrub"}
	if !slices.Equal(ChangeFlags, want) {
		t.Fatalf("flags %v", ChangeFlags)
	}
	for _, bad := range []Flag{"pause", "pauserd", "pausewr", "nodown", "noup", "noin", "full", "sortbitwise", "", "noout ", "noout;rm"} {
		if _, err := OSDSet(bad); err == nil {
			t.Errorf("OSDSet(%q) accepted", bad)
		}
		if _, err := OSDUnset(bad); err == nil {
			t.Errorf("OSDUnset(%q) accepted", bad)
		}
	}
	mon := ChangeCapabilities()
	for _, f := range want {
		if !strings.Contains(mon, `allow command "osd set" with key="`+string(f)+`"`) || !strings.Contains(mon, `allow command "osd unset" with key="`+string(f)+`"`) {
			t.Errorf("caps miss %s: %s", f, mon)
		}
	}
	for _, bad := range []string{"pause", "nodown", "noup", "noin", `"osd set",`, `"osd set"]`, "allow r", "allow *", "auth", "config-key", "log last", "purge", "destroy"} {
		if strings.Contains(mon, bad) && !strings.Contains(bad, "osd set") {
			t.Errorf("caps contain %q: %s", bad, mon)
		}
	}
	if strings.Contains(mon, `allow command "osd set",`) || strings.HasSuffix(mon, `allow command "osd set"`) {
		t.Errorf("osd set without a key: %s", mon)
	}
}

func TestChangeArgv(t *testing.T) {
	set, _ := OSDSet(FlagNoOut)
	out, _ := OSDOut([]int32{3, 1})
	in, _ := OSDIn([]int32{7})
	rm, _ := RmPGUpmapItems(2, 0x1f)
	rp, _ := RmPGUpmapPrimary(2, 0)
	ru, _ := RmPGUpmap(10, 255)
	for _, tc := range []struct {
		c    AnyCommand
		want string
	}{
		{set, "--connect-timeout 15 osd set noout --format json"},
		{out, "--connect-timeout 15 osd out 1 3 --format json"},
		{in, "--connect-timeout 15 osd in 7 --format json"},
		{rm, "--connect-timeout 15 osd rm-pg-upmap-items 2.1f --format json"},
		{rp, "--connect-timeout 15 osd rm-pg-upmap-primary 2.0 --format json"},
		{ru, "--connect-timeout 15 osd rm-pg-upmap 10.ff --format json"},
	} {
		c, want := tc.c, tc.want
		if got := strings.Join(c.Argv(), " "); got != want {
			t.Errorf("argv %q, want %q", got, want)
		}
		if !c.Spec().Change {
			t.Errorf("%s: not marked as a change", c.Name())
		}
		for _, a := range c.Argv() {
			if strings.Contains(a, "yes-i-really") || strings.Contains(a, "force") {
				t.Errorf("%s: %q", c.Name(), a)
			}
		}
	}
}

func TestChangeConstructorsRefuseBadParameters(t *testing.T) {
	many := make([]int32, MaxChangeOSDs+1)
	for i := range many {
		many[i] = int32(i)
	}
	for _, ids := range [][]int32{nil, {}, {-1}, {1, 1}, many} {
		if _, err := OSDOut(ids); err == nil {
			t.Errorf("OSDOut(%v) accepted", ids)
		}
		if _, err := OSDIn(ids); err == nil {
			t.Errorf("OSDIn(%v) accepted", ids)
		}
	}
	if _, err := RmPGUpmapItems(-1, 0); err == nil {
		t.Error("negative pool accepted")
	}
}
