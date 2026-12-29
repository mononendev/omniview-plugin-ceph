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
