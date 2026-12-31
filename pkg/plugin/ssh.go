package plugin

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/omniviewdev/systems-broker/pkg/sshaccess"

	"github.com/mononendev/omniview-plugin-ceph/pkg/cephcmd"
	"github.com/mononendev/omniview-plugin-ceph/pkg/connections"
	"github.com/mononendev/omniview-plugin-ceph/pkg/sshrunner"
)

// accesses holds the SSH access of each connection, by connection id. An access outlives a failed start, so that a
// host key that was offered can be approved; it ends with the stop of a connection that started.
//
// The access of a started session belongs to the session and is never rebuilt under it. The dialog of the SSH actions
// speaks for the files as they are now: when they differ from the description a started session runs on, the dialog
// has an access of its own, built from them.
type accesses struct {
	mu      sync.Mutex
	byID    map[string]*accessEntry
	dialogs map[string]*sshrunner.Access
}

type accessEntry struct {
	acc  *sshrunner.Access
	live bool // a started session runs on it
}

func newAccesses() *accesses {
	return &accesses{byID: map[string]*accessEntry{}, dialogs: map[string]*sshrunner.Access{}}
}

// same says whether an access was built from the same description of the cluster.
func same(a, b connections.Spec) bool {
	return a.ID == b.ID && a.File == b.File && a.Source == b.Source && slices.Equal(a.Hosts, b.Hosts) && reflect.DeepEqual(a.SSH, b.SSH)
}

// get returns the access of the spec's connection for a start, building it when there is none or the file changed.
func (a *accesses) get(spec connections.Spec) (*sshrunner.Access, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.byID[spec.ID]; ok {
		if same(e.acc.Spec, spec) {
			return e.acc, nil
		}
		e.acc.Close()
		delete(a.byID, spec.ID)
	}
	acc, err := sshrunner.NewAccess(spec)
	if err != nil {
		return nil, err
	}
	a.byID[spec.ID] = &accessEntry{acc: acc}
	return acc, nil
}

// markLive records that a started session runs on acc.
func (a *accesses) markLive(id string, acc *sshrunner.Access) {
	a.mu.Lock()
	if e, ok := a.byID[id]; ok && e.acc == acc {
		e.live = true
	}
	a.mu.Unlock()
}

// forDialog returns the access that the dialog of the SSH actions uses for the present description of a cluster.
func (a *accesses) forDialog(spec connections.Spec) (*sshrunner.Access, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if e, ok := a.byID[spec.ID]; ok {
		if same(e.acc.Spec, spec) {
			return e.acc, nil
		}
		if !e.live {
			// Only a failed start holds it: what the file says now replaces it.
			e.acc.Close()
			delete(a.byID, spec.ID)
		}
	}
	if e, ok := a.byID[spec.ID]; ok && !same(e.acc.Spec, spec) {
		// A started session runs on an older description of the cluster: the dialog has its own access.
		if d, ok := a.dialogs[spec.ID]; ok {
			if same(d.Spec, spec) {
				return d, nil
			}
			d.Close()
			delete(a.dialogs, spec.ID)
		}
		d, err := sshrunner.NewAccess(spec)
		if err != nil {
			return nil, err
		}
		a.dialogs[spec.ID] = d
		return d, nil
	}
	acc, err := sshrunner.NewAccess(spec)
	if err != nil {
		return nil, err
	}
	a.byID[spec.ID] = &accessEntry{acc: acc}
	return acc, nil
}

// forget closes what a connection that the files no longer describe left behind. The access of a started session
// stays until its stop.
func (a *accesses) forget(id string) {
	a.mu.Lock()
	var closing []*sshrunner.Access
	if d, ok := a.dialogs[id]; ok {
		closing = append(closing, d)
		delete(a.dialogs, id)
	}
	if e, ok := a.byID[id]; ok && !e.live {
		closing = append(closing, e.acc)
		delete(a.byID, id)
	}
	a.mu.Unlock()
	for _, acc := range closing {
		acc.Close()
	}
}

