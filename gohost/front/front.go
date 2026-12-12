// Package front is the host's HTTP front: one request record per HTTP request, handed to the
// kernel of the instance the path names (pool.Pool.Enter: its view pass, and its one job when the
// pass built a step), and the client answered from what the call ends in (kernel-zig/src/scheduler.zig
// enter): the kernel's response (a refusal, a read's answer), or a thread followed for its answer.
//
// The host matches no route: the only rules here name the instance — a path starting `/@<handle>`,
// else the host-name table, else the request's host name `<handle>.<…>`, else the default instance when
// the host has one (InstanceOf) — and the
// BRC-103 handshake,
// `POST /.well-known/auth` at an instance (signed.go), and the instance card, `GET /.well-known/skein`
// at an instance (card.go, the host's own read). Dispatch is the kernel's one layer. The host parses
// no body.
//
// Signed requests (BRC-103/104, WP-H9, signed.go): the handshake is answered through the BRC-103/104
// module (gohost/auth) and its session kept in go-sdk's session manager (auth.Sessions). A request
// with x-bsv-auth-* headers reaches the kernel only if it names a live session of its instance for
// its identity key and its nonce is unused there; the kernel checks its signature itself. Every answer
// after that gate is signed: the kernel's by the kernel's own call to the host's signer (its part,
// rendered here: plan-ka-brc104), the host's own through the module; every refusal before it is not.
//
// Other carriers (H2, ServeRecord): a request record that did not come over HTTP (a host service's
// `signed` request) goes through the same flow from its record on — whether the host runs the
// instance, the call, the response or the wait for the thread's fact — and is answered as
// ServeHTTP answers before any BRC-104 signing. Its caller names the instance with InstanceOf.
//
// CORS (H2): every answer ServeHTTP writes carries the four `Access-Control-*: *` headers, and a
// browser's preflight (OPTIONS with Access-Control-Request-Method) is answered 204 here, before
// anything else; any other OPTIONS goes to the kernel as any request does.
package front

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
	"unicode/utf8"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

const (
	// DefaultMaxBody: the largest request body taken. The body is copied into the kernel's memory
	// several times per call and the pool discards a kernel past 128 MiB.
	DefaultMaxBody = 4 << 20
	// DefaultAnswerWait: how long a request waits for its answer after the commit: a waiting
	// thread's fact `kernel/thread/<thread>` (design 2d). Then 202.
	DefaultAnswerWait = 30 * time.Second
	// DefaultRequestTimeout: the whole request, the waits for a turn and a slot included.
	DefaultRequestTimeout = 60 * time.Second
)

// Options of a Front. Pool and Stopped are required. The chain is the pool's (pool.Config.Chain): a
// request whose check asks it is validated in its call and its half written with its step.
type Options struct {
	Pool           *pool.Pool
	MaxBody        int64         // 0 → DefaultMaxBody
	AnswerWait     time.Duration // 0 → DefaultAnswerWait
	RequestTimeout time.Duration // 0 → DefaultRequestTimeout
	Log            *slog.Logger  // nil → slog.Default()
	// Auth and Sessions (WP-H9): the BRC-103/104 module and the host's sessions, both or neither.
	// Neither: a request with x-bsv-auth-* headers is refused 401 ERR_SIGNED, nothing of it read.
	Auth     *auth.Module
	Sessions *auth.Sessions
	// HostNames (H2): exact host names that name an instance ("id.1sat.app" → "accounts"),
	// consulted by InstanceOf after a `/@<handle>` path and before the first-label rule; names are
	// compared as HostKey gives them. Nil: none.
	HostNames map[string]string
	// Stopped (BUILD-host H5): whether the host does not run the instance — stopped, or no instance
	// here at all (the host's own knowledge: Host.Stopped). Such a handle is answered as no instance
	// here (404 ERR_NO_INSTANCE, as the released host answered a disabled row: no target, its 404), by
	// path, host name and ServeRecord alike, and no check is run.
	Stopped func(handle string) bool
	// Default (BUILD-host-2 K3; the released host's SKEIN_ROOT_INSTANCE, skein v0.9.1 router.ts:2055-2060):
	// the instance a request is served by when its path and host name name no instance (defaultTakes),
	// its path as sent (base 0). A stopped or missing Default answers as any stopped or missing
	// instance (404 ERR_NO_INSTANCE). "": none (such a request names no instance).
	Default string
	// Card (BUILD-host-3, card.go): the instance card of a running instance, for a `GET` whose route is
	// CardPath at the instance the request names (the same rules as for any request; a missing or
	// stopped one: its 404 first). Answered here, before the handshake, the session gate and the
	// kernel; unsigned. Nil: that path goes to the instance as any other.
	Card func(ctx context.Context, handle string) (Card, error)
}

