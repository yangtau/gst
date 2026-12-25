package mesh

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yangtau/ssh-tunnel/internal/config"
	"github.com/yangtau/ssh-tunnel/internal/direct"
	"github.com/yangtau/ssh-tunnel/internal/wire"
)

// loopback is a network of the loopback address alone, where the routes
// decide.
var loopback = direct.Network{Addresses: func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("127.0.0.1")} }}

// enableDirect lets nodes use UDP paths on the loopback interface, and
// puts them on the virtual network; it returns what each receives.
func enableDirect(t *testing.T, nodes ...*Node) map[*Node]*inbox {
	t.Helper()
	boxes := map[*Node]*inbox{}
	for _, n := range nodes {
		boxes[n] = &inbox{}
		n.HandlePackets(boxes[n].handle)
		n.EnableDirect(t.Context(), loopback)
	}
	return boxes
}

func hasDirect(n *Node, id string) bool {
	return n.packetPeer(id).direct.Load() != nil
}

// goDirect sets up a UDP path between a and b, which reach each other.
func goDirect(t *testing.T, a, b *Node) {
	t.Helper()
	aID, bID := a.Self().ID, b.Self().ID
	waitFor(t, "one reaches the other", func() bool { n, _ := findTopo(a.Topology(), bID); return n.Reachable })
	a.tryDirect(bID)
	waitFor(t, "the path runs", func() bool { return hasDirect(a, bID) && hasDirect(b, aID) })
}

// wg makes a packet that looks like WireGuard's, as UDP paths only carry
// those.
func wg(text string) []byte { return append([]byte{4}, text...) }

// Traffic between two nodes sets up a UDP path: packets go along the
// links first, then over UDP, and along the links again when it ends.
func TestDirectPath(t *testing.T) {
	a, b := newNode(t, "a"), newNode(t, "b")
	boxes := enableDirect(t, a, b)
	linkUp(t, a, b)
	waitFor(t, "a sees b", func() bool { n, _ := findTopo(a.Topology(), nid("b")); return n.Reachable })

	a.SendPacket(nid("b"), wg("first"))
	waitFor(t, "the first packet arrives", func() bool { return boxes[b].has(nid("a"), string(wg("first"))) })
	waitFor(t, "the path runs on a", func() bool { return hasDirect(a, nid("b")) })
	waitFor(t, "the path runs on b", func() bool { return hasDirect(b, nid("a")) })
	if got := a.PacketWay(nid("b")); got != wire.WayDirect {
		t.Fatalf("path = %q", got)
	}
	node, _ := findTopo(a.Topology(), nid("b"))
	if !node.Direct {
		t.Fatal("the topology does not show the path")
	}
	// A path is no link: only the SSH link counts.
	if links := a.Topology().Links; len(links) != 1 {
		t.Fatalf("links = %+v", links)
	}

	a.SendPacket(nid("b"), wg("over udp"))
	waitFor(t, "the packet arrives over UDP", func() bool { return boxes[b].has(nid("a"), string(wg("over udp"))) })
	b.SendPacket(nid("a"), wg("back over udp"))
	waitFor(t, "the packet arrives over UDP on the side that offered", func() bool { return boxes[a].has(nid("b"), string(wg("back over udp"))) })

	a.packetPeer(nid("b")).direct.Load().Close()
	waitFor(t, "the path ends on b", func() bool { return !hasDirect(b, nid("a")) })
	waitFor(t, "the path ends on a", func() bool { return !hasDirect(a, nid("b")) })
	a.SendPacket(nid("b"), wg("back on ssh"))
	waitFor(t, "the packet arrives along the link", func() bool { return boxes[b].has(nid("a"), string(wg("back on ssh"))) })
	// A path closed on purpose is no failure.
	if waiting(a, nid("b")) || waiting(b, nid("a")) {
		t.Fatal("waiting after a path was closed")
	}
}

// waiting reports whether n holds off trying node id again.
func waiting(n *Node, id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return time.Now().Before(n.directWaits[id].next)
}

