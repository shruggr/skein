package front

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"strings"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/dagcbor"
)

// wellKnownAuth: the BRC-104 handshake's path at an instance (BRC-104 §6.1).
const wellKnownAuth = "/.well-known/auth"

// InstanceOf: the instance a request names (WP-H9), and where its route starts in the path — the
// front's own rule, in order:
//   - a path that starts `/@<handle>` (handleOf): that handle, base = the prefix's length — the
//     handshake at `/@<handle>/.well-known/auth` included;
//   - otherwise, for a path that starts `/`, the host-name table (Options.HostNames, H2): the
//     handle its exact host name names (compared as HostKey gives it), base 0;
//   - otherwise the host name's first label (hostHandle), base 0, the path as sent;
//   - (BUILD-host-2 K3) when that names no instance — no `/@<handle>` path, no host name of the table,
//     and no first label naming a running instance — the default instance (Options.Default), base 0, the
//     path as sent (defaultTakes).
//
// host: the request's Host (with or without a port); path: the path as the client sent it. This is
// the ONE way to name an instance: a service beside the front (a socket, a host service handing a
// record in through ServeRecord) calls it on the host's Front (host.Host.Front().InstanceOf), so it
// sees the same table. An instance at its own origin is the reference's (docs/HOST.md,
// "How a request finds its instance"). Whether the host runs the handle is NOT tested (Options.Stopped: ServeHTTP and
// ServeRecord test it).
func (f *Front) InstanceOf(host, path string) (handle string, base int, ok bool) {
	h, base, ok := f.named(host, path)
	if f.defaultTakes(host, path, h, base, ok) {
		return f.o.Default, 0, true
	}
	return h, base, ok
}

// defaultTakes (K3): whether the default instance serves a request named (h, base, ok) by named: a default
// instance is set; the path starts `/` and names no instance (base 0: no `/@<handle>`); no exact host
// name of the table names one; and the host name's first label names none, or one that is no running
// instance (the released router's target(): only an enabled instance is named by its label).
func (f *Front) defaultTakes(host, path, h string, base int, ok bool) bool {
	if f.o.Default == "" || base > 0 || !strings.HasPrefix(path, "/") {
		return false
	}
	if _, named := f.hosts[HostKey(host)]; named {
		return false
	}
	return !ok || !f.running(h)
}

// named: InstanceOf's rule without the default instance.
func (f *Front) named(host, path string) (handle string, base int, ok bool) {
	if h, b, ok := handleOf(path); ok {
		return h, b, true
	}
	if !strings.HasPrefix(path, "/") {
		return "", 0, false
	}
	if h, ok := f.hosts[HostKey(host)]; ok {
		return h, 0, true
	}
	h, ok := hostHandle(host)
	return h, 0, ok
}

// HostKey: the form a host name is compared in (H2): the port dropped, `[…]` unwrapped, one trailing
// dot dropped, lower-cased. `ID.1sat.app.:443` → `id.1sat.app`.
func HostKey(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// hostHandle: the handle a Host names — the port dropped; an IP literal or a name of one label names
// none; else its FIRST label, lower-cased, when that is a DNS label (lower-case letters, digits and
// `-`, not at either end, 1 to 63 characters). No domain setting: `ov.localhost`, `ov.example.com`
// and `ov.a.b` all name `ov`. A handle that is not a DNS label is reachable by path only.
func hostHandle(host string) (string, bool) {
	host = HostKey(host)
	if host == "" || net.ParseIP(host) != nil {
		return "", false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return "", false
	}
	l := strings.ToLower(labels[0])
	if !ByHostName(l) {
		return "", false
	}
	return l, true
}

// ByHostName: whether a handle can be named by a host name's first label (hostHandle's rule): a DNS
// label — lower-case letters, digits and `-`, not at either end, 1 to 63 characters. Any other handle
// is reachable by path only (`/@<handle>`).
func ByHostName(handle string) bool {
	l := handle
	if len(l) == 0 || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '-' {
			return false
		}
	}
	return true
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
func (f *Front) gate(ctx context.Context, w http.ResponseWriter, h string, hs map[string]string) (gated, bool) {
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

// signingWriter: an answer held whole until it is signed (H8 writes every answer whole). kernel: the
// answer is the kernel's (writeAnswer), part its signature part (nil: the host's signer signed none).
type signingWriter struct {
	h      http.Header
	status int
	body   bytes.Buffer
	wrote  bool
	kernel bool
	part   map[string]any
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

// signAndWrite: the held answer written with its six x-bsv-auth-* headers (BRC-104 §6.9). The
// kernel's answer is signed already, by the kernel's call to the host's signer (plan-ka-brc104): its
// part is rendered — your-nonce the client's initialNonce from the session the gate found — and not
// signed again; a kernel answer with no part (the signer signed none: C-2 (a)) is 500, unsigned. The
// host's own answers after the gate (202, 503, 500, 404: C-1 (a)) are signed here through the module
// on the request's session. Nothing held (the client is gone): nothing written. A signing failure:
// 500, unsigned.
func (f *Front) signAndWrite(ctx context.Context, w http.ResponseWriter, s *signingWriter, h string, g gated) {
	if !s.wrote {
		return
	}
	if s.kernel {
		hs, ok := rendered(s.part, g)
		if !ok {
			f.log.Error("front: a kernel answer to a brc104 request carries no signature", "handle", h)
			writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not sign its answer")
			return
		}
		dst := w.Header()
		for k, vs := range s.h {
			dst[k] = vs // a nil value too: no Content-Type and no sniffing (writeAnswer)
		}
		for k, v := range hs {
			dst.Set(k, v)
		}
		w.WriteHeader(s.status)
		w.Write(s.body.Bytes())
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

// rendered: a kernel answer's brc104 signature part as the six x-bsv-auth-* headers — five from the
// part, x-bsv-auth-your-nonce the client's initialNonce from the request's session (it never enters
// the kernel); false: no part, or one of another shape.
func rendered(part map[string]any, g gated) (map[string]string, bool) {
	version, _ := part["version"].(string)
	id, _ := part["identityKey"].([]byte)
	nonce, _ := part["nonce"].(string)
	rid, _ := part["requestId"].(string)
	sig, _ := part["signature"].([]byte)
	if part == nil || version == "" || len(id) != 33 || nonce == "" || rid == "" || len(sig) == 0 {
		return nil, false
	}
	return map[string]string{
		"x-bsv-auth-version": version, "x-bsv-auth-identity-key": hex.EncodeToString(id), "x-bsv-auth-nonce": nonce,
		"x-bsv-auth-your-nonce": g.session.PeerNonce, "x-bsv-auth-request-id": rid, "x-bsv-auth-signature": hex.EncodeToString(sig),
	}, true
}
