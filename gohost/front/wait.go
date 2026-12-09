package front

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/tell"
)

// A paused request waits for its thread's fact (design 2d: a thread finishing is a fact). The
// kernel states `kernel/thread/<thread>` {state, update} under its own name in the write that holds
// the thread's last update; the store tells it (Service) only after that write is saved
// (kernel-zig/src/log.zig threadFact, scheduler.zig launchFor), so a waiter is never woken
// by a write rolled back. The waiter is registered, then the fact is read (latest by name): a fact
// saved before the waiter was registered is found by the read, one saved after wakes the waiter.
// The response is the kernel's (the `answer` op, scheduler.zig answerOf); the host decodes no
// update record.

// ThreadFacts: the names of the kernel's thread facts, `kernel/thread/<thread, base32>`.
const ThreadFacts = "kernel/thread/"

// threadFact: the fact's name of a thread.
func threadFact(thread cid.Cid) string { return ThreadFacts + thread.String() }

type waitKey struct {
	handle string
	name   string // kernel/thread/<thread>
}

type waiters struct {
	mu   sync.Mutex
	m    map[waitKey]chan struct{}
	stop context.Context
	end  context.CancelFunc
}

func newWaiters() *waiters {
	ctx, cancel := context.WithCancel(context.Background())
	return &waiters{m: map[waitKey]chan struct{}{}, stop: ctx, end: cancel}
}

// add: a waiter for the fact of (handle, thread); its channel is closed once when the fact is
// told.
func (ws *waiters) add(handle string, thread cid.Cid) (waitKey, chan struct{}) {
	k := waitKey{handle, threadFact(thread)}
	ch := make(chan struct{})
	ws.mu.Lock()
	ws.m[k] = ch
	ws.mu.Unlock()
	return k, ch
}

// remove: the waiter gone (answered, timed out, or the client went away).
func (ws *waiters) remove(k waitKey, ch chan struct{}) {
	ws.mu.Lock()
	if ws.m[k] == ch {
		delete(ws.m, k)
	}
	ws.mu.Unlock()
}

func (ws *waiters) len() int {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return len(ws.m)
}

// Service: the front's waiting requests as a live service of the host's tool (plan-host-events.md
// 5.2): told a thread's fact (`kernel/thread/…` of any instance) after its save, the waiter of
// (handle, that name), if any, woken (its channel closed, removed from the map first); no waiter (a
// restart, a timed-out request, a thread nobody waits on): nothing. No progress: no waiter outlives
// the process.
func (f *Front) Service() tell.Service {
	return tell.Service{Name: "front", Patterns: []tell.Pattern{{Prefix: ThreadFacts}}, Handle: func(w *tell.Work) {
		for _, fa := range w.Facts {
			k := waitKey{fa.Source, fa.Name}
			f.ws.mu.Lock()
			ch := f.ws.m[k]
			delete(f.ws.m, k)
			f.ws.mu.Unlock()
			if ch != nil {
				close(ch)
			}
		}
		w.Done()
	}}
}

// Waiting: how many requests wait for their thread's fact now.
func (f *Front) Waiting() int { return f.ws.len() }

// Stopping: every wait ends now (answered 202), and a wait begun later ends at once. Nothing else
// is cut short. Called first in the host's stop.
func (f *Front) Stopping() { f.ws.end() }

// await: a committed request whose thread is waiting: its waiter, then its fact read (latest by
// name); a fact stated → the thread's response; else the wait for the fact, AnswerWait at most, then
// 202 naming the entry and the thread. ctx: the request's; client: the carrier's own.
func (f *Front) await(ctx, client context.Context, w http.ResponseWriter, h string, entry, thread cid.Cid) {
	k, ch := f.ws.add(h, thread)
	defer f.ws.remove(k, ch)
	if f.answered(ctx, client, w, h, entry, thread) {
		return
	}
	timer := time.NewTimer(f.o.AnswerWait)
	defer timer.Stop()
	select {
	case <-ch:
		if !f.answered(ctx, client, w, h, entry, thread) {
			f.defect(w, h, "the thread's fact", errors.New("told, not read"))
		}
	case <-timer.C:
		writeAccepted(w, "committed; its answer is not known yet", entry, thread)
	case <-f.ws.stop.Done():
		writeAccepted(w, "committed; its answer is not known yet (the host is stopping)", entry, thread)
	case <-ctx.Done():
		if client.Err() == nil {
			writeAccepted(w, "committed; its answer is not known yet", entry, thread)
		}
	}
}

// answered: the thread's fact read on a view (`events` {name, latest: true}); when it is stated,
// the thread's response (the `answer` op: {state, answer?}) written, and true. False: no fact yet,
// nothing written. A failed read is answered (true).
func (f *Front) answered(ctx, client context.Context, w http.ResponseWriter, h string, entry, thread cid.Cid) bool {
	var stated bool
	var res map[string]any
	err := f.o.Pool.View(ctx, h, func(c *pool.Call) error {
		rep, err := c.Op("events", map[string]any{"name": threadFact(thread), "latest": true})
		if err != nil {
			return err
		}
		if rep.Error != "" {
			return errors.New(rep.Error)
		}
		rows, err := dagcbor.Decode(rep.OK)
		if err != nil {
			return err
		}
		if rs, ok := rows.([]any); !ok || len(rs) == 0 {
			return nil
		}
		stated = true
		if rep, err = c.Op("answer", thread); err != nil {
			return err
		}
		if rep.Error != "" {
			return errors.New(rep.Error)
		}
		res, err = dagcbor.Map(rep.OK)
		return err
	})
	if err != nil {
		f.failed(w, client, h, "the thread's answer", err)
		return true
	}
	if !stated {
		return false
	}
	if ans, ok := res["answer"].(map[string]any); ok {
		f.writeAnswer(w, ans)
		return true
	}
	writeAccepted(w, "committed; its thread came to rest with no answer", entry, thread)
	return true
}
