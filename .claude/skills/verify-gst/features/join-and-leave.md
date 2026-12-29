# Join and leave the network

A user adds a machine with the SSH destination they already use, and from then on every machine of the network lists it. They can drop a link, take a machine out for good, bring it back, or stop gst on it.

## Sub-features

- `add-new` adds a machine, or joins the network of the other one.
- `add-again` links to a machine already in the network, or changes a link's ssh options.
- `add-refused` says what is missing: an argument, a key, or `gst up` at the other end.
- `unlink` removes a link; the machine stays in the network, offline.
- `remove` takes a machine out for all, and tells it who did.
- `down-up` stops gst, and brings it back.

## How to get to it (user POV)

- Run `gst add <destination> [-- <ssh option>...]` on either machine.
- Run `gst unlink <destination>` on the machine that made the link.
- Run `gst remove <machine>` on any machine, itself included.
- Run `gst down` and `gst up` on the machine itself.

## Driving it with lab

Preconditions:

- `$lab up --bare`.
- `$lab gst a status` lists only a, and says `No links yet.`

- **Add a machine.** `$lab gst a add host-b` prints `Added b to the network: <gst IP>, b.gst.`
- **Join a network.** `$lab gst c add host-b` prints `Joined the network through b: <gst IP>, b.gst.`
- **See it from a third machine.** `$lab until 30 ' c ' a status` lists c, though a has no link to it.
- **Link to a known machine.** `$lab gst a add host-c` prints `c is already in the network; this machine now also links to it.`
- **Change ssh options.** `$lab gst a add host-b -- -p 22` prints `Changed this machine's link to host-b.`
- **Leave out the destination.** `$lab gst a add` exits 2 with `error: missing argument <destination>` and `usage:`.
- **Give a destination without a key.** `$lab gst a add nowhere` exits 1 with an `error:` about identity files and a `hint:` with `ssh-keygen`. `$lab gst a status -v` shows no link to it.
- **Unlink.** `$lab gst a unlink host-c`, then `$lab gst c unlink host-b`, print `Unlinked ...`. `$lab until 60 'c .*offline, seen ' b status` still lists c.
- **Link again.** `$lab gst c add host-b` prints `b is already in the network; ...`: c never left.
- **Remove a machine.** `$lab gst b remove c` prints `Removed c from the network.` `$lab until-not 30 ' c ' a status` no longer lists it, and `$lab until 30 'removed from the network by b' c status` shows that c knows.
- **Bring it back.** `$lab gst c add host-b` prints `Joined the network through b`, and `$lab until 30 ' c ' a status` lists it.
- **Leave.** `$lab gst a remove a` prints `This machine left the network.`, and `$lab until-not 30 ' a ' b status` no longer lists it.
- **Stop gst.** `$lab gst b down` prints `gst is down.` and `The network helper is removed.` `$lab gst b status` exits 1 with ``hint: start it with `gst up` ``, and `$lab root b 'ip link show gst0'` fails.
- **Add a machine that is down.** `$lab gst a add host-b` exits 1 with `gst is not up there` and the hint ``run `ssh -t host-b gst up` ``.
- **Start it.** `$lab gst b up` prints `gst is up. This machine is b`. `$lab until 60 ' b .*relay' a status` shows that the link of the step before connected by itself.

## Gotchas

- `gst add` watches the link for a few seconds only. On a slow machine it may print `Added the link to ... It connects in the background`: wait with `lab until`.
- After `gst down`, `gst up` alone leaves b off the network, because `lab up` stands in for `sudo`: run `$lab root b 'gst install --user tunnel'` as well.
- A removed machine keeps its gst IP and still lists itself; look for the sentence about the removal.
- Names match loosely: write `' c '` with its spaces, or the regex matches ids and versions.
