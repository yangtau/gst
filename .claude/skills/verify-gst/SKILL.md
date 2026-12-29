---
name: verify-gst
description: Drive the real gst CLI, daemon, and network helper on a disposable three-machine network (Linux containers with real sshd) and keep a transcript as proof. Use it to prove a change to gst works the way a user meets it - linking machines, `gst status`, `gst ping`, `.gst` names, direct and relayed traffic, exposed ports, `gst ui` - to reproduce a bug in them, or whenever unit tests alone do not show the behavior. Not for the iOS and Android apps or for what only macOS does.
---

# Verify gst

`scripts/lab` builds gst from this checkout and starts three containers, `a`, `b`, and `c`. Each runs a real sshd, the gst daemon, and the network helper, as a user's machine does. You run gst on them and read what a user would read. Commands below are relative to the root of the repository; call the script by its full path:

```sh
lab=$PWD/.claude/skills/verify-gst/scripts/lab
```

**Never run gst on this machine for a verification.** The developer's own gst daemon may run here, with real links, and `gst up`, `add`, `remove`, `subnet`, or `down` would change it and every machine of their network. Everything goes through `lab`.

`make test-integration` is the regression suite on the same image. Use it as well after a change to what it covers; use the lab to look at one behavior closely, to try what no test does, and to have output to show.

## Launch

```sh
$lab up                # a -> b <- c linked and on the network; UDP paths on, as users have them
$lab up --no-direct    # the same with GST_DIRECT=off: a and c always go "relay via b"
$lab up --bare         # gst up has run on all three, but there are no links: for `gst add`
```

Ready is the line `ready after Ns: run <id>`, some 10 seconds later: by then every machine has its `gst0` interface and, without `--bare`, `gst ping` works between a and c. If `up` fails it says why, keeps the logs, and removes what it started.

Two things must exist, and `up` prints the command for the one that is missing. Both change the developer's machine, so **ask before running them** (`integration/README.md` leaves them to the user):

- The container service. With Homebrew's Apple `container`, start it with the `--install-root` that `up` prints. Without it the service finds no plugins, restarts forever, and `container system start` hangs. If you started the service, `container system stop` puts it back; do not stop one that was already running.
- The sshd image, whose tag follows the files in `integration/sshd`. The build downloads Debian packages.

`go` need not be in `PATH`: the build then goes through `nix develop`.

## Doctor

```sh
$lab doctor
```

It changes nothing, and exits 1 if a line says `FAIL`. It checks that the containers answer, that each daemon is the gst that this run built, that each machine is on the network, and that the checkout has not changed since the build. Run it first whenever something looks off, and again before you call a result proof: after an edit, the lab still runs the old gst until `down` and `up`.

After `gst down` on a machine, doctor reports that machine as failed. That is right.

## Drive

```sh
$lab gst a status -v                              # gst on a, as its user
$lab until 60 '^reply from c .*direct ' a ping c -c 1    # poll gst on a until the output matches
$lab until-not 30 ' c ' a status                  # poll until gst succeeds and the output does not match
$lab sh a 'gst-it roundtrip c.gst:5999'           # any shell script as gst's user
$lab root a 'ping -c 2 c.gst'                     # as root
$lab start c 'gst-it echo-server 127.0.0.1:8080'  # in the background, until down
```

- They print the command's output and exit with its code. `gst` exits 0 for success, 1 for failed work, and 2 for a usage error.
- `until` takes an extended regular expression and matches stdout and stderr together. Use it for anything that happens in the background, never a fixed `sleep`.
- Machines are named `a`, `b`, and `c`. The ssh destinations are `host-a`, `host-b`, and `host-c`, and every machine can log in to every other. `host-dead` passes the checks of `gst add`, but nothing listens there, so its link stays down.
- `gst-it` is the network client and server of the integration tests: TCP and UDP echo, HTTP, DNS, throughput. `integration/ithelper/main.go` lists its commands. `gst-it call daemon.status` prints the daemon's state as JSON: use it to find out why something fails, not as proof of what a user sees.
- The image has no curl, dig, sudo, or systemd.
- `$lab proxy a` prints a SOCKS5 address on this machine's loopback whose connections leave from a and resolve `.gst` there. It is for `gst ui`: `curl -x "$($lab proxy a)" http://b.gst:8370/`.

Several runs can live side by side. With more than one, set `GST_VERIFY_RUN` to the id that your `up` printed; `$lab runs` lists them. Do not drive or remove a run that you did not start.

What to drive for each feature is in [`features/`](features/README.md).

## Evidence

Everything is in `/tmp/gst-verify/<run id>/evidence/` (`GST_VERIFY_DIR` replaces `/tmp/gst-verify`):

| File | What it holds |
| --- | --- |
| `transcript.txt` | every command of `lab`, with its time, stdout, stderr, and exit code, in order |
| `run.txt` | the commit, the uncommitted files in the build, the SHA-256 of gst, and the image |
| `a.log`, `b.log`, `c.log` | the logs of the daemon and the helper, written by `lab down` |
| `build.log` | the output of the build |

`/tmp` does not last; copy what must.

A proof:

- goes the user's way: `gst` commands, and ordinary traffic to `<machine>.gst`. It does not edit `config.json` or call the daemon's methods in place of a command.
- holds the state before, the action, and the state after.
- looks from a second machine. `gst` on the machine that acted says what it intends; the others show whether it happened.
- moves data where data is the point. A `running` in `gst expose` means that the listener is open, not that bytes arrive.
- covers the refusal as well as the success when the change touches one: the `error:`, the `hint:`, and the exit code.
- for a bug fix, shows the failure on the old commit too: `git worktree add` it, copy this skill into the worktree if it lacks it, and run its `lab up` there.

## Cleanup

```sh
$lab down
```

It writes the logs to the evidence, removes the run's three containers by name, stops its proxies, and deletes its keys and binaries. The evidence stays. Run it after a failed attempt too. Never remove containers by pattern or with a prune: others may belong to another run or to the developer.

## What the lab does for you, and a real machine does not

A result here says nothing about these:

- **Root.** `lab up` runs `gst install --user tunnel` as root directly. The question that `gst up` asks, its `sudo` command, and `--yes` are not exercised (`TestUpInstallsTheHelper` covers part).
- **The service.** `integration/sshd/systemctl` stands in for systemd: no start at login, and no restart after a crash.
- **SSH.** Keys, `authorized_keys`, `known_hosts`, and `~/.ssh/config` are written in advance; no agent, no passphrase.
- **Names.** Only the `/etc/hosts` way of resolving `.gst`, not systemd-resolved or macOS's `/etc/resolver`.
- **The network.** The three share one subnet without NAT or loss, so a direct path always works unless you block UDP.
- **macOS and phones.** The lab runs Linux only. `ios/README.md` and `android/README.md` say how to test the apps.
