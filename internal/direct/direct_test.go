package direct

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/yangtau/ssh-tunnel/internal/wire"
)

var loopback = netip.MustParseAddr("127.0.0.1")

func never(netip.Addr) bool { return false }

func transport(t *testing.T) *Transport {
	t.Helper()
	tr, err := Listen(0, Network{Addresses: func() []netip.Addr { return []netip.Addr{loopback} }}, never)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	return tr
}

func within(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), d)
	t.Cleanup(cancel)
	return ctx
}

// connect runs a try between two transports. change, when not nil, sees
// what each side gets from the other.
func connect(ctx context.Context, t *testing.T, client, server *Transport, change func(offer, answer *wire.DirectOffer)) (*Path, *Path, error) {
	t.Helper()
	c, err := client.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	offer := c.Offer()
	s, err := server.Join(offer, nil)
	if err != nil {
		t.Fatal(err)
	}
	answer := s.Offer()
	if change != nil {
		change(&offer, &answer)
	}
	t.Cleanup(func() { c.Close(); s.Close() })
	failed := make(chan error, 1)
	go func() { failed <- s.Connect(ctx, offer) }()
	if err := c.Connect(ctx, answer); err != nil {
		return nil, nil, err
	}
	if err := <-failed; err != nil {
		return nil, nil, err
	}
	return c, s, nil
}

