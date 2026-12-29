package plugin

import (
	"context"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
)

// The RBD backend of the explorer: its read actions. Owned by the RBD part; it keeps its reader in s.storage
// (readerOf with cephcmd.ProgramRBD).

// rbdActionDescriptors are the read actions of the block images.
func rbdActionDescriptors() []sdkaction.Descriptor { return nil }

// runRBDAction runs a read action of the block images; handled is false for an action that is not one of them.
func (p *provider) runRBDAction(_ context.Context, _ *session, _ resource.ActionRequest) (resource.Value, bool, error) {
	return resource.Value{}, false, nil
}
