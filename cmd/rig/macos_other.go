//go:build !(darwin && arm64)

package main

func (a *app) vzBuildMacOS(_, _, _ string, _ bool) error { return errNotMac("--macos") }

func (a *app) vzImportMacOS(_, _, _, _ string, _ bool) error { return errNotMac("--os macos") }
