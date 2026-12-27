package connections

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"

	"gopkg.in/yaml.v3"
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
	SSH  *struct {
		User         string `yaml:"user"`
		Port         int    `yaml:"port"`
		IdentityFile string `yaml:"identity_file"`
	} `yaml:"ssh"`
}

var yamlLine = regexp.MustCompile(`line (\d+)`)

// parsePVEFile reads the clusters of that file. A cluster gets the id the file gives it, which is the connection id the
// Proxmox VE plugin gives it. Ceph runs on the nodes of such a cluster, so the host to reach is the one its API url
// names. Errors name a line and never quote the file, which holds a secret.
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
		spec, err := c.spec()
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

func (c pveCluster) spec() (Spec, error) {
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
	spec := Spec{ID: c.ID, Name: c.Name, Hosts: []string{host}, Run: Run{Mode: RunPlain}}
	if spec.Name == "" {
		spec.Name = spec.ID
	}
	if c.SSH != nil {
		spec.SSH = SSH{User: c.SSH.User, Port: c.SSH.Port, IdentityFile: c.SSH.IdentityFile}
		if err := spec.SSH.validate(); err != nil {
			return Spec{}, fmt.Errorf("cluster %q: %w", c.ID, err)
		}
	}
	return spec, nil
}
