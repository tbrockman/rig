package incus

import "github.com/tbrockman/rig/internal/backend"

// The types every backend shares live in internal/backend; these names keep
// the Incus-side code reading as it always has.
type (
	Device        = backend.Device
	Instance      = backend.Instance
	ExecOpts      = backend.ExecOpts
	ExitError     = backend.ExitError
	FileInfo      = backend.FileInfo
	NotAFileError = backend.NotAFileError
	GuestEntry    = backend.GuestEntry
)

// Kind names this backend in messages.
func (c *Client) Kind() string { return "incus" }

var _ backend.Backend = (*Client)(nil)
