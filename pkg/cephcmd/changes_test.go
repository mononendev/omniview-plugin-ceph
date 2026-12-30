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
