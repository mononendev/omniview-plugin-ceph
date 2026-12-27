package connections

import (
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/omniviewdev/systems-broker/pkg/sshsection"
)

// Node is a node of the cluster that the plugin may run ceph on. The name is what the ssh section refers to
// (`nodes`, `host_keys`) and what a person sees; Host is the address to dial, empty when the section gives it.
type Node struct {
	Name string
	Host string
}

// Nodes are the nodes that may run ceph, in the order they are tried: the hosts of the cluster in the order the file
// lists them, then the nodes that only the ssh section names, by name.
//
// A host is named by its first label, in lower case ("ceph1.lan" is ceph1). A host that is an address, whose first
// label is not a node name, or whose name another host already has, is named by its position: n1, n2, ...
func (s Spec) Nodes() []Node {
	var nodes []Node
	seen := map[string]bool{}
	for i, host := range s.Hosts {
		name := nodeNameOf(host, i)
		if seen[name] {
			name = "n" + strconv.Itoa(i+1)
		}
		seen[name] = true
		nodes = append(nodes, Node{Name: name, Host: host})
	}
	if s.SSH != nil {
		for _, name := range slices.Sorted(maps.Keys(s.SSH.Nodes)) {
			if !seen[name] {
				seen[name] = true
				nodes = append(nodes, Node{Name: name})
			}
		}
	}
	return nodes
}

func nodeNameOf(host string, index int) string {
	if _, err := netip.ParseAddr(host); err == nil {
		return "n" + strconv.Itoa(index+1)
	}
	label, _, _ := strings.Cut(strings.ToLower(host), ".")
	if sshsection.ValidNodeName(label) {
		return label
	}
	return "n" + strconv.Itoa(index+1)
}
