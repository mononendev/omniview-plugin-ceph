// Package plugin is the Ceph plugin: the resource types, the connection lifecycle, the finite metrics and the read
// actions, served from the snapshots of pkg/cluster.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	logging "github.com/omniviewdev/plugin-sdk/log"
	"github.com/omniviewdev/plugin-sdk/pkg/link"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
	"github.com/omniviewdev/plugin-sdk/pkg/sdk"
	"github.com/omniviewdev/plugin-sdk/pkg/types"
	"github.com/omniviewdev/plugin-sdk/settings"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/cluster"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

func cephLog() logging.Logger { return logging.Default().Named("ceph") }

// Settings that list the files connections are read from.
const (
	SettingCephFiles    = "ceph_files"
	SettingProxmoxFiles = "proxmox_files"

	DefaultCephFile    = "~/.config/omniview-ceph/clusters.yaml"
	DefaultProxmoxFile = "~/.config/omniview-proxmox/clusters.yaml"
)

func fileSetting(id, label, description, def, dir string) settings.Setting {
	return settings.Setting{
		ID: id, Label: label, Description: description, Type: settings.Text, Default: []string{def}, Display: settings.DisplayList,
		Keywords: []string{"clusters", "connections"},
		// A change re-runs connection discovery: new clusters appear and removed ones go, with no restart.
		Effects:       []settings.Effect{settings.EffectConnectionDiscovery},
		FileSelection: &settings.SettingFileSelection{Enabled: true, Multiple: true, DefaultPath: dir},
	}
}

// Settings are the settings of the plugin.
func Settings() []settings.Setting {
	return []settings.Setting{
		fileSetting(SettingCephFiles, "Ceph cluster files", "YAML files that list direct Ceph clusters. Each entry under `clusters:` becomes a connection.", DefaultCephFile, "~/.config/omniview-ceph"),
		fileSetting(SettingProxmoxFiles, "Proxmox VE cluster files", "Cluster files of the Proxmox VE plugin. Each cluster becomes a connection with the same id. The API token in them is never read.", DefaultProxmoxFile, "~/.config/omniview-proxmox"),
	}
}

// Options are what the host process gives the plugin.
type Options struct {
	// Dial replaces the transport: tests give it a fake runner. Nil reaches the hosts over SSH, and the toolbox of a
	// Rook cluster through the Kubernetes API.
	Dial Dialer
	// AcceptedDir is where the files of accepted risks are: DefaultAcceptedDir when empty.
	AcceptedDir string
}

// Register adds the resource and metric capabilities to plugin.
func Register(plugin *sdk.Plugin, opts Options) error {
	_, err := register(plugin, opts)
	return err
}

func register(plugin *sdk.Plugin, opts Options) (*provider, error) {
	files := func() (connections.Files, error) {
		var f connections.Files
		var err error
		if f.Ceph, err = plugin.SettingsProvider.GetStringSlice(SettingCephFiles); err != nil {
			return f, fmt.Errorf("read %s setting: %w", SettingCephFiles, err)
		}
		if f.Proxmox, err = plugin.SettingsProvider.GetStringSlice(SettingProxmoxFiles); err != nil {
			return f, fmt.Errorf("read %s setting: %w", SettingProxmoxFiles, err)
		}
		return f, nil
	}
	p, err := newProvider(files, opts)
	if err != nil {
		return nil, err
	}
	sdk.RegisterResourcePlugin(plugin, p)
	return p, registerMetrics(plugin, p.sessions)
}

// provider is the resource controller with the relationships and the schemas of the types.
type provider struct {
	*resource.Controller[session]
	files    func() (connections.Files, error)
	dial     Dialer
	sessions *registry
	accesses *accesses
	starts   *startFailures
	// accepted are the risks of the design that people accepted, by fsid (accepted.go).
	accepted *acceptedStore

	mu      sync.RWMutex
	fsids   map[string]string   // fsid of each started connection
	owners  map[string]*session // the session that set fsids[id]
	learned sync.Map            // connection id -> fsid it answered with, to refuse another one later
}

