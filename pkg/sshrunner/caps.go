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

// CreateChangeUserCommand is the command, run on a node as an administrator, that creates the cephx user of the
// changes with exactly the change table's capabilities and writes its keyring where ceph finds it.
func CreateChangeUserCommand(id string) string {
	file := "/etc/ceph/ceph.client." + id + ".keyring"
	return "ceph auth get-or-create client." + id + " mon '" + cephcmd.ChangeCapabilities() + "' -o " + file
}
