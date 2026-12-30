//go:build !linux && !darwin

package main

// setHostname leaves the name alone where rig does not know how to set it.
func setHostname(string) {}