var (
	_ resource.RelationshipProvider = (*provider)(nil)
	_ resource.SchemaResolver       = (*provider)(nil)
	_ resource.FeatureNegotiator    = (*provider)(nil)
)

func newProvider(files func() (connections.Files, error), opts Options) (*provider, error) {
	p := &provider{files: files, dial: opts.Dial, sessions: newRegistry(), accesses: newAccesses(), starts: newStartFailures(), fsids: map[string]string{}, owners: map[string]*session{},
		accepted: newAcceptedStore(opts.AcceptedDir)}
	registrations := make([]resource.Registration[session], len(kinds))
	for i, k := range kinds {
		// The actions of the cluster (accepted risks, and the changes with the opt-in) come from resolveRegistration.
		registrations[i] = k.registration()
	}
	controller, err := resource.NewController(resource.Config[session]{
		Catalog:       p.catalog,
		Registrations: registrations,
		// The changes exist only on a started connection that opted in (changes.go).
		ResolveRegistration:   p.resolveRegistration,
		DynamicActionRevision: true,
		ConnectionActions:     p.connectionActions(),
		PluginActions:         p.pluginActions(),
		ConnectionMetadata:    p.connectionMetadata,
		ErrorClassifier:       classifier{},
		Lifecycle: &resource.Lifecycle[session]{
			LoadConnections: func(ctx context.Context) ([]types.Connection, error) {
				f, err := files()
				if err != nil {
					return nil, err
				}
				return connections.Load(ctx, f)
			},
			CreateClient:    p.startClient,
			DestroyClient:   p.destroyClient,
			CheckConnection: checkConnection,
			OnStart:         p.startSession,
			OnStop: func(_ context.Context, conn types.Connection, s *session) error {
				p.starts.stopped(conn.ID)
				p.forget(conn.ID, s)
				return nil
			},
		},
	})
	if err != nil {
		return nil, err
	}
	p.Controller = controller
	return p, nil
}

func (p *provider) createClient(ctx context.Context, conn types.Connection) (*session, error) {
	f, err := p.files()
	if err != nil {
		return nil, err
	}
	spec, err := connections.Resolve(f, conn)
	if err != nil {
		return nil, err
	}
	var (
		runner cephcmd.Runner
		acc    *sshrunner.Access
	)
	switch {
	case p.dial != nil:
		runner, err = p.dial(ctx, spec)
	case spec.Run.Mode == connections.RunRook:
		runner, err = toolboxDial(ctx, spec)
	default:
		if err = spec.Reachable(); err == nil {
			runner, acc, err = p.sshDial(ctx, spec)
		}
	}
	if err != nil {
		return nil, err
	}
	if setter, ok := runner.(interface{ SetFSID(string) }); ok && spec.FSID != "" {
		setter.SetFSID(spec.FSID)
	}
	fsid := spec.FSID
	if fsid == "" {
		if known, ok := p.learned.Load(conn.ID); ok {
			fsid = known.(string)
			if setter, ok := runner.(interface{ SetFSID(string) }); ok {
				setter.SetFSID(fsid)
			}
		}
	}
	var probed *cluster.ProbeResult
	if fsid == "" {
		probe, err := cluster.Probe(ctx, runner)
		if err != nil {
			_ = runner.Close()
			return nil, startFailure(spec, runner, err)
		}
		fsid = probe.FSID
		probed = &probe
		if setter, ok := runner.(interface{ SetFSID(string) }); ok {
			setter.SetFSID(fsid)
		}
	}
	c, err := cluster.Open(ctx, runner, cluster.Options{ExpectedFSID: fsid, Sensitive: spec.Sensitive, Changes: spec.Changes, Interval: refreshInterval, Probed: probed})
	if err != nil {
		_ = runner.Close()
		err = startFailure(spec, runner, err)
		var mismatch *cluster.FSIDMismatchError
		if errors.As(err, &mismatch) {
			err = &wrongClusterError{expected: mismatch.Expected, actual: mismatch.Actual, pinned: spec.FSID != ""}
		}
		return nil, err
	}
	p.learned.Store(conn.ID, fsid)
	id := conn.ID
	// The node or the pod in use is a fact: when the runner moves to another, the facts are read again.
	moved := func() { _ = p.InvalidateConnectionMetadata(context.WithoutCancel(ctx), id) }
	s := newSession(spec, runner, acc, c, moved)
	s.accepted = p.accepted
	return s, nil
}

