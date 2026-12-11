package front

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
)

// A paused request waits for its thread's answer. Every step of a thread is stated under
// `kernel/thread/<thread>` (stage S2) in the write that holds it; the store tells it (Service) only
// after that write is saved, so a waiter is never woken by a write rolled back. The waiter is
// registered, then the thread's newest step read by name (store.ThreadStep): ended, its `client`
// (the answer the kernel made for the request's sender) → written; not ended → the waiter woken by
// the thread's next step reads again, till AnswerWait.

// ThreadFacts: the names of the kernel's thread facts, `kernel/thread/<thread, base32>`.
const ThreadFacts = "kernel/thread/"

// threadFact: the fact's name of a thread.
func threadFact(thread cid.Cid) string { return ThreadFacts + thread.String() }

type waitKey struct {
	handle string
	name   string // kernel/thread/<thread>
}

// waiters: the requests waiting, by the fact they wait for — several on one thread when copies of
// one request follow it (kernel-app stage 1: the same request is one thread).
type waiters struct {
	mu   sync.Mutex
	m    map[waitKey]map[chan struct{}]struct{}
	stop context.Context
	end  context.CancelFunc
}

func newWaiters() *waiters {
	ctx, cancel := context.WithCancel(context.Background())
	return &waiters{m: map[waitKey]map[chan struct{}]struct{}{}, stop: ctx, end: cancel}
}

// add: a waiter for the fact of (handle, thread); its channel is closed once when the fact is
// told.
func (ws *waiters) add(handle string, thread cid.Cid) (waitKey, chan struct{}) {
	k := waitKey{handle, threadFact(thread)}
	ch := make(chan struct{})
	ws.mu.Lock()
	if ws.m[k] == nil {
		ws.m[k] = map[chan struct{}]struct{}{}
	}
	ws.m[k][ch] = struct{}{}
	ws.mu.Unlock()
	return k, ch
}

// remove: the waiter gone (answered, timed out, or the client went away).
func (ws *waiters) remove(k waitKey, ch chan struct{}) {
	ws.mu.Lock()
	delete(ws.m[k], ch)
	if len(ws.m[k]) == 0 {
		delete(ws.m, k)
	}
	ws.mu.Unlock()
}

func (ws *waiters) len() int {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	n := 0
	for _, chs := range ws.m {
		n += len(chs)
	}
	return n
}

// Service: the front's waiting requests as a live service of the host's tool (plan-host-events.md
// 5.2): told a thread's fact (`kernel/thread/…` of any instance) after its save, the waiters of
// (handle, that name), if any, woken (their channels closed, removed from the map first); no waiter (a
// restart, a timed-out request, a thread nobody waits on): nothing. No progress: no waiter outlives
// the process.
func (f *Front) Service() tell.Service {
	return tell.Service{Name: "front", Patterns: []tell.Pattern{{Prefix: ThreadFacts}}, Handle: func(w *tell.Work) {
		for _, fa := range w.Facts {
			k := waitKey{fa.Source, fa.Name}
			f.ws.mu.Lock()
			chs := f.ws.m[k]
			delete(f.ws.m, k)
			f.ws.mu.Unlock()
			for ch := range chs {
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

// await: a committed request whose thread is waiting: its waiter, then its answer read; an answer →
// written; else the wait for the thread's next step (and its answer read again), AnswerWait in all at
// most, then 202 naming the thread. ctx: the request's; client: the carrier's own.
func (f *Front) await(ctx, client context.Context, w http.ResponseWriter, h string, thread cid.Cid) {
	timer := time.NewTimer(f.o.AnswerWait)
	defer timer.Stop()
	for {
		k, ch := f.ws.add(h, thread)
		if f.answered(ctx, client, w, h, thread) {
			f.ws.remove(k, ch)
			return
		}
		select {
		case <-ch:
			continue
		case <-timer.C:
			writeAccepted(w, "committed; its answer is not known yet", thread)
		case <-f.ws.stop.Done():
			writeAccepted(w, "committed; its answer is not known yet (the host is stopping)", thread)
		case <-ctx.Done():
			if client.Err() == nil {
				writeAccepted(w, "committed; its answer is not known yet", thread)
			}
		}
		f.ws.remove(k, ch)
		return
	}
}

// answered: the thread's newest step read on a store view (store.ThreadStep): ended with a client's
// answer → that answer written, and true. False: not ended yet, nothing written. A failed read is
// answered (true).
func (f *Front) answered(ctx, client context.Context, w http.ResponseWriter, h string, thread cid.Cid) bool {
	var ans map[string]any
	err := f.o.Pool.Read(ctx, h, func(v store.View) error {
		st, ok, err := store.ThreadStep(v, thread)
		if err != nil || !ok || !st.Ended || !st.Client.Defined() {
			return err
		}
		b, ok, err := v.Get(st.Client.Bytes())
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("the answer %s of thread %s is not in the store", st.Client, thread)
		}
		ans, err = dagcbor.Map(b)
		return err
	})
	if err != nil {
		f.failed(w, client, h, "the thread's answer", err)
		return true
	}
	if ans != nil {
		f.writeAnswer(w, ans)
		return true
	}
	return false
}
