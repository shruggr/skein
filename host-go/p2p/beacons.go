package p2p

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/host-go/membership"
)

// beacon is one running beacon (p2p.ts beats): what the next beat carries, its timer.
type beacon struct {
	mu     sync.Mutex
	b      membership.Beacon
	ticker *time.Ticker
	done   chan struct{}
	once   sync.Once
}

func (b *beacon) current() membership.Beacon { b.mu.Lock(); defer b.mu.Unlock(); return b.b }

func (b *beacon) stop() { b.once.Do(func() { b.ticker.Stop(); close(b.done) }) }

// Beacons is p2p.ts beacons (#126): each a new frame published on its topic every `Every` ms, on the node's clock;
// the first at once; a replacing beacon swaps what the next beat carries (its timer reset only when `Every`
// changed, no publish now); one line when a beacon starts or stops. No node: nothing beats.
func (h *Host) Beacons(handle string, bs []membership.Beacon) {
	h.mu.Lock()
	n := h.byHandle[handle]
	var hs *handleState
	if n != nil {
		hs = n.handles[handle]
	}
	if n == nil || hs == nil {
		h.mu.Unlock()
		return
	}
	want := map[string]membership.Beacon{}
	var order []string
	for _, b := range bs {
		k := b.App + " " + b.Topic
		if _, ok := want[k]; !ok {
			order = append(order, k)
		}
		want[k] = b
	}
	var stopped []membership.Beacon
	var started []*beacon
	for k, x := range hs.beats {
		b, ok := want[k]
		if ok {
			x.mu.Lock()
			if b.Every != x.b.Every {
				x.ticker.Reset(every(b.Every))
			}
			x.b = b // the next beat carries it
			x.mu.Unlock()
			continue
		}
		x.stop()
		delete(hs.beats, k)
		stopped = append(stopped, x.current())
	}
	for _, k := range order {
		if _, ok := hs.beats[k]; ok {
			continue
		}
		b := want[k]
		x := &beacon{b: b, ticker: time.NewTicker(every(b.Every)), done: make(chan struct{})}
		hs.beats[k] = x
		started = append(started, x)
	}
	h.mu.Unlock()
	for _, b := range stopped {
		h.say(handle, fmt.Sprintf("libp2p: beacon %s (app %s) stopped", b.Topic, b.App))
	}
	for _, x := range started {
		h.runBeacon(n, hs, handle, x)
		b := x.current()
		h.say(handle, fmt.Sprintf("libp2p: beacon %s (app %s) every %d ms, %d bytes", b.Topic, b.App, b.Every, len(b.Body)))
	}
}

// runBeacon beats once now and then on the timer until the beacon stops.
func (h *Host) runBeacon(n *node, hs *handleState, handle string, x *beacon) {
	go h.beat(n, hs, handle, x)
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		for {
			select {
			case <-x.ticker.C:
				go h.beat(n, hs, handle, x)
			case <-x.done:
				return
			case <-n.ctx.Done():
				x.stop()
				return
			}
		}
	}()
}

// beat is p2p.ts beatOf: the beacon's body as it stands now, signed by the instance, published; the node's own
// beat into its liveness set (gossip does not echo it). A failed beat is dropped: the next one is the retry.
func (h *Host) beat(n *node, hs *handleState, handle string, x *beacon) {
	h.mu.Lock()
	current := h.byHandle[handle] == n && n.handles[handle] == hs
	h.mu.Unlock()
	if !current || h.o.Sign == nil || h.o.Identity == nil {
		return
	}
	b := x.current()
	sender, ok := h.o.Identity(handle)
	if !ok || len(sender) == 0 {
		return
	}
	frame, err := membership.BeaconFrame(b.Topic, b.Body, h.o.Now(), sender, func(d []byte) ([]byte, error) { return h.o.Sign(handle, d) })
	if err != nil {
		return
	}
	if _, err := h.Publish(handle, b.Topic, frame); err != nil {
		return
	}
	if h.live.takes(handle, b.Topic) {
		h.live.observe(handle, b.Topic, frame, n.h.ID().String())
	}
}

// Liveness is p2p.ts liveness (#138): the liveness handle's apps keep now; the node subscribes each topic (its
// messages judged by liveness alone) and leaves those nothing takes; one line per topic taken or left. No node:
// kept for when it starts.
func (h *Host) Liveness(handle string, lives []membership.Live) {
	h.live.set(handle, lives)
	h.mu.Lock()
	n := h.byHandle[handle]
	h.mu.Unlock()
	if n == nil {
		return
	}
	added, removed := h.resubscribe(n)
	for _, t := range added {
		var apps []string
		for _, l := range lives {
			if l.Topic == t {
				apps = append(apps, l.App)
			}
		}
		h.say(handle, fmt.Sprintf("libp2p: liveness %s (app %s)", t, strings.Join(apps, ", ")))
	}
	for _, t := range removed {
		h.say(handle, fmt.Sprintf("libp2p: %s left", t))
	}
	if len(added) > 0 {
		h.soon(n)
	}
}

// Live is liveness.ts live: every beat live on topic at handle (newer than the longest window), in the order kept.
func (h *Host) Live(handle, topic string) []membership.Beat { return h.live.live(handle, topic) }

// LiveRead is liveness.ts read: the beats live for app's liveness on topic, newest first; false: none kept.
func (h *Host) LiveRead(handle, app, topic string) ([]membership.Beat, bool) {
	return h.live.read(handle, app, topic)
}

// every is a beacon's interval (setInterval's: below 1 ms it is 1 ms).
func every(ms int64) time.Duration {
	if ms < 1 {
		ms = 1
	}
	return time.Duration(ms) * time.Millisecond
}