// drop closes acc and forgets it, unless a later start built another for the connection. It also ends the dialog's own
// access: the session that made it different is gone.
func (a *accesses) drop(id string, acc *sshrunner.Access) {
	a.mu.Lock()
	var dialog *sshrunner.Access
	if e, ok := a.byID[id]; ok && e.acc == acc {
		delete(a.byID, id)
		dialog = a.dialogs[id]
		delete(a.dialogs, id)
	}
	a.mu.Unlock()
	acc.Close()
	if dialog != nil {
		dialog.Close()
	}
}

// sshDial is the transport of a build that reaches the cluster over SSH: the runner over the connection's access.
func (p *provider) sshDial(_ context.Context, spec connections.Spec) (cephcmd.Runner, *sshrunner.Access, error) {
	acc, err := p.accesses.get(spec)
	if err != nil {
		return nil, nil, err
	}
	r, err := sshrunner.New(sshrunner.Options{Access: acc, Run: spec.Run, FSID: spec.FSID, Changes: spec.Changes,
		Notice: func(msg string) { cephLog().Warnw(context.Background(), msg, "connection_id", spec.ID) }})
	if err != nil {
		return nil, nil, err
	}
	return r, acc, nil
}

// The SSH actions of a connection. They serve the host-key dialog and are for people only: hidden from menus and the
// palette, and never offered to an agent, which must not open an SSH connection or approve a host key. They run on
// the plugin, not on a started connection, because a host key is approved while the connection cannot start.
const (
	actionSSHState    = "ssh-state"
	actionSSHCheck    = "ssh-check-host-key"
	actionSSHTrustKey = "ssh-trust-host-key"
)

func notForAgents() *sdkaction.Presentation {
	return &sdkaction.Presentation{Agent: new(false), Palette: new(false)}
}

func sshParams(extra map[string]sdkaction.SchemaProperty, required ...string) *sdkaction.Schema {
	props := map[string]sdkaction.SchemaProperty{
		"connection": {Type: sdkaction.SchemaString, Description: "The id of the connection.", MinLength: new(uint64(1))},
		"node":       {Type: sdkaction.SchemaString, Description: "The node to read or check. The node that needs attention, else the first, when omitted."},
	}
	for k, v := range extra {
		props[k] = v
	}
	return &sdkaction.Schema{Properties: props, Required: append([]string{"connection"}, required...), AdditionalProperties: new(false)}
}

func (p *provider) pluginActions() *resource.PluginActionRegistration {
	return &resource.PluginActionRegistration{
		Actions: []sdkaction.Descriptor{
			{
				ID: actionSSHState, Label: "SSH state", Icon: "key-round", Hidden: true,
				Description: "Read how a node of the connection is reached over SSH and whether a host key waits for approval. Never connects over SSH.",
				Scope:       sdkaction.ScopePlugin, Effect: sdkaction.EffectRead, ParamsSchema: sshParams(nil), Presentation: notForAgents(),
			},
			{
				ID: actionSSHCheck, Label: "Check SSH host key", Icon: "key-round", Hidden: true,
				Description: "Connect to a node over SSH to learn whether its host key is trusted, and read the state.",
				Scope:       sdkaction.ScopePlugin, Effect: sdkaction.EffectRead, ParamsSchema: sshParams(nil), OpenWorld: true, Presentation: notForAgents(),
			},
			{
				ID: actionSSHTrustKey, Label: "Trust SSH host key", Icon: "key-round", Hidden: true,
				Description: "Add the host key the node offered, by its fingerprint, to the first known-hosts file.",
				Scope:       sdkaction.ScopePlugin, Effect: sdkaction.EffectWrite,
				Confirmation: &sdkaction.Confirmation{
					Title: "Trust this SSH host key?",
					Message: "Trust the key only if its fingerprint is identical to the one the node prints on its own console " +
						"(or a local login) with ssh-keygen -lf /etc/ssh/ssh_host_<type>_key.pub. " +
						"A wrong key lets someone else read everything the plugin runs on the node.",
					Label: "Trust key",
				},
				ParamsSchema: sshParams(map[string]sdkaction.SchemaProperty{
					"fingerprint": {Type: sdkaction.SchemaString, Description: "SHA256 fingerprint of the offered key, as the state shows it.", MinLength: new(uint64(1))},
				}, "fingerprint"),
				Presentation: notForAgents(),
			},
			{
				ID: actionStartFailures, Label: "Why connections did not start", Icon: "circle-alert", Hidden: true,
				Description: "Read the last failed start of each connection that has not started since: the title, the reason and the advice, in the plugin's words. Never connects.",
				Scope:       sdkaction.ScopePlugin, Effect: sdkaction.EffectRead,
				ParamsSchema: &sdkaction.Schema{AdditionalProperties: new(false)}, Presentation: notForAgents(),
			},
		},
		Action: p.runSSHAction,
	}
}

