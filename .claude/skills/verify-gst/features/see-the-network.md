# See the network

A user asks any machine what the network looks like, how packets go to each machine, and what is wrong. `gst status` lists it, `gst ping` measures it, and `gst log` tells what happened.

## Sub-features

- `status-list` lists every machine with its id, version, gst IP, and way.
- `status-verbose` adds the links and the traffic.
- `status-machine` shows one machine, asked through the network.
- `status-problems` lists links that are down under `Problems:`.
- `ping` measures the way that programs' packets take.
- `log` shows the log of this machine or of another one.

## How to get to it (user POV)

- Run `gst status`, `gst status -v`, or `gst status <machine>`.
- Run `gst ping <machine> [-c N] [-s BYTES] [-v]`.
- Run `gst log` or `gst log <machine>`.
- Open the page of `gst ui`; see [Web page](web-page.md).

## Driving it with lab

Preconditions:

- `$lab up --no-direct`, so that the way is always the relay.

- **List the machines.** `$lab gst a status` shows a with `-`, b with `relay`, and c with `relay via b`, each with a gst IP.
- **Show links and traffic.** `$lab gst a ping c -c 1`, then `$lab gst a status -v`, shows `a -> b` with the destination `host-b`, `c -> b` with the destination `-`, and a handshake with c `ago`.
- **Ask about a machine two hops away.** `$lab gst a status c` prints `gst IP:` and the link `c -> b` with `host-b`, which only c knows.
- **Name a machine in other ways.** `$lab gst a ping c.gst -c 1` and `$lab gst a ping C -c 1` print `reply from c (<gst IP>): relay via b, <time> ms`.
- **Ping with detail.** `$lab gst a ping c -c 2 -v` ends with `2 sent, 2 received, 0% lost`, then `SSH links: c answered via b` and `UDP path to c: off on this machine`.
- **Ping a large packet.** `$lab gst a ping c -c 1 -s 4000` gets a reply.
- **Ping an unknown machine.** `$lab gst a ping nobody -c 1` exits 1 with `nobody did not answer` and a hint that names `gst status`.
- **Read a log.** `$lab gst a log c` shows c's `daemon ready` and `link <id>: up in`, and contains neither `host-b` nor an address of b.
- **See a problem.** `$lab gst a add host-dead`, then `$lab until 30 'link to host-dead: down' a status`, lists it under `Problems:` with the last error.
- **Clear it.** `$lab gst a unlink host-dead`, and `$lab until-not 10 'Problems:' a status`.

## Gotchas

- Handshakes and traffic show `never` and `0 B` until something sends packets.
- `gst status` exits 0 even with problems; read the output.
- With `--no-direct` off, a and c go `direct` within seconds of the first packet, and the ways above differ.
