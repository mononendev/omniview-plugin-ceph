package sshrunner

import (
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// CreateUserCommand is the command, as text for a person to read and run on a node, that makes a read-only cephx user
// for the plugin with a keyring that members of the group can read. The plugin never runs it and never reads a keyring.
func CreateUserCommand(id string) string {
	mon, mgr := cephcmd.Capabilities()
	file := "/etc/ceph/ceph.client." + id + ".keyring"
	return "ceph auth get-or-create client." + id + " mon '" + mon + "' mgr '" + mgr + "' -o " + file
}