// accessOf is the access that the dialog of a connection uses: always built from the files as they are now. A
// connection that the files no longer describe has none, and what it left behind is closed.
func (p *provider) accessOf(ctx context.Context, id string) (*sshrunner.Access, error) {
	spec, err := p.presentSpec(ctx, id)
	if err != nil {
		var missing *connections.NotConfiguredError
		if !errors.As(err, &missing) {
			p.accesses.forget(id)
		}
		return nil, err
	}
	return p.accesses.forDialog(spec)
}

func (p *provider) presentSpec(ctx context.Context, id string) (connections.Spec, error) {
	conn, err := p.GetConnection(ctx, id)
	if err != nil {
		return connections.Spec{}, err
	}
	f, err := p.files()
	if err != nil {
		return connections.Spec{}, err
	}
	return connections.Resolve(f, conn)
}

func (p *provider) runSSHAction(ctx context.Context, req resource.ActionRequest) (resource.Value, error) {
	switch req.Action {
	case actionSSHState, actionSSHCheck, actionSSHTrustKey:
	case actionStartFailures:
		if _, err := parameters(req.Input); err != nil {
			return resource.Value{}, err
		}
		return p.starts.value()
	default:
		return resource.Value{}, resource.NewError("UNSUPPORTED", "The plugin has no action "+req.Action+".")
	}
	params, err := parameters(req.Input, "connection", "node", "fingerprint")
	if err != nil {
		return resource.Value{}, err
	}
	id, err := textParam(params, "connection", true, 4096)
	if err != nil {
		return resource.Value{}, err
	}
	node, err := textParam(params, "node", false, 64)
	if err != nil {
		return resource.Value{}, err
	}
	acc, err := p.accessOf(ctx, id)
	var missing *connections.NotConfiguredError
	switch {
	case errors.As(err, &missing):
		return resource.ValueFromNative(map[string]any{"configured": false, "failure": map[string]any{
			"class": string(sshaccess.ClassNotConfigured), "title": "SSH not configured", "message": missing.Error(), "suggestion": "", "retryable": false,
		}})
	case err != nil:
		return resource.Value{}, classifier{}.ClassifyError(err)
	}
	if node == "" {
		node = p.attention(ctx, acc)
	} else if !slices.Contains(acc.NodeNames(), node) {
		return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This connection has no node " + node + "."}
	}
	switch req.Action {
	case actionSSHState:
		state, err := acc.State(ctx, node)
		return sshStateValue(acc, state, err)
	case actionSSHCheck:
		state, err := acc.Check(ctx, node)
		return sshStateValue(acc, state, err)
	default:
		fingerprint, err := textParam(params, "fingerprint", true, 256)
		if err != nil {
			return resource.Value{}, err
		}
		key, err := acc.Trust(ctx, node, fingerprint)
		if err != nil {
			return resource.Value{}, classifier{}.ClassifyError(err)
		}
		// The next command of a started connection dials at once instead of waiting out its backoff.
		if s, ok := p.sessions.get(id); ok {
			if r, ok := s.runner.(*sshrunner.Runner); ok {
				r.Reset()
			}
		}
		return resource.ValueFromNative(map[string]any{"trusted": hostKeyValue(&key)})
	}
}

// attention picks the node the person has to look at: one with a host key that waits, else one that failed, else the
// first. It never dials.
func (p *provider) attention(ctx context.Context, acc *sshrunner.Access) string {
	names := acc.NodeNames()
	pick := names[0]
	rank := 0
	for _, name := range names {
		state, err := acc.State(ctx, name)
		if err != nil {
			continue
		}
		switch {
		case state.HostKey != nil && rank < 2:
			pick, rank = name, 2
		case state.Failure != nil && rank < 1:
			pick, rank = name, 1
		}
	}
	return pick
}

