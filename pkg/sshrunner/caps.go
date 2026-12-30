package sshrunner

import (
	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// keyringCommand creates a cephx user and writes its keyring under umask 077 in a subshell: under root's usual umask
// 022 the file would be 0644, and any local account of the node could use the key.
func keyringCommand(id, caps string) string {
	return "(umask 077; ceph auth get-or-create client." + id + " " + caps + " -o /etc/ceph/ceph.client." + id + ".keyring)"
}

// CreateUserCommand is the command, as text for a person to read and run on a node as root, that makes a read-only
// cephx user for the plugin with a keyring that only root can read. The plugin never runs it and never reads a keyring.
func CreateUserCommand(id string) string {
	mon, mgr := cephcmd.Capabilities()
	return keyringCommand(id, "mon '"+mon+"' mgr '"+mgr+"'")
}

// CreateToolUserCommand is the command, run on a node as root, that creates the read-only cephx user of rbd or
// radosgw-admin with the capabilities of cephcmd.ToolCapabilities for the pools (rbd; none: all pools) or the zone
// (radosgw-admin) on Ceph release r, and writes its keyring readable by root only. users adds the user records of the gateway, whose
// holder can read every S3 key: see the README.
func CreateToolUserCommand(p cephcmd.Program, id string, pools []string, users bool, r cephcmd.Release) string {
	mon, osd := cephcmd.ToolCapabilities(p, pools, users, r)
	return keyringCommand(id, "mon '"+mon+"' osd '"+osd+"'")
}

// ChangeUserWarning is what the key of the change user permits: more than the plugin sends, because a capability
// cannot limit the arguments of `osd out` and `osd in`, nor which upmap entries are removed.
const ChangeUserWarning = "The key of the change user can stop all I/O of the cluster: `ceph osd out any` marks every OSD out at once, " +
	"and it may remove every upmap entry and set or clear the six flags. A capability cannot limit that. " +
	"Keep its keyring only on nodes where only root can read it, and do not copy it elsewhere."

// CreateChangeUserCommand is the command, run on a node as root, that creates the cephx user of the changes with the
// change table's capabilities and writes its keyring, readable by root only, where ceph finds it. ChangeUserWarning
// says what the key permits.
func CreateChangeUserCommand(id string) string {
	return keyringCommand(id, "mon '"+cephcmd.ChangeCapabilities()+"'")
}
