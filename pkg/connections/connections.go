package connections

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"

	"github.com/omniviewdev/plugin-sdk/pkg/link"
	"github.com/omniviewdev/plugin-sdk/pkg/types"
)

// Source says which kind of file a cluster was read from.
type Source string

const (
	// SourceCeph is a file of the plugin's own, with direct clusters.
	SourceCeph Source = "ceph"
	// SourcePVE is the cluster file of the Proxmox VE plugin.
	SourcePVE Source = "proxmox"
)

// Connection data and labels. Data holds what the plugin needs to find its cluster again, and nothing secret.
const (
	dataSource = "source"
	dataFile   = "file"
)

// Files are the files that the settings list, as the person wrote them.
type Files struct {
	Ceph    []string
	Proxmox []string
}

type loaded struct {
	spec   Spec
	source Source
	file   string
}

// readAll reads every listed file. A file that does not exist is skipped, as the Proxmox VE plugin skips it. An entry
// of the plugin's own files replaces the entry of the same id in a Proxmox VE file, whole: nothing of the two is mixed.
func readAll(files Files) ([]loaded, error) {
	var all []loaded
	own := map[string]string{} // the ids of the plugin's own files
	for _, source := range []struct {
		kind  Source
		paths []string
		parse func([]byte, string) ([]Spec, error)
	}{{SourceCeph, files.Ceph, parseClusterFile}, {SourcePVE, files.Proxmox, parsePVEFile}} {
		owner := map[string]string{}
		for _, path := range source.paths {
			raw, err := readFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			specs, err := source.parse(raw, path)
			if err != nil {
				return nil, err
			}
			expanded, err := expandPath(path)
			if err != nil {
				return nil, err
			}
			for _, spec := range specs {
				if prev, dup := owner[spec.ID]; dup {
					return nil, fmt.Errorf("cluster id %q is defined in both %s and %s", spec.ID, prev, path)
				}
				owner[spec.ID] = path
				if _, replaced := own[spec.ID]; replaced {
					continue
				}
				all = append(all, loaded{spec: spec, source: source.kind, file: expanded})
			}
		}
		if source.kind == SourceCeph {
			own = owner
		}
	}
	return all, nil
}

// Load reads the files and returns one connection for each cluster, sorted by name. It reads no secret and makes no
// call to a cluster.
func Load(_ context.Context, files Files) ([]types.Connection, error) {
	all, err := readAll(files)
	if err != nil {
		return nil, err
	}
	connections := make([]types.Connection, 0, len(all))
	for _, l := range all {
		connection, err := connectionOf(l)
		if err != nil {
			return nil, err
		}
		connections = append(connections, *connection)
	}
	sort.SliceStable(connections, func(i, j int) bool {
		if connections[i].Name != connections[j].Name {
			return connections[i].Name < connections[j].Name
		}
		return connections[i].ID < connections[j].ID
	})
	return connections, nil
}

func connectionOf(l loaded) (*types.Connection, error) {
	spec := l.spec
	labels := map[string]any{
		"source": map[Source]string{SourceCeph: "Ceph cluster file", SourcePVE: "Proxmox VE cluster file"}[l.source],
		"run":    string(spec.Run.Mode),
	}
	if len(spec.Hosts) > 0 {
		labels["hosts"] = strings.Join(spec.Hosts, ", ")
	}
	switch {
	case spec.Run.Rook != nil:
		// Never the path of the kubeconfig: it names where credentials are.
		labels["kube_context"] = spec.Run.Rook.Context
		labels["namespace"] = spec.Run.Rook.Namespace
		if spec.Run.Rook.Selector != "" {
			labels["toolbox_selector"] = spec.Run.Rook.Selector
		} else {
			labels["toolbox"] = spec.Run.Rook.Deployment
		}
	case spec.SSH != nil && spec.NoNode != "":
		labels["ssh"] = "no node"
		labels["ssh_user"] = spec.SSH.User
	case spec.SSH != nil:
		labels["ssh"] = "configured"
		labels["ssh_user"] = spec.SSH.User
	case spec.SSHProblem != "":
		labels["ssh"] = "invalid"
	default:
		labels["ssh"] = "not configured"
	}
	if spec.Run.User != "" {
		labels["cephx_user"] = spec.Run.User
	}
	var keys []link.ConnectionKey
	target := ""
	if spec.FSID != "" {
		keys = []link.ConnectionKey{{Kind: link.KindCephFSID, Value: spec.FSID}}
		sum := sha256.Sum256([]byte("ceph.fsid\n" + spec.FSID))
		target = "sha256:" + hex.EncodeToString(sum[:])
		labels["fsid"] = spec.FSID
	}
	connection, err := types.NewConnection(types.ConnectionOpts{
		ID:     spec.ID,
		Name:   spec.Name,
		Labels: labels,
		Keys:   keys,
		Data:   map[string]any{dataSource: string(l.source), dataFile: l.file},
	})
	if err != nil {
		return nil, err
	}
	connection.Target = target
	return connection, nil
}

// Resolve finds the cluster of a connection in its file, again, and returns it with what the file holds only for a
// start (the path of an identity file). The file must be one that the settings list: data that a host or a person
// changed does not make the plugin read another file. A connection made from a Proxmox VE file gets the entry of the
// plugin's own files once one has its id, as readAll lists it.
func Resolve(files Files, connection types.Connection) (Spec, error) {
	source, _ := connection.Data[dataSource].(string)
	file, _ := connection.Data[dataFile].(string)
	if Source(source) == SourcePVE {
		own, err := readAll(Files{Ceph: files.Ceph})
		if err != nil {
			return Spec{}, err
		}
		for _, l := range own {
			if l.spec.ID == connection.ID {
				return l.spec, nil
			}
		}
	}
	var paths []string
	switch Source(source) {
	case SourceCeph:
		paths = files.Ceph
	case SourcePVE:
		paths = files.Proxmox
	default:
		return Spec{}, errors.New("the connection does not say which file it was read from")
	}
	listed := slices.ContainsFunc(paths, func(p string) bool {
		expanded, err := expandPath(p)
		return err == nil && expanded == file
	})
	if !listed {
		return Spec{}, errors.New("the file of this connection is no longer listed in the settings")
	}
	raw, err := readFile(file)
	if err != nil {
		return Spec{}, err
	}
	parse := parseClusterFile
	if Source(source) == SourcePVE {
		parse = parsePVEFile
	}
	specs, err := parse(raw, file)
	if err != nil {
		return Spec{}, err
	}
	for _, spec := range specs {
		if spec.ID == connection.ID {
			return spec, nil
		}
	}
	return Spec{}, errors.New("the cluster is no longer in its file")
}

func normalizeFSID(value string) (string, bool) {
	kind, ok := link.Core().Lookup(link.KindCephFSID)
	if !ok {
		return "", false
	}
	return kind.Normalize(value)
}