func (p *provider) destroyClient(ctx context.Context, s *session) error {
	if err := s.close(); err != nil {
		cephLog().Warnw(ctx, "closing a cluster connection failed")
	}
	// The SSH of a connection that started ends with it. One that failed to start keeps its access: a host key that
	// was offered can still be approved.
	if s.acc != nil && s.started.Load() {
		p.accesses.drop(s.spec.ID, s.acc)
	}
	return nil
}

// onStart waits for the first snapshot, which comes right after the first `status`: the parts arrive in later
// snapshots. A connection whose monitors do not answer does not start.
func (p *provider) onStart(ctx context.Context, conn types.Connection, s *session) error {
	if _, _, err := s.next(ctx, 0); err != nil {
		return err
	}
	// The start is judged by the first thing the cluster published, not by what a later read made of it: a cluster that
	// answered once and was lost right after starts, and is shown as lost.
	snap := s.cluster.First()
	if snap == nil {
		return errSessionClosed
	}
	if _, err := s.newest(); err != nil {
		return err
	}
	where := reach(s.spec)
	switch snap.Conn.State {
	case cluster.ConnOK:
	case cluster.ConnNoQuorum:
		return &resource.ResourceOperationError{
			Code: "CONNECTION_ERROR", Title: "No quorum",
			Message: "`ceph status` runs on " + where + ", but waited for the monitors in vain: they have no quorum or are not reachable from there, or ceph hangs there.",
		}
	case cluster.ConnNoAnswer:
		return &resource.ResourceOperationError{
			Code: "CONNECTION_ERROR", Title: "No answer",
			Message: "`ceph status` did not finish on " + where + " within its time limit: the monitors may have no quorum, or the link to " + where + " is too slow to tell.",
		}
	default:
		return &resource.ResourceOperationError{
			Code: "CONNECTION_ERROR", Title: "Cluster not reachable",
			Message: "The first read of the cluster failed: the connection to " + where + " is lost.",
		}
	}
	p.mu.Lock()
	for id, fsid := range p.fsids {
		if id != conn.ID && fsid == s.cluster.FSID() {
			p.mu.Unlock()
			return &resource.ResourceOperationError{
				Code: "CONFLICT", Title: "Already connected",
				Message:     "This cluster (fsid " + fsid + ") is already connected as " + id + ". Reading one cluster through two connections doubles the load on it, so this one does not start.",
				Suggestions: []string{"If one entry is in the Proxmox VE cluster file and the other in the Ceph cluster file, give the one in the Ceph cluster file the id of the other (lower-case letters, digits, '-', '.' and '_'): it then replaces it, and the cluster is listed once. Otherwise remove one of the two."},
			}
		}
	}
	p.fsids[conn.ID], p.owners[conn.ID] = s.cluster.FSID(), s
	p.sessions.set(conn.ID, s)
	p.mu.Unlock()
	s.started.Store(true)
	if s.acc != nil {
		p.accesses.markLive(s.spec.ID, s.acc)
	}
	cephLog().Infow(ctx, "ceph connected", "connection_id", conn.ID, "release", snap.Release.Name)
	return nil
}

// forget drops what the session s of connection id registered. A late stop of an older session of the same
// connection leaves the entries of a newer one alone.
func (p *provider) forget(id string, s *session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sessions.remove(id, s)
	if p.owners[id] == s {
		delete(p.fsids, id)
		delete(p.owners, id)
	}
}

// reach names where ceph runs for a connection: its hosts, or the toolbox pod of a Rook cluster.
func reach(spec connections.Spec) string {
	if spec.Run.Mode == connections.RunRook {
		return "the toolbox pod of the cluster"
	}
	return "the hosts of the cluster"
}

