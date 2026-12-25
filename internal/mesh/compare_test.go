package mesh

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/yangtau/ssh-tunnel/internal/config"
	"github.com/yangtau/ssh-tunnel/internal/direct"
	"github.com/yangtau/ssh-tunnel/internal/mesh/route"
	"github.com/yangtau/ssh-tunnel/internal/wire"
)

// qualities are what the UDP paths between two nodes measure in a test, by
// the first letters of their names.
type qualities struct {
	mu sync.Mutex
	of map[string]direct.Quality
}

func (q *qualities) set(pair string, rtt time.Duration, loss float64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.of[pair] = direct.Quality{RTT: rtt, Loss: loss, Samples: 60}
}

// measured sets up a and b, with a UDP path between them, and r, which
// relays and which both link to. Their paths measure what the test says.
func measured(t *testing.T, idle time.Duration) (a, b, r *Node, boxes map[*Node]*inbox, q *qualities) {
	t.Helper()
	q = &qualities{of: map[string]direct.Quality{}}
	q.set("ar", 88*time.Millisecond, 0)
	q.set("br", 88*time.Millisecond, 0)
	a, b, r = newNode(t, "a"), newNode(t, "b"), newNode(t, "r")
	for _, n := range []*Node{a, b, r} {
		n.directIdle = idle
		n.quality = func(path *direct.Path) (direct.Quality, bool) {
			for _, other := range []string{"a", "b", "r"} {
				if n.packetPeer(nid(other)).direct.Load() == path {
					pair := min(n.Self().Name, other) + max(n.Self().Name, other)
					q.mu.Lock()
					defer q.mu.Unlock()
					return q.of[pair], true
				}
			}
			return direct.Quality{}, false
		}
	}
	r.Configure(&config.Node{ID: nid("r"), Name: "r", Relay: true})
	boxes = enableDirect(t, a, b, r)
	linkUp(t, a, r)
	linkUp(t, b, r)
	waitFor(t, "a and b know that r relays", func() bool {
		at, _ := findTopo(a.Topology(), nid("r"))
		bt, _ := findTopo(b.Topology(), nid("r"))
		return at.Relay && bt.Relay && reaches(a, "b") && reaches(b, "a")
	})
	return a, b, r, boxes, q
}

func bothSend(a, b *Node, way string) func() bool {
	return func() bool { return a.PacketWay(nid("b")) == way && b.PacketWay(nid("a")) == way }
}

// comparing runs a comparison from n with node id, whatever waits for it,
// until it ended.
func comparing(t *testing.T, n *Node, id string) {
	t.Helper()
	p := n.packetPeer(id)
	n.mu.Lock()
	p.compare.next = time.Time{}
	n.mu.Unlock()
	n.tryRelay(id)
	waitFor(t, "the comparison ends", func() bool {
		n.mu.Lock()
		defer n.mu.Unlock()
		return !n.relayTries[id]
	})
}

// staying returns how long node n keeps packets to id on a relay.
func staying(n *Node, id string) time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.packetPeer(id).relayStay
}

// Two nodes whose UDP path carries packets badly send through a relay that
// does it well, and over their path again once it does.
func TestPoorDirectPathGivesWay(t *testing.T) {
	a, b, r, boxes, q := measured(t, directIdle)
	q.set("ab", 270*time.Millisecond, 0.3)
	goDirect(t, a, b)
	a.tryRelay(nid("b"))
	waitFor(t, "a and b send through r", bothSend(a, b, wire.WayUDPRelay))
	if !hasDirect(a, nid("b")) || !hasDirect(b, nid("a")) {
		t.Fatal("the path ended, so nothing measures it")
	}
	if node, _ := findTopo(a.Topology(), nid("b")); node.Via != nid("r") || node.Direct || a.PacketEndpoint(nid("b")) != "" {
		t.Fatalf("the topology shows %+v", node)
	}
	a.SendPacket(nid("b"), wg("through r"))
	waitFor(t, "the packet arrives", func() bool { return boxes[b].has(nid("a"), string(wg("through r"))) })
	if a.packetPeer(nid("r")).direct.Load().Idle() > time.Second || a.packetPeer(nid("b")).direct.Load().Idle() < time.Millisecond {
		t.Fatal("the packet did not go through the relay")
	}
	if a.packetPeer(nid("b")).relayIdle() > time.Second {
		t.Fatal("the packet does not keep the path open")
	}

	// The path got better: it takes the packets back, but not at once.
	q.set("ab", 100*time.Millisecond, 0)
	a.tryRelay(nid("b"))
	a.mu.Lock()
	again := a.relayTries[nid("b")]
	a.mu.Unlock()
	if again {
		t.Fatal("comparing again at once")
	}
	comparing(t, a, nid("b"))
	waitFor(t, "a and b send directly", bothSend(a, b, wire.WayDirect))

	// It got worse again soon: the relay keeps the packets for longer.
	if got := staying(a, nid("b")); got != relayMinStay {
		t.Fatalf("on the relay for %s at first", got)
	}
	q.set("ab", 270*time.Millisecond, 0.3)
	comparing(t, b, nid("a"))
	waitFor(t, "a and b send through r again", bothSend(a, b, wire.WayUDPRelay))
	if staying(a, nid("b")) != 2*relayMinStay || staying(b, nid("a")) != 2*relayMinStay {
		t.Fatalf("on the relay for %s and %s", staying(a, nid("b")), staying(b, nid("a")))
	}

	// Without the relay, the path takes the packets, good or bad.
	r.Configure(&config.Node{ID: nid("r"), Name: "r"})
	waitFor(t, "a and b send directly without r", bothSend(a, b, wire.WayDirect))
}

