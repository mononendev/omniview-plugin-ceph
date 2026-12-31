package plugin

import (
	"context"
	"reflect"
	"slices"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/omniviewdev/systems-broker/pkg/nodebroker"
)

// The broker that stays on a host. With ssh.broker.keep_broker the plugin leaves the broker in a private directory of
// the SSH account, so that the next start does not upload it again. A person sees what a host holds when they open the
// broker section of the Shelves page, and can remove it. These actions are for people only: hidden from menus and the
// palette, and never offered to an agent. An agent gets no way to open an SSH session on a node, and no word of an
// action reaches a Ceph command: each takes a host name of the connection and a fixed scope, and the library runs its
// own fixed checks.
const (
	actionBrokerKept   = "broker-kept"
	actionBrokerRemove = "broker-remove"
	actionBrokerStop   = "broker-stop"

	// keptTimeout bounds one check or removal on a host: it may have to dial it first.
	keptTimeout = 2 * time.Minute
)

// brokerDescriptors are the actions of the broker section of the Shelves page, on the cluster of the connection. The
// check and the stop are not confirmed; the removal is, in the host's own window.
func brokerDescriptors() []sdkaction.Descriptor {
	host := map[string]sdkaction.SchemaProperty{"host": {Type: sdkaction.SchemaString, Description: "The host, as the shelf view names it.", MinLength: new(uint64(1))}}
	params := func(extra map[string]sdkaction.SchemaProperty, required ...string) *sdkaction.Schema {
		props := map[string]sdkaction.SchemaProperty{"host": host["host"]}
		for k, v := range extra {
			props[k] = v
		}
		return &sdkaction.Schema{Properties: props, Required: append([]string{"host"}, required...), AdditionalProperties: new(false)}
	}
	return []sdkaction.Descriptor{
		{
			ID: actionBrokerKept, Label: "Check the broker kept on the host", Icon: "server", Hidden: true,
			Description: "Asks a host what it holds of the broker, over its SSH connection, with one fixed check that changes nothing there. For the person who opens the broker section of the shelf views.",
			Scope:       sdkaction.ScopeInstance, Effect: sdkaction.EffectRead, OpenWorld: true, Presentation: notForAgents(),
			ParamsSchema: params(nil), OutputSchema: actionSchemaOf(reflect.TypeFor[keptOutput]()),
		},
		{
			ID: actionBrokerRemove, Label: wordsRemove, Icon: "trash-2", Hidden: true,
			Description: "Removes the broker that a host keeps for this plugin, after the library's checks of its owner. A broker of this plugin that runs on the host is stopped first. For the person who reads the shelf views.",
			Scope:       sdkaction.ScopeInstance, Effect: sdkaction.EffectDestructive, OpenWorld: true, Presentation: notForAgents(),
			Confirmation: &sdkaction.Confirmation{
				Title: "Remove the broker from the node?",
				Message: "This removes the broker from the SSH account on the node: the file in its .systems-broker-kept-v1 directory, " +
					"and this computer's reference to it. A broker of this plugin that runs on the node is stopped first. " +
					"Where only another version is on the node, the directory is removed whole; other programs and computers that use it upload it again at their next start. " +
					"The next read of the drives uploads the broker again, and keeps it again while keep_broker is on. Nothing else on the node is touched.",
				Label: wordsRemove,
			},
			ParamsSchema: params(map[string]sdkaction.SchemaProperty{
				"scope": {Type: sdkaction.SchemaString, Enum: []string{string(nodebroker.RemoveOwn), string(nodebroker.RemoveAll)}, Description: "own: this computer's reference, and the copy when no other reference names it. all: the whole directory."},
			}, "scope"),
			OutputSchema: actionSchemaOf(reflect.TypeFor[keptOutput]()),
		},
		{
			ID: actionBrokerStop, Label: "Stop the upload of the broker", Icon: "square", Hidden: true,
			Description: "Ends the start of the broker on a host, also while it uploads, at once; the host cleans up its temporary files within about a minute. Nothing starts it again until the person says Try again. For the person who reads the shelf views.",
			Scope:       sdkaction.ScopeInstance, Effect: sdkaction.EffectWrite, Presentation: notForAgents(),
			ParamsSchema: params(nil), OutputSchema: actionSchemaOf(reflect.TypeFor[stopOutput]()),
		},
	}
}

