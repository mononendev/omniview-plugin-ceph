// Package sshrunner runs the ceph commands of the plugin on a node of the cluster over SSH.
//
// Access keeps the one SSH connection of each node through the shared sshaccess manager, with host-key approval and the
// failures in the shared words. Runner is the cephcmd.Runner on top of it: one lease for the life of a connection, the
// nodes of the cluster in order with failover, the limits and the end of the remote command.
package sshrunner

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	logging "github.com/omniviewdev/plugin-sdk/log"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
)

// Access is the SSH of one cluster: the manager, and the nodes that may run ceph, in the order they are tried.
type Access struct {
	*sshaccess.Manager
	Spec  connections.Spec
	Nodes []connections.Node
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
type resolver struct {
	spec  connections.Spec
	nodes []connections.Node
}

// lookupNetIP resolves a host name; interfaceAddrs lists the addresses of the interfaces of this computer. Both are
// variables so that the tests can give names and interfaces of their own.
var (
	lookupNetIP = func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}
	interfaceAddrs = func() ([]netip.Addr, error) {
		list, err := net.InterfaceAddrs()
		if err != nil {
			return nil, err
		}
		var out []netip.Addr
		for _, a := range list {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if addr, ok := netip.AddrFromSlice(ip); ok {
				out = append(out, addr.Unmap().WithZone(""))
			}
		}
		return out, nil
	}
)

// lookupWait bounds the resolution of the name of one node.
const lookupWait = 5 * time.Second

// ownWords says what is wrong with addr when it is an address of this computer, else "".
func ownWords(addr netip.Addr, own []netip.Addr) string {
	addr = addr.Unmap().WithZone("")
	switch {
	case addr.IsLoopback():
		return addr.String() + " is a loopback address"
	case addr.IsUnspecified():
		return addr.String() + " is the unspecified address, which means this computer"
	case slices.Contains(own, addr):
		return addr.String() + " is the address of an interface of this computer"
	}
	return ""
}

// check resolves host and says in words why none of its addresses may be dialled, else "". The connection dials the name
// and resolves it again: sshaccess has no way to dial the address that was checked and to trust the name (a host key
// alias on Address would be it), and trust by name is kept, because a known_hosts entry of the name must match and a
// changed key of that name must be seen. The window between this check and the dial is one resolution.
func check(ctx context.Context, host string, own []netip.Addr) string {
	var addrs []netip.Addr
	if literal, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{literal}
	} else {
		ctx, cancel := context.WithTimeout(ctx, lookupWait)
		defer cancel()
		found, err := lookupNetIP(ctx, host)
		if err != nil || len(found) == 0 {
			return host + " could not be resolved to an address, so the plugin does not connect to it."
		}
		addrs = found
	}
	var refused []string
	for _, a := range addrs {
		why := ownWords(a, own)
		if why == "" {
			return ""
		}
		refused = append(refused, why)
	}
	return host + " is this computer, not a node of the cluster (" + strings.Join(slices.Compact(refused), "; ") + "), so the plugin does not connect to it."
}

func (r resolver) Directory(ctx context.Context) (sshaccess.Directory, error) {
	if err := ctx.Err(); err != nil {
		return sshaccess.Directory{}, err
	}
	own, err := interfaceAddrs()
	if err != nil {
		return sshaccess.Directory{}, fmt.Errorf("the addresses of this computer could not be read: %w", err)
	}
	dir := sshaccess.Directory{Nodes: make(map[string]sshaccess.Address, len(r.nodes)), Complete: true}
	reasons := make([]string, len(r.nodes))
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, n := range r.nodes {
		if n.Host == "" {
			dir.Nodes[n.Name] = sshaccess.Address{Note: n.Name + " has no entry in hosts; its address comes from ssh.nodes."}
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			why := check(ctx, n.Host, own)
			if why != "" {
				reasons[i] = why
				return
			}
			from := r.spec.HostsFrom
			if from == "" {
				from = "the hosts list of the cluster in " + r.spec.File
			}
			mu.Lock()
			dir.Nodes[n.Name] = sshaccess.Address{Host: n.Host, Source: "hosts", Detail: from}
			mu.Unlock()
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return sshaccess.Directory{}, err
	}
	dir.Unlisted = "This node is not one of the hosts of the cluster in " + r.spec.File + ", so the plugin does not connect to it."
	if refused := slices.DeleteFunc(reasons, func(s string) bool { return s == "" }); len(refused) > 0 {
		dir.Unlisted = strings.Join(refused, " ") + " Name the node under ssh.nodes in " + r.spec.File + " with its address, if that is what you mean."
	}
	return dir, nil
}