// A UDP path that is not clearly worse keeps the packets, and the nodes
// compare again only after a while, or when it got worse.
func TestFairDirectPathStays(t *testing.T) {
	a, b, _, _, q := measured(t, directIdle)
	q.set("ab", 200*time.Millisecond, 0.02)
	goDirect(t, a, b)
	comparing(t, a, nid("b"))
	if !bothSend(a, b, wire.WayDirect)() {
		t.Fatal("left a path that is about as good")
	}
	p := a.packetPeer(nid("b"))
	due := func(direct time.Duration, later time.Duration) bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		was := p.compare
		defer func() { p.compare = was }()
		p.compare.next = p.compare.next.Add(-later)
		return p.compareDue(direct)
	}
	comparing(t, a, nid("b")) // The next one is a minute away now.
	for _, c := range []struct {
		name          string
		direct, later time.Duration
		want          bool
	}{
		{"as before", 220 * time.Millisecond, relayRetry, false},
		{"as before, after the wait", 220 * time.Millisecond, 2 * relayRetry, true},
		{"worse", 500 * time.Millisecond, relayRetry, true},
		{"worse, but just compared", 500 * time.Millisecond, 0, false},
		{"better than any relay", 20 * time.Millisecond, time.Hour, false},
	} {
		if got := due(c.direct, c.later); got != c.want {
			t.Errorf("%s: due = %v", c.name, got)
		}
	}
}

// While a relay carries the packets, a UDP path that comes up does not take
// them before it is measured.
func TestNewDirectPathIsMeasuredFirst(t *testing.T) {
	a, b, _, _, q := measured(t, directIdle)
	q.set("ab", 270*time.Millisecond, 0.3)
	noDirect(a, b)
	a.SendPacket(nid("b"), wg("first"))
	waitFor(t, "a and b send through r", bothSend(a, b, wire.WayUDPRelay))
	for _, n := range []*Node{a, b} {
		n.mu.Lock()
		clear(n.directWaits)
		n.mu.Unlock()
	}
	goDirect(t, a, b)
	comparing(t, a, nid("b"))
	if !bothSend(a, b, wire.WayUDPRelay)() {
		t.Fatal("a poor path took the packets")
	}
	q.set("ab", 30*time.Millisecond, 0)
	comparing(t, a, nid("b"))
	waitFor(t, "a and b send directly", bothSend(a, b, wire.WayDirect))
}

// After a pause, which closes the UDP paths, packets go through the relay
// again without a new agreement.
func TestRelayOutlivesAPause(t *testing.T) {
	a, b, _, _, q := measured(t, 500*time.Millisecond)
	q.set("ab", 270*time.Millisecond, 0.3)
	goDirect(t, a, b)
	a.tryRelay(nid("b"))
	waitFor(t, "a and b send through r", bothSend(a, b, wire.WayUDPRelay))
	waitFor(t, "the paths close", func() bool {
		return !hasDirect(a, nid("b")) && !hasDirect(a, nid("r")) && !hasDirect(b, nid("r"))
	})
	// No agreement from here on.
	for _, n := range []*Node{a, b} {
		route.Handle(n.router, wire.MethodRelayOffer, func(context.Context, string, wire.RelayOffer) (any, error) {
			return nil, wire.Errorf(wire.CodeFailed, "no")
		})
	}
	waitFor(t, "a and b send through r after the pause", func() bool {
		a.SendPacket(nid("b"), wg("again"))
		b.SendPacket(nid("a"), wg("again"))
		return bothSend(a, b, wire.WayUDPRelay)()
	})
}

// An earlier gst sends over the UDP path whenever there is one, so this
// node does too.
func TestComparingWithAnEarlierGst(t *testing.T) {
	a, b, _, _, q := measured(t, directIdle)
	q.set("ab", 270*time.Millisecond, 0.3)
	route.Handle(b.router, wire.MethodRelayOffer, func(context.Context, string, wire.RelayOffer) (any, error) {
		return map[string]string{"node": nid("r")}, nil
	})
	goDirect(t, a, b)
	comparing(t, a, nid("b"))
	if got := a.PacketWay(nid("b")); got != wire.WayDirect {
		t.Fatalf("a sends %q", got)
	}
}

func TestRelayWins(t *testing.T) {
	ms := func(rtt, loss float64) time.Duration { return cost(wire.Quality{RTTMS: rtt, Loss: loss}) }
	for _, c := range []struct {
		name          string
		relay, direct time.Duration
		won, keeps    bool
	}{
		{"far better", ms(177, 0), ms(270, 0.25), true, true},
		{"as good", ms(177, 0), ms(177, 0), false, false},
		{"a lost beat", ms(150, 0), ms(150, 1.0/60), false, false},
		{"a little better", ms(150, 0), ms(190, 0), false, true},
		{"a lossy local network", ms(100, 0), ms(1, 0.05), false, false},
	} {
		if won, keeps := relayWins(c.relay, c.direct, false), relayWins(c.relay, c.direct, true); won != c.won || keeps != c.keeps {
			t.Errorf("%s: wins %v, keeps the packets %v", c.name, won, keeps)
		}
	}
	if got := through(wire.Quality{RTTMS: 10, Loss: 0.5}, wire.Quality{RTTMS: 20, Loss: 0.5}); got.RTTMS != 30 || got.Loss != 0.75 {
		t.Errorf("through = %+v", got)
	}
}
