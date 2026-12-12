package front

import (
	"context"
	"encoding/hex"
	"net"
	"net/http"
	"strings"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// InstanceOf: the instance a request names (WP-H9), and where its route starts in the path — the
// front's own rule, in order:
//   - a path that starts `/@<handle>` (handleOf): that handle, base = the prefix's length;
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

// gather: a signed request's x-bsv-auth-* headers gathered into the record's brc104 signature (the
// module's `request` op: no key work). Malformed headers: 400, plain, nothing reaches the kernel.
// Whether the request names a session of the instance, and whether its signature verifies, is the
// kernel's door (the session is the instance's fact).
func (f *Front) gather(ctx context.Context, w http.ResponseWriter, h string, hs map[string]string) (dagcbor.Raw, bool) {
	req, err := f.o.Auth.Request(ctx, hs)
	if err != nil {
		f.log.Error("front: gathering a signed request's headers", "handle", h, "error", err)
		writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not read the request's BRC-104 headers")
		return nil, false
	}
	if req.Refused != nil {
		writeError(w, req.Refused.Status, req.Refused.Code, req.Refused.Reason)
		return nil, false
	}
	return req.Signature, true
}

// rendered: a kernel answer's brc104 signature part (made by the kernel's call `brc104.sign` while
// the thread's ending step was built) as the six x-bsv-auth-* headers (BRC-104 §6.9), all from the
// part; false: no part, or one of another shape.
func rendered(part map[string]any) (map[string]string, bool) {
	version, _ := part["version"].(string)
	id, _ := part["identityKey"].([]byte)
	nonce, _ := part["nonce"].(string)
	your, _ := part["yourNonce"].(string)
	rid, _ := part["requestId"].(string)
	sig, _ := part["signature"].([]byte)
	if part == nil || version == "" || len(id) != 33 || nonce == "" || your == "" || rid == "" || len(sig) == 0 {
		return nil, false
	}
	return map[string]string{
		"x-bsv-auth-version": version, "x-bsv-auth-identity-key": hex.EncodeToString(id), "x-bsv-auth-nonce": nonce,
		"x-bsv-auth-your-nonce": your, "x-bsv-auth-request-id": rid, "x-bsv-auth-signature": hex.EncodeToString(sig),
	}, true
}
