//go:build !darwin

package vz

import "golang.org/x/sys/unix"

func cloneFile(string, string) error { return unix.ENOTSUP }
