package plugin

import (
	"context"

	sdkaction "github.com/omniviewdev/plugin-sdk/pkg/action"
	resource "github.com/omniviewdev/plugin-sdk/pkg/resource/v2"
)

// The RGW backend of the explorer: its read actions. Owned by the RGW part; it keeps its reader in s.storage
// (readerOf with cephcmd.ProgramRGW).

// rgwActionDescriptors are the read actions of the object gateway.
func rgwActionDescriptors() []sdkaction.Descriptor { return nil }

// runRGWAction runs a read action of the object gateway; handled is false for an action that is not one of them.
func (p *provider) runRGWAction(_ context.Context, _ *session, _ resource.ActionRequest) (resource.Value, bool, error) {
	return resource.Value{}, false, nil
}
