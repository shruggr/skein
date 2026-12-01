package host

import "time"

// reap stops the machines idle for ms with nothing queued (router.ts:1635-1642): no call in flight
// either way, no host arrival queued, the last call at least ms ago.
func (h *Host) reap(ms int64) {
	h.mu.Lock()
	ls := h.loaded.values()
	h.mu.Unlock()
	for _, l := range ls {
		handle := l.Row.Handle
		h.mu.Lock()
		_, queued := h.queues[handle]
		cur, ok := h.loaded.get(handle)
		if !ok || cur != l || l.Machine.Busy() > 0 || queued || time.Since(l.Machine.Last()) < time.Duration(ms)*time.Millisecond {
			h.mu.Unlock()
			continue
		}
		h.loaded.del(handle)
		h.mu.Unlock()
		h.say("router", handle+": idle, stopped")
		_ = h.stopMachine(handle, l.Machine)
	}
}
