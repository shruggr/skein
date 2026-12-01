package front

import (
	"context"

	"github.com/shruggr/skein/host-go/auth"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/machine"
)

// forward is router.ts forward (:1888-1908): a request for an instance. The BRC-103 handshake answered here
// (POST /.well-known/auth, nothing logged); the sync row not offered; any other request made ONE record — the
// path and query as the URL gives them, the x-bsv-auth-* headers gathered into its signature — and carried
// through CHECK and COMMIT (Host.Carry), the client's connection held until the handler answers (ctx: the
// connection; no timer). A signed request on a session the host does not hold: 401 before the kernel is
// asked. An answer carrying a signed transaction waits on this host's broadcast (HeldAnswer, on every
// interface). A signed request's answer is signed on its session. base: where the route starts in the path.
func (f *Front) forward(ctx context.Context, handle, route string, base int, req Request) Response {
	if f.stopped() {
		return fromHTTP(door.Unavailable("the host is shutting down"))
	}
	l, err := f.h.Hydrate(handle)
	if err != nil {
		return problem(503, "ERR_UNAVAILABLE", err.Error())
	}
	w := l.Wallet
	if route == auth.HandshakePath {
		if req.Method != "POST" {
			return problem(405, "ERR_METHOD", auth.HandshakePath+" takes POST (the BRC-103 handshake)")
		}
		return fromHTTP(auth.Handshake(f.sessions, handle, w, req.Body, f.rand))
	}
	if f.h.SyncRows(handle)[route] {
		return problem(404, "ERR_NOT_FOUND", route+" is the host's sync row: not offered here")
	}
	p := door.Payload{Method: req.Method, Path: req.URL.Pathname, Query: req.URL.Search, Headers: req.Headers, Body: req.Body}
	var sig map[string]any
	var a auth.Headers
	signed := auth.IsSigned(req.Headers)
	if signed {
		var prob string
		if a, prob = auth.Parse(req.Headers); prob != "" {
			return problem(400, "ERR_AUTH_MALFORMED", prob)
		}
		sig = auth.Signature(a)
	}
	rec := door.Record(p, sig)
	var session auth.Session
	if signed {
		s, ok := f.sessions.Get(handle, a.YourNonce)
		if !ok || s.Client != a.IdentityKey {
			return fromHTTP(auth.SessionGone())
		}
		session = s
	}
	o, err := f.h.Carry(ctx, handle, machine.Arrival{Request: rec, Base: base})
	if err != nil {
		return problem(503, "ERR_UNAVAILABLE", err.Error())
	}
	ans := door.HTTPOf(o)
	ans.Body = f.h.HeldAnswer(ctx, handle, ans.Body)
	if signed {
		ans = auth.SignReply(w, session, a.RequestID, ans, f.rand)
	}
	return fromHTTP(ans)
}
