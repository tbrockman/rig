// Package guestdbin carries rig-guestd, the agent a VM on a Mac runs, for
// each system a guest can be: the holder puts the right one on the guest's
// share at every start. `make` builds them into bin/ before it builds rig;
// they are not committed, so a checkout that has not run make embeds only
// bin/README, and For says how to get the rest. Only a Mac's rig carries
// them: no other host runs these guests.
package guestdbin

import "fmt"

// File is the embedded name of the build for a guest's system, in Go's
// names: linux or darwin, arm64 or amd64.
func File(goos, goarch string) string { return "rig-guestd-" + goos + "-" + goarch }

// For is the build for a guest's system.
func For(goos, goarch string) ([]byte, error) {
	b, err := read(File(goos, goarch))
	if err != nil {
		return nil, fmt.Errorf("this rig was built without rig-guestd for %s/%s, the agent its VMs run: "+
			"build rig with make, which builds that first; `go build` and `go install` alone leave it out", goos, goarch)
	}
	return b, nil
}
