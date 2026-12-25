package direct

import (
	"net/netip"
	"slices"
	"time"
)

const (
	lossWindow = 60         // the beats that the loss counts, so about a minute
	lossWait   = staleLimit // an answer that takes longer counts as lost
)

// Quality is how well the pair of addresses in use carries packets.
type Quality struct {
	RTT     time.Duration // smoothed
	Loss    float64       // the share of beats without an answer: lost on the way there or back
	Samples int           // the beats that Loss counts; with none, it is 0
}

// beat is a probe of the address in use, for the loss.
type beat struct {
	at       time.Time
	answered bool
}

// beats are the latest probes of remote, the address in use, one for each
// beatInterval however many leave, so that the seconds in which a path
// probes faster, as it does when it hears nothing, weigh no more than others.
type beats struct {
	remote netip.AddrPort
	list   []beat
}

// sent notes the probes that leave to remote from now on.
func (b *beats) sent(remote netip.AddrPort, now time.Time) {
	if b.remote != remote {
		*b = beats{remote: remote}
	}
	if n := len(b.list); n > 0 && now.Sub(b.list[n-1].at) < beatInterval {
		return
	}
	if most := lossWindow + int(lossWait/beatInterval); len(b.list) >= most {
		b.list = slices.Delete(b.list, 0, len(b.list)-most+1)
	}
	b.list = append(b.list, beat{at: now})
}

// answered notes the answer to a probe that left to remote at the time at.
func (b *beats) answered(remote netip.AddrPort, at time.Time) {
	if b.remote != remote {
		return
	}
	for i := len(b.list) - 1; i >= 0; i-- {
		if since := at.Sub(b.list[i].at); since >= 0 {
			if since < probeInterval { // Later ones belong to no beat.
				b.list[i].answered = true
			}
			return
		}
	}
}

// loss returns the share of the beats without an answer, of those that had
// the time to get one, and how many those are.
func (b *beats) loss(now time.Time) (float64, int) {
	var lost, settled int
	for _, e := range b.list {
		if now.Sub(e.at) <= lossWait {
			break
		}
		settled++
		if !e.answered {
			lost++
		}
	}
	if settled == 0 {
		return 0, 0
	}
	return float64(lost) / float64(settled), settled
}

// Quality measures the pair of addresses in use; false while there is no
// pair, or nothing measured its round trip yet, as when the other side's
// probes confirmed it.
func (p *Path) Quality() (Quality, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	remote := bestRemote(p.best.Load())
	t := p.targets[remote]
	if t == nil || t.samples == 0 {
		return Quality{}, false
	}
	q := Quality{RTT: t.rtt}
	if p.beats.remote == remote {
		q.Loss, q.Samples = p.beats.loss(time.Now())
	}
	return q, true
}
