package mesh

import (
	"cmp"
	"context"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/yangtau/ssh-tunnel/internal/direct"
	"github.com/yangtau/ssh-tunnel/internal/wire"
)

const (
	relayRetry = 30 * time.Second // first wait after a try at a relay fails
	relayWait  = 8 * time.Second  // for the UDP paths to the relays, on each side of a try
	maxRelays  = 8                // relays that a try looks at

	// Comparing a UDP path with the ways through relays.
	compareSamples = 20               // beats that the UDP path between the two nodes must have
	legSamples     = 8                // and those to a relay, which may be new
	compareTime    = 15 * time.Second // for those beats, on each side
	compareEvery   = time.Minute      // while packets go through a relay
	compareMaxWait = 30 * time.Minute // while the UDP path stays the better way
	relayMinStay   = 2 * time.Minute  // see useRelay
	relayMaxStay   = time.Hour
	relayMargin    = 50 * time.Millisecond // of cost; see relayWins
	lossCost       = time.Second           // of losing every packet; see cost
)

// Two nodes that find no UDP path between them, as behind NATs that give
// every destination another port, may each have one to a third node. When
// that node relays (gst relay), it carries their packets between its two
// paths, over UDP all the way, which beats the SSH links: those are TCP,
// where a lost packet holds up the ones behind it, and lead only where the
// links do.
//
// The two nodes agree on the relay with one routed call, relay.offer, so a
// node that knows nothing of relays is never sent through one. The caller
// names the relays it has a UDP path to, with the quality of each path; the
// callee finds its own paths to them and picks the relay with the best way
// through it. Both then send through that relay, which matters: each
// keeps its path to the relay by sending on it, and the relay its two
// paths by handing on what comes (see runDirect).
//
// The relay itself is told nothing. It hands a packet to its UDP path to
// the node named, and to the links when it has none, so that nothing is
// lost while a path is gone. A node gives a relay up when its path to it
// fails, or when nothing came back through it for as long as an idle path
// lasts, while it sent: WireGuard answers what it receives within 10
// seconds, so silence that long says that the other node left it. The next
// packets take another way and ask again. A pause gives nothing up: the paths
// to the relay close as they are idle, and the next packets open them again.
//
// The relay also serves as the node that tells the others their public
// addresses: the answers on a path to it name the source it saw, which the
// next offers of a UDP path carry, so the two nodes may yet find a path of
// their own. They keep trying.
//
// A UDP path between the two is not always the better way: some networks
// carry packets between two machines badly, and both well to a third. So
// once there are both, the way that carries the packets keeps them until
// the other is measured to be the better one. Every UDP path measures its
// round trip and its loss with the probes that keep it open (direct.Path's
// Quality), and the way through a relay is worth its two paths together.
// The nodes compare with the same call, relay.offer, in which the caller
// also names what it measures of the path between them; the callee picks a
// relay or that path, for both. The path stays open while a relay stands in
// for it, which is what measures it.
//
// Three things keep packets from going to and fro. A relay must beat the
// path by a margin, and then keeps the packets until it no longer wins by
// half of that (relayWins). It keeps them for a while in any case, longer
// each time that the path took them back and soon lost them again
// (useRelay), as one does that fails only under load. And a comparison that
// changed nothing makes the next one wait, longer each time, unless the
// path got worse (compareDue).

// relayPacket sends packet to the node of p through relay, and reports
// whether it went. It gives up a relay that it can have no UDP path to, or
// that nothing came back through.
func (n *Node) relayPacket(p *packetPeer, relay *string, packet []byte) bool {
	now := time.Now().UnixNano()
	if now-p.relaySent.Swap(now) > int64(n.directIdle) {
		p.relayHeard.Store(now) // Nothing was to come back during the pause.
	}
	path := n.packetPeer(*relay).direct.Load()
	if path == nil {
		// Closed as it was idle, unless tries at it fail.
		n.tryDirect(*relay)
	}
	if now-p.relayHeard.Load() > int64(n.directIdle) || path == nil && n.directFails(*relay) {
		n.mu.Lock()
		left := p.leaveRelay(relay)
		if left && p.direct.Load() != nil {
			p.compared(p.comparedCost) // The relay may fail again: not at once.
		}
		n.mu.Unlock()
		if left {
			n.Update()
		}
		return false
	}
	return path != nil && path.WriteRelay(direct.RelayTo, p.key, packet) == nil
}

