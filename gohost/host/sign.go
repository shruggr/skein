package host

// THE SIGNING ANSWERER (plan-signing-thread.md, design 6: key work is a launched thread). A program's
// `sign` launches a signing thread S whose origin carries the BRC-100 request frame; the kernel states
// the fact `kernel/sign/<S>` {kind: event, event, app: kernel, thread: S} — a POINTER, not the frame —
// in the write that launched S, and hands it over only after that write is saved (again at each start
// while S still waits: kernel-zig scheduler.zig signAgain). The host's one job:
//
//  1. on the emit notice `kernel/sign/…` (the pool's one sink, inside the instance's turn), start the
//     answer OFF the notice path (a goroutine: the sink must not block or call the pool);
//  2. read S's origin on a view (`get`), its `sign` frame;
//  3. answer it with the instance's own wallet (keys.Keys.Answer: go-sdk, the instance's key);
//  4. hand the answer in as a `signed` request: POST /kernel/sign, application/cbor {thread: S, frame},
//     from the instance's own identity key to itself (Q-O1: the kernel checks the principal is the
//     instance), through Front.ServeRecord, as any host service hands a request in.
//
// The kernel checks the answer (its CHECK: a signature or key under counterparty anyone verified
// against the instance's key, anything else recorded as the host's answer), ends S, and resumes the
// thread that awaits it in the same write. Nothing here is a source of truth: a lost answer (a stop,
// a crash) is asked again at the next start; a second answer for one thread is refused by the kernel
// (409 ERR_NOT_WAITING, its check's read of S's chain tip a condition of the commit).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
)

// SignFacts: the names of the kernel's signing-thread facts, `kernel/sign/<thread, base32>`.
const SignFacts = "kernel/sign/"

// SignPath: the kernel row a signing thread's answer comes in at (role user; handler kernel.sign).
const SignPath = "/kernel/sign"

// signer: the answerer's in-flight answers, by instance and thread, and its stop.
type signer struct {
	mu       sync.Mutex
	stopping bool
	flying   map[signKey]bool
	wg       sync.WaitGroup
	ctx      context.Context
	cancel   context.CancelFunc
}

type signKey struct {
	handle string
	thread cid.Cid
}

func newSigner() *signer {
	ctx, cancel := context.WithCancel(context.Background())
	return &signer{flying: map[signKey]bool{}, ctx: ctx, cancel: cancel}
}

// signNotices: the sink's part — each `kernel/sign/…` emit starts its answer off the notice path. One
// answer per (instance, thread) in flight; none once the host's stop began.
func (h *Host) signNotices(handle string, ns []pool.Notice) {
	for _, n := range ns {
		if n.Op != "emit" {
			continue
		}
		e, err := pool.DecodeEmit(n.V)
		if err != nil || !strings.HasPrefix(e.Address, SignFacts) {
			continue
		}
		rec, err := dagcbor.Map(e.Message)
		thread, ok := rec["thread"].(cid.Cid)
		if err != nil || !ok {
			h.log.Error("host: a signing fact names no thread", "handle", handle, "fact", e.Address)
			continue
		}
		k := signKey{handle, thread}
		s := h.sg
		s.mu.Lock()
		if s.stopping || s.flying[k] {
			s.mu.Unlock()
			continue
		}
		s.flying[k] = true
		s.wg.Add(1)
		s.mu.Unlock()
		go func() {
			defer func() {
				s.mu.Lock()
				delete(s.flying, k)
				s.mu.Unlock()
				s.wg.Done()
			}()
			if err := h.answerSign(s.ctx, handle, thread); err != nil && s.ctx.Err() == nil {
				h.log.Warn("host: a signing thread was not answered (asked again at the next start)", "handle", handle, "thread", thread, "error", err)
			}
		}()
	}
}

// stopSigning: no answer starts from now; those in flight are cancelled and waited for (before the
// pool and the store close). Their threads still wait: the next start asks again.
func (h *Host) stopSigning() {
	if h.sg == nil {
		return
	}
	h.sg.mu.Lock()
	h.sg.stopping = true
	h.sg.mu.Unlock()
	h.sg.cancel()
	h.sg.wg.Wait()
}

// answerSign: steps 2-4 for the signing thread `thread` of handle.
func (h *Host) answerSign(ctx context.Context, handle string, thread cid.Cid) error {
	var frame []byte
	err := h.p.View(ctx, handle, func(c *pool.Call) error {
		r, err := c.Op("get", thread)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("get: %s", r.Error)
		}
		v, err := r.Value()
		if err != nil {
			return err
		}
		o, _ := v.(map[string]any)
		f, ok := o["sign"].([]byte)
		if !ok || o["kind"] != "thread" {
			return errors.New("the thread is no signing thread (its origin carries no `sign` frame)")
		}
		frame = f
		return nil
	})
	if err != nil {
		return fmt.Errorf("reading the thread's origin: %w", err)
	}
	answer := h.ks.Answer(ctx, handle, frame)
	w, err := h.ks.Wallet(handle)
	if err != nil {
		return err
	}
	id, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return fmt.Errorf("the instance's identity key: %w", err)
	}
	body, err := dagcbor.Encode(map[string]any{"thread": thread, "frame": answer})
	if err != nil {
		return err
	}
	rec := front.Record{Method: http.MethodPost, Path: SignPath, Headers: map[string]string{"content-type": "application/cbor"}, Body: body}
	if rec.Signature, err = signed.Signature(ctx, w, id.PublicKey.Compressed(), rec.Payload()); err != nil {
		return fmt.Errorf("signing the hand-in: %w", err)
	}
	rw := &answerWriter{header: http.Header{}}
	h.fr.ServeRecord(ctx, rw, handle, 0, rec)
	if rw.code != http.StatusOK {
		return fmt.Errorf("the kernel answered %d: %s", rw.code, rw.body)
	}
	return nil
}

// answerWriter: the hand-in's response, kept (status and body, for the log).
type answerWriter struct {
	header http.Header
	code   int
	body   []byte
}

func (w *answerWriter) Header() http.Header { return w.header }
func (w *answerWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *answerWriter) Write(b []byte) (int, error) {
	if w.code == 0 {
		w.code = http.StatusOK
	}
	w.body = append(w.body, b...)
	return len(b), nil
}
