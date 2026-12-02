// Package front is the host's HTTP front: one request record per HTTP request, handed to the
// kernel of the instance the path names, and the client answered from what the kernel's CHECK ends
// in (kernel-zig/src/scheduler.zig:3141-3170): a refusal, a read's answer, READY (committed on the
// instance's queue), or a hand-off to the chain service (the node's commit, the instance hearing its
// own event, then the row's answer read).
//
// The host matches no route: the only rules here name the instance — a path starting `/@<handle>`,
// else the request's host name `<handle>.<…>` (InstanceOf) — and the BRC-103 handshake,
// `POST /.well-known/auth` at an instance (signed.go). Dispatch is the kernel's one layer, and a
// hand-off carries the matched row. The host parses no body.
//
// Signed requests (BRC-103/104, WP-H9, signed.go): the handshake is answered through the BRC-103/104
// module (gohost/auth) and its session kept in go-sdk's session manager (auth.Sessions). A request
// with x-bsv-auth-* headers reaches the kernel only if it names a live session of its instance for
// its identity key and its nonce is unused there; the kernel checks its signature itself. Every answer
// after that gate is signed through the module; every refusal before it is not.
package front

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
	"unicode/utf8"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/deliver"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
)

const (
	// DefaultMaxBody: the largest request body taken. The body is copied into the kernel's memory
	// several times per CHECK and the pool discards a kernel past 128 MiB.
	DefaultMaxBody = 4 << 20
	// DefaultAnswerWait: how long a request waits for its answer after the commit: the instance
	// hearing the node's event (a submission), or a waiting thread's `answered` notice. Then 202.
	DefaultAnswerWait = 30 * time.Second
	// DefaultRequestTimeout: the whole request, the waits for a turn and a slot included.
	DefaultRequestTimeout = 60 * time.Second
)

// Options of a Front. Pool and Store are required. Chain and Deliver are both set on a host with a
// chain node and both nil on a host with none (WP-H10): no ticket table is made, and a request whose
// check asks the chain gets the kernel's refusal, as given.
type Options struct {
	Pool    *pool.Pool
	Chain   *chain.Service     // nil: this host has no chain node
	Deliver *deliver.Deliverer // nil exactly when Chain is
	// Store: the instance records; only a handle with an i<handle> record is served (a set with a
	// state and no record is a leftover, never an instance: WP-H5).
	Store          store.Engine
	MaxBody        int64         // 0 → DefaultMaxBody
	AnswerWait     time.Duration // 0 → DefaultAnswerWait
	RequestTimeout time.Duration // 0 → DefaultRequestTimeout
	Log            *slog.Logger  // nil → slog.Default()
	// Auth and Sessions (WP-H9): the BRC-103/104 module and the host's sessions, both or neither.
	// Neither: a request with x-bsv-auth-* headers is refused 401 ERR_SIGNED, nothing of it read.
	Auth     *auth.Module
	Sessions *auth.Sessions
}

// Front: an http.Handler. Safe for concurrent use.
type Front struct {
	o   Options
	log *slog.Logger
	ws  *waiters
}

// New makes a Front.
func New(o Options) *Front {
	if o.MaxBody <= 0 {
		o.MaxBody = DefaultMaxBody
	}
	if o.AnswerWait <= 0 {
		o.AnswerWait = DefaultAnswerWait
	}
	if o.RequestTimeout <= 0 {
		o.RequestTimeout = DefaultRequestTimeout
	}
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	return &Front{o: o, log: log, ws: newWaiters()}
}

// tracked: whether anything was written (a panic answers 500 only if nothing was).
type tracked struct {
	http.ResponseWriter
	wrote bool
}

func (t *tracked) WriteHeader(s int) { t.wrote = true; t.ResponseWriter.WriteHeader(s) }
func (t *tracked) Write(b []byte) (int, error) {
	t.wrote = true
	return t.ResponseWriter.Write(b)
}

// ServeHTTP: see the package comment.
func (f *Front) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w := &tracked{ResponseWriter: rw}
	defer f.recovered(w, r)
	f.serve(w, r)
}

// recovered: a panic in the handler (one the pool raised again after discarding its kernel
// included) is logged and answered 500 when nothing was written; http.ErrAbortHandler goes on.
func (f *Front) recovered(w *tracked, r *http.Request) {
	x := recover()
	if x == nil {
		return
	}
	if x == http.ErrAbortHandler {
		panic(x)
	}
	f.log.Error("front: a panic in a request", "path", pathOf(r), "panic", x, "stack", string(debug.Stack()))
	if !w.wrote {
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host failed on this request")
	}
}