// busyLimit is the longest that a cluster whose status is late only because the broker is uploaded is taken for busy and
// not for silent. The bound is a choice: one upload takes 75 to 100 s on the slowest link that is promised, and a status
// read that gets through in between ends the silence, so the time starts again at the next late one. A storage cluster
// that really hangs during an upload is said so after 3 minutes at the latest, and at once when the upload has ended or
// its bytes have stopped.
const busyLimit = 3 * time.Minute

// nowFunc is the clock of the check; a test replaces it.
var nowFunc = time.Now

// busy says whether the status of the cluster is late because the broker is uploaded to a host and fills the link: the
// cluster said so (Conn.Busy, set by a status read that ran out of time during an upload), an upload still moves, and
// the cluster has been silent for less than busyLimit.
func (s *session) busy(conn *cluster.Connection) bool {
	if !conn.Busy || s.acc == nil || nowFunc().Sub(conn.Since) > busyLimit {
		return false
	}
	_, uploading := s.acc.Uploads.Moving("")
	return uploading
}

func checkConnection(_ context.Context, conn types.Connection, s *session) (types.ConnectionStatus, error) {
	status := types.ConnectionStatus{Connection: &conn}
	snap, _ := s.current()
	where := reach(s.spec)
	switch {
	case snap == nil:
		status.Status, status.Error, status.Details = types.ConnectionStatusPending, "Not read yet", "The cluster has not been read yet."
	case snap.Conn.State == cluster.ConnLost:
		status.Status, status.Error, status.Details = types.ConnectionStatusUnavailable, "Connection lost", "No answer from "+where+" since "+snap.Conn.Since.UTC().Format(time.RFC3339)+"."+transportWords(s)
	case snap.Conn.State == cluster.ConnNoQuorum:
		status.Status, status.Error, status.Details = types.ConnectionStatusUnavailable, "No quorum", "ceph has waited for the monitors in vain since "+snap.Conn.Since.UTC().Format(time.RFC3339)+": they have no quorum or are not reachable from "+where+", or ceph hangs there."
	case snap.Conn.State == cluster.ConnNoAnswer && s.busy(&snap.Conn):
		// Pending says nothing against the server: the host counts no failure, keeps the views that are open and asks again
		// in 5 s (connection_health.go healthFindingOf and healthObserve, connectionReadiness.ts isPending). Connected
		// would claim an answer that did not come.
		status.Status, status.Error, status.Details = types.ConnectionStatusPending, "Link busy", "The link to "+where+" is busy with the upload of the broker to a host; the last answer of the cluster came "+nowFunc().Sub(snap.Conn.Since).Round(time.Second).String()+" ago. This page asks again by itself."
	case snap.Conn.State == cluster.ConnNoAnswer:
		status.Status, status.Error, status.Details = types.ConnectionStatusUnavailable, "No answer", "`ceph status` has not finished within its time limit since "+snap.Conn.Since.UTC().Format(time.RFC3339)+": the monitors may have no quorum, or the link to "+where+" is too slow to tell."
	case snap.Conn.State == cluster.ConnMismatch:
		status.Status, status.Error, status.Details = types.ConnectionStatusError, "Another cluster", "This connection now reaches the cluster "+snap.Conn.ActualFSID+", not "+snap.FSID+", through "+where+". The connection reads nothing more."
	default:
		status.Status, status.Details = types.ConnectionStatusConnected, "Connected to a Ceph "+snap.Release.Name+" cluster"
		if account(s.spec) == adminAccount {
			status.Details += ". Read as " + adminAccount + ", which can change the cluster: the plugin runs only the read commands of its table, but a read-only cephx user (see the README) takes the risk away."
		}
	}
	return status, nil
}

// adminAccount is the cephx user that ceph uses when the connection names none.
const adminAccount = "client.admin"

// account is the cephx user the commands of the connection run as.
func account(spec connections.Spec) string {
	if spec.Run.User != "" {
		return "client." + spec.Run.User
	}
	return adminAccount
}

