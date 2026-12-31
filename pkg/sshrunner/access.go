// Package sshrunner runs the ceph commands of the plugin on a node of the cluster over SSH.
//
// Access keeps the one SSH connection of each node through the shared sshaccess manager, with host-key approval and the
// failures in the shared words. Runner is the cephcmd.Runner on top of it: one lease for the life of a connection, the
// nodes of the cluster in order with failover, the limits and the end of the remote command.
package sshrunner

import (
	"context"
	"log/slog"
	"sync"
	"time"

	logging "github.com/omniviewdev/plugin-sdk/log"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
	"github.com/omniviewdev/systems-broker/pkg/sshroute"

	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// Access is the SSH of one cluster: the manager, and the nodes that may run ceph, in the order they are tried.
type Access struct {
	*sshaccess.Manager
	Spec  connections.Spec
	Nodes []connections.Node
	// Uploads says whether the broker is being uploaded to a host of the cluster, and so whether the link is busy with it.
	Uploads UploadWatch
}

// UploadWatch tells whether bytes of an upload arrive at the hosts of the cluster, and at which. Bytes that arrive at the
// very node of a late question prove that node, whatever session they come by: the question is late because the upload
// fills the link, and no loss. Bytes that arrive at another host fill the same link of this computer, but prove nothing
// of this node: its keepalive gets more time before it is called lost. The program sets the source; without it nothing is
// moving.
type UploadWatch struct {
	mu     sync.Mutex
	source func() map[string]int64
	marks  map[string]uploadMark
}

type uploadMark struct {
	sent int64
	at   time.Time
	// proved: the bytes changed between two looks. A first look proves nothing.
	proved bool
}

// movedWithin is how recently the bytes of an upload must have changed, or been seen first, to count. It does not extend
// a stopped upload: after its last byte the normal rule holds.
const movedWithin = 5 * time.Second

// SetSource sets how the watch reads the bytes that arrived, for each host whose broker is being uploaded.
func (w *UploadWatch) SetSource(source func() map[string]int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.source, w.marks = source, nil
}

// Moving says whether bytes of an upload arrived at node between two looks of the watch (same), and whether an upload to
// any host runs that has not stopped (any): a host seen for the first time counts as running, not as proved.
func (w *UploadWatch) Moving(node string) (same, any bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.source == nil {
		return false, false
	}
	now := time.Now()
	current := w.source()
	next := make(map[string]uploadMark, len(current))
	for host, sent := range current {
		m, seen := w.marks[host]
		switch {
		case !seen:
			m = uploadMark{sent: sent, at: now}
		case sent != m.sent:
			m = uploadMark{sent: sent, at: now, proved: true}
		}
		next[host] = m
		if now.Sub(m.at) >= movedWithin {
			continue
		}
		any = true
		same = same || host == node && m.proved
	}
	w.marks = next
	return same, any
}

// Texts are the plugin's words in the manager's messages.
func Texts(spec connections.Spec) sshaccess.Texts {
	return sshaccess.Texts{
		ConfigFile: spec.File,
		Compare:    "the node's own console or a local login on it",
		Approve:    "Approve it on the Clusters page of the Ceph plugin: Check host key.",
	}
}

// NewAccess builds the access of a cluster whose spec has an ssh section. It connects to nothing until a lease is
// acquired. The manager's records go to the plugin's log under ceph.ssh.
func NewAccess(spec connections.Spec) (*Access, error) {
	if err := spec.Reachable(); err != nil {
		return nil, err
	}
	log := logging.Default().Named("ceph.ssh").With(logging.String("cluster_id", spec.ID))
	nodes := spec.Nodes()
	m, err := sshaccess.NewManager(&sshaccess.Config{
		Section: spec.SSH, Resolver: resolver{spec: spec, nodes: nodes}, Texts: Texts(spec), Log: slog.New(&logHandler{log: log}),
	})
	if err != nil {
		return nil, err
	}
	return &Access{Manager: m, Spec: spec, Nodes: nodes}, nil
}

// NodeNames are the names of the nodes, in the order they are tried.
func (a *Access) NodeNames() []string {
	names := make([]string, len(a.Nodes))
	for i, n := range a.Nodes {
		names[i] = n.Name
	}
	return names
}

// resolver gives the address of each node from the hosts of the cluster. The list is complete: a name that is no node
// of the cluster is refused, never dialled.
//
// A host of the list is dialled with sshroute.RefuseThisComputer: every address that this computer is about to dial for
// it, after the name is resolved, must not be this computer, so that its own SSH server never answers as a node. A
// refused address gets no connection; a host whose every address is refused fails with sshaccess.ClassAddressRefused,
// in words that name the host and the address. Trust stays with the name in known_hosts. A node that only ssh.nodes
// names, without an address, is dialled by its name and checked the same way. A node behind a jump host is dialled by
// the jump host, and an address that the person wrote under ssh.nodes is the person's own: neither is checked.
type resolver struct {
	spec  connections.Spec
	nodes []connections.Node
}

func (r resolver) Directory(ctx context.Context) (sshaccess.Directory, error) {
	if err := ctx.Err(); err != nil {
		return sshaccess.Directory{}, err
	}
	from := r.spec.HostsFrom
	if from == "" {
		from = "the hosts list of the cluster in " + r.spec.File
	}
	dir := sshaccess.Directory{
		Nodes:    make(map[string]sshaccess.Address, len(r.nodes)),
		Complete: true,
		Unlisted: "This node is not one of the hosts of the cluster in " + r.spec.File + ", so the plugin does not connect to it.",
	}
	for _, n := range r.nodes {
		if n.Host == "" {
			// Without an address under ssh.nodes, the node's name is dialled, and checked as a host of the list is.
			dir.Nodes[n.Name] = sshaccess.Address{
				Note:  n.Name + " has no entry in hosts and no address under ssh.nodes; its name is resolved by this computer.",
				Check: sshroute.RefuseThisComputer,
			}
			continue
		}
		dir.Nodes[n.Name] = sshaccess.Address{Host: n.Host, Source: "hosts", Detail: from, Check: sshroute.RefuseThisComputer}
	}
	return dir, nil
}