// A path that carries nothing ends, and traffic finds one again at once.
func TestIdleDirectPathEnds(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	a.directIdle, c.directIdle = 300*time.Millisecond, 300*time.Millisecond
	boxes := enableDirect(t, a, c)
	linkUp(t, a, c)
	goDirect(t, a, c)
	waitFor(t, "the path ends at both ends", func() bool { return !hasDirect(a, nid("c")) && !hasDirect(c, nid("a")) })

	a.SendPacket(nid("c"), wg("again"))
	waitFor(t, "the packet arrives", func() bool { return boxes[c].has(nid("a"), string(wg("again"))) })
	waitFor(t, "traffic finds a path again", func() bool { return hasDirect(a, nid("c")) && hasDirect(c, nid("a")) })
}

// An idle path that is the only way to a node stays.
func TestIdleDirectPathWithoutLinksStays(t *testing.T) {
	a, b, c := newNode(t, "a"), newNode(t, "b"), newNode(t, "c")
	a.directIdle, c.directIdle = 300*time.Millisecond, 300*time.Millisecond
	enableDirect(t, a, c)
	ab, cb := linkUp(t, a, b), linkUp(t, c, b)
	goDirect(t, a, c)
	// Traffic keeps the path until the links are gone.
	busy := make(chan struct{})
	go func() {
		for {
			select {
			case <-busy:
				return
			case <-time.After(50 * time.Millisecond):
				a.SendPacket(nid("c"), wg("busy"))
				c.SendPacket(nid("a"), wg("busy"))
			}
		}
	}()
	ab.cut()
	cb.cut()
	ab.wait(t)
	cb.wait(t)
	waitFor(t, "a loses b", func() bool { n, _ := findTopo(a.Topology(), nid("b")); return !n.Reachable })
	waitFor(t, "c loses b", func() bool { n, _ := findTopo(c.Topology(), nid("b")); return !n.Reachable })
	close(busy)
	time.Sleep(3 * a.directIdle)
	if !hasDirect(a, nid("c")) || !hasDirect(c, nid("a")) {
		t.Fatal("the only way to the node ended")
	}
}

// Two nodes that have no link between them get a path too, and the
// node between them sees no sign of it.
func TestDirectPathAcrossTheMesh(t *testing.T) {
	a, b, c := newNode(t, "a"), newNode(t, "b"), newNode(t, "c")
	boxes := enableDirect(t, a, c)
	linkUp(t, a, b)
	linkUp(t, c, b)
	goDirect(t, a, c)
	a.SendPacket(nid("c"), wg("hello"))
	waitFor(t, "the packet arrives", func() bool { return boxes[c].has(nid("a"), string(wg("hello"))) })
	if n, _ := findTopo(a.Topology(), nid("c")); !n.Direct || len(n.Route) != 3 {
		t.Fatalf("a sees c as %+v", n)
	}
	if n, _ := findTopo(b.Topology(), nid("a")); n.Direct {
		t.Fatal("b has a path")
	}
}

// When the machine between two nodes goes away, as when it sleeps, their
// UDP path carries on: they are in the network still.
func TestDirectPathOutlivesSSH(t *testing.T) {
	a, b, c := newNode(t, "a"), newNode(t, "b"), newNode(t, "c")
	boxes := enableDirect(t, a, c)
	ab, cb := linkUp(t, a, b), linkUp(t, c, b)
	goDirect(t, a, c)

	ab.cut()
	cb.cut()
	ab.wait(t)
	cb.wait(t)
	waitFor(t, "a loses b", func() bool { n, _ := findTopo(a.Topology(), nid("b")); return !n.Reachable })
	if !hasDirect(a, nid("c")) || !hasDirect(c, nid("a")) {
		t.Fatal("the path ended with the SSH links")
	}
	a.SendPacket(nid("c"), wg("hello"))
	waitFor(t, "the packet arrives", func() bool { return boxes[c].has(nid("a"), string(wg("hello"))) })
	if n, _ := findTopo(a.Topology(), nid("c")); !n.Online() || n.Reachable {
		t.Fatalf("a sees c as %+v", n)
	}
}

