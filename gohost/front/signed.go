package front

import (
	"bytes"
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"strings"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/dagcbor"
)

// wellKnownAuth: the BRC-104 handshake's path at an instance (BRC-104 §6.1).
const wellKnownAuth = "/.well-known/auth"

// InstanceOf: the instance a request names (WP-H9), and where its route starts in the path — the
// front's own rule:
//   - a path that starts `/@<handle>` (handleOf): that handle, base = the prefix's length — the
//     handshake at `/@<handle>/.well-known/auth` included;
//   - otherwise the host name (hostHandle): its first label, base 0, the path as sent.
//
// host: the request's Host (with or without a port); path: the path as the client sent it. A service
// beside the front (H1: a socket) names the instance with this same function: the Host its client
// connected with, and the path or namespace it named. An instance at its own origin is the
// reference's (docs/MESSAGES.md, docs/ARCH.md). Whether the handle is an instance here is NOT tested
// (its i<handle> record; ServeHTTP tests it).
func InstanceOf(host, path string) (handle string, base int, ok bool) {
	if h, b, ok := handleOf(path); ok {
		return h, b, true
	}
	if !strings.HasPrefix(path, "/") {
		return "", 0, false
	}
	h, ok := hostHandle(host)
	return h, 0, ok
}

// hostHandle: the handle a Host names — the port dropped; an IP literal or a name of one label names
// none; else its FIRST label, lower-cased, when that is a DNS label (lower-case letters, digits and
// `-`, not at either end, 1 to 63 characters). No domain setting: `ov.localhost`, `ov.example.com`
// and `ov.a.b` all name `ov`. A handle that is not a DNS label is reachable by path only.
func hostHandle(host string) (string, bool) {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host == "" || net.ParseIP(host) != nil {
		return "", false
	}
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	if len(labels) < 2 {
		return "", false
	}
	l := strings.ToLower(labels[0])
	if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return "", false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '-' {
			return "", false
		}
	}
	return l, true
}

// routeOf: the route of a path over a base (kernel-zig/src/scheduler.zig routeOf; the base is
// handleOf's, on a `/`, or 0).
func routeOf(path string, base int) string {
	if base >= len(path) {
		return "/"
	}
	return path[base:]
}

// handshake: BRC-103's initialRequest at an instance, answered through the module; the session kept.
func (f *Front) handshake(w http.ResponseWriter, r *http.Request, h string) {
	body, err := bodyOf(w, r, f.o.MaxBody)
	if err != nil {
		if he, ok := err.(*hostError); ok {
			writeHostError(w, he)
		}
		return
	}
	var rnd [auth.SessionNonceLen]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		f.log.Error("front: no random bytes for a session nonce", "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not make a session nonce")
		return
	}
	hs, err := f.o.Auth.Handshake(r.Context(), h, body, rnd)
	if err != nil {
		f.log.Error("front: the handshake", "handle", h, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not answer the handshake")
		return
	}
	if hs.Refused != nil {
		writeError(w, hs.Refused.Status, hs.Refused.Code, hs.Refused.Reason)
		return
	}
	if err := f.o.Sessions.Add(h, *hs.Session); err != nil {
		f.log.Error("front: keeping a session", "handle", h, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not keep the session")
		return
	}
	w.Header().Set("Content-Type", hs.Answer.Type)
	w.WriteHeader(hs.Answer.Status)
	w.Write(hs.Answer.Body)
}

// gated: what the session gate let through.
type gated struct {
	session   auth.Session
	signature dagcbor.Raw // the record's `signature`, the module's bytes
	requestID string      // x-bsv-auth-request-id, echoed in the signed reply
}

// gate: a signed request's x-bsv-auth-* headers gathered (the module), then the session (go-sdk's
// manager): a live session of THIS instance naming the request's identity key, and the request's
// nonce claimed on it. Every refusal here is unsigned and nothing reaches the kernel: 400 malformed
// headers, 401 ERR_SESSION, 409 ERR_REPLAYED.
func (f *Front) gate(ctx context.Context, w http.ResponseWriter, h string, headers map[string]any) (gated, bool) {
	hs := make(map[string]string, len(headers))
	for k, v := range headers {
		hs[k], _ = v.(string)
	}
	req, err := f.o.Auth.Request(ctx, hs)
	if err != nil {
		f.log.Error("front: gathering a signed request's headers", "handle", h, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not read the request's BRC-104 headers")
		return gated{}, false
	}
	if req.Refused != nil {
		writeError(w, req.Refused.Status, req.Refused.Code, req.Refused.Reason)
		return gated{}, false
	}
	s, out := f.o.Sessions.Take(h, req.Session, req.Peer, req.Nonce)
	switch out {
	case auth.Unknown:
		writeError(w, http.StatusUnauthorized, "ERR_SESSION", "no live session of this instance names this x-bsv-auth-your-nonce for this identity key: shake hands again")
		return gated{}, false
	case auth.Replayed:
		writeError(w, http.StatusConflict, "ERR_REPLAYED", "this x-bsv-auth-nonce was used on this session already")
		return gated{}, false
	}
	return gated{session: s, signature: req.Signature, requestID: hs["x-bsv-auth-request-id"]}, true
}

// signingWriter: an answer held whole until it is signed (H8 writes every answer whole).
type signingWriter struct {
	h      http.Header
	status int
	body   bytes.Buffer
	wrote  bool
}

func newSigningWriter() *signingWriter { return &signingWriter{h: http.Header{}} }

func (s *signingWriter) Header() http.Header { return s.h }
func (s *signingWriter) WriteHeader(c int) {
	if !s.wrote {
		s.status, s.wrote = c, true
	}
}
func (s *signingWriter) Write(b []byte) (int, error) {
	if !s.wrote {
		s.WriteHeader(http.StatusOK)
	}
	return s.body.Write(b)
}

// signAndWrite: the held answer signed through the module on the request's session (BRC-104 §6.9:
// the six x-bsv-auth-* headers beside the answer's own) and written. Nothing held (the client is
// gone): nothing written. A signing failure: 500, unsigned.
func (f *Front) signAndWrite(ctx context.Context, w http.ResponseWriter, s *signingWriter, h string, g gated) {
	if !s.wrote {
		return
	}
	hs := make(map[string]string, len(s.h))
	for k, vs := range s.h {
		if len(vs) > 0 {
			hs[strings.ToLower(k)] = strings.Join(vs, ", ")
		}
	}
	var rnd [auth.MessageNonceLen]byte
	_, err := rand.Read(rnd[:])
	var signedHs map[string]string
	if err == nil {
		signedHs, err = f.o.Auth.Reply(ctx, h, auth.ReplyIn{RequestID: g.requestID, Status: s.status, Headers: hs, Body: s.body.Bytes(),
			Peer: g.session.Peer, PeerNonce: g.session.PeerNonce, Random: rnd})
	}
	if err != nil {
		f.log.Error("front: signing an answer", "handle", h, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not sign its answer")
		return
	}
	dst := w.Header()
	for k, vs := range s.h {
		dst[k] = vs // a nil value too: no Content-Type and no sniffing (writeAnswer)
	}
	for k, v := range signedHs {
		dst.Set(k, v)
	}
	w.WriteHeader(s.status)
	w.Write(s.body.Bytes())
}
