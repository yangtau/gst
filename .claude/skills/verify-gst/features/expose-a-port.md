# Expose a port

A user makes a service that listens only on its own machine, on a loopback port or a Unix socket, reachable by the other machines at `<machine>.gst:<port>`, and nowhere else.

## Sub-features

- `expose-tcp` exposes a loopback TCP port, under its own number or another.
- `expose-udp` exposes a UDP port; TCP and UDP can share a number.
- `expose-unix` exposes a Unix stream socket.
- `expose-list` lists the ports with their state.
- `expose-refused` refuses a second target for a port that is taken.
- `unexpose` stops one protocol of a port, and leaves the other.
- `expose-restart` keeps the rules when gst restarts.

## How to get to it (user POV)

- Run `gst expose <target> [--port <port>] [--udp]` on the machine with the service.
- Run `gst expose` there, or `gst status <machine>` anywhere, for the list.
- Run `gst unexpose <port> [--udp]`.

## Driving it with lab

Preconditions:

- `$lab up`.
- Services on c that only c can reach: `$lab start c 'gst-it echo-server 127.0.0.1:8080'`, `$lab start c 'gst-it udp-echo 127.0.0.1:8080'`, and `$lab start c 'gst-it echo-server unix:///tmp/service.sock'`.
- `$lab sh c 'until nc -z 127.0.0.1 8080 && test -S /tmp/service.sock; do sleep 0.2; done'` returns.
- `$lab sh a 'gst-it roundtrip c.gst:8080'` fails: nothing is exposed yet.

- **Start empty.** `$lab gst c expose` prints `No exposed ports.`
- **Expose TCP.** `$lab gst c expose 8080 --port 5999` prints a row with `tcp`, `5999`, `tcp://127.0.0.1:8080`, and `running`.
- **Expose UDP on the same port.** `$lab gst c expose 8080 --port 5999 --udp` prints a `udp` row, `running`.
- **Expose a Unix socket.** `$lab gst c expose unix:///tmp/service.sock --port 6000` prints a row, `running`.
- **Use them from another machine.** `$lab sh a 'gst-it roundtrip -conns 4 c.gst:5999 c.gst:6000'` exits 0, and `$lab sh a 'gst-it udp c.gst:5999 hello'` prints `reply:hello`.
- **Try c's own address.** `$lab sh a 'nc -z -w 2 $(sed -n "/^Host host-c$/{n;s/.*HostName //p;}" ~/.ssh/config) 5999'` exits 1: only the gst IP listens.
- **Refuse another target.** `$lab gst c expose 9090 --port 5999` exits 1 with `already exposed, with another target` and a hint that names `gst unexpose 5999`.
- **See it from elsewhere.** `$lab gst a status c` lists all three.
- **Restart gst.** `$lab root c 'pkill -KILL -u tunnel -f "gst daemon"'`, `$lab gst c up`, then `$lab sh a 'for i in $(seq 40); do gst-it roundtrip c.gst:5999 && exit; sleep 1; done; exit 1'` exits 0.
- **Stop UDP only.** `$lab gst c unexpose 5999 --udp` prints `Unexposed udp/5999.` `$lab sh a 'gst-it udp c.gst:5999 hello'` fails with `no reply`, and `$lab sh a 'gst-it roundtrip c.gst:5999'` still exits 0.
- **Stop TCP.** `$lab gst c unexpose 5999` prints `Unexposed tcp/5999.` `$lab sh a 'nc -z -w 2 c.gst 5999'` exits 1.

## Gotchas

- `running` means that gst listens. A target that is not there shows `running` too, and connections to it close at once: prove it with `gst-it roundtrip`.
- After a restart, the first connection can take up to 20 seconds, while the machines shake hands again.
- `gst-it udp` tries for 5 seconds before it says `no reply`.