// A new identity is a new node: the other end knows its UDP paths by
// the old one, so they end at once.
func TestANewIdentityEndsDirect(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	enableDirect(t, a, c)
	linkUp(t, a, c)
	goDirect(t, a, c)
	a.SetNet(&wire.NodeNet{Address: "10.0.0.1"})

	a.Configure(&config.Node{ID: nid("n"), Name: "a"})
	waitFor(t, "the path ends at both ends", func() bool { return !hasDirect(a, nid("c")) && !hasDirect(c, nid("a")) })
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.net != nil {
		t.Fatalf("the new identity took the old one's place in the network: %+v", a.net)
	}
}

// Removing a node ends the UDP paths to it.
func TestRemovingANodeEndsDirect(t *testing.T) {
	a, b, c := newNode(t, "a"), newNode(t, "b"), newNode(t, "c")
	enableDirect(t, a, c)
	linkUp(t, a, b)
	linkUp(t, c, b)
	goDirect(t, a, c)

	if _, err := b.Remove("c"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the path ends", func() bool { return !hasDirect(a, nid("c")) && !hasDirect(c, nid("a")) })
	a.SendPacket(nid("c"), wg("hello"))
	a.mu.Lock()
	tries := len(a.directTries)
	a.mu.Unlock()
	if tries != 0 {
		t.Fatal("a tries a path to a removed machine")
	}
	if _, err := a.serveOffer(t.Context(), nid("c"), wire.DirectOffer{}); err == nil {
		t.Fatal("a answered a removed machine")
	}
}

// When both nodes offer at the same time, one path results.
func TestDirectOffersCross(t *testing.T) {
	a, b := newNode(t, "a"), newNode(t, "b")
	boxes := enableDirect(t, a, b)
	linkUp(t, a, b)
	waitFor(t, "they see each other", func() bool {
		x, _ := findTopo(a.Topology(), nid("b"))
		y, _ := findTopo(b.Topology(), nid("a"))
		return x.Reachable && y.Reachable
	})
	go a.tryDirect(nid("b"))
	go b.tryDirect(nid("a"))
	waitFor(t, "the path runs", func() bool { return hasDirect(a, nid("b")) && hasDirect(b, nid("a")) })
	time.Sleep(200 * time.Millisecond)
	a.SendPacket(nid("b"), wg("hello"))
	waitFor(t, "the packet arrives", func() bool { return boxes[b].has(nid("a"), string(wg("hello"))) })
}

// probeOf makes a probe of the try with token, a byte repeated, as the
// other node would send it; works says that the pair of addresses works.
func probeOf(token byte, works bool) []byte {
	probe := append([]byte{0x11}, bytes.Repeat([]byte{token}, 16)...)
	probe = append(probe, make([]byte, 8+8+18)...)
	if works {
		return append(probe, 1)
	}
	return append(probe, 0)
}

// A node takes packets on a path, and sends on it, once the two nodes
// confirmed it to each other, and not before: a probe of the other node
// proves no path. The other node's word that its probe was answered does,
// though this node's own probes found nothing.
func TestPathNeedsBothNodes(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	boxes := enableDirect(t, c)
	linkUp(t, a, c)
	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	// The other node's side of the try, which never answers c's probes.
	if _, err := c.serveOffer(t.Context(), nid("a"), wire.DirectOffer{Token: strings.Repeat("ab", 16), Addresses: []string{other.LocalAddr().String()}}); err != nil {
		t.Fatal(err)
	}
	to := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: c.udp.Stats().Port}
	other.WriteToUDP(probeOf(0xab, false), to)
	for range 5 {
		other.WriteToUDP(wg("early"), to)
		time.Sleep(20 * time.Millisecond)
	}
	if boxes[c].has(nid("a"), string(wg("early"))) || hasDirect(c, nid("a")) {
		t.Fatal("c took a path that nothing confirmed")
	}
	other.WriteToUDP(probeOf(0xab, true), to)
	waitFor(t, "the path runs on c", func() bool { return hasDirect(c, nid("a")) })
	waitFor(t, "the packet arrives", func() bool {
		other.WriteToUDP(wg("confirmed"), to)
		return boxes[c].has(nid("a"), string(wg("confirmed")))
	})
}