// Front: an http.Handler. Safe for concurrent use.
type Front struct {
	o     Options
	log   *slog.Logger
	ws    *waiters
	hosts map[string]string // Options.HostNames, keyed by HostKey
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
	hosts := make(map[string]string, len(o.HostNames))
	for name, h := range o.HostNames {
		hosts[HostKey(name)] = h
	}
	return &Front{o: o, log: log, ws: newWaiters(), hosts: hosts}
}

// cors: the CORS headers of every answer ServeHTTP writes and of a preflight (H2) — the old router's
// set (v0.4.1 src/host/router.ts:2336-2339). A browser's AuthFetch sends no credentials, so `*` is
// a wildcard: any origin; any request header (its content-type, x-bsv-auth-* and x-bsv-* headers —
// not `authorization`, which the wildcard does not cover); any method; every response header
// exposed (it reads the x-bsv-auth-* reply headers and verifies every x-bsv-* one).
var cors = [...][2]string{
	{"Access-Control-Allow-Origin", "*"},
	{"Access-Control-Allow-Headers", "*"},
	{"Access-Control-Allow-Methods", "*"},
	{"Access-Control-Expose-Headers", "*"},
}

// preflight: a browser's CORS preflight (OPTIONS naming the method it wants to send).
func preflight(r *http.Request) bool {
	return r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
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

// ServeHTTP: see the package comment. The CORS headers first, on every answer; a preflight is
// answered 204 here and goes no further (no instance, no session, no kernel).
func (f *Front) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	hd := rw.Header()
	for _, c := range cors {
		hd.Set(c[0], c[1])
	}
	if preflight(r) {
		rw.WriteHeader(http.StatusNoContent)
		return
	}
	w := &tracked{ResponseWriter: rw}
	defer f.recovered(w, pathOf(r))
	f.serve(w, r)
}

