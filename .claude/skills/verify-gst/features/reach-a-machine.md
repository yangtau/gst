# Reach a machine

Any program reaches any machine of the network at `<machine>.gst`, with ping, TCP, or UDP and without setup. Traffic goes directly over UDP when it can, falls back to the SSH links when it cannot, and returns to the direct way by itself.

## Sub-features

- `names` resolves `<machine>.gst` for every program.
- `protocols` carries ICMP, TCP, and UDP between machines without a link of their own.
- `direct` moves traffic to a direct path.
- `fallback` keeps traffic going over the links while UDP is blocked, and returns.
- `subnet` moves the whole network to another subnet.

## How to get to it (user POV)

- Use `<machine>.gst` in any program.
- Use a machine's gst IP, as `gst status` shows it.
- Run `gst subnet` or `gst subnet <cidr>`.

## Driving it with lab

Preconditions:

- `$lab up`.

- **Resolve a name.** `$lab root a 'getent hosts c.gst'` prints c's gst IP, the one in `$lab gst c status c`.
- **Ping.** `$lab root a 'ping -c 2 c.gst'` loses nothing.
- **TCP.** `$lab start c 'gst-it echo-server 0.0.0.0:7000'`, then `$lab sh c 'until nc -z 127.0.0.1 7000; do sleep 0.2; done'` and `$lab sh a 'gst-it roundtrip -conns 4 c.gst:7000'`, which exits 0 only if every payload came back intact.
- **UDP.** `$lab start c 'gst-it udp-echo 0.0.0.0:7001'`, then `$lab sh a 'gst-it udp c.gst:7001 hello'` prints `reply:hello`.
- **Go direct.** `$lab until 30 '^reply from c .*direct ' a ping c -c 1`. `$lab gst a status` shows c as `direct`.
- **Block UDP.** `$lab root a 'for t in iptables ip6tables; do $t -A INPUT -p udp -i eth0 -j DROP; $t -A OUTPUT -p udp -o eth0 -j DROP; done'`
- **Fall back.** `$lab until 60 '^reply from c .*relay via b,' a ping c -c 1` succeeds within seconds, and `$lab sh a 'gst-it roundtrip c.gst:7000'` still exits 0.
- **Return.** `$lab root a 'for t in iptables ip6tables; do $t -F; done'`, then `$lab until 90 '^reply from c .*direct ' a ping c -c 1`.
- **Show the subnet.** `$lab gst a subnet` prints the prefix that holds the gst IPs of `gst status`.
- **Refuse a bad subnet.** `$lab gst a subnet nonsense` exits 2 with `usage:`.
- **Move the network.** `$lab gst a subnet 172.30.0.0/16` prints `The subnet is 172.30.0.0/16.` `$lab until 30 'gst IP: 172\.30\.' c status c` shows that c followed, and `$lab until 40 '^reply from c \(172\.30\.' a ping c -c 1` that packets do too.

## Gotchas

- Block both `iptables` and `ip6tables`: the containers have IPv6 addresses, and gst takes that way when only IPv4 is blocked.
- Limit the rules to `eth0`, or they also drop the UDP that programs send through `gst0`.
- A direct path needs traffic to start and closes when idle, so `gst status` may show `relay` on a quiet network. That is right; ping first.
- `relay via b` goes along the SSH links. `relay via b over UDP` is another way, which needs `gst relay on`.
- gst picks its subnet at random. If it picked the one that a step sets, choose another.
