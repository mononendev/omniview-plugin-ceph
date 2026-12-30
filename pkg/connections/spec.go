// Package connections reads the clusters the plugin may connect to, from two kinds of file, and turns each into a
// connection of the host.
//
// A file of the plugin itself lists direct clusters with a strict schema (see ClusterFile). The cluster file of the
// Proxmox VE plugin lists clusters that run Ceph on their nodes; only its id, name, the host of its url and an optional
// ssh section are read, and a cluster gets the id the Proxmox VE plugin gives it, so that the host shows one cluster.
//
// A connection holds no secret and no path of a key: its data names the file and the cluster in it, and the
// plugin reads the file again when the connection starts (Resolve).
package connections

import (
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github.com/omniviewdev/systems-broker/pkg/sshsection"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
)

// RunMode is how the ceph command runs on a host.
type RunMode string

const (
	// RunPlain runs the ceph command of the host.
	RunPlain RunMode = "plain"
	// RunCephadm runs it in `cephadm shell`.
	RunCephadm RunMode = "cephadm"
	// RunRook runs it in the toolbox deployment of a Rook cluster.
	RunRook RunMode = "rook"
)

// Rook says where the toolbox of a Rook cluster is, and how the Kubernetes API that reaches it is found.
type Rook struct {
	// Kubeconfig is the path of the kubeconfig as the file writes it: absolute, or under the home directory with `~/`.
	// It has no default: `~/.kube/config` is used only when the file names it.
	Kubeconfig string
	// Context is the context of the kubeconfig that reaches the cluster.
	Context   string
	Namespace string
	// Deployment is the toolbox deployment whose pods run ceph; Selector is a label selector of the pods instead.
	// Exactly one of the two is set.
	Deployment string
	Selector   string
	// Container is the container of the pod that runs ceph; empty is the pod's default container.
	Container string
}

// KubeconfigFile is the path of the kubeconfig with `~/` resolved.
func (r Rook) KubeconfigFile() (string, error) { return expandPath(r.Kubeconfig) }

// Toolbox names the pods that run ceph, for messages: the deployment, or the selector.
func (r Rook) Toolbox() string {
	if r.Selector != "" {
		return "the pods that match " + r.Selector
	}
	return "the deployment " + r.Deployment
}

// Run says how the ceph command runs on the hosts of a cluster.
type Run struct {
	Mode RunMode
	// User is the cephx user (`--id`). Empty runs as the default, client.admin.
	User string
	// ChangeUser is the cephx user of the changes of a connection with Spec.Changes; empty runs them as User.
	ChangeUser string
	// RBDUser and RGWUser are the cephx users of rbd and radosgw-admin, each with its own read-only capabilities
	// (cephcmd.ToolCapabilities). Empty turns the block images or the object gateway off: those programs never run as
	// User.
	RBDUser string
	RGWUser string
	// Cluster is the name of the cluster (`--cluster`) of a plain run. Empty is "ceph".
	Cluster string
	// Rook is set when, and only when, Mode is RunRook. The cephx user (User) is then the one ceph uses in the pod.
	Rook *Rook
}

// ToolUser is the cephx user of a program of the tool table, or "" when the file names none.
func (r Run) ToolUser(p cephcmd.Program) string {
	switch p {
	case cephcmd.ProgramRBD:
		return r.RBDUser
	case cephcmd.ProgramRGW:
		return r.RGWUser
	}
	return ""
}

// Spec is one cluster, fully resolved from its file.
type Spec struct {
	ID   string
	Name string
	// FSID is the fsid the file pins, normalized, or empty. A cluster that answers with another one is refused.
	FSID string
	// Sensitive is the opt-in to what can be sensitive: the values of the stored configuration. Only the plugin's own
	// file can give it.
	Sensitive bool
	// Changes is the opt-in to changes (`changes: true`): set and clear six flags, mark OSDs out and in, remove upmap
	// entries for OSDs that do not exist. Only the plugin's own file can give it; without it no change is offered or run.
	Changes bool
	// Hosts are the hosts to reach, in the order to try them. A Rook cluster has none.
	Hosts []string
	// HostsFrom says in words where Hosts came from, for the person who checks the address of a node.
	HostsFrom string
	// NoNode is why the file names no node to run ceph on, though the cluster has an ssh section; then Hosts is empty.
	NoNode string
	// File is the base name of the file the cluster was read from, for messages. Source is its kind: the default files
	// of both kinds have the same base name.
	File   string
	Source Source
	// SSH is the cluster's ssh section, decoded strictly by the shared package. Nil: the cluster has none, and the plugin
	// contacts nothing.
	SSH *sshsection.Section
	// SSHProblem is why the section was refused, with the line; then SSH is nil.
	SSHProblem string
	Run        Run
}

