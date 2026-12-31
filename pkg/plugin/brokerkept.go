package plugin

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"

	"github.com/omniviewdev/systems-broker/pkg/nodebroker"
	"github.com/omniviewdev/systems-broker/pkg/sshaccess"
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
)

// keptTimeout bounds one check or removal on a host: it may have to dial it first. A test shortens it.
var keptTimeout = 2 * time.Minute

const (
	wordsRemovedUnchecked = "You removed it from the node, but the check afterwards got no answer, so what the node keeps is not known. Nothing starts it again until you ask."
	wordsRemovalUnknown   = "It is not known if the copy was removed from the node: the node did not answer in time. Nothing starts the broker again until you ask. Ask the node again to see what it keeps."
	wordsStoppedAfter     = "The broker is stopped at your request. Nothing starts it again until you ask."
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
			Description: "Remove this installation's copy of the systems broker from the host, and stop the broker. The copy is in the SSH account's home directory, with this installation's reference to it. " +
				"A copy that another program or computer still uses stays until it stops using it. For the person who reads the shelf views.",
			Scope: sdkaction.ScopeInstance, Effect: sdkaction.EffectDestructive, OpenWorld: true, Presentation: notForAgents(),
			Confirmation: &sdkaction.Confirmation{
				Title: "Remove the broker from the node?",
				Message: "This removes this plugin's reference to the systems broker in the SSH account's home directory on the node, and the copy " +
					"itself unless another program or computer still uses it. The broker stops on this node, and stays stopped until you press Try again; " +
					"the next start then uploads it again, which takes a while on a slow link.",
				Label: "Remove",
			},
			ParamsSchema: params(nil), OutputSchema: actionSchemaOf(reflect.TypeFor[keptOutput]()),
		},
		{
			ID: actionBrokerStop, Label: "Cancel the broker upload", Icon: "square", Hidden: true,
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
	// Removable: a person can remove this installation's part of it.
	Removable bool `json:"removable"`
	// UsedByOthers: a removal took this installation's reference, and the copy stays because another program or
	// computer uses it.
	UsedByOthers bool `json:"used_by_others,omitempty"`
}

type stopOutput struct {
	Host string `json:"host"`
	// Running: a start was running and has ended.
	Running bool `json:"running"`
}

func keptOutputOf(host string, k *nodebroker.Kept) keptOutput {
	text, removable := keptWords(*k)
	out := keptOutput{Host: host, State: string(k.State), Text: text, Removable: removable}
	if k.State == nodebroker.KeptKept {
		out.Version, out.Size = k.Version, k.Size
	}
	return out
}

// runBrokerAction runs an action of the broker section on host of the session.
func (s *session) runBrokerAction(ctx context.Context, req resource.ActionRequest) (resource.Value, error) {
	params, err := parameters(req.Input, "host")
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
		var kept nodebroker.Kept
		err := s.drives.remove(host, func() (string, error) {
			// Once confirmed, a removal does not end because the page is left: it has its own bounded context.
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), keptTimeout)
			defer cancel()
			var err error
			kept, err = s.removeKept(rctx, host)
			switch {
			case err == nil:
			case checkAfterRemovalFailed(err):
				// The removal worked; only the look at the node afterwards failed. The host stays removed, what it holds is
				// not known, and no upload starts.
				kept = nodebroker.Kept{State: nodebroker.KeptUnknown}
				return wordsRemovedUnchecked, nil
			case rctx.Err() != nil:
				// The time ended: the library gives only the context's error, for the removal and for the check alike.
				kept = nodebroker.Kept{State: nodebroker.KeptUnknown}
				return wordsRemovalUnknown, nil
			default:
				return "", err
			}
			if kept.State == nodebroker.KeptKept || kept.State == nodebroker.KeptForeignVersion {
				// The removal took this installation's reference; a copy that is still there is another's.
				return wordsUsedByOthers + " Nothing starts the broker again until you ask.", nil
			}
			return wordsRemoved, nil
		})
		if errors.Is(err, errRemovalRunning) {
			return resource.Value{}, &resource.ResourceOperationError{Code: "CONFLICT", Title: "Removal running", Message: "A removal is already running on this node."}
		}
		if err != nil {
			if failure, ok := errors.AsType[*sshaccess.Error](err); ok && failure.Class == nodebroker.ClassKept && strings.Contains(failure.Message, "keeps nothing") {
				failure.Message = "Nothing was removed: this installation has no reference on the node. A copy that is still there is not named by it; another program or computer may still use it, or none does any more."
			}
			return resource.Value{}, classifier{}.ClassifyError(err)
		}
		out := keptOutputOf(host, &kept)
		// The removal took this installation's reference; a copy that is still there is another's.
		out.UsedByOthers = kept.State == nodebroker.KeptKept || kept.State == nodebroker.KeptForeignVersion
		if out.UsedByOthers {
			out.Text, out.Removable = wordsUsedByOthers, false
		}
		return answer(out)
	}
	kept, err := s.checkKept(ctx, host)
	if err != nil {
		return resource.Value{}, classifier{}.ClassifyError(err)
	}
	s.drives.settled(host)
	return answer(keptOutputOf(host, &kept))
}

// checkKept asks host what it holds of the broker. Only a person's press gets here: no view and no timer does.
func (s *session) checkKept(ctx context.Context, host string) (nodebroker.Kept, error) {
	ctx, cancel := context.WithTimeout(ctx, keptTimeout)
	defer cancel()
	return untilDone(ctx, func() (nodebroker.Kept, error) { return s.brokers.CheckKept(ctx, host) })
}

// removeKept removes what host keeps of the broker, until ctx ends. Only a person's confirmed press gets here.
func (s *session) removeKept(ctx context.Context, host string) (nodebroker.Kept, error) {
	return untilDone(ctx, func() (nodebroker.Kept, error) { return s.brokers.RemoveKept(ctx, host, nodebroker.RemoveOwn) })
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

// checkAfterRemovalFailed says whether err is the library's failure of the look at the node after a removal that had
// worked: it words the failed step, and the removal itself is the step before.
func checkAfterRemovalFailed(err error) bool {
	failure, ok := errors.AsType[*sshaccess.Error](err)
	return ok && failure.Class == nodebroker.ClassKept && strings.Contains(failure.Message, "checking the broker kept on")
}

// untilDone returns fn's answer, or ctx's error when ctx ends first. The library's calls to a node that stops answering
// can outlast their context, and a page action must not wait for them; the call ends by itself when its connection does.
func untilDone[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := fn()
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