// recovered: a panic in the handler (one the pool raised again after discarding its kernel
// included) is logged and answered 500 when nothing was written; http.ErrAbortHandler goes on.
func (f *Front) recovered(w *tracked, path string) {
	x := recover()
	if x == nil {
		return
	}
	if x == http.ErrAbortHandler {
		panic(x)
	}
	f.log.Error("front: a panic in a request", "path", path, "panic", x, "stack", string(debug.Stack()))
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
	h, base, ok := f.InstanceOf(r.Host, path)
	if !ok {
		writeError(w, http.StatusNotFound, "ERR_NO_INSTANCE", "the request names no instance (/@<handle>/…, or the host name <handle>.<…>)")
		return
	}
	if !f.known(w, h) {
		return
	}
	// BUILD-host-3: the instance card, the host's own read (the released router answered it first,
	// v0.9.1 router.ts:2035): no session gate, no kernel request, unsigned.
	if f.o.Card != nil && isCard(r.Method, path, base) {
		f.card(r.Context(), w, h)
		return
	}
	if !utf8.ValidString(path) {
		writeHostError(w, errPathText)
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
	rec := Record{Method: r.Method, Path: path, Query: query, Headers: headers, Body: body}

	ctx, cancel := context.WithTimeout(r.Context(), f.o.RequestTimeout)
	defer cancel()
	if isSigned {
		g, ok := f.gate(ctx, w, h, headers)
		if !ok {
			return // refused before the kernel, unsigned
		}
		rec.Signature = g.signature
		sw, out := newSigningWriter(), w
		defer func() {
			if x := recover(); x != nil {
				panic(x) // nothing signed: ServeHTTP's recovery answers (unsigned)
			}
			f.signAndWrite(r.Context(), out, sw, h, g)
		}()
		w = sw
	}
	f.answer(ctx, r.Context(), w, h, base, rec.value())
}

// known: whether the host runs h (Options.Stopped); if not, answered 404.
func (f *Front) known(w http.ResponseWriter, h string) bool {
	if !f.running(h) {
		writeNoInstance(w, h)
		return false
	}
	return true
}

// running: whether the host runs h (nothing answered).
func (f *Front) running(h string) bool { return !f.o.Stopped(h) }

// writeNoInstance: the answer for a handle that is no instance here (or a stopped one).
func writeNoInstance(w http.ResponseWriter, h string) {
	writeError(w, http.StatusNotFound, "ERR_NO_INSTANCE", "no instance "+h+" here")
}

// ServeRecord: one request record that did NOT come over HTTP (first: a host service's `signed`
// request), through the same flow as an HTTP request after its record is built: whether the host runs
// the instance checked (404 ERR_NO_INSTANCE), the record's text checked (400 ERR_BAD_REQUEST), the call
// under RequestTimeout, then the response or the wait for the thread's fact —
// answered into w exactly as ServeHTTP answers before any BRC-104 signing and without its CORS
// headers. The answer is written UNSIGNED (a kernel answer's signature part, if any, is not rendered:
// no session is held here). A panic is recovered as ServeHTTP recovers it (500
// ERR_HOST when nothing was written).
//
// handle, base: f.InstanceOf over the caller's host name and rec.Path. ctx: the caller's; done means
// its client is gone, and then nothing is written.
//
// What the caller has done before calling, by the record's kind:
//   - unsigned (rec.Signature nil): nothing more; the row's role decides, as for an unsigned HTTP
//     request.
//   - `brc104` (a wallet's BRC-104 request taken off some carrier): the signature gathered (the
//     host's module) and the session gate ServeHTTP runs itself for HTTP passed —
//     Sessions.Take(handle, yourNonce, identity key, nonce) answering Live, a live session of THIS
//     instance for that identity key, the message nonce claimed now; on Unknown or Replayed it
//     refuses and does not call this (the kernel no longer checks the nonce: that gate is the host's).
//   - `signed` (a host service handing a request in, SPEC 2): no session and no gate. The caller
//     signed with its own key under [2, "metanet handles envelope"], key "send", counterparty anyone
//     (go-sdk CreateSignature), over the dag-cbor of {sender, recipient, nonce, payload}: recipient
//     the instance's identity key (its genesis `identity`), nonce fresh random bytes, payload exactly
//     rec.Payload(), the {method, path, query, headers, body} the kernel gets.
//
// Whatever the caller did, this entry never reads rec.Signature: the kernel's check verifies it and
// refuses a signed request admitted once (its replay map), and the row's role decides who may call.
//
// Also the caller's: bounding the body (MaxBody is the HTTP body's), and not calling this from inside
// an instance's job (it calls the pool) or after the host's Stop began (the store closes).
func (f *Front) ServeRecord(ctx context.Context, rw http.ResponseWriter, handle string, base int, rec Record) {
	w := &tracked{ResponseWriter: rw}
	defer f.recovered(w, rec.Path)
	if !f.known(w, handle) {
		return
	}
	if he := rec.text(); he != nil {
		writeHostError(w, he)
		return
	}
	ctx2, cancel := context.WithTimeout(ctx, f.o.RequestTimeout)
	defer cancel()
	f.answer(ctx2, ctx, w, handle, base, rec.value())
}

// answer: the flow from a record on, for both carriers. ctx: the request's (RequestTimeout);
// client: the carrier's own (done = the client is gone: nothing is written). The arrival's view pass
// and, when it built a step, its one job (pool.Pool.Enter): the kernel's answer written as it is; a
// thread (written now, or there already: the same request is one thread) followed for its answer.
func (f *Front) answer(ctx, client context.Context, w http.ResponseWriter, h string, base int, rec map[string]any) {
	e, err := f.o.Pool.Enter(ctx, h, arrival(rec, base), time.Now())
	if err != nil {
		var r *kernel.Refusal
		if errors.As(err, &r) {
			f.log.Error("front: the kernel took the arrival as invalid", "handle", h, "error", r.Text)
			writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host made an arrival the kernel refuses: "+r.Text)
			return
		}
		f.failed(w, client, h, "the request", err)
		return
	}
	if e.Response != nil {
		f.writeAnswer(w, e.Response.Map())
		return
	}
	f.await(ctx, client, w, h, e.Thread)
}

// failed: a pool or service error, mapped to what the client is told. wrote: whether the failed
// step may have written (a commit), for the text.
func (f *Front) failed(w http.ResponseWriter, client context.Context, h, what string, err error) {
	if client.Err() != nil {
		return // the client is gone; nobody to answer
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusServiceUnavailable, "ERR_BUSY", "the host was too busy for this request; nothing was recorded")
	case errors.Is(err, pool.ErrNotAppended):
		writeError(w, http.StatusServiceUnavailable, "ERR_NOT_APPENDED", "nothing was recorded; send it again")
	case errors.Is(err, pool.ErrClosed):
		writeError(w, http.StatusServiceUnavailable, "ERR_STOPPING", "the host is stopping")
	case errors.Is(err, pool.ErrStopped): // stopped after known(): as known() answers a stopped one
		writeNoInstance(w, h)
	case errors.Is(err, kernel.ErrDead):
		f.log.Error("front: a kernel died", "handle", h, "during", what, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", what+" failed in the kernel; it is not known whether anything was recorded")
	default:
		f.log.Error("front: a request failed", "handle", h, "during", what, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", what+" failed")
	}
}
