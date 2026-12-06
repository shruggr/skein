package front

import (
	"context"
	"sync"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
)

// The `answered` waiters: a request whose COMMIT returned with its thread still waiting waits for the
// kernel's `answered` notice of that thread (kernel-zig/src/scheduler.zig step, handOverAnswered,
// answeredValue: {entry, thread, state, answer?}), keyed by (instance, thread). The kernel hands it
// over only after the save that brought the thread to rest (its outbox), so a waiter is never
// answered from a write rolled back. A waiter is registered inside the commit's job, before the
// instance's turn is handed on, so no later job's notice can come first.

type waitKey struct {
	handle string
	thread string // the thread CID's bytes
}

type waiters struct {
	mu   sync.Mutex
	m    map[waitKey]chan map[string]any
	stop context.Context
	end  context.CancelFunc
}

func newWaiters() *waiters {
	ctx, cancel := context.WithCancel(context.Background())
	return &waiters{m: map[waitKey]chan map[string]any{}, stop: ctx, end: cancel}
}

// add: a waiter for (handle, thread); its channel gets the notice's value once.
func (ws *waiters) add(handle string, thread cid.Cid) (waitKey, chan map[string]any) {
	k := waitKey{handle, string(thread.Bytes())}
	ch := make(chan map[string]any, 1)
	ws.mu.Lock()
	ws.m[k] = ch
	ws.mu.Unlock()
	return k, ch
}

// remove: the waiter gone (answered, timed out, or the client went away).
func (ws *waiters) remove(k waitKey, ch chan map[string]any) {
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

// Notices: the front's part of the one sink. `answered` → the waiter of (handle, thread), if any,
// by a send that never blocks (the channel holds one and is removed from the map first); no waiter
// (a restart, a timed-out request, the kernel announcing a reprocessed answer again): dropped. Every
// other notice is not the front's. Never blocks; never calls the pool.
func (f *Front) Notices(handle string, ns []pool.Notice) {
	for _, n := range ns {
		if n.Op != "answered" {
			continue
		}
		v, err := dagcbor.Map(n.V)
		if err != nil {
			f.log.Warn("front: an answered notice that does not decode", "handle", handle, "error", err)
			continue
		}
		t, ok := v["thread"].(cid.Cid)
		if !ok {
			continue
		}
		k := waitKey{handle, string(t.Bytes())}
		f.ws.mu.Lock()
		ch := f.ws.m[k]
		delete(f.ws.m, k)
		f.ws.mu.Unlock()
		if ch != nil {
			select {
			case ch <- v:
			default:
			}
		}
	}
}

// Waiting: how many requests wait for an `answered` notice now.
func (f *Front) Waiting() int { return f.ws.len() }

// Stopping: every wait ends now (answered 202), and a wait begun later ends at once. Nothing else
// is cut short. Called first in the host's stop.
func (f *Front) Stopping() { f.ws.end() }
