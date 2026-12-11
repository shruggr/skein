// Package due is the host's DUE SERVICE (kernel-app stage 3: one step per write; a due thread is
// run by its own call). The host registers it with its tool (gohost/host); a test stands it up the
// same way beside a tool of its own.
package due

// THE DUE SERVICE (kernel-app stage 3: one step per write; a due thread is run by its own call). A
// step that creates a thread or makes one due states that thread's own name `kernel/thread/<T>`
// among its facts (a MARKER, at a place > 0), and a thread's own step is its place-0 row under that
// name. The service is a DURABLE service of the host's tool (gohost/tell): told every save of a
// `kernel/thread/` fact of any instance, it makes ONE due call (pool.Due) per told fact, in the
// order told — the thread named, nothing else — and the kernel decides: it runs the thread's one
// next step in a write of its own, or answers that nothing is to do (a repeat, a thread not due).
// Calls are never merged: two facts naming one thread are two calls.
//
// The stock host writes ONE STEP AT A TIME: a COMMIT's job writes its admitting step and ends; this
// service makes every step after it — a handler's, a launched thread's, a woken waiter's — each
// call a job of its own in the instance's queue, after the jobs queued before it (other requests are
// handled before a handler's step runs). No guarantee rests on that order: a step's write holds what
// it read, and a changed read makes the kernel run that one call again. A crash, or a call that
// failed, leaves nothing owed unfound: the fact's save stays below this service's progress.
//
// A told save is DONE when each of its facts had its call answered, or its instance does not run and
// the work is kept for its start (tell.Work.Skip), or it is no instance (dropped). Any other failure
// is logged and the call made again after a back-off: nothing times out. So a crash between a
// commit step and its handler's step loses nothing: the fact's save stays below the service's
// progress until its call is answered, and the next start tells it again.

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/tell"
)

// ThreadFacts: the names of a thread's steps and markers, `kernel/thread/<thread, base32>`.
const ThreadFacts = pool.ThreadFacts

// Runner: the due service of one pool, and its stop (its calls cancelled and waited for).
type Runner struct {
	p        *pool.Pool
	log      *slog.Logger
	mu       sync.Mutex
	stopping bool
	wg       sync.WaitGroup
	ctx      context.Context
	cancel   context.CancelFunc
}

// New: the due service over p; log nil: slog.Default().
func New(p *pool.Pool, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Runner{p: p, log: log, ctx: ctx, cancel: cancel}
}

// Name: the service's name in the tool.
const Name = "due"

// Service: the due service as a durable service of the tool: every instance's `kernel/thread/`
// facts.
func (d *Runner) Service() tell.Service {
	return tell.Service{Name: Name, Durable: true, Handle: d.told,
		Patterns: []tell.Pattern{{Prefix: ThreadFacts}}}
}

// told: the tool's handler, on the service's goroutine: one due call per fact of w (of w.For
// only, at an instance's start), in order; then w done. An instance that does not run: w kept for
// its start (or dropped: no instance), its other facts not called. Nothing once the host's stop
// began (w is told again at the next start).
func (d *Runner) told(w *tell.Work) {
	d.mu.Lock()
	if d.stopping {
		d.mu.Unlock()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()
	kept := map[string]bool{}
	for _, f := range w.Facts {
		if (w.For != "" && f.Source != w.For) || kept[f.Source] {
			continue
		}
		thread, err := cid.Decode(strings.TrimPrefix(f.Name, ThreadFacts))
		if err != nil {
			d.log.Error("host: a thread fact names no thread", "handle", f.Source, "fact", f.Name, "error", err)
			continue
		}
		for failures := 0; ; failures++ {
			_, err := d.p.Due(d.ctx, f.Source, thread, time.Now())
			if err == nil {
				break
			}
			if errors.Is(err, pool.ErrStopped) || errors.Is(err, pool.ErrNoState) {
				k, serr := w.Skip(f.Source)
				if serr == nil && k {
					kept[f.Source] = true
					break
				}
				if serr != nil {
					d.log.Warn("host: keeping a due thread for its instance's start; again later", "handle", f.Source, "error", serr)
				}
			} else if d.ctx.Err() == nil {
				d.log.Warn("host: a due call failed; again later", "handle", f.Source, "thread", thread, "error", err)
			}
			if tell.Pause(d.ctx, failures) != nil {
				return // the host stops: the next start tells it again
			}
		}
	}
	w.Done()
}

// Stop: no due call starts from now; the one in flight is cancelled and waited for (before the
// tool, the pool and the store close). What is not done stays below the service's progress: the
// next start tells it again.
func (d *Runner) Stop() {
	d.mu.Lock()
	d.stopping = true
	d.mu.Unlock()
	d.cancel()
	d.wg.Wait()
}