// An offer that crossed this node's, and arrives once the path runs, leaves
// the path alone: the other node answers on it, so it gave up its own
// offer, and taking it would end the path for one that never comes up.
func TestStaleOfferLeavesThePath(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	enableDirect(t, a, c)
	linkUp(t, a, c)
	goDirect(t, a, c)
	running := c.packetPeer(nid("a")).direct.Load()
	waitFor(t, "a answers on the path", running.Answering)

	given, err := a.udp.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	given.Close()
	if _, err := c.serveOffer(t.Context(), nid("a"), given.Offer()); err == nil {
		t.Fatal("c took an offer while its path runs")
	}
	if c.packetPeer(nid("a")).direct.Load() != running || !running.Answering() {
		t.Fatal("the path that runs ended")
	}
}

// A node with UDP paths off refuses, and the other waits before it tries
// again. Packets take the links all the same.
func TestDirectOffOnTheOtherSide(t *testing.T) {
	a, b := newNode(t, "a"), newNode(t, "b")
	enableDirect(t, a)
	var atB inbox
	b.HandlePackets(atB.handle)
	linkUp(t, a, b)
	waitFor(t, "a sees b", func() bool { n, _ := findTopo(a.Topology(), nid("b")); return n.Reachable })
	a.SendPacket(nid("b"), wg("hello"))
	waitFor(t, "a holds off", func() bool { return waiting(a, nid("b")) })
	waitFor(t, "the packet arrives", func() bool { return atB.has(nid("a"), string(wg("hello"))) })
	if hasDirect(a, nid("b")) {
		t.Fatal("a path without the other side")
	}
}

// A node off the virtual network neither asks for a path nor takes one.
func TestDirectNeedsTheNetwork(t *testing.T) {
	a := newNode(t, "a")
	a.EnableDirect(t.Context(), loopback)
	if _, err := a.serveOffer(t.Context(), nid("b"), wire.DirectOffer{}); err == nil {
		t.Error("answered off the network")
	}
	a.tryDirect(nid("b"))
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.directTries) != 0 {
		t.Error("tried a path off the network")
	}
}

func TestDirectOfferInvalid(t *testing.T) {
	a := newNode(t, "a")
	a.HandlePackets(func(string, []byte) {})
	if _, err := a.serveOffer(t.Context(), nid("b"), wire.DirectOffer{}); err == nil {
		t.Error("answered with UDP paths off")
	}
	enableDirect(t, a)
	if _, err := a.serveOffer(t.Context(), nid("a"), wire.DirectOffer{}); err == nil {
		t.Error("answered an offer from itself")
	}
}

// Addresses of the virtual network are no way to a node.
func TestAddressesOfTheNetworkAreSkipped(t *testing.T) {
	a := newNode(t, "a")
	addr := netip.MustParseAddr("10.99.0.7")
	if a.inSubnet(addr) {
		t.Fatal("without a subnet, no address is in it")
	}
	a.SetSubnet("10.99.0.0/16", true)
	waitFor(t, "the subnet decides", func() bool {
		return a.inSubnet(addr) && !a.inSubnet(netip.MustParseAddr("192.0.2.1"))
	})
}

// A node reports the addresses of a path, and what both ends did to set
// it up.
func TestDirectReport(t *testing.T) {
	a, b, c := newNode(t, "a"), newNode(t, "b"), newNode(t, "c")
	enableDirect(t, a, c)
	linkUp(t, a, b)
	linkUp(t, c, b)
	goDirect(t, a, c)

	var r wire.DirectReport
	waitFor(t, "the report of the path", func() bool {
		var err error
		r, err = a.DirectReport(t.Context(), "c")
		return err == nil && r.Path != nil && !r.Trying && len(r.Peer.Events) > 0 && slices.ContainsFunc(r.Peer.Events, hasText("up: ")) && slices.ContainsFunc(r.Local.Events, hasText("up: "))
	})
	if r.PeerError != "" || r.Path.Local == "" || r.Path.Remote == "" {
		t.Fatalf("report %+v", r)
	}
	opener, other := r.Local.Events, r.Peer.Events
	if !slices.ContainsFunc(opener, hasText("offering")) {
		opener, other = other, opener // c offered.
	}
	for _, want := range []string{"offering", "the answer offers", "both sides know that it works", "up: using "} {
		if !slices.ContainsFunc(opener, hasText(want)) {
			t.Fatalf("the offering side's trace lacks %q: %v", want, opener)
		}
	}
	for _, want := range []string{"offer over SSH", "answering with", "probe from", "up: using "} {
		if !slices.ContainsFunc(other, hasText(want)) {
			t.Fatalf("the answering side's trace lacks %q: %v", want, other)
		}
	}

	if _, err := a.DirectReport(t.Context(), "a"); err == nil {
		t.Fatal("a report on this machine")
	}
}

