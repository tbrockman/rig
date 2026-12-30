package main

import (
	"github.com/spf13/cobra"

	"github.com/tbrockman/rig/internal/vz"
	"github.com/tbrockman/rig/internal/vz/holder"
)

// holderCmd is the verb launchd runs to hold a VM (internal/vz/holder).
// Hidden: rig start runs it, and nothing else should.
func (a *app) holderCmd() *cobra.Command {
	return &cobra.Command{
		Use:    vz.HolderVerb + " <vm>",
		Short:  "Run a VM until it stops (rig start runs this under launchd)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			return holder.Run(a.vz.S, args[0])
		},
	}
}
