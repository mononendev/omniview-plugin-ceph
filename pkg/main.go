package main

import (
	"log"

	"github.com/omniviewdev/plugin-sdk/pkg/sdk"

	cephplugin "github.com/mononendev/omniview-plugin-ceph/pkg/plugin"
)

func main() {
	plugin := sdk.NewPlugin(sdk.PluginOpts{ID: "ceph", Settings: cephplugin.Settings()})
	if err := cephplugin.Register(plugin, cephplugin.Options{}); err != nil {
		log.Fatal(err)
	}
	plugin.Serve()
}