// relayIdle returns how long ago a packet was last to go through a relay.
func (p *packetPeer) relayIdle() time.Duration {
	return time.Since(time.Unix(0, p.relaySent.Load()))
}

// directFails reports whether the latest try at a UDP path to node id
// failed, or the path did.
func (n *Node) directFails(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.directCtx == nil || n.directWaits[id].wait > 0
}

// carry handles a packet that a relay carries, which came over the UDP
// path to node from, whose id in packets is key. One that names where it
// goes asks this node to relay it: to its UDP path to that node, or, while
// it has none, along the links, as from sent it. One that names where it
// came from is for this node, and from is the relay.
func (n *Node) carry(from string, key [direct.NodeLen]byte, kind direct.Relay, node [direct.NodeLen]byte, packet []byte) {
	other := hex.EncodeToString(node[:])
	peer, _ := n.packets.Load(other)
	switch kind {
	case direct.RelayTo:
		if !n.relaying.Load() {
			return
		}
		if peer != nil {
			if path := peer.(*packetPeer).direct.Load(); path != nil && path.WriteRelay(direct.RelayFrom, key, packet) == nil {
				return
			}
		}
		n.router.Forward(from, other, packet)
	case direct.RelayFrom:
		if peer != nil {
			if p := peer.(*packetPeer); p.relayIs(from) {
				p.relayHeard.Store(time.Now().UnixNano())
			}
		}
		n.deliver(other, packet)
	}
}

func (p *packetPeer) relayIs(id string) bool {
	relay := p.relay.Load()
	return relay != nil && *relay == id
}

// PacketRelay returns the id of the relay that packets to node id go
// through now; empty when they go another way.
func (n *Node) PacketRelay(id string) string {
	if relay := n.packetPeer(id).relay.Load(); relay != nil && n.packetPeer(*relay).direct.Load() != nil {
		return *relay
	}
	return ""
}

// useRelay makes packets to node id go through relay. They stay there for
// relayMinStay before a UDP path between the two nodes may take them, or
// twice as long as the last time when that path has taken them back since,
// for less than that time.
func (n *Node) useRelay(id, relay string) {
	p := n.packetPeer(id)
	n.mu.Lock()
	old := p.relay.Load()
	if old == nil {
		if time.Since(p.directSince) < p.relayStay {
			p.relayStay = min(2*p.relayStay, relayMaxStay)
		} else {
			p.relayStay = relayMinStay
		}
		p.compare = directWait{next: time.Now().Add(p.relayStay)}
	}
	if old == nil || *old != relay {
		p.relayHeard.Store(time.Now().UnixNano())
		p.relay.Store(&relay)
	}
	p.relayFails.Store(0)
	n.mu.Unlock()
	if old == nil || *old != relay {
		n.log.Printf("UDP relay to %s: through %s", n.nodeName(id), n.nodeName(relay))
		n.Update()
	}
}

// useDirect makes packets to node id go over the UDP path to it.
func (n *Node) useDirect(id string) {
	p := n.packetPeer(id)
	n.mu.Lock()
	left := p.leaveRelay(p.relay.Load())
	n.mu.Unlock()
	if left {
		n.log.Printf("UDP relay to %s: left for the UDP path", n.nodeName(id))
		n.Update()
	}
}

// leaveRelay makes packets to the node of p no longer go through relay,
// and reports whether they did. Node.mu is held.
func (p *packetPeer) leaveRelay(relay *string) bool {
	if relay == nil || !p.relay.CompareAndSwap(relay, nil) {
		return false
	}
	p.compare = directWait{}
	if p.direct.Load() != nil {
		p.directSince = time.Now()
	}
	return true
}

// dropRelays gives up the relays that keep reports no longer to be one.
// n.mu is held.
func (n *Node) dropRelays(keep func(relay string) bool) {
	n.packets.Range(func(_, value any) bool {
		p := value.(*packetPeer)
		if relay := p.relay.Load(); relay != nil && !keep(*relay) {
			p.leaveRelay(relay)
		}
		return true
	})
}