// sshStateValue is the answer of the state and check actions, in the form the Proxmox VE plugin's dialog reads. A
// failure to reach the node is part of the state, not an error of the action.
func sshStateValue(acc *sshrunner.Access, state sshaccess.NodeState, err error) (resource.Value, error) {
	var failure *sshaccess.Error
	switch {
	case errors.As(err, &failure) && failure.Class == sshaccess.ClassNotConfigured:
		return resource.ValueFromNative(map[string]any{"configured": false, "failure": failureValue(failure)})
	case err != nil:
		return resource.Value{}, classifier{}.ClassifyError(err)
	}
	nodes := make([]any, 0, len(acc.Nodes))
	for _, n := range acc.NodeNames() {
		nodes = append(nodes, n)
	}
	out := map[string]any{
		"configured": true,
		"node":       state.Node,
		"nodes":      nodes,
		"state":      string(state.State),
		"since":      state.Since.UTC().Format(time.RFC3339),
		"sessions":   int64(state.Sessions),
	}
	if e := state.Endpoint; e != nil {
		jumps := make([]any, len(e.Jumps))
		for i, j := range e.Jumps {
			jumps[i] = j
		}
		out["endpoint"] = map[string]any{
			"host": e.Host, "port": int64(e.Port), "user": e.User,
			"source": string(e.Source), "detail": e.Detail, "note": e.Note, "jumps": jumps,
		}
	}
	if state.Failure != nil {
		out["failure"] = failureValue(state.Failure)
	}
	if state.HostKey != nil {
		out["hostKey"] = hostKeyValue(state.HostKey)
	}
	return resource.ValueFromNative(out)
}

func failureValue(e *sshaccess.Error) map[string]any {
	out := map[string]any{"class": string(e.Class), "title": e.Title, "message": e.Message, "suggestion": e.Suggestion, "retryable": e.Retryable}
	if e.HostKey != nil {
		out["hostKey"] = hostKeyValue(e.HostKey)
	}
	return out
}

func hostKeyValue(k *sshaccess.HostKey) map[string]any {
	return map[string]any{
		"node": k.Node, "hop": k.Hop, "jump": k.Jump, "host": k.Host, "address": k.Address,
		"algorithm": k.Algorithm, "fingerprint": k.Fingerprint, "knownHostsFile": k.KnownHostsFile,
		"knownHostsLine": int64(k.KnownHostsLine), "verify": k.Verify,
	}
}

// sshFailure words a failure of a node's SSH for the host, as the Proxmox VE plugin does.
func sshFailure(failure *sshaccess.Error) *resource.ResourceOperationError {
	code := "CONNECTION_ERROR"
	switch failure.Class {
	case sshaccess.ClassNotConfigured:
		code = "UNSUPPORTED"
	case sshaccess.ClassClosed:
		code = "UNAVAILABLE"
	case sshaccess.ClassNoApproval:
		code = "CONFLICT"
	case sshaccess.ClassInvalidNode:
		code = "INVALID_REQUEST"
	case sshaccess.ClassUnknownNode:
		code = "NOT_FOUND"
	case sshaccess.ClassHostKeyUnknown, sshaccess.ClassHostKeyChanged, sshaccess.ClassHostKeyRevoked, sshaccess.ClassHostKeyRefused:
		code = "FORBIDDEN"
	case sshaccess.ClassAuth, sshaccess.ClassAgent, sshaccess.ClassPassphrase, sshaccess.ClassPassword:
		code = "UNAUTHORIZED"
	case sshaccess.ClassLocalFile, sshaccess.ClassApprovalFailed, sshaccess.ClassConfig:
		code = "PROVIDER_ERROR"
	}
	out := &resource.ResourceOperationError{Err: failure, Code: code, Title: failure.Title, Message: failure.Message}
	if failure.Suggestion != "" {
		out.Suggestions = []string{failure.Suggestion}
	}
	return out
}
