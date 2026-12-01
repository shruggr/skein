package kernel

import (
	"errors"
	"sync"

	"github.com/shruggr/skein/host-go/cbor"
)

// Runner is the Node worker's equivalent (wasm-worker.ts; plan B2): one goroutine owning an
// Instance, its calls taken from a FIFO inbox one at a time in arrival order. The Hooks run on
// that goroutine (the wallet answered synchronously there, the notices in order).
//
// It ends three ways: Stop (the inbox drained first), a "stop" frame (the jobs behind it get
// ErrStopped, as the worker exits after replying to it), or the instance's panic (the job in which
// it came gets its reply; every job behind it and every later call gets ErrDead, as the worker
// exits after replying: wasm-worker.ts:119). Done is closed when it has ended.
type Runner struct {
	mu      sync.Mutex
	cond    *sync.Cond
	inbox   []job
	running int
	stopped bool  // no more jobs taken in
	ended   error // ErrStopped or ErrDead once the runner has ended (what later calls get)
	err     error // Err: ErrDead after a panic, nil otherwise
	done    chan struct{}
}

type job struct {
	f    func(*Instance) ([]byte, error)
	then func(*Instance) // after the reply is handed back, before the next job (a start's drain)
	stop bool            // the runner ends after this job (the "stop" frame)
	out  chan jobResult
}

type jobResult struct {
	b   []byte
	err error
}

// ErrStopped: the Runner was stopped.
var ErrStopped = errors.New("kernel: the runner is stopped")

// Run opens an Instance over s on a goroutine of its own (Open's skein_open(1)) and serves Do.
func (e *Engine) Run(s Store, h Hooks) (*Runner, error) {
	return e.run(func() (*Instance, error) { return e.Open(s, h) })
}

// RunChain opens the host chain's holder over s (OpenChain: skein_open_chain(1, network)) on the
// runner's goroutine: the chain holder machine (wasm-kernel.ts:165-177), its own backlog.
func (e *Engine) RunChain(s Store, network string, h Hooks) (*Runner, error) {
	return e.run(func() (*Instance, error) { return e.OpenChain(s, network, h) })
}

func (e *Engine) run(open func() (*Instance, error)) (*Runner, error) {
	r := &Runner{done: make(chan struct{})}
	r.cond = sync.NewCond(&r.mu)
	opened := make(chan error, 1)
	go func() {
		defer close(r.done)
		i, err := open()
		opened <- err
		if err != nil {
			r.end(ErrStopped, nil)
			return
		}
		defer i.Close()
		for {
			r.mu.Lock()
			for len(r.inbox) == 0 && !r.stopped {
				r.cond.Wait()
			}
			if len(r.inbox) == 0 {
				r.ended = ErrStopped
				r.mu.Unlock()
				return
			}
			j := r.inbox[0]
			r.inbox = r.inbox[1:]
			r.running = 1
			r.mu.Unlock()
			b, err := j.f(i)
			j.out <- jobResult{b, err}
			if j.then != nil {
				j.then(i)
			}
			r.mu.Lock()
			r.running = 0
			r.mu.Unlock()
			if i.dead {
				r.end(ErrDead, ErrDead)
				return
			}
			if j.stop {
				r.end(ErrStopped, nil)
				return
			}
		}
	}()
	if err := <-opened; err != nil {
		return nil, err
	}
	return r, nil
}

// end: the runner takes nothing more; the jobs still in the inbox get `ended`.
func (r *Runner) end(ended, err error) {
	r.mu.Lock()
	r.stopped = true
	r.ended = ended
	r.err = err
	left := r.inbox
	r.inbox = nil
	r.mu.Unlock()
	for _, j := range left {
		j.out <- jobResult{nil, ended}
	}
}

func (r *Runner) submit(j job) ([]byte, error) {
	j.out = make(chan jobResult, 1)
	r.mu.Lock()
	if r.stopped {
		err := r.ended
		if err == nil {
			err = ErrStopped
		}
		r.mu.Unlock()
		return nil, err
	}
	r.inbox = append(r.inbox, j)
	r.cond.Signal()
	r.mu.Unlock()
	res := <-j.out
	return res.b, res.err
}

// Do runs f on the instance's goroutine after everything that arrived before it.
func (r *Runner) Do(f func(*Instance) ([]byte, error)) ([]byte, error) {
	return r.submit(job{f: f})
}

// Frame is the worker's handle() (wasm-worker.ts:82-120) for one frame, dag-cbor {op, v}:
//   - "start": Start(); the reply is Start's; Drain() runs before the next job (its result unused);
//   - "drain": Drain(); "idle": {ok: null}; "stop": {ok: null}, then the runner ends (the jobs
//     behind it get ErrStopped);
//   - any other op: Instance.Call(frame) (chain-import included: the kernel answers it itself);
//   - an error from Start, Drain or Call: the reply {error: "<op>: <the error's text>"}.
//
// It returns an error only when the runner is gone (ErrStopped, ErrDead).
func (r *Runner) Frame(frame []byte) ([]byte, error) {
	op := opOf(frame)
	switch op {
	case "start":
		started := false
		return r.submit(job{
			f: func(i *Instance) ([]byte, error) {
				b, err := i.Start()
				if err != nil {
					return errorReply(op, err), nil
				}
				started = true
				return b, nil
			},
			then: func(i *Instance) {
				if started {
					_, _ = i.Drain()
				}
			},
		})
	case "drain":
		return r.submit(job{f: func(i *Instance) ([]byte, error) {
			b, err := i.Drain()
			if err != nil {
				return errorReply(op, err), nil
			}
			return b, nil
		}})
	case "idle":
		return r.submit(job{f: func(*Instance) ([]byte, error) { return okNull(), nil }})
	case "stop":
		return r.submit(job{f: func(*Instance) ([]byte, error) { return okNull(), nil }, stop: true})
	}
	return r.submit(job{f: func(i *Instance) ([]byte, error) {
		b, err := i.Call(frame)
		if err != nil {
			return errorReply(op, err), nil
		}
		return b, nil
	}})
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

// Done is closed when the runner has ended (Stop, a "stop" frame, the instance's panic).
func (r *Runner) Done() <-chan struct{} { return r.done }

// Err: ErrDead when the runner ended at the instance's panic; nil otherwise.
func (r *Runner) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Pending: the jobs queued plus the one running.
func (r *Runner) Pending() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.inbox) + r.running
}

// ------------------------------------------------------------ the worker's own replies

// opOf: the frame's op as the worker reads it (`f.op`); a frame without a text op is "undefined"
// (JavaScript's template text of a missing field) and goes to the kernel as any other op.
func opOf(frame []byte) string {
	v, err := cbor.Decode(frame)
	if err != nil {
		return "undefined"
	}
	m, ok := v.(map[string]any)
	if !ok {
		return "undefined"
	}
	op, ok := m["op"].(string)
	if !ok {
		return "undefined"
	}
	return op
}

// okNull: dag-cbor {ok: null}.
func okNull() []byte { return []byte{0xa1, 0x62, 'o', 'k', 0xf6} }

// errorReply: dag-cbor {error: "<op>: <message>"} (wasm-worker.ts:117).
func errorReply(op string, err error) []byte {
	msg := decodeUTF8([]byte(op + ": " + err.Error())) // the text as a JavaScript string holds it
	b, e := cbor.Encode(map[string]any{"error": msg})
	if e != nil {
		panic(e) // a valid UTF-8 text always encodes
	}
	return b
}
