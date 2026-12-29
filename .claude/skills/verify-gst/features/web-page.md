# Web page

`gst ui` shows the network in a web page that every machine of the network can open. It prints an address whose secret part the page needs, changes nothing, and serves until interrupted.

## Sub-features

- `ui-serve` prints the address and serves on the gst IP only.
- `ui-secret` gives the state only to holders of the secret.
- `ui-machines` shows the machines, links, exposed ports, and problems.

## How to get to it (user POV)

- Run `gst ui [--port N]` and open the address it prints, on this machine or another one of the network.

## Driving it with lab

Preconditions:

- `$lab up`.

- **Start it.** `$lab start b 'gst ui --port 8370 >~/ui.out 2>&1'`, then `$lab sh b 'until grep -q "#" ~/ui.out; do sleep 0.2; done; cat ~/ui.out'` prints `gst ui: http://b.gst:8370/#<secret>`. Keep the secret: `secret=$($lab sh b 'sed -n "s/.*#//p" ~/ui.out')`.
- **Open the page from another machine.** `$lab sh a 'gst-it http GET http://b.gst:8370/'` prints `200` and the HTML with `<title>gst</title>`.
- **Read the state as the page does.** `$lab sh a "gst-it http GET http://b.gst:8370/api/state $secret"` prints `200` and JSON with a, b, and c.
- **Try without the secret.** `$lab sh a 'gst-it http GET http://b.gst:8370/api/state'` prints `401`.
- **Try beside the network.** `$lab sh b 'nc -z -w 2 127.0.0.1 8370'` exits 1.
- **Look at it.** `$lab proxy a` prints a proxy address. Give it to a browser of your own, with a profile of its own, that resolves names at the proxy (Chromium: `--proxy-server=socks5://127.0.0.1:<port> --user-data-dir=<new directory>`), and open the printed address. `#summary` reads `3 machines`, `#machines` has a row for each machine, and the button `[data-id="<id>"]` of a row opens its links and ports. Save a screenshot in the evidence directory.

## Gotchas

- A change to `internal/cli/ui` needs a new run: the page is embedded in gst.
- The page answers only to `<name>.gst` and the gst IP. Through a plain port forward to `127.0.0.1` it says 403, so use the proxy.
- Without the proxy, the developer's own gst may resolve `b.gst` on this machine to a machine of theirs.
- HTTP answers prove the server, not the page: `app.js` draws everything. If no browser is at hand, report `ui-machines` as not seen.
- Do not use the developer's own browser profile for this without asking.