// connectionMetadata publishes the identity, the release and the node or pod in use. The session asks for them again
// when the node or the pod changes.
func (p *provider) connectionMetadata(_ context.Context, _ types.Connection, s *session) (resource.ConnectionMetadataUpdate, error) {
	update := resource.ConnectionMetadataUpdate{Set: map[string]resource.ConnectionMetadataObservation{}}
	if s == nil {
		return update, nil
	}
	now := time.Now().UTC()
	update.Set[FactFSID] = resource.ConnectionMetadataObservation{State: "success", Value: s.cluster.FSID(), ObservedAt: now}
	update.Set[FactAccount] = resource.ConnectionMetadataObservation{State: "success", Value: account(s.spec), ObservedAt: now}
	if info := transportOf(s); info != nil && info.node != "" {
		update.Set[FactNode] = resource.ConnectionMetadataObservation{State: "success", Value: info.node, ObservedAt: now}
	}
	if snap, _ := s.current(); snap != nil && snap.Release.Major != 0 {
		update.Set[FactRelease] = resource.ConnectionMetadataObservation{State: "success", Value: snap.Release.Name, ObservedAt: now}
	}
	return update, nil
}

// refreshInterval is the cadence at which a started cluster is read; zero is the default of pkg/cluster.
var refreshInterval time.Duration

// Connection facts.
const (
	FactFSID    = "ceph.fsid"
	FactRelease = "ceph.release"
	// FactNode is the node that runs ceph for the connection, or the toolbox pod of a Rook cluster.
	FactNode = "ceph.node"
	// FactAccount is the cephx user the commands run as: client.admin when the connection names none.
	FactAccount = "ceph.account"
)

var errNotStarted = errors.New("connection is not started")

// catalog lists the types, which are the same on every connection, with the identity of the cluster the connection
// reached when it started.
func (p *provider) catalog(ctx context.Context, req resource.CatalogRequest) (resource.Catalog, error) {
	if err := ctx.Err(); err != nil {
		return resource.Catalog{}, err
	}
	p.mu.RLock()
	fsid, started := p.fsids[req.Route.Connection]
	p.mu.RUnlock()
	if !started {
		return resource.Catalog{}, resource.NewError("INVALID_REQUEST", errNotStarted.Error()+".")
	}
	// The change actions (changes.go) exist only on a connection that opted in: there the Cluster and OSD types
	// declare actions, and the catalog has a revision of its own.
	s, _ := p.sessions.get(req.Route.Connection)
	changes := s != nil && s.spec.Changes
	revision := catalogRevision + "-" + fsid[:8]
	if changes {
		revision += "-changes"
	}
	types := make([]resource.ResourceType, len(kinds))
	for i, k := range kinds {
		types[i] = k.resourceType(fsid)
		if changes && (k.typ == typeCluster || k.typ == typeOSD) {
			types[i].Capabilities = append(types[i].Capabilities, resource.Capability{Operation: resource.OperationAction, Scope: scopeAny()})
		}
	}
	return resource.Catalog{
		Provider: providerID, Types: types, Revision: revision, Coverage: resource.Coverage{Kind: "complete"},
		ConnectionKeys: []link.ConnectionKey{{Kind: link.KindCephFSID, Value: fsid}},
	}, nil
}

// Features adds the relationships and the schemas to the traits of the controller.
func (p *provider) Features(ctx context.Context) (resource.FeatureSet, error) {
	features, err := p.Controller.Features(ctx)
	if err != nil {
		return features, err
	}
	features.Traits = append(features.Traits, resource.FeatureRelationships, resource.FeatureSchemaResolver)
	return features, nil
}

// GetRelationships declares the edges of one type; the host extracts them from the bodies it receives.
func (p *provider) GetRelationships(ctx context.Context, _ resource.AccessRoute, typ string) ([]resource.RelationshipDescriptor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k, ok := kindByType(typ)
	if !ok {
		return nil, resource.NewError("NOT_FOUND", "Unknown Ceph resource type.")
	}
	return append([]resource.RelationshipDescriptor(nil), k.relationships...), nil
}