// relayNodes returns the nodes of the network that relay, besides this one
// and but. n.mu is held.
func (n *Node) relayNodes(but string) []string {
	var list []string
	for id, e := range nodeEntries(n.table.Entries()) {
		if e.value.Relay && id != n.info.ID && id != but && !n.isRemoved(id) {
			list = append(list, id)
		}
	}
	slices.Sort(list)
	return list[:min(len(list), maxRelays)]
}

// cost is what ways compete on: the round trip, and for the loss, 10 ms
// for each percent. A lost packet costs a program about another round trip
// and the time to notice, and slows down what it sends from then on.
func cost(q wire.Quality) time.Duration {
	return time.Duration(q.RTTMS*float64(time.Millisecond) + q.Loss*float64(lossCost))
}

// through returns the quality of the way over two UDP paths.
func through(a, b wire.Quality) wire.Quality {
	return wire.Quality{RTTMS: a.RTTMS + b.RTTMS, Loss: 1 - (1-a.Loss)*(1-b.Loss)}
}

// relayWins reports whether packets should go through a relay rather than
// over the UDP path between two nodes, by the cost of each. The relay must
// win by relayMargin, or a quarter when that is more, as it takes the
// bandwidth of a third machine; one that has the packets, inUse, by half.
func relayWins(relay, direct time.Duration, inUse bool) bool {
	margin := max(relayMargin, direct/4)
	if inUse {
		margin /= 2
	}
	return relay+margin <= direct
}

// directQuality returns what this node measures of the UDP path to node
// id; nil when there is none, or it has not had samples beats yet.
func (n *Node) directQuality(id string, samples int) *wire.Quality {
	path := n.packetPeer(id).direct.Load()
	if path == nil {
		return nil
	}
	q, ok := n.quality(path)
	if !ok || q.Samples < samples {
		return nil
	}
	return &wire.Quality{RTTMS: float64(q.RTT.Microseconds()) / 1000, Loss: q.Loss}
}

// compareDue reports whether to compare the UDP path to the node of p,
// which costs direct now, with a relay. n.mu is held.
func (p *packetPeer) compareDue(direct time.Duration) bool {
	now := time.Now()
	switch {
	case p.relay.Load() != nil:
		return !now.Before(p.compare.next)
	case !relayWins(0, direct, false):
		return false // No relay is that good.
	case !now.Before(p.compare.next):
		return true
	}
	// Sooner when the path got worse, but not at once: it may be passing.
	asked := p.compare.next.Add(-p.compare.wait)
	return relayWins(p.comparedCost, direct, false) && now.Sub(asked) >= relayRetry
}

// compared notes that the UDP path to the node of p, which costs direct,
// was compared with a relay, or could not be. n.mu is held.
func (p *packetPeer) compared(direct time.Duration) {
	now := time.Now()
	switch {
	case p.relay.Load() == nil:
		wait := min(max(2*p.compare.wait, relayRetry), compareMaxWait)
		p.compare = directWait{next: now.Add(wait), wait: wait}
		p.comparedCost = direct
	case !now.Before(p.compare.next):
		p.compare.next = now.Add(compareEvery)
	}
}

// compareAnew makes the nodes compare their ways again soon, as this
// machine's network changed and what was measured no longer holds. n.mu is
// held.
func (n *Node) compareAnew() {
	n.packets.Range(func(_, value any) bool {
		p := value.(*packetPeer)
		p.compare, p.comparedCost, p.relayStay = directWait{}, 0, 0
		return true
	})
}

