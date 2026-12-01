package pool

import "context"

// The per-instance commit queue. A queue exists while a job of its handle runs or waits: the first
// job makes it, the last one's release deletes it. The running job is not in `waiting`; it holds
// the TURN from acquire to release and runs on its own caller's goroutine. p.mu guards the map and
// every queue, held only for these few slice and map operations.

type turn struct {
	ready   chan struct{} // closed when this job may run
	granted bool          // set by release under p.mu
}

type queue struct{ waiting []*turn } // FIFO

// acquire: the turn of key, after every job that reached it before.
func (p *Pool) acquire(ctx context.Context, key string) error {
	p.mu.Lock()
	q := p.queues[key]
	if q == nil {
		p.queues[key] = &queue{}
		p.mu.Unlock()
		return nil
	}
	t := &turn{ready: make(chan struct{})}
	q.waiting = append(q.waiting, t)
	p.mu.Unlock()
	select {
	case <-t.ready:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		if t.granted {
			// Handed the turn while giving up: hand it on.
			p.mu.Unlock()
			p.release(key)
			return ctx.Err()
		}
		for i, x := range q.waiting {
			if x == t {
				q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
				break
			}
		}
		p.mu.Unlock()
		return ctx.Err()
	}
}

// release: the turn to the next waiting job, or the queue is gone.
func (p *Pool) release(key string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.queues[key]
	if len(q.waiting) == 0 {
		delete(p.queues, key)
		return
	}
	t := q.waiting[0]
	q.waiting[0] = nil
	q.waiting = q.waiting[1:]
	t.granted = true
	close(t.ready)
}
