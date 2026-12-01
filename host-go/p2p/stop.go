package p2p

import (
	"fmt"
	"sync"
)

// drop is p2p.ts drop: handle leaves its node (its beats stopped, its liveness forgotten); the node stops with its
// last handle (not the host node), else follows the handles left.
func (h *Host) drop(handle string) {
	h.mu.Lock()
	n := h.byHandle[handle]
	if n == nil {
		h.mu.Unlock()
		return
	}
	hs := n.handles[handle]
	delete(n.handles, handle)
	for i, x := range n.order {
		if x == handle {
			n.order = append(n.order[:i:i], n.order[i+1:]...)
			break
		}
	}
	delete(h.byHandle, handle)
	left := len(n.handles)
	keep := left > 0 || n.isHost
	if !keep {
		delete(h.nodes, n.id)
	}
	h.mu.Unlock()
	if hs != nil {
		for _, b := range hs.beats {
			b.stop()
		}
	}
	h.live.drop(handle)
	if keep {
		h.resubscribe(n)
		h.say(handle, fmt.Sprintf("libp2p: left the node of its key %s (%d instances on it)", n.id, left))
		return
	}
	h.closeNode(n)
}

// closeNode stops a node: discovery, HTTP (in-flight requests aborted "the node stopped"), pubsub, DHT, the host.
func (h *Host) closeNode(n *node) {
	if n.fetch != nil {
		n.fetch.close()
	}
	if n.srv != nil {
		_ = n.srv.close() // every stream closed first: a response in progress ends unfinished for its peer
	}
	if n.mdns != nil {
		_ = n.mdns.Close()
	}
	n.cancel() // then every handler's request context (serveHTTPWith): one still running (an event stream) returns
	n.wg.Wait()
	n.subMu.Lock()
	for _, s := range n.subs {
		s.Cancel()
	}
	n.subMu.Unlock()
	if n.dht != nil {
		_ = n.dht.Close()
	}
	if err := n.h.Close(); err != nil {
		h.say(h.nameOf(n), "libp2p: stop: "+err.Error())
	}
}

// Stop is p2p.ts stop: every node stopped at once, its handles with it (their stored beats stay); every dial,
// stream and request in flight aborted "the node stopped". Declares in progress settle first.
func (h *Host) Stop() error {
	h.mu.Lock()
	h.stopped = true
	h.mu.Unlock()
	h.declares.Wait()
	h.mu.Lock()
	nodes := make([]*node, 0, len(h.nodes))
	for _, n := range h.nodes {
		nodes = append(nodes, n)
	}
	var beats []*beacon
	for _, n := range nodes {
		for _, handle := range n.order {
			if hs := n.handles[handle]; hs != nil {
				for _, b := range hs.beats {
					beats = append(beats, b)
				}
			}
			delete(h.byHandle, handle)
			h.live.forget(handle)
		}
		n.handles = map[string]*handleState{}
		n.order = nil
		delete(h.nodes, n.id)
	}
	h.mu.Unlock()
	for _, b := range beats {
		b.stop()
	}
	var wg sync.WaitGroup
	for _, n := range nodes {
		wg.Add(1)
		go func() { defer wg.Done(); h.closeNode(n) }()
	}
	wg.Wait()
	return nil
}