// ResolveSchema gives the schema of the body of a type, for the exact representation the catalog declares.
func (p *provider) ResolveSchema(ctx context.Context, request resource.SchemaRequest) (resource.SchemaBinding, error) {
	if err := resource.ValidateSchemaRequest(request); err != nil {
		return resource.SchemaBinding{}, err
	}
	if _, ok := kindByType(request.Type); !ok {
		return resource.SchemaBinding{}, resource.NewError("NOT_FOUND", "Resource type is not present in this connection catalog.")
	}
	if request.Target.Auxiliary != nil {
		return resource.SchemaBinding{}, resource.NewError("UNSUPPORTED", "Ceph resources do not provide auxiliary schemas.")
	}
	if representation := request.Target.Representation; representation == nil || *representation != nativeRepresentation() {
		return resource.SchemaBinding{}, resource.NewError("RESET_REQUIRED", "The exact schema representation is not current.")
	}
	if err := p.WithClient(ctx, request.Route, func(context.Context, *session) error { return nil }); err != nil {
		return resource.SchemaBinding{}, err
	}
	document, ok := schemaDocument(request.Type)
	if !ok {
		return resource.SchemaBinding{}, resource.NewError("INTERNAL", "The schema of this type cannot be written.")
	}
	revision := representationRev
	return resource.SchemaBinding{State: "available", Revision: &revision, Dialect: resource.DialectJSONSchema202012, Document: document}, nil
}

// The transports, as the cluster record names them.
const (
	viaSSH        = "ssh"
	viaKubernetes = "kubernetes"
)

// transportInfo is how the commands of a connection reach the cluster, whatever the transport.
type transportInfo struct {
	via string
	// node is the node that runs ceph over SSH, or the toolbox pod.
	node     string
	state    string
	since    time.Time
	failure  *transportFailure
	mismatch *sshrunner.ClusterMismatchError
	passed   []sshrunner.Passed
	// batchesOff: see transportBody.BatchesOff.
	batchesOff string
	// insecure: the kubeconfig of a Rook cluster does not check the certificate of the API server.
	insecure bool
}

// noun is what node names, for a sentence.
func (t *transportInfo) noun() string {
	if t.via == viaKubernetes {
		return "Pod"
	}
	return "Node"
}

// transportOf says how the connection's commands reach the cluster; nil for a runner that a test gives.
func transportOf(s *session) *transportInfo {
	switch r := s.runner.(type) {
	case *sshrunner.Runner:
		info := r.Info()
		out := &transportInfo{via: viaSSH, node: info.Node, state: info.State, since: info.Since, mismatch: info.Mismatch, passed: info.Passed, batchesOff: info.BatchesOff}
		if f := info.Failure; f != nil {
			out.failure = &transportFailure{Class: string(f.Class), Title: f.Title, Message: f.Message, Suggestion: f.Suggestion}
		}
		return out
	case *sshrunner.Toolbox:
		info := r.Info()
		out := &transportInfo{via: viaKubernetes, node: info.Pod, state: info.State, since: info.Since, mismatch: info.Mismatch, insecure: info.Insecure}
		if f := info.Failure; f != nil {
			out.failure = &transportFailure{Class: string(f.Class), Title: f.Title, Message: f.Message}
		}
		return out
	}
	return nil
}

// transportWords is the why of a lost connection in the words of the transport, with the node or the pod.
func transportWords(s *session) string {
	info := transportOf(s)
	if info == nil || info.node == "" {
		return ""
	}
	switch {
	case info.mismatch != nil:
		return " " + info.noun() + " " + info.node + " is in another cluster."
	case info.failure != nil:
		return " " + info.noun() + " " + info.node + ": " + info.failure.Title + ": " + info.failure.Message
	}
	return " " + info.noun() + " " + info.node + "."
}

// toolboxDial is the transport of a Rook cluster: ceph in its toolbox pod, through the Kubernetes API of the
// kubeconfig context of the cluster's entry.
func toolboxDial(_ context.Context, spec connections.Spec) (cephcmd.Runner, error) {
	return sshrunner.NewToolbox(sshrunner.ToolboxOptions{Spec: spec, FSID: spec.FSID})
}
