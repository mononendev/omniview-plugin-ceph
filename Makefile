PLUGIN_ID := ceph
PLATFORMS ?= darwin_arm64 darwin_amd64 linux_amd64 linux_arm64 windows_amd64
# Releases pass the tag here; the default is whatever plugin.yaml says.
VERSION ?= $(shell sed -n 's/^version: *//p' plugin.yaml)

override export GOWORK := off
override export GOFLAGS :=

.PHONY: init build build-go broker test package clean

init:
	cd ui && pnpm install --frozen-lockfile

build: init
	cd ui && pnpm build

build-go:
	mkdir -p build/bin
	CGO_ENABLED=0 go build -trimpath -o build/bin/plugin ./pkg

# Builds the linux/amd64 systems broker the plugin embeds for the shelf views, from the pinned module source, with the
# broker module's own scripts/embed-broker.sh of that version. Without it the broker is "not bundled".
BROKER_MODULE := github.com/omniviewdev/systems-broker
broker:
	go mod download $(BROKER_MODULE)
	bash "$$(go list -m -f '{{.Dir}}' $(BROKER_MODULE))/scripts/embed-broker.sh" pkg/broker/embedded

test:
	go test ./...

# Produces dist/$(PLUGIN_ID)-<os>_<arch>.tar.gz with a backend for each platform, and verifies each.
package:
	hack/package.sh "$(VERSION)" $(PLATFORMS)

clean:
	rm -rf dist ui/dist build .tools
	find pkg/broker/embedded -mindepth 1 ! -name .gitkeep -delete
