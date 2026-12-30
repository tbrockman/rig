This is Lima's `pkg/apfs` (github.com/lima-vm/lima, v2.3.2), under the
Apache License 2.0 in LICENSE here; copyright The Lima Authors. It sets the
owner of files on an unmounted APFS disk, which is how rig gives the files
it adds to a macOS guest's disk the root ownership launchd requires,
without root on the host.

Changed from Lima's: the tests' gotest.tools assertions are replaced by the
small helpers in assert_test.go, so rig takes no dependency for them; and
an inode that already has the ownership asked for is left as it is rather
than refused, so a disk can be prepared twice (marked `rig:` in chown.go and
its test). Everything else is Lima's as released.
