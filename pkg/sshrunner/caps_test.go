package sshrunner

import (
	"strings"
	"testing"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// The capabilities that the error suggests are exactly the table: every command of it, and none that can change a
// cluster or reveal a secret.
func TestCapabilitiesAreTheTable(t *testing.T) {
	mon, mgr := cephcmd.Capabilities()
	all := mon + ", " + mgr
	for _, spec := range cephcmd.Table() {
		grant := `allow command "` + spec.CapabilityPrefix() + `"`
		want := mon
		if spec.Service == cephcmd.ServiceMgr {
			want = mgr
		}
		if !strings.Contains(want, grant) {
			t.Errorf("%s is missing from its service", spec.Name)
		}
	}
	grants := strings.Count(all, "allow command")
	if !strings.Contains(mon, "allow service mon r") || strings.Count(all, "allow service") != 1 {
		t.Error("the monitors need the read of their maps and nothing else of that kind")
	}
	// One grant per prefix: `pg dump pgs_brief` and `pg dump summary` share `pg dump`.
	prefixes := map[string]bool{}
	for _, spec := range cephcmd.Table() {
		prefixes[string(spec.Service)+" "+spec.CapabilityPrefix()] = true
	}
	if grants != len(prefixes) {
		t.Errorf("%d grants for %d command prefixes", grants, len(prefixes))
	}
	for _, forbidden := range []string{"balancer execute", "balancer optimize", "config-key", `"auth`, `"tell`, `"daemon`, "allow r", "allow *", "allow rw", " set", "delete", "purge"} {
		if strings.Contains(all, forbidden) {
			t.Errorf("the capabilities hold %q", forbidden)
		}
	}
	if !strings.HasPrefix(CreateUserCommand("omniview"), "(umask 077; ceph auth get-or-create client.omniview mon '") {
		t.Error(CreateUserCommand("omniview"))
	}
}