// NotConfiguredError says that a cluster has no usable ssh section, or no node to dial: nothing is contacted over SSH
// until it has.
type NotConfiguredError struct {
	File   string
	Reason string
	// Rook: the cluster is reached through the Kubernetes API and has no SSH at all.
	Rook bool
	// NoNode is why the file names no node, when that is the problem (Spec.NoNode).
	NoNode string
}

func (e *NotConfiguredError) Error() string {
	if e.NoNode != "" {
		return e.NoNode
	}
	if e.Rook {
		return "This cluster in " + e.File + " runs ceph in the toolbox of a Rook cluster through the Kubernetes API of its kubeconfig context. It has no SSH: the plugin opens no SSH connection for it and there is no host key to approve."
	}
	if e.Reason != "" {
		return "The ssh section of this cluster in " + e.File + " is not valid, so nothing is contacted: " + e.Reason + "."
	}
	return "This cluster has no ssh section in " + e.File + ", so the plugin opens no SSH connection and contacts nothing. " +
		"Add `ssh:` with at least `user:` to the cluster's entry (see the README for an example) and connect again."
}

// Reachable returns a *NotConfiguredError when the cluster has no valid ssh section, and for a Rook cluster, which has
// no SSH.
func (s Spec) Reachable() error {
	if s.Run.Mode == RunRook {
		return &NotConfiguredError{File: s.File, Rook: true}
	}
	if s.SSH == nil {
		return &NotConfiguredError{File: s.File, Reason: s.SSHProblem}
	}
	if s.NoNode != "" {
		return &NotConfiguredError{File: s.File, NoNode: s.NoNode}
	}
	return nil
}

const (
	maxHosts    = 8
	maxHostLen  = 253
	maxIDLen    = 63
	maxNameLen  = 128
	maxFieldLen = 128
)

func validateID(id string) error {
	if id == "" {
		return errors.New("id is required")
	}
	if len(id) > maxIDLen {
		return fmt.Errorf("id is longer than %d bytes", maxIDLen)
	}
	for i := range len(id) {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case (c == '-' || c == '.' || c == '_') && i > 0:
		default:
			return errors.New("id may hold lower-case letters, digits, '-', '.' and '_', and starts with a letter or digit")
		}
	}
	return nil
}

func validateName(name string) error {
	if len(name) > maxNameLen || hasControl(name) || name != strings.TrimSpace(name) {
		return fmt.Errorf("name must be one line of at most %d bytes without a space at either end", maxNameLen)
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029 {
			return true
		}
	}
	return false
}

// validHost accepts a DNS name or an IP address, and nothing that SSH or a shell could read as more.
func validHost(host string) bool {
	if host == "" || len(host) > maxHostLen {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return !strings.Contains(host, "%")
	}
	if host[0] == '-' || host[0] == '.' || host[len(host)-1] == '.' {
		return false
	}
	for i := range len(host) {
		c := host[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_':
		default:
			return false
		}
	}
	return true
}

func validateHosts(hosts []string) error {
	if len(hosts) == 0 {
		return errors.New("hosts must list at least one host to reach")
	}
	if len(hosts) > maxHosts {
		return fmt.Errorf("hosts lists more than %d hosts", maxHosts)
	}
	seen := map[string]struct{}{}
	for i, host := range hosts {
		if !validHost(host) {
			return fmt.Errorf("hosts[%d] is not a host name or an address", i)
		}
		key := strings.ToLower(host)
		if _, dup := seen[key]; dup {
			return fmt.Errorf("hosts[%d] repeats an earlier host", i)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// dnsLabel accepts a Kubernetes name of the RFC 1123 label form: a namespace or a container.
func dnsLabel(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// dnsSubdomain accepts a Kubernetes name of the RFC 1123 subdomain form: a deployment.
func dnsSubdomain(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if !dnsLabel(label) {
			return false
		}
	}
	return true
}

// validToken accepts the names the ceph command takes as one argument: a cephx user or a cluster name.
func validToken(s string) bool {
	if s == "" || len(s) > maxFieldLen || s[0] == '-' {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '.', c == '_':
		default:
			return false
		}
	}
	return true
}
