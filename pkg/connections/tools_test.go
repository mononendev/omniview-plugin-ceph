package connections

import (
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// rbd and radosgw-admin run as the users the run section names, and are off without them.
func TestToolUsersOfTheRunSection(t *testing.T) {
	run, err := RunEntry{User: "ro", RBDUser: "ro-rbd", RGWUser: "ro-rgw"}.run()
	if err != nil {
		t.Fatal(err)
	}
	if run.ToolUser(cephcmd.ProgramRBD) != "ro-rbd" || run.ToolUser(cephcmd.ProgramRGW) != "ro-rgw" || run.ToolUser("ceph") != "" {
		t.Errorf("%+v", run)
	}
	if run, _ := (RunEntry{User: "ro"}).run(); run.ToolUser(cephcmd.ProgramRBD) != "" || run.ToolUser(cephcmd.ProgramRGW) != "" {
		t.Error("a program runs without its own user")
	}
	for _, e := range []RunEntry{{RBDUser: "-x"}, {RGWUser: "a b"}, {RBDUser: "a;b"}} {
		if _, err := e.run(); err == nil || !strings.Contains(err.Error(), "_user is not a cephx user name") {
			t.Errorf("%+v: %v", e, err)
		}
	}
}

// The S3 user alone holds the write-mode right of radosgw-admin's start: it is never admin, the read user, the change
// user or the RBD user, and the RBD user is never one of the first three either.
func TestToolUsersAreTheirOwn(t *testing.T) {
	for _, e := range []RunEntry{
		{User: "ro", RGWUser: "ro"}, {User: "ro", RGWUser: "admin"}, {User: "ro", RGWUser: "client.admin"},
		{User: "ro", ChangeUser: "rw", RGWUser: "rw"}, {User: "ro", RBDUser: "tools", RGWUser: "tools"},
		{User: "ro", RBDUser: "ro"}, {User: "ro", RBDUser: "Admin"},
	} {
		if _, err := e.run(); err == nil || !strings.Contains(err.Error(), "of its own") {
			t.Errorf("%+v: %v", e, err)
		}
	}
	if _, err := (RunEntry{User: "ro", RBDUser: "ro-rbd", RGWUser: "ro-rgw"}).run(); err != nil {
		t.Error(err)
	}
}