func mustConnect(t *testing.T, client, server *Transport) (*Path, *Path) {
	t.Helper()
	c, s, err := connect(within(t, 10*time.Second), t, client, server, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, s
}

// exchange checks that packets go both ways.
func exchange(t *testing.T, a, b *Path) {
	t.Helper()
	for _, ends := range [][2]*Path{{a, b}, {b, a}} {
		got := make(chan string, 16)
		ends[1].HandlePackets(func(p []byte) { got <- string(p) })
		if err := ends[0].WritePacket([]byte("\x04ping")); err != nil {
			t.Fatal(err)
		}
		select {
		case p := <-got:
			if p != "\x04ping" {
				t.Fatalf("got %q", p)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the packet did not arrive")
		}
	}
}

func TestConnect(t *testing.T) {
	start := time.Now()
	c, s := mustConnect(t, transport(t), transport(t))
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("connecting took %v, as if it waited for the context", took)
	}
	exchange(t, c, s)
	// The answers tell where they arrive, and packets leave from there.
	if want := netip.AddrPortFrom(loopback, c.t.v4.port).String(); c.Local() != want || c.Remote() == "" {
		t.Fatalf("local %q, remote %q", c.Local(), c.Remote())
	}
}

// Paths to several machines share one socket, and packets reach the path
// of the machine they came from.
func TestPathsShareAPort(t *testing.T) {
	hub, b, c := transport(t), transport(t), transport(t)
	toB, atB := mustConnect(t, hub, b)
	toC, atC := mustConnect(t, hub, c)
	if toB.Local() != toC.Local() {
		t.Fatalf("ports %s and %s", toB.Local(), toC.Local())
	}
	var fromB, fromC atomic.Int32
	toB.HandlePackets(func([]byte) { fromB.Add(1) })
	toC.HandlePackets(func([]byte) { fromC.Add(1) })
	atB.WritePacket([]byte("\x04b"))
	atC.WritePacket([]byte("\x04c"))
	atC.WritePacket([]byte("\x04c"))
	waitFor(t, "the packets arrive", func() bool { return fromB.Load() == 1 && fromC.Load() == 2 })
	exchange(t, toB, atB)
	exchange(t, toC, atC)

	// One path ending leaves the other.
	toB.Close()
	waitFor(t, "the other side ends", atB.ended)
	exchange(t, toC, atC)
}

// Bursts of packets arrive, as the frames of a video do.
func TestPackets(t *testing.T) {
	c, s := mustConnect(t, transport(t), transport(t))
	const burst = 500
	got := make(chan string, burst)
	s.HandlePackets(func(p []byte) { got <- string(p) })
	for i := range burst {
		if err := c.WritePacket(fmt.Appendf(nil, "\x04%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(seen) < burst*9/10 {
		select {
		case p := <-got:
			seen[p] = true
		case <-deadline:
			t.Fatalf("%d of %d packets arrived", len(seen), burst)
		}
	}
}

// What is not WireGuard's stays out, and so does what comes from an
// address that did not prove itself.
func TestStrayPackets(t *testing.T) {
	client, server := transport(t), transport(t)
	c, s := mustConnect(t, client, server)
	got := make(chan string, 16)
	s.HandlePackets(func(p []byte) { got <- string(p) })
	stranger, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(loopback, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()
	to := netip.AddrPortFrom(loopback, server.v4.port)
	stranger.WriteToUDPAddrPort([]byte("\x04stranger"), to)
	c.WritePacket([]byte("\x7fnot wireguard"))
	c.WritePacket([]byte("\x04mine"))
	select {
	case p := <-got:
		if p != "\x04mine" {
			t.Fatalf("got %q", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the packet did not arrive")
	}
}

// A side that cannot be reached, as behind NAT, offers addresses that
// lead nowhere. The other side finds it from the probes that it sends.
func TestPathFromProbes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hidden func(offer, answer *wire.DirectOffer)
	}{
		{"client hidden", func(offer, _ *wire.DirectOffer) { offer.Addresses = []string{"127.0.0.1:9"} }},
		{"server hidden", func(_, answer *wire.DirectOffer) { answer.Addresses = []string{"127.0.0.1:9"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s, err := connect(within(t, 10*time.Second), t, transport(t), transport(t), tc.hidden)
			if err != nil {
				t.Fatal(err)
			}
			exchange(t, c, s)
		})
	}
}

// Probes with another token prove nothing: the other side stays silent.
func TestWrongToken(t *testing.T) {
	client, server := transport(t), transport(t)
	c, err := client.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := server.Join(wire.DirectOffer{Token: hex.EncodeToString(make([]byte, tokenLen))}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := c.Connect(within(t, time.Second), s.Offer()); err == nil {
		t.Fatal("connected with a wrong token")
	}
}

func TestInvalidOffers(t *testing.T) {
	tr := transport(t)
	if _, err := tr.Join(wire.DirectOffer{Token: "xx"}, nil); err == nil {
		t.Error("joined with an invalid token")
	}
	p, err := tr.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for name, offer := range map[string]wire.DirectOffer{
		"address":   {Addresses: []string{"nonsense"}},
		"addresses": {Addresses: make([]string, maxAddresses+1)},
	} {
		if err := p.Connect(t.Context(), offer); err == nil {
			t.Errorf("connected with an invalid %s", name)
		}
	}
}

// A machine may reach an address of its own, when another machine has the
// same one, as on the bridge of a container runtime, and the same port. A
// try must not take itself for the other side.
func TestProbesThatReachThisNode(t *testing.T) {
	tr := transport(t)
	p, err := tr.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	own := netip.AddrPortFrom(loopback, tr.v4.port).String()
	if err := p.Connect(within(t, time.Second), wire.DirectOffer{Addresses: []string{own}}); err == nil {
		t.Fatal("connected to itself")
	}
}

// Addresses of the virtual network are no way to a machine, whether this
// machine has them, the other side offers them, or packets come from them.
func TestSkippedAddresses(t *testing.T) {
	gst := netip.MustParseAddr("10.99.0.1")
	skip := func(a netip.Addr) bool { return a == gst || a == loopback }
	tr, err := Listen(0, Network{Addresses: func() []netip.Addr { return []netip.Addr{gst, netip.MustParseAddr("192.0.2.1")} }}, skip)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	p, err := tr.Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if got := p.Offer().Addresses; len(got) != 1 || !strings.HasPrefix(got[0], "192.0.2.1:") {
		t.Fatalf("offer %v", got)
	}
	list, err := tr.addresses(wire.DirectOffer{Addresses: []string{"10.99.0.1:5000", "192.0.2.2:5000"}})
	if err != nil || len(list) != 1 || list[0].String() != "192.0.2.2:5000" {
		t.Fatalf("addresses %v, %v", list, err)
	}
	// A probe from such an address gets no answer.
	stranger, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(loopback, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()
	probe := make([]byte, probeLen)
	probe[0] = kindProbe
	copy(probe[1:], p.token[:])
	stranger.WriteToUDPAddrPort(probe, netip.AddrPortFrom(loopback, tr.v4.port))
	stranger.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _, err := stranger.ReadFromUDPAddrPort(make([]byte, 128)); err == nil {
		t.Fatalf("got %d bytes", n)
	}
}

// What another machine sees of this one goes into the offers to others.
func TestPublicAddress(t *testing.T) {
	tr := transport(t)
	public := netip.MustParseAddrPort("203.0.113.7:41000")
	tr.sawPublic(public)
	tr.sawPublic(netip.MustParseAddrPort("[::]:41000"))
	if got := tr.offerAddresses(); !slices.Contains(got, public.String()) || len(got) != 2 {
		t.Fatalf("offer %v", got)
	}
	for i := range 2 * maxPublic {
		tr.sawPublic(netip.AddrPortFrom(netip.MustParseAddr("203.0.113.8"), uint16(1000+i)))
	}
	if got := len(tr.offerAddresses()); got != 1+maxPublic {
		t.Fatalf("%d addresses", got)
	}
}

// An address of this machine's own that others saw takes no place among
// those kept: the offers name it already, and the probes that leave from
// each address would fill the places with them.
func TestOwnAddressesAreNotPublic(t *testing.T) {
	own := netip.MustParseAddr("2001:db8::7")
	tr, err := Listen(0, Network{Addresses: func() []netip.Addr { return []netip.Addr{own} }}, never)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	tr.sawPublic(netip.AddrPortFrom(own, 41000))
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.public) != 0 {
		t.Fatalf("kept %v", tr.public)
	}
}

// An answer tells the machine that probed where it came from.
func TestAnswersTellTheSource(t *testing.T) {
	client, server := transport(t), transport(t)
	c, _ := mustConnect(t, client, server)
	packet := answer(c.token, make([]byte, 8+addrLen), netip.MustParseAddrPort("203.0.113.7:41000"))
	if seen, ok := parseAddr(packet[len(packet)-addrLen:]); !ok || seen.String() != "203.0.113.7:41000" {
		t.Fatalf("seen %v", seen)
	}
}

func newTestPath(t *testing.T, addrs ...netip.AddrPort) *Path {
	t.Helper()
	p, err := transport(t).Start(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	for _, a := range addrs {
		p.add(a).offered = true
	}
	return p
}

// Packets move only to a pair that the other side knows to work, however
// fast its answers are.
func TestOnlyAPairThatBothKnowIsUsed(t *testing.T) {
	slow, fast := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	p := newTestPath(t, slow, fast)
	now := time.Now()
	p.record(fast, netip.Addr{}, time.Millisecond, false, now)
	if p.best.Load() != nil {
		t.Fatal("using a pair that the other side does not know of")
	}
	p.record(slow, netip.Addr{}, 50*time.Millisecond, true, now)
	for range minSamples {
		p.record(fast, netip.Addr{}, time.Millisecond, false, now)
	}
	if got := p.best.Load(); got.remote != slow {
		t.Fatalf("using %s", got)
	}
	p.record(fast, netip.Addr{}, time.Millisecond, true, now)
	if got := p.best.Load(); got.remote != fast {
		t.Fatalf("using %s once both know", got)
	}
	// A pair that stopped working is confirmed again before it is used.
	later := now.Add(staleLimit + time.Second)
	p.record(slow, netip.Addr{}, 50*time.Millisecond, true, later)
	p.record(fast, netip.Addr{}, time.Millisecond, false, later.Add(staleLimit+time.Second))
	if p.targets[fast].confirmed {
		t.Fatal("a pair that stopped working still counts as confirmed")
	}
}

// A faster address takes over once it is measured to be clearly faster,
// and only then: paths must not hop between equals.
func TestChoosingTheFastestAddress(t *testing.T) {
	slow, fast, near := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2"), netip.MustParseAddrPort("192.0.2.3:3")
	p := newTestPath(t, slow, fast, near)
	now := time.Now()
	p.record(slow, netip.Addr{}, 50*time.Millisecond, true, now)
	if p.Remote() != slow.String() {
		t.Fatalf("using %s", p.Remote())
	}
	for range 10 {
		p.record(near, netip.Addr{}, 49*time.Millisecond, true, now)
		p.record(slow, netip.Addr{}, 50*time.Millisecond, true, now)
	}
	if p.Remote() != slow.String() {
		t.Fatalf("hopped to %s", p.Remote())
	}
	p.record(fast, netip.Addr{}, 5*time.Millisecond, true, now)
	p.record(fast, netip.Addr{}, 5*time.Millisecond, true, now)
	if p.Remote() != slow.String() {
		t.Fatal("moved on too few measures")
	}
	p.record(fast, netip.Addr{}, 5*time.Millisecond, true, now)
	if p.Remote() != fast.String() {
		t.Fatalf("still using %s", p.Remote())
	}
}

// A private address wins when it is about as fast as a public one, but not
// when it is clearly slower; and a public address must be clearly faster
// still to take its place.
func TestPreferringPrivateAddresses(t *testing.T) {
	public, private := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("10.0.0.2:2")
	measure := func(p *Path, addr netip.AddrPort, rtt time.Duration) {
		for range minSamples {
			p.record(addr, netip.Addr{}, rtt, true, time.Now())
		}
	}
	for _, c := range []struct {
		name            string
		first, then     netip.AddrPort
		firstRTT, other time.Duration
		want            netip.AddrPort
	}{
		{"as fast on a LAN", public, private, time.Millisecond, time.Millisecond, private},
		{"a little slower", public, private, 40 * time.Millisecond, 43 * time.Millisecond, private},
		{"clearly slower", public, private, 40 * time.Millisecond, 50 * time.Millisecond, public},
		{"public a little faster", private, public, 43 * time.Millisecond, 40 * time.Millisecond, private},
		{"public faster by the margin", private, public, 50 * time.Millisecond, 40 * time.Millisecond, private},
		{"public much faster", private, public, 50 * time.Millisecond, 30 * time.Millisecond, public},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newTestPath(t, public, private)
			measure(p, c.first, c.firstRTT)
			measure(p, c.then, c.other)
			if got := p.best.Load().remote; got != c.want {
				t.Fatalf("using %s", got)
			}
		})
	}
}

// An address in use that stopped answering gives way to any that answers.
func TestStaleAddress(t *testing.T) {
	first, other := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	p := newTestPath(t, first, other)
	now := time.Now()
	p.record(first, netip.Addr{}, time.Millisecond, true, now)
	p.record(other, netip.Addr{}, 90*time.Millisecond, true, now.Add(staleLimit+time.Second))
	if p.Remote() != other.String() {
		t.Fatalf("still using %s", p.Remote())
	}
}

// Probes go to every address during a sweep and to the one in use between
// sweeps.
func TestSweeps(t *testing.T) {
	first, other := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	p := newTestPath(t, first, other)
	p.t.locals.Store(&[]netip.Addr{}) // One probe to an address: from where the system says.
	now := time.Now()
	if got := p.due(now); len(got) != 2 {
		t.Fatalf("before the path: %v", got)
	}
	p.record(first, netip.Addr{}, time.Millisecond, true, now)
	if got := p.due(now); len(got) != 2 {
		t.Fatalf("right after it came up: %v", got)
	}
	later := now.Add(sweepTime)
	p.record(first, netip.Addr{}, time.Millisecond, true, later)
	if got := p.due(later); len(got) != 1 || got[0].remote != first {
		t.Fatalf("between sweeps: %v", got)
	}
	if got := p.due(later.Add(probeInterval)); len(got) != 0 {
		t.Fatalf("before the next beat: %v", got)
	}
	next := now.Add(sweepInterval)
	p.record(first, netip.Addr{}, time.Millisecond, true, next)
	if got := p.due(next); len(got) != 2 {
		t.Fatalf("at the next sweep: %v", got)
	}
}

// A path wakes at every probe interval only during a try and a sweep; in
// between, for its next beat, or earlier when the address in use goes
// stale or the path would fall silent.
func TestWakesWhenDue(t *testing.T) {
	first, other := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	p := newTestPath(t, first, other)
	now := time.Now()
	if got := p.wakeAt(now); !got.Equal(now.Add(probeInterval)) {
		t.Fatalf("during the try: %s", got.Sub(now))
	}
	p.record(first, netip.Addr{}, time.Millisecond, true, now)
	p.heard.Store(now.UnixNano())
	p.due(now)
	if got := p.wakeAt(now); !got.Equal(now.Add(probeInterval)) {
		t.Fatalf("during the first sweep: %s", got.Sub(now))
	}
	later := now.Add(sweepTime)
	p.record(first, netip.Addr{}, time.Millisecond, true, later)
	p.heard.Store(later.UnixNano())
	p.due(later)
	if got := p.wakeAt(later); !got.Equal(later.Add(beatInterval)) {
		t.Fatalf("between sweeps: %s", got.Sub(later))
	}
	// Nothing arrived since now, and the next beat is far: the address in
	// use goes stale first, then the path falls silent.
	p.heard.Store(now.UnixNano())
	p.targets[first].heard = now
	p.nextBeat = now.Add(time.Hour)
	if got, want := p.wakeAt(later), now.Add(staleLimit+time.Millisecond); !got.Equal(want) {
		t.Fatalf("with the address in use quiet: %s, want %s", got.Sub(now), want.Sub(now))
	}
	p.targets[first].heard = later
	if got, want := p.wakeAt(later), now.Add(silenceLimit+time.Millisecond); !got.Equal(want) {
		t.Fatalf("with the path quiet: %s, want %s", got.Sub(now), want.Sub(now))
	}
	if got := p.wakeAt(now.Add(time.Hour)); !got.Equal(now.Add(time.Hour + time.Millisecond)) {
		t.Fatalf("long after it fell silent: %s", got.Sub(now))
	}
}

// A probe that cannot leave goes into the trace, once for each kind of
// error however many addresses fail alike.
func TestProbesThatDoNotLeave(t *testing.T) {
	var mu sync.Mutex
	var trace []string
	p, err := transport(t).Start(func(text string) {
		mu.Lock()
		defer mu.Unlock()
		trace = append(trace, text)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.t.locals.Store(&[]netip.Addr{})
	p.add(netip.MustParseAddrPort("192.0.2.1:1"))
	p.add(netip.MustParseAddrPort("192.0.2.2:2"))
	p.t.v4.udp.Close() // Nothing leaves any more.
	p.probe(time.Now())
	p.probe(time.Now().Add(probeInterval))
	mu.Lock()
	defer mu.Unlock()
	if len(trace) != 1 || !strings.Contains(trace[0], "did not leave") {
		t.Fatalf("trace: %q", trace)
	}
	mu.Unlock()
	// Errors of two kinds, as IPv4 and IPv6 give, are told once each.
	for range 3 {
		for _, err := range []error{syscall.EHOSTUNREACH, syscall.ENETUNREACH} {
			p.sendFailed(netip.MustParseAddrPort("192.0.2.1:1"), &net.OpError{Op: "write", Net: "udp", Err: err})
		}
	}
	mu.Lock()
	if len(trace) != 3 {
		t.Fatalf("trace: %q", trace)
	}
}

// A side that moved to another address keeps its path: its probes prove
// the new address.
func TestMovingToAnotherAddress(t *testing.T) {
	client, server := transport(t), transport(t)
	c, s := mustConnect(t, client, server)
	got := make(chan string, 16)
	s.HandlePackets(func(p []byte) { got <- string(p) })
	moved, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.AddrPortFrom(loopback, 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer moved.Close()
	to := netip.AddrPortFrom(loopback, server.v4.port)
	moved.WriteToUDPAddrPort([]byte("\x04early"), to)
	moved.WriteToUDPAddrPort(probeOf(c, to, false), to)
	buf := make([]byte, 128)
	moved.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, _, err := moved.ReadFromUDPAddrPort(buf); err != nil || n != answerLen {
		t.Fatalf("answer: %d bytes, %v", n, err)
	}
	moved.WriteToUDPAddrPort([]byte("\x04moved"), to)
	select {
	case p := <-got:
		if p != "\x04moved" {
			t.Fatalf("got %q", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the packet did not arrive")
	}
}

// Learned addresses have a limit, and the one in use survives it.
func TestTargetLimit(t *testing.T) {
	first := netip.MustParseAddrPort("192.0.2.1:1")
	p := newTestPath(t, first)
	p.record(first, netip.Addr{}, time.Millisecond, true, time.Now())
	for i := range 3 * maxTargets {
		p.probed(netip.AddrPortFrom(netip.MustParseAddr("192.0.2.2"), uint16(1000+i)), netip.Addr{}, false)
	}
	if len(p.targets) > maxTargets || p.targets[first] == nil {
		t.Fatalf("%d targets, first %v", len(p.targets), p.targets[first])
	}
}

// Closing a path tells the other side at once.
func TestClose(t *testing.T) {
	c, s := mustConnect(t, transport(t), transport(t))
	c.Close()
	select {
	case <-s.Done():
	case <-time.After(silenceLimit / 2):
		t.Fatal("the other side did not notice")
	}
	if c.FellSilent() || s.FellSilent() {
		t.Fatal("a closed path counts as fallen silent")
	}
}

// A path whose other end stopped answering ends by itself.
func TestSilence(t *testing.T) {
	c, s := mustConnect(t, transport(t), transport(t))
	s.end() // Without a word to the other side.
	select {
	case <-c.Done():
	case <-time.After(2 * silenceLimit):
		t.Fatal("the path did not end")
	}
	if !c.FellSilent() {
		t.Fatal("the path does not tell why it ended")
	}
}

// A path is idle while this side sends nothing on it: probes and what
// arrives do not count.
func TestIdle(t *testing.T) {
	c, s := mustConnect(t, transport(t), transport(t))
	time.Sleep(probeInterval)
	if err := c.WritePacket(wg()); err != nil {
		t.Fatal(err)
	}
	if c.Idle() >= probeInterval || s.Idle() < probeInterval {
		t.Fatalf("idle for %s and %s", c.Idle(), s.Idle())
	}
}

// A path keeps running while the two ends hear each other.
func TestBeats(t *testing.T) {
	c, s := mustConnect(t, transport(t), transport(t))
	select {
	case <-c.Done():
		t.Fatal("the path ended")
	case <-s.Done():
		t.Fatal("the path ended")
	case <-time.After(silenceLimit + beatInterval):
	}
	exchange(t, c, s)
}

// Closing the transport ends its paths, and no more can start.
func TestCloseTransport(t *testing.T) {
	client, server := transport(t), transport(t)
	c, s := mustConnect(t, client, server)
	client.Close()
	waitFor(t, "the paths end", func() bool { return c.ended() && s.ended() })
	if _, err := client.Start(nil); err == nil {
		t.Fatal("started a path on a closed transport")
	}
}

// A taken port does not keep a second daemon from running.
func TestPortTaken(t *testing.T) {
	first := transport(t)
	second, err := Listen(int(first.v4.port), first.network, never)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if second.v4.port == first.v4.port {
		t.Fatal("two sockets on one port")
	}
}

func TestAddresses(t *testing.T) {
	for _, addr := range Addresses() {
		if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || !addr.IsValid() {
			t.Errorf("unusable address %s", addr)
		}
	}
}

func waitFor(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out: " + msg)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Answers from ever new sources stay within the limit on addresses, and
// answers to a probe of no address of the path count for nothing.
func TestAnswerSourcesAreBounded(t *testing.T) {
	first := netip.MustParseAddrPort("192.0.2.1:1")
	p := newTestPath(t, first)
	p.record(first, netip.Addr{}, time.Millisecond, true, time.Now())
	for i := range 3 * maxTargets {
		p.answered(first, netip.AddrPortFrom(netip.MustParseAddr("192.0.2.2"), uint16(1000+i)), netip.Addr{}, time.Millisecond, true)
	}
	waitFor(t, "the old sources go", func() bool {
		count := 0
		for _, q := range *p.t.sources.Load() {
			if q == p {
				count++
			}
		}
		return count <= maxTargets
	})
	if len(p.targets) > maxTargets {
		t.Fatalf("%d targets", len(p.targets))
	}

	stranger := netip.MustParseAddrPort("192.0.2.3:3")
	p.answered(netip.MustParseAddrPort("192.0.2.4:4"), stranger, netip.Addr{}, time.Millisecond, true)
	if p.knows(stranger) || (*p.t.sources.Load())[stranger] != nil {
		t.Fatal("an answer to no probe of this path counted")
	}
}

// What an address measured long ago says nothing of it now: it must prove
// itself again before it takes over.
func TestOldMeasuresDoNotCount(t *testing.T) {
	fast, slow := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	p := newTestPath(t, fast, slow)
	now := time.Now()
	p.record(slow, netip.Addr{}, 50*time.Millisecond, true, now)
	for range minSamples {
		p.record(fast, netip.Addr{}, time.Millisecond, true, now)
	}
	if got := p.best.Load().remote; got != fast {
		t.Fatalf("best = %s", got)
	}
	p.best.Store(newPair(netip.Addr{}, slow))

	later := now.Add(measureLife + time.Second)
	p.record(slow, netip.Addr{}, 50*time.Millisecond, true, later)
	p.record(fast, netip.Addr{}, 60*time.Millisecond, true, later)
	if got := p.best.Load().remote; got != slow {
		t.Fatalf("moved to %s on an old measure", got)
	}
	if got := p.targets[fast]; got.samples != 1 || got.rtt != 60*time.Millisecond {
		t.Fatalf("target: %+v", got)
	}
}

func TestRefresh(t *testing.T) {
	addr, fresh := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	p := newTestPath(t, addr)
	p.record(addr, netip.Addr{}, time.Millisecond, true, time.Now())

	if err := p.Refresh(wire.DirectOffer{Token: "00", Addresses: []string{fresh.String()}}); err == nil {
		t.Fatal("took the update of another path")
	}
	if err := p.Refresh(wire.DirectOffer{Token: p.Offer().Token, Addresses: []string{fresh.String()}}); err != nil {
		t.Fatal(err)
	}
	if !p.knows(fresh) || p.targets[addr].samples != 0 {
		t.Fatalf("targets: %v", p.targets)
	}
	// No pair is known to work any more: the probes leave as at the start.
	now := time.Now()
	for _, to := range []netip.AddrPort{addr, fresh} {
		if got := sources(p, now, to); !slices.Equal(got, []netip.Addr{{}, loopback}) {
			t.Fatalf("probing %s from %v", to, got)
		}
	}
}

// A change of addresses is told once, and what others saw is gone with it.
func TestAddressesChange(t *testing.T) {
	addrs := []netip.Addr{loopback}
	tr, err := Listen(0, Network{Addresses: func() []netip.Addr { return slices.Clone(addrs) }}, never)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	changed := func() bool {
		select {
		case <-tr.Changed():
			return true
		default:
			return false
		}
	}
	tr.look(false)
	if changed() {
		t.Fatal("nothing changed")
	}
	public := netip.MustParseAddrPort("203.0.113.7:4000")
	tr.sawPublic(public)
	addrs = []netip.Addr{loopback, netip.MustParseAddr("192.0.2.1")}
	tr.look(false)
	if !changed() {
		t.Fatal("no word of new addresses")
	}
	if slices.Contains(tr.offerAddresses(), public.String()) {
		t.Fatal("kept what others saw on the old network")
	}
	// A new default route: the same addresses, but packets leave from
	// another, which is a move.
	addrs = []netip.Addr{netip.MustParseAddr("192.0.2.1"), loopback}
	tr.look(false)
	select {
	case <-tr.Moved():
	default:
		t.Fatal("no word of another address to leave from")
	}
	tr.look(false)
	if changed() {
		t.Fatal("nothing changed since")
	}
}

// A move is a change of the address that packets leave from, of a family
// that the machine had before and has now; temporary IPv6 addresses come
// and go within a /64, and the way from one network to another passes
// through having no address, or one family first.
func TestMoves(t *testing.T) {
	a := netip.MustParseAddr
	wifi4, wifi6, wifi6tmp := a("192.168.1.5"), a("2001:db8:1:1::5"), a("2001:db8:1:1:abcd::7")
	cell4, cell6 := a("10.20.30.40"), a("2001:db8:9:9::40")
	type step struct {
		addrs []netip.Addr
		moved bool
	}
	for _, c := range []struct {
		name  string
		steps []step
	}{
		{"temporary IPv6 address", []step{{[]netip.Addr{wifi4, wifi6tmp, wifi6}, false}}},
		{"Wi-Fi to cellular", []step{{[]netip.Addr{cell4, cell6}, true}, {[]netip.Addr{cell4, cell6}, false}}},
		{"through no address", []step{{nil, false}, {[]netip.Addr{cell4, cell6}, true}}},
		{"one family first", []step{{[]netip.Addr{cell6}, true}, {[]netip.Addr{cell4, cell6}, false}}},
		{"a family lost and back", []step{{[]netip.Addr{wifi4}, false}, {[]netip.Addr{wifi4, wifi6}, false}}},
		{"cellular kept, Wi-Fi first", []step{{[]netip.Addr{wifi4, cell4, wifi6, cell6}, false}, {[]netip.Addr{cell4, cell6}, true}}},
		{"back to Wi-Fi", []step{{[]netip.Addr{cell4, cell6}, true}, {[]netip.Addr{wifi4, wifi6}, true}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			addrs := []netip.Addr{wifi4, wifi6}
			tr, err := Listen(0, Network{Addresses: func() []netip.Addr { return slices.Clone(addrs) }}, never)
			if err != nil {
				t.Fatal(err)
			}
			defer tr.Close()
			for i, st := range c.steps {
				addrs = st.addrs
				tr.look(false)
				moved := false
				select {
				case <-tr.Moved():
					moved = true
				default:
				}
				if moved != st.moved {
					t.Fatalf("step %d (%v): moved %v", i, st.addrs, moved)
				}
			}
		})
	}
}

// When the system says that the network changed, the transport looks at
// once, rather than at its next look.
func TestLookNow(t *testing.T) {
	var mu sync.Mutex
	addrs := []netip.Addr{netip.MustParseAddr("192.168.1.5")}
	watching := make(chan func(), 1)
	tr, err := Listen(0, Network{
		Addresses: func() []netip.Addr { mu.Lock(); defer mu.Unlock(); return slices.Clone(addrs) },
		Watch:     func(changed func(), _ <-chan struct{}) { watching <- changed },
	}, never)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	changed := <-watching
	mu.Lock()
	addrs = []netip.Addr{netip.MustParseAddr("10.20.30.40")}
	mu.Unlock()
	start := time.Now()
	changed()
	changed() // A change comes in steps; one look suffices.
	select {
	case <-tr.Moved():
		if took := time.Since(start); took < settleTime || took > watchEvery/2 {
			t.Errorf("looked after %v", took)
		}
		if m := tr.LastMove(); !m.Heard || m.Families != "IPv4" {
			t.Error("the move is not one that the system said")
		}
	case <-time.After(watchEvery / 2):
		t.Fatal("no look")
	}
}

// New addresses on the same network are a change, not a move, which
// names the family that changed.
func TestLookFindsChanges(t *testing.T) {
	var mu sync.Mutex
	addrs := []netip.Addr{netip.MustParseAddr("192.168.1.5"), netip.MustParseAddr("2001:db8::1")}
	watching := make(chan func(), 1)
	tr, err := Listen(0, Network{
		Addresses: func() []netip.Addr { mu.Lock(); defer mu.Unlock(); return slices.Clone(addrs) },
		Watch:     func(changed func(), _ <-chan struct{}) { watching <- changed },
	}, never)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	changed := <-watching
	mu.Lock()
	addrs = append(addrs, netip.MustParseAddr("2001:db8::2"))
	mu.Unlock()
	changed()
	select {
	case <-tr.Changed():
		if c := tr.LastChange(); !c.Heard || c.Families != "IPv6" {
			t.Errorf("change = %+v", c)
		}
	case <-tr.Moved():
		t.Fatal("a new address on the same network is a move")
	case <-time.After(watchEvery / 2):
		t.Fatal("no look")
	}
}

// A path answers while the other side does: not before it is up, once it
// is quiet for longer than an address in use may be, or once it ended.
func TestAnswering(t *testing.T) {
	p := &Path{done: make(chan struct{})}
	if p.Answering() {
		t.Fatal("a path that is not up answers")
	}
	p.best.Store(newPair(netip.Addr{}, netip.MustParseAddrPort("192.0.2.1:1")))
	p.heard.Store(time.Now().UnixNano())
	if !p.Answering() {
		t.Fatal("a path that was just heard does not answer")
	}
	p.heard.Store(time.Now().Add(-staleLimit - time.Second).UnixNano())
	if p.Answering() {
		t.Fatal("a quiet path answers")
	}
	p.heard.Store(time.Now().UnixNano())
	close(p.done)
	if p.Answering() {
		t.Fatal("a path that ended answers")
	}
}

func TestStats(t *testing.T) {
	tr := transport(t)
	tr.receive(tr.v4, wg(), netip.MustParseAddrPort("192.0.2.1:1"), netip.Addr{})
	s := tr.Stats()
	if s.Port == 0 || s.ReadBuffer <= 0 || s.WriteBuffer <= 0 || s.Strays != 1 {
		t.Fatalf("stats: %+v", s)
	}
}

func wg() []byte { return []byte{4, 0, 0, 0} }

// What the SSH links show of this machine is offered with the port of the
// sockets, unless it tells nothing new or is no way in.
func TestSeenAddresses(t *testing.T) {
	own := netip.MustParseAddr("100.64.0.7") // as a VPN's interface has
	skipped := netip.MustParseAddr("192.0.2.9")
	tr, err := Listen(0, Network{
		Addresses: func() []netip.Addr { return []netip.Addr{loopback} },
		Has:       func(a netip.Addr) bool { return a == own || a == loopback },
	}, func(a netip.Addr) bool { return a == skipped })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	public := netip.MustParseAddr("203.0.113.7")
	tr.SetSeen([]netip.Addr{public, own, skipped, loopback, netip.MustParseAddr("fe80::1")})
	want := []string{
		netip.AddrPortFrom(loopback, tr.v4.port).String(),
		netip.AddrPortFrom(public, tr.v4.port).String(),
	}
	if got := tr.offerAddresses(); !slices.Equal(got, want) {
		t.Fatalf("offer %v, want %v", got, want)
	}
	// It holds through a change of network: the links say when it ends.
	tr.known = nil
	tr.look(false)
	if got := tr.offerAddresses(); !slices.Equal(got, want) {
		t.Fatalf("offer %v after a change, want %v", got, want)
	}
	tr.SetSeen(nil)
	if got := tr.offerAddresses(); !slices.Equal(got, want[:1]) {
		t.Fatalf("offer %v with nothing seen", got)
	}
	// The limit counts what is of use: the machine's own come first here.
	many := []netip.Addr{own, skipped, loopback}
	for i := range 2 * maxSeen {
		many = append(many, netip.AddrFrom4([4]byte{203, 0, 113, byte(10 + i)}))
	}
	tr.SetSeen(many)
	if got := len(tr.offerAddresses()); got != 1+maxSeen {
		t.Fatalf("%d addresses", got)
	}
}

func probedRemotes(probes []probe) []netip.AddrPort {
	var out []netip.AddrPort
	for _, pr := range probes {
		if !slices.Contains(out, pr.remote) {
			out = append(out, pr.remote)
		}
	}
	return out
}

func connectNoRun(t *testing.T, p *Path, addrs ...netip.AddrPort) {
	t.Helper()
	p.mu.Lock()
	p.running = true
	p.mu.Unlock()
	list := make([]string, len(addrs))
	for i, a := range addrs {
		list[i] = a.String()
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_ = p.Connect(ctx, wire.DirectOffer{Addresses: list})
}

func TestDeadTargetsRestAndBackOff(t *testing.T) {
	t.Run("try backoff", func(t *testing.T) {
		dead := netip.MustParseAddrPort("192.0.2.1:1")
		p := newTestPath(t, dead)
		p.t.locals.Store(&[]netip.Addr{})
		now := time.Now()
		probed := 0
		for i := range 50 {
			if slices.Contains(probedRemotes(p.due(now.Add(time.Duration(i)*probeInterval))), dead) {
				probed++
			}
		}
		if probed > 15 {
			t.Fatalf("dead target probed %d times in 10s; expected backoff", probed)
		}
		if probed < 6 {
			t.Fatalf("dead target probed only %d times in 10s; expected retries during try", probed)
		}
	})

	t.Run("rest in sweeps and revive when best goes stale", func(t *testing.T) {
		good := netip.MustParseAddrPort("192.0.2.1:1")
		dead := netip.MustParseAddrPort("192.0.2.2:2")
		liveBackup := netip.MustParseAddrPort("192.0.2.3:3")
		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, good, dead, liveBackup)
		now := time.Now()
		p.record(good, netip.Addr{}, 20*time.Millisecond, true, now)
		for i := range 5 {
			ts := now.Add(time.Duration(i) * probeInterval)
			p.record(good, netip.Addr{}, 20*time.Millisecond, true, ts)
			p.record(liveBackup, netip.Addr{}, 50*time.Millisecond, true, ts)
			p.due(ts)
		}

		oneMin := now.Add(time.Minute)
		p.record(good, netip.Addr{}, 20*time.Millisecond, true, oneMin)
		if got := probedRemotes(p.due(oneMin)); slices.Contains(got, liveBackup) || slices.Contains(got, dead) {
			t.Fatalf("swept too early at 1m: %v", got)
		}

		next := now.Add(5 * time.Minute)
		p.record(good, netip.Addr{}, 20*time.Millisecond, true, next)
		got := probedRemotes(p.due(next))
		if !slices.Contains(got, liveBackup) {
			t.Fatalf("live backup was not probed at 5m sweep: %v", got)
		}
		if slices.Contains(got, dead) {
			t.Fatalf("dead target was probed at 5m sweep: %v", got)
		}

		stale := next.Add(staleLimit + time.Second)
		if got := probedRemotes(p.due(stale)); !slices.Contains(got, dead) {
			t.Fatalf("dead target did not revive when best went stale: %v", got)
		}
	})

	t.Run("no sweep started when all backups are dead", func(t *testing.T) {
		good := netip.MustParseAddrPort("192.0.2.1:1")
		dead := netip.MustParseAddrPort("192.0.2.2:2")
		p := newTestPath(t, good, dead)
		p.t.locals.Store(&[]netip.Addr{})
		now := time.Now()
		p.record(good, netip.Addr{}, 20*time.Millisecond, true, now)
		for i := range 5 {
			ts := now.Add(time.Duration(i) * probeInterval)
			p.record(good, netip.Addr{}, 20*time.Millisecond, true, ts)
			p.due(ts)
		}
		next := now.Add(5 * time.Minute)
		p.record(good, netip.Addr{}, 20*time.Millisecond, true, next)
		p.heard.Store(next.UnixNano())
		if got := probedRemotes(p.due(next)); !slices.Equal(got, []netip.AddrPort{good}) {
			t.Fatalf("probed %v with only dead backups", got)
		}
		if got := p.wakeAt(next); !got.Equal(next.Add(beatInterval)) {
			t.Fatalf("woke in %s instead of beatInterval when no live backups", got.Sub(next))
		}
	})

	t.Run("revive on Remeasure and Refresh", func(t *testing.T) {
		for _, mode := range []string{"Remeasure", "Refresh"} {
			t.Run(mode, func(t *testing.T) {
				good := netip.MustParseAddrPort("192.0.2.1:1")
				dead := netip.MustParseAddrPort("192.0.2.2:2")
				p := newTestPath(t)
				p.t.locals.Store(&[]netip.Addr{})
				connectNoRun(t, p, good, dead)
				now := time.Now()
				p.record(good, netip.Addr{}, 20*time.Millisecond, true, now)
				for i := range 5 {
					ts := now.Add(time.Duration(i) * probeInterval)
					p.record(good, netip.Addr{}, 20*time.Millisecond, true, ts)
					p.due(ts)
				}
				if got := probedRemotes(p.due(now.Add(sweepTime - time.Millisecond))); slices.Contains(got, dead) {
					t.Fatalf("dead target still probed after 5 misses: %v", got)
				}
				if mode == "Remeasure" {
					p.Remeasure()
				} else {
					if err := p.Refresh(wire.DirectOffer{Token: p.Offer().Token, Addresses: []string{good.String(), dead.String()}}); err != nil {
						t.Fatal(err)
					}
				}
				if got := probedRemotes(p.due(time.Now())); !slices.Contains(got, dead) {
					t.Fatalf("dead target did not revive after %s: %v", mode, got)
				}
			})
		}
	})
}

func TestFastPrivateSkipsPublicAndSweeps(t *testing.T) {
	t.Run("fast private skips public and stops periodic sweeps", func(t *testing.T) {
		priv := netip.MustParseAddrPort("10.0.0.1:1")
		priv2 := netip.MustParseAddrPort("10.0.0.2:2")
		pubV4 := netip.MustParseAddrPort("192.0.2.1:1")
		pubV6 := netip.MustParseAddrPort("[2001:db8::1]:1")
		p := newTestPath(t, priv, priv2, pubV4, pubV6)
		p.t.locals.Store(&[]netip.Addr{})
		now := time.Now()
		p.record(priv, netip.Addr{}, 2*time.Millisecond, true, now)

		got := probedRemotes(p.due(now))
		if !slices.Contains(got, priv) || !slices.Contains(got, priv2) {
			t.Fatalf("initial sweep should probe private targets: %v", got)
		}
		if slices.Contains(got, pubV4) || slices.Contains(got, pubV6) {
			t.Fatalf("fast private path should skip public targets: %v", got)
		}

		later := now.Add(sweepTime)
		p.record(priv, netip.Addr{}, 2*time.Millisecond, true, later)
		p.heard.Store(later.UnixNano())
		p.due(later)
		if wake := p.wakeAt(later); !wake.Equal(later.Add(beatInterval)) {
			t.Fatalf("wakeAt after initial sweep = %s, want %s", wake.Sub(later), beatInterval)
		}

		far := later.Add(10 * time.Minute)
		p.record(priv, netip.Addr{}, 2*time.Millisecond, true, far)
		p.heard.Store(far.UnixNano())
		if got := probedRemotes(p.due(far)); !slices.Equal(got, []netip.AddrPort{priv}) {
			t.Fatalf("fast private path swept at 10m: %v", got)
		}
		if wake := p.wakeAt(far); !wake.Equal(far.Add(beatInterval)) {
			t.Fatalf("wakeAt at 10m = %s, want %s", wake.Sub(far), beatInterval)
		}
	})

	t.Run("slow private lets much faster public win during initial sweep", func(t *testing.T) {
		priv := netip.MustParseAddrPort("10.0.0.1:1")
		pubV4 := netip.MustParseAddrPort("192.0.2.1:1")
		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, priv, pubV4)

		now := time.Now()
		p.record(priv, netip.Addr{}, 50*time.Millisecond, true, now)
		if got := probedRemotes(p.due(now.Add(200 * time.Millisecond))); slices.Contains(got, pubV4) {
			t.Fatalf("public IPv4 probed before stagger delay: %v", got)
		}

		for i := range minSamples {
			ts := now.Add(700*time.Millisecond + time.Duration(i)*probeInterval)
			p.record(priv, netip.Addr{}, 50*time.Millisecond, true, ts)
			if got := probedRemotes(p.due(ts)); !slices.Contains(got, pubV4) {
				t.Fatalf("sample %d at +%s: pubV4 not probed during extended sweep: %v", i, ts.Sub(now), got)
			}
			p.record(pubV4, netip.Addr{}, 5*time.Millisecond, true, ts)
		}
		if p.Remote() != pubV4.String() {
			t.Fatalf("slow private did not yield to much faster public: using %s", p.Remote())
		}
	})
}

func TestPublicIPv4StaggeredOnConnect(t *testing.T) {
	pubV4 := netip.MustParseAddrPort("192.0.2.1:1")
	pubV4b := netip.MustParseAddrPort("192.0.2.2:2")
	priv := netip.MustParseAddrPort("10.0.0.1:1")
	pubV6 := netip.MustParseAddrPort("[2001:db8::1]:1")

	for _, tc := range []struct {
		name  string
		first netip.AddrPort
	}{
		{"private and public IPv4", priv},
		{"IPv6 and public IPv4", pubV6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPath(t)
			p.t.locals.Store(&[]netip.Addr{})
			before := time.Now()
			connectNoRun(t, p, tc.first, pubV4)
			after := time.Now()
			if got := probedRemotes(p.due(before)); !slices.Contains(got, tc.first) || slices.Contains(got, pubV4) {
				t.Fatalf("at start: probed %v", got)
			}
			if got := probedRemotes(p.due(before.Add(publicDelay - time.Millisecond))); slices.Contains(got, pubV4) {
				t.Fatalf("before delay elapsed: probed %v", got)
			}
			if got := probedRemotes(p.due(after.Add(publicDelay + time.Millisecond))); !slices.Contains(got, pubV4) {
				t.Fatalf("after delay elapsed: pubV4 not probed: %v", got)
			}
		})
	}

	t.Run("public IPv4 only is not delayed", func(t *testing.T) {
		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, pubV4, pubV4b)
		got := probedRemotes(p.due(time.Now()))
		if !slices.Contains(got, pubV4) || !slices.Contains(got, pubV4b) {
			t.Fatalf("public-only offer was delayed: %v", got)
		}
	})

	t.Run("Remeasure keeps public IPv4 staggered on a LAN path", func(t *testing.T) {
		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, priv, pubV6, pubV4)
		now := time.Now()
		p.record(priv, netip.Addr{}, time.Millisecond, true, now)
		p.heard.Store(now.UnixNano())

		before := time.Now()
		p.Remeasure()
		after := time.Now()
		if got := probedRemotes(p.due(before)); slices.Contains(got, pubV4) {
			t.Fatalf("Remeasure probed public IPv4 immediately: %v", got)
		}
		p.record(priv, netip.Addr{}, time.Millisecond, true, after)
		p.heard.Store(after.UnixNano())
		if got := probedRemotes(p.due(after.Add(publicDelay + time.Millisecond))); slices.Contains(got, pubV4) {
			t.Fatalf("fast private path probed public IPv4 after Remeasure: %v", got)
		}
	})

	t.Run("Remeasure on a quiet path probes public IPv4 at once for rescue", func(t *testing.T) {
		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, pubV6, pubV4)
		now := time.Now()
		p.record(pubV6, netip.Addr{}, 20*time.Millisecond, true, now)
		p.heard.Store(now.Add(-(staleLimit + 500*time.Millisecond)).UnixNano())

		p.Remeasure()
		if got := probedRemotes(p.due(time.Now())); !slices.Contains(got, pubV4) {
			t.Fatalf("quiet path delayed public IPv4 rescue after Remeasure: %v", got)
		}
	})
}

func TestRefreshPrunesOfferedAndLearnedTargets(t *testing.T) {
	t.Run("refresh drops omitted offered targets and keeps best until moved", func(t *testing.T) {
		oldBest := netip.MustParseAddrPort("192.0.2.1:1")
		oldOther := netip.MustParseAddrPort("192.0.2.2:2")
		learned := netip.MustParseAddrPort("192.0.2.3:3")
		fresh := netip.MustParseAddrPort("192.0.2.4:4")

		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, oldBest, oldOther)
		p.t.allow(oldBest, p)
		p.t.allow(oldOther, p)
		now := time.Now()
		p.record(oldBest, netip.Addr{}, 10*time.Millisecond, true, now)
		p.probed(learned, netip.Addr{}, false)

		if err := p.Refresh(wire.DirectOffer{Token: p.Offer().Token, Addresses: []string{fresh.String()}}); err != nil {
			t.Fatal(err)
		}
		if p.knows(oldOther) {
			t.Fatal("Refresh kept omitted offered target")
		}
		if (*p.t.sources.Load())[oldOther] == p {
			t.Fatal("Refresh did not disallow omitted offered target")
		}
		if !p.knows(oldBest) || !p.knows(fresh) || !p.knows(learned) {
			t.Fatalf("expected oldBest, fresh, and learned to remain; knows=(%v,%v,%v)", p.knows(oldBest), p.knows(fresh), p.knows(learned))
		}

		p.record(fresh, netip.Addr{}, 10*time.Millisecond, true, now)
		if p.Remote() != fresh.String() {
			t.Fatalf("expected move to fresh, got %s", p.Remote())
		}
		later := now.Add(3 * time.Minute)
		p.record(fresh, netip.Addr{}, 10*time.Millisecond, true, later)
		p.due(later)

		if p.knows(learned) {
			t.Fatal("stale learned target was not pruned")
		}
		if p.knows(oldBest) {
			t.Fatal("former best omitted from Refresh was not pruned after moving away")
		}
		if !p.knows(fresh) {
			t.Fatal("offered target fresh was pruned")
		}
		srcs := *p.t.sources.Load()
		if srcs[learned] == p || srcs[oldBest] == p {
			t.Fatal("pruned targets remained allowed")
		}
	})

	t.Run("learned best survives and recent learned target is kept", func(t *testing.T) {
		offered := netip.MustParseAddrPort("192.0.2.1:1")
		learnedBest := netip.MustParseAddrPort("192.0.2.2:2")
		recent := netip.MustParseAddrPort("192.0.2.3:3")

		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, offered)
		p.probed(learnedBest, netip.Addr{}, false)
		p.probed(recent, netip.Addr{}, false)
		now := time.Now()
		p.record(learnedBest, netip.Addr{}, 10*time.Millisecond, true, now)

		mid := now.Add(time.Minute)
		p.record(learnedBest, netip.Addr{}, 10*time.Millisecond, true, mid)
		p.due(mid)
		if !p.knows(recent) || !p.knows(learnedBest) {
			t.Fatalf("pruned too early: recent=%v learnedBest=%v", p.knows(recent), p.knows(learnedBest))
		}

		later := now.Add(3 * time.Minute)
		p.record(learnedBest, netip.Addr{}, 10*time.Millisecond, true, later)
		p.due(later)
		if p.knows(recent) {
			t.Fatal("stale unoffered learned target was not pruned")
		}
		if !p.knows(learnedBest) {
			t.Fatal("learned target in use as best was pruned")
		}
		if !p.knows(offered) {
			t.Fatal("offered target was pruned")
		}
	})

	t.Run("concurrent Refresh and probed keep targets and sources aligned", func(t *testing.T) {
		addrA := netip.MustParseAddrPort("192.0.2.1:1")
		addrB := netip.MustParseAddrPort("192.0.2.2:2")
		p := newTestPath(t)
		p.t.locals.Store(&[]netip.Addr{})
		connectNoRun(t, p, addrA)
		token := p.Offer().Token

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := range 200 {
				addrs := []string{addrA.String()}
				if i%2 == 1 {
					addrs = []string{addrB.String()}
				}
				_ = p.Refresh(wire.DirectOffer{Token: token, Addresses: addrs})
			}
		}()
		go func() {
			defer wg.Done()
			for range 200 {
				p.probed(addrA, netip.Addr{}, false)
				p.probed(addrB, netip.Addr{}, false)
			}
		}()
		wg.Wait()

		p.mu.Lock()
		srcs := *p.t.sources.Load()
		for a, owner := range srcs {
			if owner == p && p.targets[a] == nil {
				p.mu.Unlock()
				t.Fatalf("allowed source %s has no target", a)
			}
		}
		for a, target := range p.targets {
			if target.probed && srcs[a] != p {
				p.mu.Unlock()
				t.Fatalf("probed target %s is not allowed", a)
			}
		}
		p.mu.Unlock()
	})
}
