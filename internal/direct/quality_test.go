package direct

import (
	"net/netip"
	"testing"
	"time"
)

// The loss counts one probe a second of the address in use, once an answer
// had the time to come.
func TestLoss(t *testing.T) {
	addr, other := netip.MustParseAddrPort("192.0.2.1:1"), netip.MustParseAddrPort("192.0.2.2:2")
	start := time.Now()
	var b beats
	for i := range 2 * lossWindow {
		at := start.Add(time.Duration(i) * beatInterval)
		b.sent(addr, at)
		if i%4 != 0 {
			b.answered(addr, at.Add(time.Millisecond))
		}
		// A sweep's probes are none of the beats, answered or not.
		b.sent(addr, at.Add(probeInterval))
		if i%4 == 0 {
			b.answered(addr, at.Add(probeInterval+time.Millisecond))
		}
	}
	end := start.Add((2*lossWindow - 1) * beatInterval)
	if loss, n := b.loss(end.Add(lossWait)); n != lossWindow+1 || loss < 0.2 || loss > 0.3 {
		t.Fatalf("lost %.2f of %d", loss, n)
	}
	if _, n := b.loss(start); n != 0 {
		t.Fatalf("%d beats count before an answer could come", n)
	}
	b.answered(other, end)
	b.sent(other, end)
	if _, n := b.loss(end.Add(time.Hour)); n != 1 {
		t.Fatalf("%d beats count after a move to another address", n)
	}
}

// A path measures the pair in use with its own probes.
func TestQuality(t *testing.T) {
	addr := netip.MustParseAddrPort("192.0.2.1:1")
	p := newTestPath(t, addr)
	if _, ok := p.Quality(); ok {
		t.Fatal("measured without a pair")
	}
	// Ten seconds ago, a beat a second, of which every other one is answered.
	start := time.Now().Add(-10 * time.Second)
	p.record(addr, netip.Addr{}, 40*time.Millisecond, true, start)
	for i := range 6 {
		at := start.Add(time.Duration(i) * beatInterval)
		p.targets[addr].heard = at
		p.due(at)
		if i%2 == 0 {
			p.answered(addr, addr, netip.Addr{}, time.Since(at), true)
		}
	}
	q, ok := p.Quality()
	if !ok || q.Samples != 6 || q.Loss != 0.5 || q.RTT <= 0 {
		t.Fatalf("quality = %+v, %v", q, ok)
	}
	p.Remeasure()
	if q, ok := p.Quality(); ok {
		t.Fatalf("still %+v after the network changed", q)
	}
}
