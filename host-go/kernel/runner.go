package kernel

import (
	"errors"
	"sync"
)

// Runner is the Node worker's equivalent (wasm-worker.ts; plan B2): one goroutine owning an
// Instance, its calls taken from a FIFO inbox one at a time in arrival order. The Hooks run on
// that goroutine (the wallet answered synchronously there, the notices in order).
type Runner struct {
	mu      sync.Mutex
	cond    *sync.Cond
	inbox   []job
	stopped bool
	done    chan struct{}
}

type job struct {
	f   func(*Instance) ([]byte, error)
	out chan jobResult
}

type jobResult struct {
	b   []byte
	err error
}

// ErrStopped: the Runner was stopped.
var ErrStopped = errors.New("kernel: the runner is stopped")

// Run opens an Instance over s on a goroutine of its own (Open's skein_open(1)) and serves Do.
func (e *Engine) Run(s Store, h Hooks) (*Runner, error) {
	r := &Runner{done: make(chan struct{})}
	r.cond = sync.NewCond(&r.mu)
	opened := make(chan error, 1)
	go func() {
		defer close(r.done)
		i, err := e.Open(s, h)
		opened <- err
		if err != nil {
			return
		}
		defer i.Close()
		for {
			r.mu.Lock()
			for len(r.inbox) == 0 && !r.stopped {
				r.cond.Wait()
			}
			if len(r.inbox) == 0 {
				r.mu.Unlock()
				return
			}
			j := r.inbox[0]
			r.inbox = r.inbox[1:]
			r.mu.Unlock()
			b, err := j.f(i)
			j.out <- jobResult{b, err}
		}
	}()
	if err := <-opened; err != nil {
		return nil, err
	}
	return r, nil
}

// Do runs f on the instance's goroutine after everything that arrived before it.
func (r *Runner) Do(f func(*Instance) ([]byte, error)) ([]byte, error) {
	out := make(chan jobResult, 1)
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil, ErrStopped
	}
	r.inbox = append(r.inbox, job{f: f, out: out})
	r.cond.Signal()
	r.mu.Unlock()
	res := <-out
	return res.b, res.err
}

// Stop takes no more calls, lets those already in the inbox finish, and closes the Instance.
func (r *Runner) Stop() error {
	r.mu.Lock()
	r.stopped = true
	r.cond.Broadcast()
	r.mu.Unlock()
	<-r.done
	return nil
}

// queued: how many calls wait in the inbox (tests).
func (r *Runner) queued() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.inbox)
}
