# gst verification map

This directory is the maintained source for verifying what users do with gst. Read this index before driving, then use the file of the feature as the recipe.

## Baseline preconditions

- `$lab up` printed `ready`, with the options that the feature names, and `$lab doctor` exits 0. `lab` is `.claude/skills/verify-gst/scripts/lab`; see [SKILL.md](../SKILL.md).
- The machines are `a`, `b`, and `c`, with the links `a -> b` and `c -> b`, or no links with `--bare`.
- Never drive gst on this machine, or a run that you did not start.

## Driving conventions

- Start each recipe on a fresh run, or undo what the last one did: `up` takes seconds.
- Take commands literally, in order: later steps rely on earlier ones.
- Ids, gst IPs, and times differ between runs. Assert names, ways, states, and exit codes.
- Wait with `lab until` and `lab until-not`, never with a fixed sleep.

## Proof and skip reporting

- The transcript of the run is the proof; name the run id and the feature's ids with it.
- Prove a change to the network from a second machine.
- Report a step that cannot be reached with the command tried and the precondition that is missing. Do not report it as verified through another entry point.
- If a recipe fails because gst changed on purpose, update the recipe with the change; if not, it found a bug. Never weaken a step to make it pass.

## Feature entry contract

Each file starts with an H1 and one paragraph on what the user sees, then has exactly four H2s: `Sub-features`, `How to get to it (user POV)`, `Driving it with lab`, and `Gotchas`. `Driving it with lab` starts with `Preconditions:`, and each step pairs an action with its command and what it shows. Keep implementation out of the map.

## Features

- [Join and leave the network](join-and-leave.md): `gst add`, `unlink`, `remove`, `down`, `up`.
- [See the network](see-the-network.md): `gst status`, `ping`, `log`, and the problems they report.
- [Reach a machine](reach-a-machine.md): ping, TCP, and UDP to `<machine>.gst`, directly and relayed, and `gst subnet`.
- [Expose a port](expose-a-port.md): `gst expose` and `unexpose`.
- [Web page](web-page.md): `gst ui`.

Not mapped yet: `gst relay` (`TestNetRelay` in `integration/net_test.go` shows how to drive it), `gst name` as a rename that others see, the `sudo` question of `gst up`, upgrading gst (`TestDaemonRestartsAfterUpgrade`), macOS, and the phone apps.
