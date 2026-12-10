package host

// THE SIGNING ANSWERER (plan-signing-thread.md, design 6: key work is a launched thread;
// plan-host-events.md 5.3 and 9.3). A program's `sign` launches a signing thread S whose origin
// carries the BRC-100 request frame; the kernel states the fact `kernel/sign/<S>` {kind: event, event,
// app: kernel, thread: S} — a POINTER, not the frame — in the write that launched S. The answerer is a
// DURABLE service of the host's tool (gohost/tell): told every save of a `kernel/sign/` fact of any
// instance, it
//
//  1. starts the answer OFF the tool's goroutine (one per (instance, thread) in flight);
//  2. reads S's origin on a view (`get`), its `sign` frame;
//  3. answers it with the instance's own wallet (keys.Keys.Answer: go-sdk, the instance's key);
//  4. hands the answer in as a `signed` request: POST /kernel/sign, application/cbor {thread: S, frame},
//     from the instance's own identity key to itself (Q-O1: the kernel checks the principal is the
//     instance), through Front.ServeRecord, as any host service hands a request in.
//
// The kernel checks the answer (its CHECK: a signature or key under counterparty anyone verified
// against the instance's key, anything else recorded as the host's answer) and ends S; in the same
// write the waiting thread's continuation runs when all it waits for are in. A told save is DONE when the kernel answered each of its
// hand-ins (202: committed — the hand-in is the signing thread's next step and opens no thread, so it
// has no answer of its own; 409 ERR_NOT_WAITING: answered before — a repeat), or the instance does not run and the
// work is kept for its start (tell.Work.Skip), or it is no instance (dropped). Anything else — a host
// error, any other answer to the hand-in (an image with no /kernel/sign row: 404) — is logged and tried
// again after a back-off: nothing times out. So a waiting signing thread is answered:
// its fact's save stays below the service's progress until answered or kept, and a crash, a stop or
// an instance stopped and started again tells it again (the kernel asks nothing again itself).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/tell"
)

// SignFacts: the names of the kernel's signing-thread facts, `kernel/sign/<thread, base32>`.
const SignFacts = "kernel/sign/"

// SignPath: the kernel row a signing thread's answer comes in at (role user; handler kernel.sign).
const SignPath = "/kernel/sign"

// signer: the answerer's in-flight answers, by instance and thread (each with the told saves waiting
// on it), the told saves' answers not ended, and its stop.
type signer struct {
	mu       sync.Mutex
	stopping bool
	flying   map[signKey][]*tell.Work
	owed     map[*tell.Work]int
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
	return &signer{flying: map[signKey][]*tell.Work{}, owed: map[*tell.Work]int{}, ctx: ctx, cancel: cancel}
}

// signService: the answerer as a durable service of the tool: every instance's `kernel/sign/` facts.
func (h *Host) signService() tell.Service {
	return tell.Service{Name: "sign", Durable: true, Handle: h.signTold,
		Patterns: []tell.Pattern{{Prefix: SignFacts}}}
}

// signTold: the tool's handler: each signing fact of w (of w.For only, at an instance's start) read
// and its answer started, w waiting on it (one answer per (instance, thread) in flight: a repeat waits
// on the one flying); w done at once when it asks none. Nothing once the host's stop began.
func (h *Host) signTold(w *tell.Work) {
	s := h.sg
	var ks []signKey
	for failures := 0; ; failures++ {
		var err error
		if ks, err = h.signKeys(w); err == nil {
			break
		}
		if s.ctx.Err() != nil {
			return
		}
		h.log.Warn("host: a told save's signing facts not read; again later", "save", w.Number, "error", err)
		if tell.Pause(s.ctx, failures) != nil {
			return
		}
	}
	if len(ks) == 0 {
		w.Done()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping {
		return
	}
	for _, k := range ks {
		ws, flying := s.flying[k]
		s.flying[k] = append(ws, w)
		s.owed[w]++
		if flying {
			continue
		}
		s.wg.Add(1)
		go h.signLoop(k)
	}
}

// signKeys: the (instance, thread) of each signing fact of w (of w.For only); a fact of an instance
// gone, or naming no thread (logged), none.
func (h *Host) signKeys(w *tell.Work) ([]signKey, error) {
	var ks []signKey
	for _, f := range w.Facts {
		if w.For != "" && f.Source != w.For {
			continue
		}
		rec, err := w.Record(f)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			continue // its instance is gone
		}
		thread, ok := rec["thread"].(cid.Cid)
		if !ok {
			h.log.Error("host: a signing fact names no thread", "handle", f.Source, "fact", f.Name)
			continue
		}
		ks = append(ks, signKey{f.Source, thread})
	}
	return ks, nil
}

