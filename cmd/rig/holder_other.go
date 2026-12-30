//go:build !darwin

package main

import "github.com/spf13/cobra"

// holderCmd: only a Mac's rig holds VMs itself; Incus holds them elsewhere.
func (a *app) holderCmd() *cobra.Command { return nil }