// isBrokerAction says whether id is an action of the broker section.
func isBrokerAction(id string) bool {
	return slices.ContainsFunc(brokerDescriptors(), func(d sdkaction.Descriptor) bool { return d.ID == id })
}

// keptOutput is what a host holds of the broker.
type keptOutput struct {
	Host string `json:"host"`
	// State is "kept", "none", "foreign_version" or "unknown".
	State   string `json:"state"`
	Version string `json:"version,omitempty"`
	Size    int64  `json:"size,omitempty"`
	// Text says it in words.
	Text string `json:"text"`
	// Removable: a person can remove it, with Scope: "own" for a copy of this version, "all" where only another
	// version is there.
	Removable bool   `json:"removable"`
	Scope     string `json:"scope,omitempty"`
}

type stopOutput struct {
	Host string `json:"host"`
	// Running: a start was running and has ended.
	Running bool `json:"running"`
}

func keptOutputOf(host string, k *nodebroker.Kept) keptOutput {
	text, removable := keptWords(*k)
	out := keptOutput{Host: host, State: string(k.State), Text: text, Removable: removable}
	switch k.State {
	case nodebroker.KeptKept:
		out.Version, out.Size, out.Scope = k.Version, k.Size, string(nodebroker.RemoveOwn)
	case nodebroker.KeptForeignVersion:
		out.Scope = string(nodebroker.RemoveAll)
	}
	return out
}

// runBrokerAction runs an action of the broker section on host of the session.
func (s *session) runBrokerAction(ctx context.Context, req resource.ActionRequest) (resource.Value, error) {
	params, err := parameters(req.Input, "host", "scope")
	if err != nil {
		return resource.Value{}, err
	}
	host, err := textParam(params, "host", true, maxNameBytes)
	if err != nil {
		return resource.Value{}, err
	}
	if s.brokers == nil || s.spec.SSH == nil || !s.spec.SSH.Broker.Enabled || !slices.Contains(s.acc.NodeNames(), host) {
		return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found",
			Message: "This connection has no broker on " + host + ": the broker is not enabled for the cluster, or the host is not one of its SSH hosts."}
	}
	switch req.Action {
	case actionBrokerStop:
		return answer(stopOutput{Host: host, Running: s.drives.stop(host)})
	case actionBrokerRemove:
		scope, err := textParam(params, "scope", true, 8)
		if err != nil {
			return resource.Value{}, err
		}
		if scope != string(nodebroker.RemoveOwn) && scope != string(nodebroker.RemoveAll) {
			return resource.Value{}, invalidInput("scope", "scope is own or all.")
		}
		kept, err := s.removeKept(ctx, host, nodebroker.RemoveScope(scope))
		if err != nil {
			return resource.Value{}, classifier{}.ClassifyError(err)
		}
		return answer(keptOutputOf(host, &kept))
	}
	kept, err := s.checkKept(ctx, host)
	if err != nil {
		return resource.Value{}, classifier{}.ClassifyError(err)
	}
	return answer(keptOutputOf(host, &kept))
}

// checkKept asks host what it holds of the broker. Only a person's press gets here: no view and no timer does.
func (s *session) checkKept(ctx context.Context, host string) (nodebroker.Kept, error) {
	ctx, cancel := context.WithTimeout(ctx, keptTimeout)
	defer cancel()
	return s.brokers.CheckKept(ctx, host)
}

// removeKept removes what host keeps of the broker. Only a person's confirmed press gets here.
func (s *session) removeKept(ctx context.Context, host string, scope nodebroker.RemoveScope) (nodebroker.Kept, error) {
	ctx, cancel := context.WithTimeout(ctx, keptTimeout)
	defer cancel()
	return s.brokers.RemoveKept(ctx, host, scope)
}

// runBrokerActionOnCluster runs an action of the broker section for the record of the cluster that the connection
// reaches.
func (s *session) runBrokerActionOnCluster(ctx context.Context, req resource.ActionRequest) (resource.Value, error) {
	snap, err := s.newest()
	if err != nil {
		return resource.Value{}, err
	}
	if req.Reference.Address.ID != snap.FSID {
		return resource.Value{}, &resource.ResourceOperationError{Code: "NOT_FOUND", Title: "Not found", Message: "This connection reaches another cluster than the record names."}
	}
	return s.runBrokerAction(ctx, req)
}
