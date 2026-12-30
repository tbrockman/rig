# rig

`rig` runs things you don't fully trust in NixOS VMs on a Linux host, and
lets you decide exactly which of the host's resources each VM gets: the GPU,
a USB controller, one USB device, published ports, storage, pinned CPUs, your
keyboard and mouse. It's built on [Incus](https://linuxcontainers.org/incus/),
and is pretty much entirely vibe-coded. It runs on a Mac too, with macOS
guests as well as NixOS ones ([On a Mac](#on-a-mac)).

It started as a sandbox for unattended coding agents
([Claude Code](https://claude.com/claude-code), running with permission prompts
off, where the VM is the only real boundary). The agent tooling is still here,
but rig has since become a general tool for giving a VM hardware and access
one declared grant at a time. It was last used to run [Septabee](https://www.youtube.com/watch?v=lW8Z98pXuSE), with a
passed-through audio interface and no network at all.

The general idea:

- **A VM gets nothing by default.** No route to the host or the LAN, no host
  devices, no host directories. Its NIC and root disk come from a `rig`
  profile, so nothing else on the host's Incus is touched.
- **Every grant is declared**, in `rig.yaml` or on the command line, and
  recorded on the instance, so `rig doctor` can tell you what a VM has and
  whether that still matches the file.
- **Grants are checked before they're made.** rig refuses to start a VM when
  its device is held by another VM, when a PCI address now holds a different
  device, or when the isolation ACL is missing.
- **Grants are handed back.** `rig stop` returns each device that has a
  return recipe to the host's driver, and checks that it actually came back.

One GPU, one VM at a time: sharing a card between running VMs isn't
supported.

## What you need

- Linux with systemd. Developed on Ubuntu 26.04.
- **Incus 6.0+** with a managed bridge, and your user in `incus-admin`. Use a
  storage pool with cheap clones (ZFS, btrfs); on `dir`, every `rig new` copies
  the whole image.
- **Nix** with flakes, to build guest images.
- **Go 1.26**, to build rig.
- For passthrough: the IOMMU on, and each passed device alone in its IOMMU
  group. GPUs must be NVIDIA (`rig.nixosModules.nvidia` is the driver). A
  second GPU (an iGPU will do) lets the host keep a display while a VM has the
  card.
- Optional: `sshfs` for `rig mount`; [witmproxy](https://witmproxy.rs)
  running as a service for `proxy.credentials` (docs/RUNBOOK.md).

## On a Mac

On a Mac with Apple silicon, rig runs VMs through Apple's
Virtualization.framework instead of Incus, with the same verbs, manifests and
`rig verify`. Each VM runs in a holder of its own, under launchd, whose
userspace network is the VM's only one: it refuses this Mac, the LAN and
every private range unless a port or forward is granted.

- Build with `make`, which signs rig with the virtualization entitlement.
- NixOS images need a Linux builder for nix (nix-darwin's
  `nix.linux-builder`), or are built elsewhere and `rig image import`ed.
- `rig image build --macos` makes a macOS guest from Apple's restore image.
  At most two run at once.
- `guest.proxy` works for NixOS guests: each guest's holder relays one port
  of its gateway to that guest's witmproxy, on a Unix socket only your
  account can open. A stand-in that leaks works from the guest and from your
  own processes, which can read the real values anyway; on Linux, from the
  guest alone. It needs a witmproxy that listens on a socket (RUNBOOK §8).
- Not on a Mac: device passthrough, pinned CPUs, input and `rig mount`. Not
  in a macOS guest yet: volumes, `guest.proxy` and `rig agent`. Its
  `env_file` is `/var/run/rig/env`, on a tmpfs rig mounts.

`docs/RUNBOOK.md` section 8 sets one up.

## Install

```bash
go install github.com/tbrockman/rig/cmd/rig@latest   # or, in a checkout: make
```

The binary carries the guest image definition and the project template, and,
built with `make`, the guest half of `rig agent` (`cmd/rig/guest`); a `go
install`ed rig has everything else, and its `rig agent start` says what is
missing. Then work through `docs/RUNBOOK.md` once: storage pool, `rig setup`,
image.

## Quick start

```bash
rig new scratch --start          # a VM with no host devices
rig verify scratch               # prove the isolation with real packets
rig sh scratch
rig stop scratch && rig rm scratch

rig init myproj --with nvidia    # myproj/rig.yaml granting the card, myproj/guest/ with its driver
$EDITOR myproj/rig.yaml          # grant anything else it needs
rig apply -f myproj/rig.yaml --start
```

`--with` takes `nvidia`, `docker` and `desktop`; without it, `rig init` writes
a manifest that grants nothing. `--image <alias>` skips the guest flake.

`rig new --gpu` is the shortcut for a VM with this host's NVIDIA card and
nothing else; it uses the `rig-nvidia` image.

## A manifest

Anything a VM is given goes in its `rig.yaml`. For example:

```yaml
host:
  devices:
    gpu:
      kind: gpu
      pci: 0000:2b:00.0
      id: 10de:abcd              # what must be at that address
      return:                    # how the host takes it back on stop
        modules: [nvidia_drm, nvidia_modeset, nvidia_uvm, nvidia]
        reset: true
        alive: drm/card*
    audio:                       # a whole USB controller, for an audio interface
      kind: pci
      pci: 0000:11:00.0
      id: 1022:2222
      return: { reset: true, alive: "usb*" }
guest:
  name: daw
  flake: ./guest                 # nixosConfigurations.guest in ./guest/flake.nix
  cpus: "4-7,12-15"              # pinned host CPUs, one vCPU each
  memory: 16GiB
  devices: [gpu, audio]
  volumes:                       # survive rm and recreation
    - { source: daw-documents, target: /home/me/Documents, owner: "1000:100" }
  network: none                  # no network device at all
  input: host                    # lend the host's keyboard and mouse while it runs
```

```bash
rig apply -f rig.yaml --start    # create it, or bring it back in line with the file
rig doctor daw                   # what it has, and where it has drifted
rig delete -f rig.yaml           # remove it; its volumes stay unless --volumes
```

<!-- fields: generated from internal/manifest by `make generate` -->
| Field | |
|---|---|
| `host.devices.<name>.kind` | `gpu`: an NVIDIA card (the guest needs rig.nixosModules.nvidia). `pci`: any PCI function, such as a USB controller. `usb`: one USB device, by id. |
| `host.devices.<name>.pci` | The PCI address, from lspci -D, for gpu and pci. It must be alone in its IOMMU group. |
| `host.devices.<name>.id` | For usb, vendor:product from lsusb. For gpu and pci, vendor:device from lspci -nn: what must be at the address, since a BIOS change can renumber the bus. Required for pci. |
| `host.devices.<name>.return` | How the host takes a gpu or pci device back after rig stop. Without it, the device stays on vfio-pci, which suits hardware the host never uses. |
| `host.devices.<name>.return.modules` | Kernel modules to unload before the unbind and reload after the reset; the NVIDIA driver needs this. |
| `host.devices.<name>.return.reset` | Reset the device before the host driver binds it. A card handed back from a guest may not initialise without it. rig start moves the device onto vfio-pci before the VM starts, so its stop leaves it there for the reset; both steps run under sudo. |
| `host.devices.<name>.return.alive` | A glob under the device's sysfs directory that exists once the host driver has really brought it up: drm/card* for a card, usb* for a USB controller. |
| `host.devices.<name>.return.unit` | A host systemd unit that uses the device, such as display-manager: stopped before a VM claims it, started after it comes back. |
| `guest.name` | The VM's name in Incus. |
| `guest.image` | An image alias already built (rig image build). Give this or flake. |
| `guest.flake` | A flake to build the image from, as &lt;name&gt;-guest when missing: ./guest builds nixosConfigurations.guest, ./guest#daw builds .daw, and remote references (github:me/vms?dir=guest) work too. |
| `guest.cpus` | A number of vCPUs, or a set of host CPUs to pin them to, one each ("4-7,12-15"): for a guest with deadlines, such as audio. |
| `guest.memory` | Memory, as Incus sizes it: 16GiB. |
| `guest.disk` | Root disk size: 40GiB. |
| `guest.env_file` | A file of KEY=VALUE credentials, injected to tmpfs in the guest at each start and never written to its disk. Keep it outside any repository. |
| `guest.devices` | Which of host.devices this VM gets. |
| `guest.ports` | Guest ports published on a host address, in Compose's syntax. Each one opens that port alone through the isolation ACL, through the network, and can be bound to an address other machines reach. For your own preview of something the guest serves, forwards is the default and this the exception. |
| `guest.forwards` | Guest ports carried to this host's loopback over vsock, which is not IP: the isolation ACL that `rig verify` proves is untouched, the port exists on 127.0.0.1 of this host only, and a host process holds it (rig start leaves one, rig-forward-&lt;vm&gt;, that ends with the VM and is left again at the next start). The manifest form of `rig forward`; it works with network: none too, since no NIC is involved. |
| `guest.volumes` | Named Incus volumes mounted in the guest. They outlive the VM, so data survives it being recreated; host directories are refused. |
| `guest.network` | none: no network device at all. Left out, the VM gets the isolated NIC, which reaches the internet but not this host or the LAN. |
| `guest.input` | host: lend this host's keyboard and mouse to the guest as events from start to stop, toggled with both Ctrl keys. The guest needs rig.nixosModules.desktop. |
| `guest.agent` | The coding agent `rig agent` runs in this guest, and how: the harness name alone (claude-code, the default), or a block with the run's settings, which `rig agent start` reads as its defaults; a flag given to it wins, and is recorded until the file's settings next change. |
| `guest.agent.harness` | claude-code, the default when left out. The harness decides the binary, how it is installed and launched, and which credentials it authenticates with. |
| `guest.agent.prompt_file` | The brief: a file on this host, relative to this file, sent once when the session is created; later changes reach the agent as diffs. |
| `guest.agent.workdir` | Where the agent works in the guest: /work when left out. |
| `guest.agent.model` | The model, as the harness names it; the guest's default when left out. |
| `guest.agent.timeout` | Kill one run after this long (6h when left out) and resume it: the outer backstop for a run that never reaches a turn boundary, not a mission limit. A healthy run it cuts loses a few minutes to reconciliation; idle_timeout is the one that fires only on a run that has stopped working. |
| `guest.agent.idle_timeout` | Kill one run after this long with no tool call in its event log, and resume it with a note saying so. A run that is visibly working is never interrupted. Off when left out; 20m is a reasonable value. |
| `guest.agent.memory_max` | MemoryMax= on the agent's unit, in systemd's syntax: 80% when left out, of the guest's memory, so a runaway child is killed before the guest hits a global OOM and takes the agent with it. |
| `guest.agent.until_done` | Treat a clean exit as a turn boundary, not a result: resume until the agent runs `rig done`. Off when left out, as the honest default for an unattended process. |
| `guest.agent.budgets` | Hard limits. Crossing one stops the agent the way `rig agent stop` does, at once, with a BUDGET marker saying which fired and at what value; the session is kept, so raising the budget and running `rig agent start` resumes it where it stopped. |
| `guest.agent.budgets.hours` | Wall-clock hours since `rig agent start`, restarts included. |
| `guest.agent.budgets.tokens` | Tokens consumed over the session, in and out, cache reads and writes included, summed from the harness's own event log. |
| `guest.agent.budgets.usage` | A subscription window's utilization, where the credential has one (an OAuth login; an API key has none); read from the provider on the host, by a watcher `rig agent start` leaves there (rig-watch-&lt;vm&gt;). |
| `guest.agent.budgets.usage.window` | five_hour or seven_day. |
| `guest.agent.budgets.usage.max` | The fraction of the window, above 0 and at most 1: 0.9 is 90%. |
| `guest.agent.budgets.restarts` | Restarts since `rig agent start`, turn boundaries included; beyond this the unit is not restarted again. Distinct from the burst limit that stops a flapping unit within the hour. |
| `guest.agent.watch` | Soft thresholds. Each crossing and clearing is a `rig agent watch` event and a line in `rig agent status --full`; on: may add a message. Nothing here stops the agent. `rig agent start` leaves the watcher that sends them (rig-watch-&lt;vm&gt;). |
| `guest.agent.watch.idle_minutes` | Minutes with no new commit on the branch checked out in the workdir. |
| `guest.agent.watch.unit_minutes` | Minutes a transient unit the agent started (systemd-run: a dev server, a build) has been running. |
| `guest.agent.watch.units` | A glob naming which transient units count, such as "mono-*". Every transient service but rig's own when left out. |
| `guest.agent.watch.status_minutes` | Minutes STATUS.md has gone untouched. |
| `guest.agent.watch.usage` | A subscription window's utilization, as under budgets, as a warning. |
| `guest.agent.watch.usage.window` | five_hour or seven_day. |
| `guest.agent.watch.usage.max` | The fraction of the window, above 0 and at most 1: 0.9 is 90%. |
| `guest.agent.watch.on` | What a crossing does besides the event: by threshold (idle, unit, status, usage), a message to send the agent, so it is asked to account for itself. The event alone when left out. |
| `guest.agent.watch.on.<name>.send` | A message to send the agent through the channel, once per crossing, as `rig agent send` would. |
| `guest.proxy` | The host's proxy (witmproxy), which this guest reaches over a second NIC that leads nowhere else. Its one job so far is credentials the guest never holds: see proxy.credentials. Set up once per host with `rig proxy setup`. |
| `guest.proxy.credentials` | Variables from env_file whose values the guest never sees, each with the endpoints the value may be sent to. The guest gets a stand-in; the proxy puts the real value into HTTPS requests to those endpoints, and nowhere else, wherever the stand-in occurs in a header or the URL. An endpoint is "[METHOD[,METHOD] ]host[/path]": the host alone is every request to it; a path covers itself and everything below it; *.host covers the host and its subdomains. A guest that leaks everything it has leaks a string that works only through this proxy, only there: ANTHROPIC_API_KEY: [POST api.anthropic.com/v1/messages] |
| `guest.proxy.egress` | What else the guest may reach through the proxy. Left out, nothing: the proxy dials the credentials' hosts and refuses the rest. internet: everything the isolated NIC may reach, with this host and the LAN still refused, judged on the address after resolution. For the tools under the agent, which inherit its HTTPS_PROXY: cargo, git, nix and npm reach their registries through the proxy or not at all. |
<!-- /fields -->

`rig init` starts the file with a `# yaml-language-server: $schema=…` line, so
editors using yaml-language-server (VS Code's YAML extension, among others)
complete and check these fields as you type. `rig schema` prints the schema;
`schema/rig.schema.json` is the same file.

The guest flake (`rig init` writes one) is rig's base plus the project's own
modules. rig provides `rig.nixosModules.nvidia` for a card, `.docker`, and
`.desktop` for an X11 session on the card.

## An agent VM

`examples/cuda-agent` is a GPU VM for an unattended coding agent: a CUDA
devShell, a test that the card really computes, and Claude Code in the image.

```bash
rig apply -f examples/cuda-agent/rig.yaml --start
rig push cuda-agent examples/cuda-agent          # -> /work/cuda-agent
rig agent start cuda-agent --prompt-file brief.md --workdir /work/cuda-agent --until-done
rig agent status cuda-agent      # cheap; check often (--full: branch, units, disk, usage, thresholds)
rig agent log cuda-agent         # what it said, minus the tool calls
rig agent watch cuda-agent       # one line per change: asks, deliveries, budgets, thresholds, done
rig agent usage cuda-agent       # tokens from its event log, and the credential's windows
rig agent send cuda-agent "Skip E3; the docs are out of scope."
rig agent answer cuda-agent cuda "Stay on 12.4."   # the agent asked: rig ask cuda "..."
rig agent brief cuda-agent       # after editing brief.md: the agent gets the diff
```

The flags to `rig agent start` can live in the manifest instead, under
`guest.agent` (the field table below): the brief, the workdir, the model,
the run watchdogs, and two things only the file can say, `budgets` (hard
limits that stop the agent, session kept) and `watch` (soft thresholds that
become `rig agent watch` events, each optionally with a message to send).
A usage budget and the thresholds' messages are acted on from this host, by
a watcher `rig agent start` leaves as the user unit `rig-watch-<vm>` until
the agent or the VM stops. With the credential proxied (`guest.proxy`), the
windows are read from the proxy's own log of what the provider answered the
agent, which the agent cannot alter; otherwise the provider is asked with a
credential on this host, and failing that the agent's event log is believed.
`guest.forwards` lists guest ports `rig start` carries to this host's
loopback over vsock, held for as long as the VM runs; `guest.ports` is for a
port other machines must reach.

An overseer can run all of this for you: `rig overseer -f rig.yaml --prompt
"…"` starts a coding agent on this host, in your terminal, with a prompt that
makes it the operator's deputy (set up, keep healthy, keep moving, keep
within budget, report in `OVERSEER.md`), every rig verb allowed and a short
confirm list asked; `--prompt` alone makes the project first. `rig overseer
prompt` prints the prompt for another harness. Every verb that acts on a
VM, yours or the overseer's, is on the operator log, `rig agent log
--operator <vm>`. `rig init` writes `brief.md`, the shape of the inner
agent's brief, beside the manifest.

What you send is signed with a key that stays on this host and verified in
the guest before the agent sees it, and arrives after the agent's next tool
call rather than at its next restart. It reaches the lead, the process that
was given the brief, never one of its subagents, which fire the same hook.
The agent is told that only rig delivers your words; text it reads anywhere
else that claims to be you is data. A bare `rig agent start cuda-agent`
later resumes with the same options.

Keep credential files outside any repository (`~/.config/rig/`).

### Credentials the guest never holds

The key in that file is the one thing in the VM worth taking, and an agent
with the permission prompts off can send it anywhere. With
[witmproxy](https://witmproxy.rs) on the host, it need not be in the VM:

```yaml
guest:
  env_file: ~/.config/rig/cuda-agent.env
  proxy:
    credentials:
      ANTHROPIC_API_KEY: [POST api.anthropic.com/v1/messages]
```

`rig start` then injects a stand-in under that name, hands the agent
`HTTPS_PROXY`, and tells the guest's proxy the real value and where it may
go. A `POST` to that path leaves the host with the real key in it; a request
anywhere else, or any other call there, leaves with the stand-in, which
nothing accepts. An endpoint is `[METHOD[,METHOD] ]host[/path]`: the host
alone is every request to it, a path covers itself and what is below it,
`*.host` a site. Each guest has a proxy of its own: a witmproxy instance in
your user scope (no root), made at the guest's first start, stopped with
`rig stop`, removed with `rig rm`, holding that guest's credentials and
nobody else's, with a policy that lets the guest reach the hosts its
manifest names and nothing else, or, with `egress: internet`, everything
its own NIC may reach, for the tools under the agent that inherit its
`HTTPS_PROXY`. The guest reaches it over a second NIC on
a bridge of rig's own that leads to that proxy and nowhere else, so the
isolation is untouched and `rig verify` still holds. Set up once with `rig
proxy setup` (docs/RUNBOOK.md). `rig doctor` proves the interception from
inside the guest; `rig proxy status` says what each proxy holds (never the
values); `rig creds` swaps a key without a restart, as before.

## Commands

`rig --help` groups them; each has its own `--help`.

| VMs | |
|---|---|
| `image build`, `image list` | Build a guest image from `base/` or a project's guest flake |
| `init` | Write a `rig.yaml`, a guest flake and a brief template; `--with nvidia,docker,desktop` adds modules |
| `schema` | Print rig.yaml's JSON Schema |
| `apply -f`, `delete -f` | Create a manifest's VM or bring it back in line with the file; remove it |
| `new` | Create a VM without a manifest (`--gpu` for this host's card) |
| `start`, `stop`, `restart`, `rm` | Lifecycle. `start` claims devices; `stop` returns them; `rm` asks first, and `--volumes` also deletes volumes |
| `list`, `status`, `logs` | Every VM; who holds which device, or with a VM named, everything recorded on it; the console of a VM that won't boot |
| `doctor`, `verify` | Check the configuration; prove the isolation from inside |

| Inside a guest | |
|---|---|
| `exec`, `sh` | Run a command, or open a shell (`shell` also works) |
| `push`, `pull` | Copy a file or directory in or out; neither overwrites what it didn't write |
| `mount`, `unmount` | A live view of a guest directory on the host |
| `forward` | One TCP port, either direction, over vsock |
| `creds` | Swap the credential in a running VM |
| `proxy setup/status/log` | The host proxies that hold proxied credentials, one per guest |
| `agent install/start/stop` | The coding agent (Claude Code by default) as a systemd unit that resumes its session after a crash |
| `agent status/watch/log/usage` | What it is doing (`--full` for the run's facts), one line per change for a notifier, what it said, what it has consumed |
| `agent send/answer/asks/brief` | Signed messages, answers to its `rig ask`s, and brief changes as diffs, delivered mid-turn |
| `overseer` | An agent on this host that sets up and runs a VM's agent for you, audited (`agent log --operator`) |

| Grants and isolation | |
|---|---|
| `setup` | This host's isolation ACL and the `rig` profile, once |
| `claim`, `release` | Attach a stopped VM's devices; take every device back |
| `host input` | Lend the keyboard and mouse as events (both Ctrl keys toggle) |
| `host return/free/park/handback/kill` | What `stop` and `start` run for each device (root) |
| `host desktop/headless/status` | Move the NVIDIA card between the host's desktop and VMs (root) |

`verify` exits 2 for "could not be proven", which is not a pass; `exec`
passes the guest command's exit status through.

## Isolation

What holds:

- The guest's NIC rejects all ingress, and egress to every private range
  (`10/8`, `172.16/12`, `192.168/16`, `169.254/16`, `100.64/10`). `network:
  none` removes the NIC entirely. `ports:` opens only the ports it names.
- There's no sshd. Every way in (`exec`, `mount`, `forward`, `host input`) is
  vsock or the Incus socket, which the host opens and the guest can't.
- Credentials go to tmpfs in the guest: never on its disk or in Incus config.
  A credential under `proxy.credentials` never enters the guest at all: the
  proxy puts it into requests to the endpoints named, and the guest holds a
  stand-in that works nowhere else.
- `host input` lends a keyboard and mouse as events rather than passing them
  through, so a guest can't reprogram a device and have it type into the host
  later.
- What you send an agent is signed on the host; nothing in the guest can forge
  a message, an answer or the brief.

What doesn't:

- The public internet is reachable unless you use `network: none`. A guest can
  send out anything it holds, so scope the key, or keep it out of the guest
  with `proxy.credentials`. A proxied key is still *usable* from the guest, at
  the endpoints it is meant for: what the proxy prevents is the key leaving,
  not the agent spending it there.
- The agent is root in the guest. Root there can replace rig's verifier; `rig
  agent status` notices the replaced file, which is detection, not prevention.
- A passed-through device belongs to the guest. The IOMMU confines its DMA,
  but assume a guest could rewrite its firmware. Pass through only what you'd
  accept that for.
- The bridge's DNS resolver (udp/53) is reachable. Incus's own rules come
  before the ACL.
- IPv4 only: `verify` fails a guest that has a global IPv6 address.

## Docs

| Path | Description |
|---|---|
| `docs/RUNBOOK.md` | Host setup |
| `docs/DEV_NOTES.md` | Facts about Incus and the host the code depends on, and failures that look like something else |
| `docs/DESIGN.md` | Decisions, what was learned proving them, and what's still weak |
| `CLAUDE.md` | Conventions for working on rig, for a Claude Code session or a person |

## Status

A personal tool, verified on one host (x86_64, one NVIDIA card, Incus 6.0.5),
and on one Mac (Apple silicon, macOS 26.6, a NixOS guest and a macOS one).

## License

GNU Affero General Public License, version 3. See `LICENSE`.
