# Binaries land in the repo root so ./rig keeps working from the docs.
BINS := rig

# The guest build of rig (cmd/rig/guest), which `rig agent start` installs in
# the guest. rig embeds it from internal/agent/guestbin/bin, so it is built
# first. Static, for any guest; one per architecture Incus runs. The flags are
# the ones TestEmbeddedGuestBuildIsCurrent rebuilds with to catch a stale one.
GUEST_DIR   := internal/agent/guestbin/bin
GUEST_BUILD := CGO_ENABLED=0 GOOS=linux go build -trimpath -buildvcs=false -ldflags='-s -w'

# rig-guestd (cmd/rig-guestd), the agent a VM on a Mac runs. A Mac's rig
# embeds it from internal/vz/guestdbin/bin, one build per system a guest can
# be; the flags are the ones TestEmbeddedGuestdIsCurrent rebuilds with.
GUESTD_DIR   := internal/vz/guestdbin/bin
GUESTD_BUILD := CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w'
UNAME        := $(shell uname -s)

# On a Mac, rig runs VMs only when it is signed with the virtualization
# entitlement. RIG_SIGN names the identity. Ad hoc, the default, is a new
# program to macOS at every build, so the Local Network question is asked
# again; a certificate of your own keeps the answer (docs/RUNBOOK.md).
RIG_SIGN ?= -
SIGN      = codesign --force --sign "$(RIG_SIGN)" --identifier rig --entitlements cmd/rig/rig.entitlements

all: $(BINS)

guest: FORCE
	GOARCH=amd64 $(GUEST_BUILD) -o $(GUEST_DIR)/rig-linux-amd64 ./cmd/rig/guest
	GOARCH=arm64 $(GUEST_BUILD) -o $(GUEST_DIR)/rig-linux-arm64 ./cmd/rig/guest

guestd: FORCE
ifeq ($(UNAME),Darwin)
	GOOS=linux GOARCH=arm64 $(GUESTD_BUILD) -o $(GUESTD_DIR)/rig-guestd-linux-arm64 ./cmd/rig-guestd
	GOOS=linux GOARCH=amd64 $(GUESTD_BUILD) -o $(GUESTD_DIR)/rig-guestd-linux-amd64 ./cmd/rig-guestd
	GOOS=darwin GOARCH=arm64 $(GUESTD_BUILD) -o $(GUESTD_DIR)/rig-guestd-darwin-arm64 ./cmd/rig-guestd
endif

$(BINS): %: guest guestd FORCE
	go build -o $@ ./cmd/$@
ifeq ($(UNAME),Darwin)
	$(SIGN) $@
endif

# The integration suite is build-tagged out of ./..., so vet it explicitly or
# it rots unnoticed: it once stopped compiling for weeks behind a signature
# change nothing else noticed.
test: guest guestd FORCE
	go vet ./...
	go vet -tags integration ./integration/
	go test ./...

# schema/rig.schema.json and README.md's field table, from internal/manifest's
# types and doc comments. `make test` fails when they are stale.
generate: FORCE
	go test ./internal/manifest -run TestGeneratedFilesAreCurrent -update

# Against real Incus and the real card. Destructive: creates and deletes
# instances, moves the GPU, and starts a VM with no isolation on purpose.
# Refuses to run while anything else is up.
test-integration: rig FORCE
	go test -tags integration ./integration/ -v -timeout 40m

# rig's witmproxy plugin. Its signed component is committed under
# internal/proxy/plugin, so this is only for changing the plugin.
plugin: FORCE
	$(MAKE) -C plugin

# Onto PATH, for use from any directory: no verb assumes it runs from this
# checkout, and the only thing tying a command to it is a path you type.
install: guest guestd FORCE
	go install ./cmd/rig
ifeq ($(UNAME),Darwin)
	$(SIGN) "$$(go env GOPATH)/bin/rig"
endif

clean: FORCE
	rm -f $(BINS) $(GUEST_DIR)/rig-linux-* $(GUESTD_DIR)/rig-guestd-*

FORCE:
.PHONY: all guest guestd test generate test-integration plugin install clean FORCE
