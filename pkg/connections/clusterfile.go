package connections

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/omniviewdev/systems-broker/pkg/sshsection"
	"go.yaml.in/yaml/v3"
)

// maxFileBytes bounds a file that is read: a list of clusters is small, and the plugin never reads what is not.
const maxFileBytes = 1 << 20

// ClusterFile is the schema of the plugin's own file of direct clusters. Every field that is not named here is an error.
//
//	clusters:
//	  - id: lab                       # required: lower case letters, digits, '-', '.', '_'
//	    name: Lab                     # optional: what the window shows; the id by default
//	    fsid: 6d8c3a1e-...            # optional: the fsid the cluster must answer with
//	    sensitive: false              # optional: show the values of the stored configuration (secret options stay hidden)
//	    hosts: [ceph1.lan, ceph2.lan] # required unless run.mode is rook: hosts to reach, in the order to try them
//	    ssh:                          # how the hosts are reached; without it the cluster is listed and nothing is contacted
//	      user: root                  # required. The same section as in the Proxmox VE plugin's file (strict; see the README)
//	      host_keys: {ceph1: ["ssh-ed25519 AAAA..."]}
//	    run:                          # optional: how the ceph command runs on a host
//	      mode: plain                 # plain (default), cephadm (`cephadm shell`) or rook (the toolbox deployment)
//	      user: omniview-ro           # the cephx user of plain and cephadm; client.admin when absent
//	      cluster: ceph               # plain only: the name of the cluster, for a host with more than one
//	      rook:                       # rook only
//	        context: prod             # required: the context of the kubeconfig
//	        namespace: rook-ceph      # default rook-ceph
//	        deployment: rook-ceph-tools
//
// A key, a keyring or a password has no field: the plugin never holds one. The cephx user is a name, and its keyring
// is the one of the host.
type ClusterFile struct {
	Clusters []ClusterEntry `yaml:"clusters"`
}

// ClusterEntry is one cluster of a ClusterFile.
type ClusterEntry struct {
	ID   string `yaml:"id"`
	Name string `yaml:"name"`
	FSID string `yaml:"fsid"`
	// Sensitive is the opt-in to configuration values.
	Sensitive bool     `yaml:"sensitive"`
	Hosts     []string `yaml:"hosts"`
	// SSH is kept as a node: the shared package decodes it, strictly, with its own errors.
	SSH yaml.Node `yaml:"ssh"`
	Run *RunEntry `yaml:"run"`
}

// RunEntry is the run section of a cluster.
type RunEntry struct {
	Mode    string     `yaml:"mode"`
	User    string     `yaml:"user"`
	Cluster string     `yaml:"cluster"`
	Rook    *RookEntry `yaml:"rook"`
}

// RookEntry is the rook section of a run section.
type RookEntry struct {
	Context    string `yaml:"context"`
	Namespace  string `yaml:"namespace"`
	Deployment string `yaml:"deployment"`
}

// expandPath resolves a leading ~ to the home directory of the person.
func expandPath(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~")), nil
}

// readFile reads at most maxFileBytes of a file. A missing file is fs.ErrNotExist.
func readFile(path string) ([]byte, error) {
	resolved, err := expandPath(path)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(resolved)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, errors.Unwrap(err))
	}
	defer func() { _ = f.Close() }() // read only: a close error loses nothing
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(raw) > maxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxFileBytes)
	}
	return raw, nil
}