func hasText(text string) func(wire.DirectEvent) bool {
	return func(e wire.DirectEvent) bool { return strings.Contains(e.Text, text) }
}

// A packet that UDP cannot send takes the links, as one too long for UDP.
func TestPacketsThatUDPCannotSend(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	boxes := enableDirect(t, a, c)
	linkUp(t, a, c)
	goDirect(t, a, c)
	big := wg(strings.Repeat("x", 65520)) // more than a UDP packet holds, not than a stream does
	a.SendPacket(nid("c"), big)
	waitFor(t, "the packet arrives", func() bool { return boxes[c].has(nid("a"), string(big)) })
	if got := a.packetPeer(nid("c")).writeErrors.Load(); got != 1 {
		t.Fatalf("%d write errors", got)
	}
	r, err := a.DirectReport(t.Context(), "c")
	if err != nil || r.Stats.WriteErrors != 1 || r.Stats.Port == 0 {
		t.Fatalf("report: %+v, %v", r.Stats, err)
	}
}

// New addresses on the same network end the wait after failures, a
// running path measures again, on both sides, and the daemon hears of
// them; the links stay.
func TestAddressesChange(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	enableDirect(t, a, c)
	l := linkUp(t, a, c)
	goDirect(t, a, c)
	a.backOff(nid("gone"))

	moved, readdressed := a.Moved(), a.Readdressed()
	a.addressesChanged(t.Context(), direct.Change{Heard: true, Families: "IPv6"})
	select {
	case <-readdressed:
	default:
		t.Fatal("Readdressed does not tell of it")
	}
	a.mu.Lock()
	waits := len(a.directWaits)
	a.mu.Unlock()
	if waits != 0 {
		t.Fatalf("%d waits left", waits)
	}
	waitFor(t, "c hears of it", func() bool {
		r, err := c.DirectReport(t.Context(), "a")
		return err == nil && slices.ContainsFunc(r.Local.Events, func(e wire.DirectEvent) bool {
			return strings.HasPrefix(e.Text, "update over SSH")
		})
	})
	if !hasDirect(a, nid("c")) || !hasDirect(c, nid("a")) {
		t.Fatal("the path ended")
	}
	select {
	case <-moved:
		t.Fatal("Moved tells of a move that did not happen")
	case err := <-l.done:
		t.Fatalf("the link ended: %v", err)
	default:
	}
}

// Moving to another network ends the links, the UDP paths, and the wait
// after failures, and tells the daemon; a new link then finds a path
// again, on new sockets.
func TestMoving(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	boxes := enableDirect(t, a, c)
	l := linkUp(t, a, c)
	goDirect(t, a, c)
	a.backOff(nid("gone"))
	old := a.transport()

	moved := a.Moved()
	udp := a.startOver(t.Context(), loopback, old)
	if udp == nil || udp == old || a.transport() != udp {
		t.Fatalf("transport %p, was %p", udp, old)
	}
	t.Cleanup(udp.Close)
	select {
	case <-moved:
	default:
		t.Fatal("Moved did not tell")
	}
	select {
	case <-a.Moved():
		t.Fatal("Moved tells of a move that did not happen")
	default:
	}
	if err := l.wait(t); err == nil || !strings.Contains(err.Error(), "moved to another network") {
		t.Fatalf("the link ended with %v", err)
	}
	waitFor(t, "the path ends on both sides", func() bool { return !hasDirect(a, nid("c")) && !hasDirect(c, nid("a")) })
	a.mu.Lock()
	waits := len(a.directWaits)
	a.mu.Unlock()
	if waits != 0 {
		t.Fatalf("%d waits left", waits)
	}

	linkUp(t, a, c)
	goDirect(t, a, c)
	a.SendPacket(nid("c"), wg("after the move"))
	waitFor(t, "the packet arrives", func() bool { return boxes[c].has(nid("a"), string(wg("after the move"))) })
}

