# Working in this repo

rig runs isolated NixOS VMs on Incus and grants each one only the host
resources it declares: devices, ports, volumes, pinned CPUs, input. On a Mac
it runs them, and macOS guests, through Virtualization.framework instead. `README.md`
is the user-facing overview, `docs/RUNBOOK.md` sets a host up,
`docs/DEV_NOTES.md` holds the facts and failure modes the code depends on, and
`docs/DESIGN.md` the decisions and their history. `rig <verb> --help` is the
reference for each verb; keep it accurate rather than repeating it here.

## Build and test

```bash
make                   # ./rig, after the guest half it embeds (cmd/rig/guest)
make test              # go vet (including the integration tag) and unit tests
make generate          # schema/rig.schema.json and README's field table, from internal/manifest
make test-integration  # real Incus and a real card; destructive, refuses if anything is up
make plugin            # rebuild and sign plugin/ (Rust, wasm32-wasip2, wasmsign2); the result is committed
```

On a Mac, `make` also builds rig-guestd for each guest system (embedded from
`internal/vz/guestdbin`) and signs rig with the virtualization entitlement,
without which the framework runs nothing; `go build` alone gives a rig that
`rig start` refuses.

Go 1.26, one module. Changes under `base/` reach a VM only through `rig image
build` and recreating the VM (`rig delete -f`, then `rig apply -f`; volumes
survive). Nix sees only files git knows about, so `git add` a new file under
`base/` before building or evaluating it.

## Rules

- **Nothing is granted by default.** A VM gets a device, a port, a volume or
  input only because a manifest or a flag asked. Keep new features opt-in.
- **Check before claiming, hand back on stop.** A grant that can be wrong
  (a renumbered PCI bus, a device held elsewhere, a missing ACL) is refused
  before anything moves, and the message names the fix.
- **Incus is the record.** Everything a manifest says is recorded on the
  instance, so later verbs work from Incus alone. Unknown manifest keys are
  errors.
- **Raw `incus` is a gap in rig.** If you reach for it while operating a VM,
  say so rather than working around it.
- **Configured is not proven.** `doctor` reads configuration; `verify` sends
  packets from inside the guest. Exit 2 from `verify` is not a pass.
- **Examples are fictional.** No real host's PCI addresses, device ids, IPs or
  paths in docs, tests or templates: GPU `0000:2b:00.0` / `10de:abcd`, tailnet
  `100.64.0.7`, `/home/me`. Credentials live outside any repository
  (`~/.config/rig/<vm>.env`).
- **A manifest field is documented once**, in its doc comment in
  `internal/manifest/manifest.go`, written for someone editing a rig.yaml.
  `make generate` turns the comments into `schema/rig.schema.json` (editor
  hover and validation) and README's field table; `make test` fails when either
  is stale, or when the schema and `validate()` disagree about a manifest.
- **Docs stay short.** A sentence of why beats a paragraph of history; history
  goes in DESIGN.md, hard-won facts in DEV_NOTES.md.

## Layout

| Path | |
|---|---|
| `cmd/rig` | the CLI |
| `cmd/rig/guest` | the guest build of `rig` (`ask`, `wait`, `brief`, `done`, the hooks), which `rig agent start` installs; it imports nothing host-side |
| `internal/manifest` | `rig.yaml`: parsing and validation |
| `internal/devices` | who holds which device: the record, the claim, the lock, identity checks |
| `internal/hostdev` | handing a device back to the host: unbind, reset, probe |
| `internal/policy` | the isolation ACL and the `rig` profile |
| `internal/ports`, `volumes`, `cpuset`, `input` | the other grants |
| `internal/verify` | probing a live guest |
| `internal/agent`, `creds`, `pushguard`, `pullguard` | the agent unit, the harness interface (`agent/claudecode` implements it) and the signed channel (`agent/guest` its guest half, `agent/operator` the host's keys, `agent/guestbin` the embedded guest build); credential injection; push's and pull's overwrite guards |
| `internal/proxy` | credentials the guest never holds: the rules, the guest's half, each guest's witmproxy instance and its API |
| `internal/backend` | what a host's VM backend does: Incus implements it, and `internal/vz` |
| `internal/incus`, `vsock`, `tty` | the Incus REST client; AF_VSOCK; terminal ioctls, per host OS |
| `internal/vz` | the Mac's backend: the store (records, images, volumes), lifecycle, the holder's control protocol; `vz/holder` holds one VM under launchd, `vz/macos` makes macOS images, `vz/apfs` is Lima's (vendored), `vz/guestdbin` the embedded rig-guestd |
| `internal/netstack` | a Mac VM's network: gvisor in the holder, judging every dial; DHCP and DNS |
| `internal/guestd`, `cmd/rig-guestd` | rig's agent in a Mac's guests (exec, files, probes, dials, volumes), over vsock |
| `plugin/` | rig's witmproxy plugin (Rust, `@joinezco/rig`); its signed build is embedded from `internal/proxy/plugin` |
| `base/` | the guest image flake: `base.nix`, and opt-in `nvidia`, `docker`, `desktop` modules; `vz.nix` makes it a disk a Mac boots |
| `project-template/` | what `rig init` writes: a `rig.yaml` and a guest flake |
| `examples/cuda-agent/` | a GPU VM for an unattended agent |
| `integration/` | build-tagged tests against real Incus |