// signLoop: k's answer, again after a back-off while the host could not hand it in; then the told
// saves waiting on it told it ended.
func (h *Host) signLoop(k signKey) {
	s := h.sg
	defer s.wg.Done()
	for failures := 0; ; failures++ {
		err := h.answerSign(s.ctx, k.handle, k.thread)
		if errors.Is(err, pool.ErrStopped) {
			if h.signSkip(k) {
				break
			}
		} else if err == nil {
			break
		} else if s.ctx.Err() == nil {
			h.log.Warn("host: a signing thread not answered; again later", "handle", k.handle, "thread", k.thread, "error", err)
		}
		if tell.Pause(s.ctx, failures) != nil {
			return // the host stops: the next start tells it again
		}
	}
	var done []*tell.Work
	s.mu.Lock()
	for _, w := range s.flying[k] {
		if s.owed[w]--; s.owed[w] <= 0 {
			delete(s.owed, w)
			done = append(done, w)
		}
	}
	delete(s.flying, k)
	s.mu.Unlock()
	for _, w := range done {
		w.Done()
	}
}

// signSkip: k's instance does not run: every told save waiting on k keeps it for the instance's start
// (or drops it: no instance). false: it runs again, or a record failed.
func (h *Host) signSkip(k signKey) bool {
	s := h.sg
	s.mu.Lock()
	ws := append([]*tell.Work(nil), s.flying[k]...)
	s.mu.Unlock()
	for _, w := range ws {
		kept, err := w.Skip(k.handle)
		if err != nil {
			h.log.Warn("host: keeping a signing thread for its instance's start; again later", "handle", k.handle, "error", err)
			return false
		}
		if !kept {
			return false
		}
	}
	return true
}

// stopSigning: no answer starts from now; those in flight are cancelled and waited for (before the
// tool, the pool and the store close). Their threads still wait, below the service's progress: the
// next start tells them again.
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

// answerSign: steps 2-4 for the signing thread `thread` of handle. nil: the kernel answered the
// hand-in (202 committed, 409 ERR_NOT_WAITING); pool.ErrStopped: the instance does not run; any other error: not
// answered (try again).
func (h *Host) answerSign(ctx context.Context, handle string, thread cid.Cid) error {
	if h.Stopped(handle) {
		return pool.ErrStopped
	}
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
			return &notSigningErr{}
		}
		frame = f
		return nil
	})
	if errors.Is(err, pool.ErrStopped) {
		return err
	}
	var notSigning *notSigningErr
	if errors.As(err, &notSigning) {
		h.log.Error("host: a signing fact's thread is no signing thread", "handle", handle, "thread", thread, "error", err)
		return nil
	}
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
	switch {
	case rw.code == http.StatusAccepted, rw.code == http.StatusConflict: // 409 ERR_NOT_WAITING: answered before
		return nil
	case h.Stopped(handle):
		return pool.ErrStopped // stopped while it was handed in (the front answered it as no instance)
	}
	return fmt.Errorf("a signing thread was not answered: the hand-in got %d: %s", rw.code, rw.body)
}

// notSigningErr: the thread a signing fact names is no signing thread (its origin carries no `sign`
// frame): the kernel's defect, not tried again.
type notSigningErr struct{}

func (*notSigningErr) Error() string {
	return "the thread is no signing thread (its origin carries no `sign` frame)"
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
