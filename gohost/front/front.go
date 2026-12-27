// Package front is the host's HTTP front: one request record per HTTP request, handed to the
// kernel of the instance the path names (pool.Pool.Enter: its view pass, and its one job when the
// pass built a step), and the client answered from what the call ends in (kernel-zig/src/scheduler.zig
// enter): the kernel's response (a refusal, a read's answer), or a thread followed for its answer.
//
// The host matches no route: the only rules here name the instance — a path starting `/@<handle>`,
// else the host-name table, else the request's host name `<handle>.<…>`, else the default instance when
// the host has one (InstanceOf) — and the instance card, `GET /.well-known/skein` at an instance
// (card.go, the host's own read), and, on a host that turns it on (Options.Facts), the read of an
// instance's facts, `GET /.well-known/skein/facts` (facts.go). Dispatch is the kernel's one layer. The
// host parses no body.
//
// The host only routes (plan-ka-doors): every request is handed to the kernel whole — its method,
// path, query, every header (names lower-cased) and its body — and the route's row names the door that
// reads it (the kernel's `kernel.brc104` reads the x-bsv-auth-* headers, its session and its signature;
// the default door, `kernel.full`, a record's signature part). The host gathers no auth header and
// refuses none. The BRC-103 handshake, `POST /.well-known/auth`, is a request like any other: the
// instance's row `kernel.session` answers it in a step and states the session as its fact. Nothing is
// signed here: a kernel answer that carries a brc104 signature part (made by the kernel's call to the
// host's signer while a handled thread's ending step was built, plan-ka-brc104) is written with it
// rendered as the six x-bsv-auth-* headers; every other answer — a read's, every refusal, the host's
// own — is plain.
//
// Other carriers (H2, ServeRecord): a request record that did not come over HTTP (a host service's
// signed request) goes through the same flow from its record on — whether the host runs the
// instance, the call, the response or the wait for the thread's fact — and is answered as
// ServeHTTP answers, no signature part rendered. Its caller names the instance with InstanceOf.
//
// CORS (H2): every answer ServeHTTP writes carries the four `Access-Control-*: *` headers, and a
// browser's preflight (OPTIONS with Access-Control-Request-Method) is answered 204 here, before
// anything else; any other OPTIONS goes to the kernel as any request does.
//
// No request ends with nothing written (net/http would send an empty 200 for it): each path answers its
// outcome, also when the client seems gone — net/http ends the request's context when the client only
// closes its sending half, and a write to a client truly gone fails harmlessly. unanswered is the last
// guard. The front takes over (hijacks) no connection; the live socket is a product's own route.
//
// The log: every HTTP request ServeHTTP serves is one `request` line at Info when it ends (logged):
// never its query, a header, a body or its sender.
package front

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"
	"unicode/utf8"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

const (
	// DefaultMaxBody: the largest request body taken. The body is copied into the kernel's memory
	// several times per call and the pool discards a kernel past pool.DefaultMaxMemory.
	DefaultMaxBody = 4 << 20
	// DefaultAnswerWait: how long a request waits for its thread's answer after the commit (the
	// thread's fact `kernel/thread/<thread>`, kernel-app section 7): 0, no limit — the wait ends when
	// the thread ends, the client goes or the host stops. A set wait run out: 504 ERR_TIMEOUT, plain.
	DefaultAnswerWait = 0
	// DefaultRequestTimeout: the request up to the commit — its body, the waits for a turn and a
	// slot, the call. The wait for the answer after it is AnswerWait's.
	DefaultRequestTimeout = 60 * time.Second
	// WriteMargin: the time an answer's write is given — the server's WriteTimeout past the request
	// timeout (host.Server), and an answer written after a wait.
	WriteMargin = 10 * time.Second
)

// Options of a Front. Pool and Stopped are required. The chain is the pool's (pool.Config.Chain): a
// request whose check asks it is validated in its call and its half written with its step.
type Options struct {
	Pool           *pool.Pool
	MaxBody        int64         // 0 → DefaultMaxBody
	AnswerWait     time.Duration // 0: no limit (DefaultAnswerWait)
	RequestTimeout time.Duration // 0 → DefaultRequestTimeout
	Log            *slog.Logger  // nil → slog.Default()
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
	// stopped one: its 404 first). Answered here, before the kernel; unsigned. Nil: that path goes to the instance as any other.
	Card func(ctx context.Context, handle string) (Card, error)
	// Facts (facts.go): serve a read of a running instance's facts, for a `GET` whose route is
	// FactsPath, to anyone. False: that path goes to the instance as any other.
	Facts bool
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

// tracked: what was written (a panic answers 500 only if nothing was), and for the request's log line
// the instance it named.
type tracked struct {
	http.ResponseWriter
	status int    // the first status written; 0: nothing written
	bytes  int64  // the body bytes the carrier's writer took
	handle string // the instance the request names; "": none
}

func (t *tracked) WriteHeader(s int) {
	if t.status == 0 {
		t.status = s
	}
	t.ResponseWriter.WriteHeader(s)
}

// Unwrap: the carrier's writer (http.ResponseController: the wait's deadlines).
func (t *tracked) Unwrap() http.ResponseWriter { return t.ResponseWriter }
func (t *tracked) Write(b []byte) (int, error) {
	if t.status == 0 {
		t.status = http.StatusOK
	}
	n, err := t.ResponseWriter.Write(b)
	t.bytes += int64(n)
	return n, err
}

// ServeHTTP: see the package comment. The CORS headers first, on every answer; a preflight is
// answered 204 here and goes no further (no instance, no kernel). Every request is logged when it
// ends, after a panic's 500 (logged is deferred first, so it runs last).
func (f *Front) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	w := &tracked{ResponseWriter: rw}
	path := pathOf(r)
	defer f.logged(w, r, path, time.Now())
	hd := w.Header()
	for _, c := range cors {
		hd.Set(c[0], c[1])
	}
	if preflight(r) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	defer f.recovered(w, path)
	f.serve(w, r)
	f.unanswered(w, path)
}