// tryRelay looks for a relay to node id in the background: once a try at a
// UDP path to it failed, unless a try at a relay failed recently, or, when
// a UDP path runs, to compare it with the ways through relays.
func (n *Node) tryRelay(id string) {
	p := n.packetPeer(id)
	runs := p.direct.Load() != nil
	direct := n.directQuality(id, compareSamples)
	if runs && direct == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case n.directCtx == nil, id == n.info.ID, n.onPacket.Load() == nil, n.removed != nil, n.relayTries[id]:
		return
	case !n.router.Reaches(id), n.isRemoved(id):
		return // The offer goes along the links.
	}
	relay := p.relay.Load()
	if direct != nil {
		if !p.compareDue(cost(*direct)) {
			return
		}
	} else {
		fails := p.relayFails.Load()
		if relay != nil || n.directWaits[id].wait == 0 ||
			fails > 0 && time.Since(time.Unix(0, p.relayAsked.Load())) < min(relayRetry<<min(fails-1, 8), directMaxWait) {
			return
		}
	}
	relays := n.relayNodes(id)
	if relay != nil {
		relays = []string{*relay} // Whether to leave it, not for which other one.
	}
	if len(relays) == 0 {
		return
	}
	wait := relayWait
	if direct != nil {
		wait = compareTime
	} else {
		p.relayAsked.Store(time.Now().UnixNano())
	}
	n.relayTries[id] = true
	ctx, cancel := context.WithTimeout(n.directCtx, 3*wait)
	go func() {
		defer cancel()
		why := n.offerRelay(ctx, id, relays, direct)
		n.mu.Lock()
		delete(n.relayTries, id)
		if direct != nil {
			p.compared(cost(*direct))
		}
		n.mu.Unlock()
		switch {
		case why == "" || ctx.Err() == context.Canceled:
		case direct != nil:
			n.trace(id, "comparing with a relay failed: %s", why)
		case p.relay.Load() == nil: // The other node's offer may have set one meanwhile.
			p.relayFails.Add(1)
			n.log.Printf("UDP relay to %s: %s", n.nodeName(id), why)
		}
	}()
}

// offerRelay is the side of a try at a relay that starts it; direct is
// what it measures of the UDP path to node id, if one runs. It returns why
// it found no relay, or could not compare, for the log, which leaves out
// what the other node reports.
func (n *Node) offerRelay(ctx context.Context, id string, relays []string, direct *wire.Quality) (why string) {
	legs := n.relayLegs(ctx, relays, direct != nil)
	if len(legs) == 0 {
		return "this machine has a UDP path to none of the relays"
	}
	var choice wire.RelayChoice
	if err := n.router.Call(ctx, id, wire.MethodRelayOffer, wire.RelayOffer{Relays: legs, Direct: direct}, &choice); err != nil {
		n.trace(id, "the offer of relays failed: %v", err)
		return "the other machine took none of the relays"
	}
	switch {
	case direct != nil && choice.Direct == nil:
		// An earlier gst, which sends over the UDP path while there is one.
		n.useDirect(id)
		return "the other machine does not compare"
	case direct != nil && choice.Node == "":
		n.traceChoice(id, *direct, choice)
		n.useDirect(id)
		return ""
	case !slices.ContainsFunc(legs, func(l wire.RelayLeg) bool { return l.Node == choice.Node }):
		return "the other machine picked a relay that was not offered"
	case direct != nil:
		n.traceChoice(id, *direct, choice)
	}
	n.useRelay(id, choice.Node)
	return ""
}

// traceChoice records how the UDP path to node id, which this node
// measures as direct, compared with a relay.
func (n *Node) traceChoice(id string, direct wire.Quality, choice wire.RelayChoice) {
	text := func(q wire.Quality) string { return fmt.Sprintf("%.1f ms, %.0f%% lost", q.RTTMS, 100*q.Loss) }
	way, relay := "the direct path", "none that both reach"
	if choice.Node != "" {
		way = "the relay " + n.nodeName(choice.Node)
	}
	if choice.Relay != nil {
		relay = text(*choice.Relay)
	}
	n.trace(id, "compared: direct %s here and %s there, relay %s: using %s", text(direct), text(*choice.Direct), relay, way)
}

