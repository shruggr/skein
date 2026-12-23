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
// the thread's next step reads again, till the thread ends (AnswerWait 0, the default), or till
// AnswerWait when one is set.

// threadFact: the fact's name of a thread.
func threadFact(thread cid.Cid) string { return store.ThreadFacts + thread.String() }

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
	return tell.Service{Name: "front", Patterns: []tell.Pattern{{Prefix: store.ThreadFacts}}, Handle: func(w *tell.Work) {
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

// Stopping: every wait ends now (answered 503 ERR_STOPPING, plain), and a wait begun later ends at
// once. Nothing else is cut short. Called first in the host's stop.
func (f *Front) Stopping() { f.ws.end() }

// await: a committed request whose thread is waiting: its waiter, then its answer read; an answer →
// written; else the wait for the thread's next step (and its answer read again). The wait is
// AnswerWait's alone and the client's (RequestTimeout covered the request up to the commit): with
// AnswerWait 0 it lasts till the thread ends; a set AnswerWait run out is 504 ERR_TIMEOUT; the host
// stopping is 503 ERR_STOPPING; both plain (the request was recorded; its thread goes on). The
// client gone (client done): 500 ERR_HOST, saying the same (a client that closed only its sending half
// reads it). Whatever the wait took, the answer's write is given
// WriteMargin from when it is written (the connection's write deadline set anew: the server's
// WriteTimeout counted from the request's start; net/http itself lifts the read deadline once the
// body is read). A carrier with no deadline (not HTTP/1, a recorder): nothing to set.
func (f *Front) await(client context.Context, w http.ResponseWriter, h string, thread cid.Cid, render bool) {
	rc := http.NewResponseController(w)
	writing := func() { _ = rc.SetWriteDeadline(time.Now().Add(WriteMargin)) }
	var limit <-chan time.Time
	if f.o.AnswerWait > 0 {
		timer := time.NewTimer(f.o.AnswerWait)
		defer timer.Stop()
		limit = timer.C
	}
	for {
		k, ch := f.ws.add(h, thread)
		if f.answered(client, w, h, thread, render, writing) {
			f.ws.remove(k, ch)
			return
		}
		select {
		case <-ch:
			continue
		case <-limit:
			writing()
			writeError(w, http.StatusGatewayTimeout, "ERR_TIMEOUT", "no answer within the host's wait; the request was recorded and its thread goes on")
		case <-f.ws.stop.Done():
			writing()
			writeError(w, http.StatusServiceUnavailable, "ERR_STOPPING", "the host is stopping; the request was recorded and its thread goes on after a restart")
		case <-client.Done():
			writing()
			writeError(w, http.StatusInternalServerError, "ERR_HOST", "the client's side of the request ended before its answer; the request was recorded and its thread goes on")
		}
		f.ws.remove(k, ch)
		return
	}
}

// answered: the thread's newest step read on a store view (store.ThreadStep): ended with a client's
// answer → that answer written (writing first), and true. False: not ended yet, nothing written. A
// failed read is answered (true).
func (f *Front) answered(client context.Context, w http.ResponseWriter, h string, thread cid.Cid, render bool, writing func()) bool {
	var ans map[string]any
	err := f.o.Pool.View(client, h, func(v store.View) error {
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
		writing()
		f.failed(w, h, "the thread's answer", err)
		return true
	}
	if ans != nil {
		writing()
		f.writeAnswer(w, ans, render)
		return true
	}
	return false
}