// unanswered: the last guard, after a request's flow returned: with nothing written, a host fault,
// logged and answered 500 (net/http would send an empty 200, a recorder reads as 200).
func (f *Front) unanswered(w *tracked, path string) {
	if w.status != 0 {
		return
	}
	f.log.Error("front: a request ended with nothing written", "path", path)
	writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host ended this request without an answer")
}

// logged: the request's one log line. Only these fields: the path without its query, and nothing of
// the headers, the body or the sender.
func (f *Front) logged(w *tracked, r *http.Request, path string, start time.Time) {
	f.log.Info("request", "method", r.Method, "host", r.Host, "path", path, "handle", w.handle,
		"status", w.status, "bytes", w.bytes, "duration", time.Since(start))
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
	if w.status == 0 {
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host failed on this request")
	}
}

func (f *Front) serve(w *tracked, r *http.Request) {
	path := pathOf(r)
	h, base, ok := f.InstanceOf(r.Host, path)
	if !ok {
		writeError(w, http.StatusNotFound, "ERR_NO_INSTANCE", "the request names no instance (/@<handle>/…, or the host name <handle>.<…>)")
		return
	}
	w.handle = h
	if !f.known(w, h) {
		return
	}
	// BUILD-host-3: the instance card, the host's own read (the released router answered it first,
	// v0.9.1 router.ts:2035): no kernel request, unsigned.
	if f.o.Card != nil && isCard(r.Method, path, base) {
		f.card(r.Context(), w, h)
		return
	}
	if f.o.Facts && isFacts(r.Method, path, base) {
		f.facts(r.Context(), w, h, r.URL.RawQuery)
		return
	}
	if !utf8.ValidString(path) {
		writeHostError(w, errPathText)
		return
	}
	query, err := queryOf(r.URL)
	if err != nil {
		writeHostError(w, err.(*hostError))
		return
	}
	headers, err := headersOf(r.Header, r.Host)
	if err != nil {
		writeHostError(w, err.(*hostError))
		return
	}
	body, err := bodyOf(w, r, f.o.MaxBody)
	if err != nil {
		writeHostError(w, err.(*hostError))
		return
	}
	rec := Record{Method: r.Method, Path: path, Query: query, Headers: headers, Body: body}

	ctx, cancel := context.WithTimeout(r.Context(), f.o.RequestTimeout)
	defer cancel()
	f.answer(ctx, r.Context(), w, h, base, rec.value(), true)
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
// answered into w as ServeHTTP answers an unsigned request and without its CORS headers. The answer
// is written as it is (a kernel answer's signature part, if any, is not rendered as headers: the
// carrier is not HTTP). A panic is recovered as ServeHTTP recovers it (500
// ERR_HOST when nothing was written).
//
// handle, base: f.InstanceOf over the caller's host name and rec.Path. ctx: the caller's; done means
// its client is gone, answered 500 ERR_HOST when that ended the request before its answer.
//
// What the caller has done before calling, by the door of the row its path meets:
//   - none (rec.Signature nil): nothing more; the row's door proves no sender and its role decides.
//   - the default door (`kernel.full`; a host service handing a request in, SPEC 2): the record's
//     signature part, made by package signed — {sender, protocol, keyID, counterparty, signature}
//     over the dag-cbor of rec.Payload(), the {method, path, query, headers, body} the kernel gets.
//   - `kernel.brc104` (a wallet's BRC-104 request taken off some carrier): its x-bsv-auth-* headers
//     among rec.Headers, as the client sent them; the kernel's door reads them.
//
// Whatever the caller did, this entry never reads rec.Signature: the row's door verifies it and
// refuses a signed request admitted once (its `kernel/unique` fact), and the row's role decides who
// may call.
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
	f.answer(ctx2, ctx, w, handle, base, rec.value(), false)
	f.unanswered(w, rec.Path)
}

// answer: the flow from a record on, for both carriers. ctx: the request's up to the commit
// (RequestTimeout); client: the carrier's own (done = the client is gone: the wait ends). The
// arrival's view pass and, when it built a step, its one job (pool.Pool.Enter): the kernel's answer
// written as it is; a thread (written now, or there already: the same request is one thread) followed
// for its answer (await: AnswerWait's and the client's, not ctx's).
// render: the carrier is HTTP — a kernel answer's brc104 signature part is written as the six
// x-bsv-auth-* headers (writeAnswer).
func (f *Front) answer(ctx, client context.Context, w http.ResponseWriter, h string, base int, rec map[string]any, render bool) {
	e, err := f.o.Pool.Enter(ctx, h, arrival(rec, base), time.Now())
	if err != nil {
		var r *kernel.Refusal
		if errors.As(err, &r) {
			f.log.Error("front: the kernel took the arrival as invalid", "handle", h, "error", r.Text)
			writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host made an arrival the kernel refuses: "+r.Text)
			return
		}
		f.failed(w, h, "the request", err)
		return
	}
	if e.Response != nil {
		f.writeAnswer(w, e.Response.Map(), false)
		return
	}
	f.await(client, w, h, e.Thread, render)
}

// failed: a pool or service error, mapped to what the client is told.
func (f *Front) failed(w http.ResponseWriter, h, what string, err error) {
	switch {
	case errors.Is(err, context.Canceled): // the client left, or closed its sending half: no fault of the host's
		writeError(w, http.StatusInternalServerError, "ERR_HOST", what+" was cut short: the client's side of it ended")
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