// parseClusterFile reads the clusters of a ClusterFile, strictly. path only names the file in errors.
func parseClusterFile(raw []byte, path string) ([]Spec, error) {
	var file ClusterFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse %s: more than one YAML document", path)
	}
	specs := make([]Spec, 0, len(file.Clusters))
	seen := make(map[string]struct{}, len(file.Clusters))
	for i, entry := range file.Clusters {
		spec, err := entry.spec(path, i)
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

func (e ClusterEntry) spec(path string, index int) (Spec, error) {
	if err := validateID(e.ID); err != nil {
		return Spec{}, err
	}
	if err := validateName(e.Name); err != nil {
		return Spec{}, fmt.Errorf("cluster %q: %w", e.ID, err)
	}
	spec := Spec{ID: e.ID, Name: e.Name, Hosts: e.Hosts, Sensitive: e.Sensitive, Run: Run{Mode: RunPlain}}
	if spec.Name == "" {
		spec.Name = spec.ID
	}
	if e.FSID != "" {
		fsid, ok := normalizeFSID(e.FSID)
		if !ok {
			return Spec{}, fmt.Errorf("cluster %q: fsid is not the UUID that `ceph fsid` prints", e.ID)
		}
		spec.FSID = fsid
	}
	spec.File = filepath.Base(path)
	spec.SSH, spec.SSHProblem = decodeSSH(&e.SSH, path, index)
	if e.Run != nil {
		run, err := e.Run.run()
		if err != nil {
			return Spec{}, fmt.Errorf("cluster %q: %w", e.ID, err)
		}
		spec.Run = run
	}
	switch spec.Run.Mode {
	case RunRook:
		if len(e.Hosts) != 0 || e.SSH.Kind != 0 {
			return Spec{}, fmt.Errorf("cluster %q: a rook cluster is reached through its kubeconfig context, so it has no hosts and no ssh section", e.ID)
		}
	default:
		if err := validateHosts(e.Hosts); err != nil {
			return Spec{}, fmt.Errorf("cluster %q: %w", e.ID, err)
		}
	}
	return spec, nil
}

func (r RunEntry) run() (Run, error) {
	run := Run{Mode: RunMode(r.Mode), User: r.User, Cluster: r.Cluster}
	switch run.Mode {
	case "":
		run.Mode = RunPlain
	case RunPlain, RunCephadm, RunRook:
	default:
		return Run{}, errors.New("run.mode must be plain, cephadm or rook")
	}
	if run.User != "" && !validToken(run.User) {
		return Run{}, errors.New("run.user is not a cephx user name")
	}
	if run.Cluster != "" {
		if run.Mode != RunPlain {
			return Run{}, errors.New("run.cluster applies to mode plain only")
		}
		if !validToken(run.Cluster) {
			return Run{}, errors.New("run.cluster is not a cluster name")
		}
	}
	switch {
	case run.Mode == RunRook && r.Rook == nil:
		return Run{}, errors.New("run.rook is required for mode rook")
	case run.Mode != RunRook && r.Rook != nil:
		return Run{}, errors.New("run.rook applies to mode rook only")
	case run.Mode == RunRook:
		rook := *r.Rook
		if rook.Context == "" || len(rook.Context) > maxFieldLen*2 || hasControl(rook.Context) {
			return Run{}, errors.New("run.rook.context is required: the context of the kubeconfig")
		}
		if rook.Namespace == "" {
			rook.Namespace = "rook-ceph"
		}
		if rook.Deployment == "" {
			rook.Deployment = "rook-ceph-tools"
		}
		if !validToken(rook.Namespace) || !validToken(rook.Deployment) {
			return Run{}, errors.New("run.rook.namespace and run.rook.deployment must be names")
		}
		run.Rook = &Rook{Context: rook.Context, Namespace: rook.Namespace, Deployment: rook.Deployment}
	}
	return run, nil
}

// decodeSSH reads the ssh section of the cluster at index of file. A cluster without one has none, and one that the
// shared package refuses has the reason, with the line, which names no value of the file.
func decodeSSH(node *yaml.Node, path string, index int) (*sshsection.Section, string) {
	if node.Kind == 0 {
		return nil, ""
	}
	section, err := sshsection.Decode(node)
	if err != nil {
		return nil, fmt.Sprintf("%s: clusters[%d]: %v", filepath.Base(path), index, err)
	}
	return section, ""
}