func (f *Front) serve(w http.ResponseWriter, r *http.Request) {
	isSigned := signed(r.Header)
	if isSigned && f.o.Auth == nil {
		writeError(w, http.StatusUnauthorized, "ERR_SIGNED", "signed requests (BRC-103/104) are not served by this host")
		return
	}
	path := pathOf(r)
	h, base, ok := InstanceOf(r.Host, path)
	if !ok {
		writeError(w, http.StatusNotFound, "ERR_NO_INSTANCE", "the request names no instance (/@<handle>/…, or the host name <handle>.<…>)")
		return
	}
	if _, ok, err := f.o.Store.Record(store.InstanceKey(h)); err != nil {
		f.log.Error("front: reading an instance record", "handle", h, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not read its instance records")
		return
	} else if !ok {
		writeError(w, http.StatusNotFound, "ERR_NO_INSTANCE", "no instance "+h+" here")
		return
	}
	if !utf8.ValidString(path) {
		writeError(w, http.StatusBadRequest, "ERR_BAD_REQUEST", "the path is not UTF-8 text")
		return
	}
	if f.o.Auth != nil && r.Method == http.MethodPost && routeOf(path, base) == wellKnownAuth {
		f.handshake(w, r, h)
		return
	}
	query, err := queryOf(r.URL)
	if err != nil {
		writeHostError(w, err.(*hostError))
		return
	}
	headers, err := headersOf(r.Header)
	if err != nil {
		writeHostError(w, err.(*hostError))
		return
	}
	body, err := bodyOf(w, r, f.o.MaxBody)
	if err != nil {
		var he *hostError
		if errors.As(err, &he) {
			writeHostError(w, he)
		}
		return // a read error: the client is gone
	}
	rec := record(r, path, query, headers, body)

	ctx, cancel := context.WithTimeout(r.Context(), f.o.RequestTimeout)
	defer cancel()
	if isSigned {
		g, ok := f.gate(ctx, w, h, headers)
		if !ok {
			return // refused before the kernel, unsigned
		}
		rec["signature"] = g.signature
		sw, out := newSigningWriter(), w
		defer func() {
			if x := recover(); x != nil {
				panic(x) // nothing signed: ServeHTTP's recovery answers (unsigned)
			}
			f.signAndWrite(r.Context(), out, sw, h, g)
		}()
		w = sw
	}
	ctx2, tk := ctx, (*chain.Tickets)(nil)
	if f.o.Chain != nil {
		ctx2, tk = f.o.Chain.Tickets(ctx)
		defer tk.Drop()
	}
	var rep kernel.Reply
	err = f.o.Pool.View(ctx2, h, func(c *pool.Call) error {
		var err error
		rep, err = c.Check(arrival(rec, base, time.Now()))
		return err
	})
	if err != nil {
		f.failed(w, r, h, "the check", err)
		return
	}
	if rep.Error != "" {
		f.log.Error("front: the kernel took the arrival as invalid", "handle", h, "error", rep.Error)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host made an arrival the kernel refuses: "+rep.Error)
		return
	}
	fs, err := dagcbor.Fields(rep.OK)
	if err != nil {
		f.defect(w, h, "the check's answer", err)
		return
	}
	switch {
	case fs["refused"] != nil:
		f.refused(w, h, fs["refused"])
	case fs["read"] != nil:
		f.read(w, h, fs["read"])
	case fs["ready"] != nil:
		f.ready(ctx, w, r, h, fs["ready"])
	case fs["handoff"] != nil && tk == nil:
		// Cannot arise: with no chain service the kernel refuses every chain check before a pass.
		f.defect(w, h, "the check's answer", errors.New("a hand-off, and this host has no chain service"))
	case fs["handoff"] != nil:
		f.handoff(ctx, w, r, h, rec, base, tk, fs["handoff"])
	default:
		f.defect(w, h, "the check's answer", fmt.Errorf("neither refused, read, ready nor handoff"))
	}
}

// failed: a pool or service error, mapped to what the client is told. wrote: whether the failed
// step may have written (a commit), for the text.
func (f *Front) failed(w http.ResponseWriter, r *http.Request, h, what string, err error) {
	if r.Context().Err() != nil {
		return // the client is gone; nobody to answer
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusServiceUnavailable, "ERR_BUSY", "the host was too busy for this request; nothing was recorded")
	case errors.Is(err, pool.ErrNotAppended):
		writeError(w, http.StatusServiceUnavailable, "ERR_NOT_APPENDED", "nothing was recorded; send it again")
	case errors.Is(err, pool.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, "ERR_STOPPING", "the host is stopping")
	case errors.Is(err, kernel.ErrDead):
		f.log.Error("front: a kernel died", "handle", h, "during", what, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", what+" failed in the kernel; it is not known whether anything was recorded")
	default:
		f.log.Error("front: a request failed", "handle", h, "during", what, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", what+" failed")
	}
}

// defect: an answer of the kernel or a service the host cannot read (a host defect).
func (f *Front) defect(w http.ResponseWriter, h, what string, err error) {
	f.log.Error("front: an answer the host cannot read", "handle", h, "what", what, "error", err)
	writeError(w, http.StatusInternalServerError, "ERR_HOST", what+": the host could not read it")
}

func (f *Front) refused(w http.ResponseWriter, h string, raw dagcbor.Raw) {
	ref, err := dagcbor.Map(raw)
	if err != nil {
		f.defect(w, h, "a refusal", err)
		return
	}
	writeRefusal(w, ref)
}

func (f *Front) read(w http.ResponseWriter, h string, raw dagcbor.Raw) {
	m, err := dagcbor.Map(raw)
	if err != nil {
		f.defect(w, h, "a read's answer", err)
		return
	}
	ans, ok := m["answer"].(map[string]any)
	if !ok {
		f.defect(w, h, "a read's answer", errors.New("no answer"))
		return
	}
	f.writeAnswer(w, ans)
}

// ready: COMMIT on the instance's queue; the committed answer, or the thread's `answered` notice.
func (f *Front) ready(ctx context.Context, w http.ResponseWriter, r *http.Request, h string, ready dagcbor.Raw) {
	var c pool.Committed
	var cerr error
	var wk waitKey
	var wch chan map[string]any
	var entry, thread cid.Cid
	err := f.o.Pool.Job(ctx, h, func(wr *pool.Writer) error {
		c, cerr = wr.Commit(ready)
		if cerr != nil && !c.Appended.Defined() {
			return cerr
		}
		if c.Appended.Defined() {
			return nil
		}
		// A thread still waiting: its waiter, before the turn is handed on.
		if cm, ok := committedOf(c.Reply); ok {
			entry, _ = cm["entry"].(cid.Cid)
			if t, ok := cm["thread"].(cid.Cid); ok && cm["answer"] == nil {
				thread = t
				wk, wch = f.ws.add(h, t)
			}
		}
		return nil
	})
	if err != nil {
		f.failed(w, r, h, "the commit", err)
		return
	}
	if c.Appended.Defined() {
		if cerr != nil {
			f.log.Warn("front: a commit appended and its drain failed; the next writer processes it", "handle", h, "error", cerr)
		}
		writeAccepted(w, "committed; its answer is not known", c.Appended, cid.Undef)
		return
	}
	if c.Reply.Error != "" {
		f.defect(w, h, "the commit", errors.New(c.Reply.Error))
		return
	}
	fs, err := dagcbor.Fields(c.Reply.OK)
	if err != nil {
		f.defect(w, h, "the commit's answer", err)
		return
	}
	if fs["refused"] != nil {
		f.refused(w, h, fs["refused"])
		return
	}
	cm, ok := committedOf(c.Reply)
	if !ok {
		f.defect(w, h, "the commit's answer", errors.New("neither committed nor refused"))
		return
	}
	if ans, ok := cm["answer"].(map[string]any); ok {
		f.writeAnswer(w, ans)
		return
	}
	if wch == nil {
		writeAccepted(w, "committed; it has no answer", entry, cid.Undef)
		return
	}
	defer f.ws.remove(wk, wch)
	timer := time.NewTimer(f.o.AnswerWait)
	defer timer.Stop()
	select {
	case v := <-wch:
		if ans, ok := v["answer"].(map[string]any); ok {
			f.writeAnswer(w, ans)
			return
		}
		writeAccepted(w, "committed; its thread came to rest with no answer", entry, thread)
	case <-timer.C:
		writeAccepted(w, "committed; its answer is not known yet", entry, thread)
	case <-f.ws.stop.Done():
		writeAccepted(w, "committed; its answer is not known yet (the host is stopping)", entry, thread)
	case <-ctx.Done():
		if r.Context().Err() == nil {
			writeAccepted(w, "committed; its answer is not known yet", entry, thread)
		}
	}
}

// committedOf: the `committed` map of a COMMIT's answer.
func committedOf(r kernel.Reply) (map[string]any, bool) {
	if r.OK == nil {
		return nil, false
	}
	m, err := dagcbor.Map(r.OK)
	if err != nil {
		return nil, false
	}
	cm, ok := m["committed"].(map[string]any)
	return cm, ok
}

// handoff: the node commits the registrations (H6 HandOff); the instance hears its own event (H7
// Wait / WaitLatest); then the row's answer read on a fresh view. Without an `answer` on the row, the
// node's own registration answer, at once (WP-K4 Q4).
func (f *Front) handoff(ctx context.Context, w http.ResponseWriter, r *http.Request, h string, rec map[string]any, base int, tk *chain.Tickets, raw dagcbor.Raw) {
	hm, err := dagcbor.Map(raw)
	if err != nil {
		f.defect(w, h, "the hand-off", err)
		return
	}
	row, _ := hm["row"].(map[string]any)
	callback, _ := row["callback"].(string)
	answer, hasAnswer := row["answer"].(string)
	regs, err := tk.HandOff(ctx, raw)
	if regs == nil {
		f.failed(w, r, h, "the chain node's commit", err)
		return
	}
	if err != nil {
		f.log.Warn("front: the node's job ran and closing its kernel failed", "handle", h, "error", err)
	}
	addr := chain.WatchAddress(h, callback)
	wctx, wcancel := context.WithTimeout(ctx, f.o.AnswerWait)
	defer wcancel()
	defer context.AfterFunc(f.ws.stop, wcancel)()
	var nodeAnswer map[string]any
	for i, reg := range regs {
		if reg.Err != nil {
			f.failed(w, r, h, "the chain node's commit", reg.Err)
			return
		}
		known := false
		if !reg.Committed.Appended.Defined() {
			rep := reg.Committed.Reply
			if rep.Error != "" {
				f.defect(w, h, "the chain node's commit", errors.New(rep.Error))
				return
			}
			fs, err := dagcbor.Fields(rep.OK)
			if err != nil {
				f.defect(w, h, "the chain node's commit", err)
				return
			}
			if fs["refused"] != nil {
				ref, err := dagcbor.Map(fs["refused"])
				if err != nil {
					f.defect(w, h, "the chain node's refusal", err)
					return
				}
				if code, _ := ref["code"].(string); code != "ERR_KNOWN" || !hasAnswer {
					writeRefusal(w, ref)
					return
				}
				known = true
			} else if cm, ok := committedOf(rep); ok && i == 0 {
				nodeAnswer, _ = cm["answer"].(map[string]any)
			}
		}
		if !hasAnswer {
			continue
		}
		var res deliver.Result
		if n := len(reg.Events); n > 0 && !known && reg.Events[n-1].Place != nil {
			res, err = f.o.Deliver.Wait(wctx, reg.Events[n-1].Address, *reg.Events[n-1].Place)
		} else {
			res, err = f.o.Deliver.WaitLatest(wctx, addr)
		}
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || errors.Is(err, deliver.ErrClosed) {
				writeAccepted(w, "recorded at the chain node; "+h+" has not heard it yet: send it again for the answer", cid.Undef, cid.Undef)
				return
			}
			f.log.Error("front: waiting for the instance to hear its event", "handle", h, "error", err)
			writeError(w, http.StatusInternalServerError, "ERR_HOST", "recorded at the chain node; waiting for "+h+" to hear it failed")
			return
		}
		switch res.Outcome {
		case deliver.Delivered, deliver.Nothing:
		case deliver.Refused:
			f.log.Warn("front: the instance refused its own registration's event", "handle", h, "status", res.Status, "code", res.Code, "reason", res.Reason)
		case deliver.Stopped:
			writeError(w, http.StatusServiceUnavailable, "ERR_STOPPED", "recorded at the chain node; this instance's delivery is stopped: "+res.Reason)
			return
		}
	}
	if !hasAnswer {
		if nodeAnswer != nil {
			f.writeAnswer(w, nodeAnswer)
			return
		}
		writeAccepted(w, "recorded at the chain node; its answer is not known", regs[0].Committed.Appended, cid.Undef)
		return
	}
	// The answer read: the same record, the path the base + the row's answer, on a fresh view.
	p := rec["payload"].(map[string]any)["path"].(string)
	var rep kernel.Reply
	err = f.o.Pool.View(ctx, h, func(c *pool.Call) error {
		var err error
		rep, err = c.Check(arrival(withPath(rec, p[:base]+answer), base, time.Now()))
		return err
	})
	if err != nil {
		f.failed(w, r, h, "the answer read", err)
		return
	}
	if rep.Error != "" {
		f.defect(w, h, "the answer read", errors.New(rep.Error))
		return
	}
	fs, err := dagcbor.Fields(rep.OK)
	if err != nil {
		f.defect(w, h, "the answer read", err)
		return
	}
	switch {
	case fs["read"] != nil:
		f.read(w, h, fs["read"])
	case fs["refused"] != nil:
		f.refused(w, h, fs["refused"])
	default:
		f.defect(w, h, "the answer read", errors.New("the row's answer is not a read row"))
	}
}