func TestDirectUpdateInvalid(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	enableDirect(t, a, c)
	linkUp(t, a, c)
	if _, err := a.serveUpdate(t.Context(), nid("c"), wire.DirectOffer{}); err != nil {
		t.Errorf("an update without a path: %v", err)
	}
	goDirect(t, a, c)
	if _, err := a.serveUpdate(t.Context(), nid("c"), wire.DirectOffer{Token: "00"}); err == nil {
		t.Error("took the update of another path")
	}
}

// The trace keeps the latest events.
func TestTraceKeepsTheLatest(t *testing.T) {
	a := newNode(t, "a")
	for i := range maxTrace + 10 {
		a.trace("x", "event %d", i)
	}
	events := a.directTrace["x"]
	if len(events) != maxTrace || events[0].Text != "event 10" || events[maxTrace-1].Text != "event 209" {
		t.Fatalf("%d events, from %q", len(events), events[0].Text)
	}
}

// A new try keeps the one before, which says how it ended, and a sleep of
// the machine shows in every trace.
func TestTraceKeepsTheTryBefore(t *testing.T) {
	a, c := newNode(t, "a"), newNode(t, "c")
	enableDirect(t, a, c)
	a.trace(nid("c"), "fell silent")
	a.mu.Lock()
	_, try := a.startDirect(nid("c"), true)
	a.mu.Unlock()
	a.endDirect(nid("c"), try)
	a.trace(nid("c"), "offering")
	a.slept(9800 * time.Millisecond)

	got := a.traceOf(nid("c"))
	if len(got.Previous) != 1 || got.Previous[0].Text != "fell silent" {
		t.Fatalf("the try before: %v", got.Previous)
	}
	if len(got.Events) != 2 || got.Events[0].Text != "offering" || got.Events[1].Text != "this machine slept for 9.8s" {
		t.Fatalf("the latest try: %v", got.Events)
	}
}

func TestSleptFor(t *testing.T) {
	last := time.Now()
	if d := sleptFor(last, last.Add(time.Second)); d != 0 {
		t.Fatalf("awake: slept for %s", d)
	}
}

// reachedAt is a link's connection that knows the address it reached the
// other machine at, as the connection of sshconn.Link does.
type reachedAt struct {
	net.Conn
	addr netip.Addr
}

func (c reachedAt) Remote() netip.Addr { return c.addr }

// The machine that opens a link tells the other the address its SSH
// connection reached, which that machine offers for UDP paths while the
// link runs: behind NAT, it is the public address that no interface has.
func TestOffersNameWhatLinksSee(t *testing.T) {
	a, b := newNode(t, "a"), newNode(t, "b")
	enableDirect(t, a, b)
	public := netip.MustParseAddr("203.0.113.7")
	offers := func(n *Node) bool {
		p, err := n.udp.Start(nil)
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		return slices.ContainsFunc(p.Offer().Addresses, func(text string) bool {
			addr, err := netip.ParseAddrPort(text)
			return err == nil && addr.Addr() == public
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	x, y := net.Pipe()
	go func() {
		if theirs, err := wire.ReadHello(y); err == nil {
			b.Accept(ctx, y, theirs)
		}
	}()
	done := make(chan error, 1)
	go func() { done <- a.Link(ctx, false, reachedAt{x, public}, nil) }()
	waitFor(t, "b offers where a reached it", func() bool { return offers(b) })
	if offers(a) {
		t.Fatal("a offers b's address")
	}
	cancel()
	<-done
	waitFor(t, "the address goes with the link", func() bool { return !offers(b) })
}
