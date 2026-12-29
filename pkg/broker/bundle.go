// Package broker holds the systems broker that the plugin embeds. `make
// broker` fills embedded/ with the linux/amd64 broker of the module version
// go.mod pins and its manifest; without it the plugin still builds, and the
// shelf views report that the broker is not bundled. Nothing is ever
// downloaded. Loading and checking it is nodebroker's.
package broker

import (
	"embed"
	"io/fs"

	"github.com/omniviewdev/systems-broker/pkg/nodebroker"
)

//go:embed all:embedded
var embedded embed.FS

// Source is the embedded broker, written below the user cache directory in
// omniview-ceph/broker for a start.
var Source = nodebroker.NewSource(must(fs.Sub(embedded, "embedded")), "omniview-ceph")

func must(fsys fs.FS, err error) fs.FS {
	if err != nil {
		panic(err)
	}
	return fsys
}