// serveRelay answers relay.offer: of the relays that both nodes have a UDP
// path to, it picks the one with the best way through it, and, when a UDP
// path between the two runs, that relay or the path. When both nodes offer
// at once, the offer of the node with the lower id goes on.
func (n *Node) serveRelay(ctx context.Context, from string, offer wire.RelayOffer) (any, error) {
	n.mu.Lock()
	var err error
	switch {
	case n.directCtx == nil || n.onPacket.Load() == nil:
		err = wire.Errorf(wire.CodeFailed, "UDP paths are off on %s", n.info.Name)
	case from == n.info.ID:
		err = wire.Errorf(wire.CodeInvalidParams, "a relay needs another machine")
	case n.removed != nil || n.isRemoved(from):
		err = wire.Errorf(wire.CodeRemoved, "%s is not in this network", n.nodeName(from))
	case n.relayTries[from] && n.info.ID < from:
		err = wire.Errorf(wire.CodeFailed, "%s is offering relays itself", n.info.Name)
	}
	relays := n.relayNodes(from)
	name := n.info.Name
	n.mu.Unlock()
	if err != nil {
		return nil, err
	}
	theirs := map[string]wire.Quality{}
	for _, leg := range offer.Relays {
		theirs[leg.Node] = leg.Quality
	}
	relays = slices.DeleteFunc(relays, func(id string) bool { _, ok := theirs[id]; return !ok })
	var choice wire.RelayChoice
	for _, leg := range n.relayLegs(ctx, relays, offer.Direct != nil) {
		if way := through(leg.Quality, theirs[leg.Node]); choice.Relay == nil || cost(way) < cost(*choice.Relay) {
			choice.Node, choice.Relay = leg.Node, &way
		}
	}
	if offer.Direct == nil {
		if choice.Relay == nil {
			return nil, wire.Errorf(wire.CodeFailed, "%s has a UDP path to none of the relays offered", name)
		}
		n.useRelay(from, choice.Node)
		return choice, nil
	}

	// Each side measures the round trip and the loss both ways, so the two
	// differ only by chance; the worse counts.
	if choice.Direct = n.directQuality(from, legSamples); choice.Direct == nil {
		return nil, wire.Errorf(wire.CodeFailed, "%s has not measured the UDP path yet", name)
	}
	p := n.packetPeer(from)
	direct := max(cost(*offer.Direct), cost(*choice.Direct))
	if choice.Relay != nil && relayWins(cost(*choice.Relay), direct, p.relay.Load() != nil) {
		n.traceChoice(from, *choice.Direct, wire.RelayChoice{Node: choice.Node, Relay: choice.Relay, Direct: offer.Direct})
		n.useRelay(from, choice.Node)
	} else {
		choice.Node = ""
		n.traceChoice(from, *choice.Direct, wire.RelayChoice{Relay: choice.Relay, Direct: offer.Direct})
		n.useDirect(from)
	}
	n.mu.Lock()
	p.compared(cost(*choice.Direct))
	n.mu.Unlock()
	return choice, nil
}

// relayLegs finds the UDP paths to relays, and returns those that it has
// within relayWait, each with its quality. To compare them with a UDP path
// between the two nodes, it gives them compareTime to be measured well.
func (n *Node) relayLegs(ctx context.Context, relays []string, compare bool) []wire.RelayLeg {
	wait, samples := relayWait, 0
	if compare {
		wait, samples = compareTime, legSamples
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var mu sync.Mutex
	var wg sync.WaitGroup
	legs := []wire.RelayLeg{}
	for _, id := range relays {
		wg.Go(func() {
			if q := n.measure(ctx, id, samples); q != nil {
				mu.Lock()
				defer mu.Unlock()
				legs = append(legs, wire.RelayLeg{Node: id, Quality: *q})
			}
		})
	}
	wg.Wait()
	slices.SortFunc(legs, func(a, b wire.RelayLeg) int { return cmp.Compare(a.Node, b.Node) })
	return legs
}

// measure returns the quality of the UDP path to node id, once it had
// samples beats; it asks for a path when there is none. It returns nil when
// a try found none, or nothing measured the path before ctx is done.
func (n *Node) measure(ctx context.Context, id string, samples int) *wire.Quality {
	p := n.packetPeer(id)
	for {
		if p.direct.Load() != nil {
			if q := n.directQuality(id, samples); q != nil {
				return q
			}
		} else if n.tryDirect(id); !n.trying(id) && p.direct.Load() == nil {
			return nil // A try found none, and the next one waits.
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// trying reports whether a try at a UDP path to node id runs.
func (n *Node) trying(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.directTries[id] != nil
}
