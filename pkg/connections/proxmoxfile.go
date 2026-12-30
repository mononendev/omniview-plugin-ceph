package connections

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// pveFile is what is read of the cluster file of the Proxmox VE plugin. The file holds an API token, and no field of it
// is declared here: the decoder skips what it does not know, so the token is never in a value of this package. Other
// keys, now or in a later version of that plugin, are not this plugin's to judge.
type pveFile struct {
	Clusters []pveCluster `yaml:"clusters"`
}

type pveCluster struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
	// SSH is kept as a node: the shared package decodes it, with the same strictness as the Proxmox VE plugin.
	SSH yaml.Node `yaml:"ssh"`
}

var yamlLine = regexp.MustCompile(`line (\d+)`)

// parsePVEFile reads the clusters of that file. A cluster gets the id the file gives it, which is the connection id the
// Proxmox VE plugin gives it. Ceph runs on the nodes of such a cluster: those that its ssh section names, and the host
// of its API url when that is a name (see nodesOf). Errors name a line and never quote the file, which holds a secret.
func parsePVEFile(raw []byte, path string) ([]Spec, error) {
	var file pveFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		if m := yamlLine.FindStringSubmatch(err.Error()); m != nil {
			return nil, fmt.Errorf("parse %s: invalid YAML near line %s", path, m[1])
		}
		return nil, fmt.Errorf("parse %s: invalid YAML", path)
	}
	specs := make([]Spec, 0, len(file.Clusters))
	seen := make(map[string]struct{}, len(file.Clusters))
	for i, c := range file.Clusters {
		spec, err := c.spec(path, i)
		if err != nil {
			return nil, fmt.Errorf("%s: clusters[%d]: %w", path, i, err)
		}
		if _, dup := seen[spec.ID]; dup {
			return nil, fmt.Errorf("%s: duplicate cluster id %q", path, spec.ID)
		}
		seen[spec.ID] = struct{}{}
		specs = append(specs, spec)
	}
	return specs, nil
}

func (c pveCluster) spec(path string, index int) (Spec, error) {
	if c.ID == "" {
		return Spec{}, errors.New("id is required")
	}
	if len(c.ID) > 4096 || hasControl(c.ID) {
		return Spec{}, errors.New("id is not a connection id")
	}
	if hasControl(c.Name) || len(c.Name) > 4096 {
		return Spec{}, fmt.Errorf("cluster %q: name is not one line of text", c.ID)
	}
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return Spec{}, fmt.Errorf("cluster %q: url does not name a host", c.ID)
	}
	host := u.Hostname()
	if !validHost(host) {
		return Spec{}, fmt.Errorf("cluster %q: the host of url is not a host name or an address", c.ID)
	}
	spec := Spec{ID: c.ID, Name: c.Name, Run: Run{Mode: RunPlain}}
	if spec.Name == "" {
		spec.Name = spec.ID
	}
	spec.File, spec.Source = filepath.Base(path), SourcePVE
	spec.SSH, spec.SSHProblem = decodeSSH(&c.SSH, path, index)
	spec.nodesOf(host)
	return spec, nil
}

// nodesOf decides what the plugin dials for a cluster of the Proxmox VE file, so that it never dials a machine that the
// file does not name as a node. The Proxmox VE plugin reads the nodes from the API and dials each by the ssh section;
// this plugin does not use the API, so the nodes are those of ssh.nodes, and the host of the url is one only when it
// can be: a name is a node's (pve1.lan is pve1); an address may be a port forward, a tunnel or a cluster address, and
// gives way to the nodes of the section; a loopback address is this computer and is never dialled.
func (s *Spec) nodesOf(host string) {
	named := s.SSH != nil && len(s.SSH.Nodes) > 0
	address, err := netip.ParseAddr(host)
	isAddress := err == nil
	loopback := (isAddress && address.IsLoopback()) || strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost")
	switch {
	case named && (isAddress || loopback):
		// The section names the nodes.
	case loopback:
		s.NoNode = "The url of this cluster in " + s.File + " names " + host + ", which is this computer and not a node of the cluster (a port forward or a tunnel), so the plugin does not run ceph there. " +
			"Name the nodes under ssh.nodes with the address and port of their SSH, such as nodes: {pve1: {address: 127.0.0.1, port: 2222}}, and connect again."
	default:
		s.Hosts = []string{host}
		s.HostsFrom = "the host of the url of the cluster in " + s.File
	}
}
