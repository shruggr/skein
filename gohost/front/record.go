package front

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// hostError: a request the host answers itself, before any kernel call (or after one failed).
type hostError struct {
	status int
	code   string
	desc   string
}

func (e *hostError) Error() string { return e.desc }

// signedPrefix: the BRC-104 headers (the kernel's own prefix, kernel-zig/src/authfetch.zig). A
// request's are handed to the kernel with the rest (its brc104 door reads them); an app's answer
// header of this prefix is not passed (reply.go: only the kernel's signature part renders them).
const signedPrefix = "x-bsv-auth"

// pathOf: the request's path exactly as the client sent it (and signed it): the raw request target
// (r.RequestURI) up to its first "?", not decoded and not re-encoded. r.URL.EscapedPath is not that:
// it re-encodes a path holding a byte Go would escape (`/a|b` → `/a%7Cb`).
//   - origin form `/p?q`: `/p`;
//   - absolute form `scheme://authority/p?q`: `/p`, without the scheme and the authority ("" when
//     the authority is followed by no path); `scheme:/p` (no authority): `/p`, as net/http reads it;
//   - anything else — `*`, the authority form of CONNECT (net/http's own rule: a CONNECT target not
//     starting with "/"), an opaque `scheme:x` — has no path: "", which names no instance.
//
// net/http has already refused a target it cannot read as one of these (400).
func pathOf(r *http.Request) string {
	t := r.RequestURI
	if i := strings.IndexByte(t, '?'); i >= 0 {
		t = t[:i]
	}
	if strings.HasPrefix(t, "/") {
		return t
	}
	if r.Method == http.MethodConnect {
		return ""
	}
	i := strings.IndexByte(t, ':') // net/http took the target as `scheme:…`: no ':' in a scheme
	if i < 0 {
		return ""
	}
	t = t[i+1:]
	if strings.HasPrefix(t, "//") {
		if j := strings.IndexByte(t[2:], '/'); j >= 0 {
			return t[2+j:]
		}
		return ""
	}
	if strings.HasPrefix(t, "/") {
		return t
	}
	return ""
}

// handleOf: the instance a path names, `/@<handle>/…`, from the path AS SENT (pathOf): the segment
// after "/@" up to the next "/" of that path, unescaped (`+` stays `+`). base: the bytes of that
// path before the route (kernel-zig/src/scheduler.zig:932-951 routeOf, baseOf). ok false: the path
// names no instance (no "/@", an empty segment, a bad escape).
func handleOf(p string) (handle string, base int, ok bool) {
	if !strings.HasPrefix(p, "/@") {
		return "", 0, false
	}
	seg := p[2:]
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	if seg == "" {
		return "", 0, false
	}
	h, err := url.PathUnescape(seg)
	if err != nil || h == "" {
		return "", 0, false
	}
	return h, 2 + len(seg), true
}

// queryOf: the record's query: "" when the request has none (a bare "?" included), else "?" + the
// raw query, not decoded. Not UTF-8 text: the record cannot hold it.
func queryOf(u *url.URL) (string, error) {
	if u.RawQuery == "" {
		return "", nil
	}
	if !utf8.ValidString(u.RawQuery) {
		return "", errQueryText
	}
	return "?" + u.RawQuery, nil
}

// headersOf: every request header as net/http gives it, its name lower-cased, `host` with them (net/http
// keeps it in r.Host, not in the header map; none when the request named none), as sent, its port
// included; repeated field lines joined in arrival order with ", " (RFC 9110 §5.3), `cookie` with
// "; " (RFC 6265 §5.4). A name or value that is not UTF-8 text: refused (the record holds text).
func headersOf(h http.Header, host string) (map[string]string, error) {
	out := make(map[string]string, len(h)+1)
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		name := strings.ToLower(k)
		sep := ", "
		if name == "cookie" {
			sep = "; "
		}
		v := strings.Join(h[k], sep)
		if !utf8.ValidString(name) || !utf8.ValidString(v) {
			return nil, errHeaderText
		}
		if prev, ok := out[name]; ok { // two keys that lower-case alike (not from net/http's own parsing)
			v = prev + sep + v
		}
		out[name] = v
	}
	if host != "" {
		if !utf8.ValidString(host) {
			return nil, errHeaderText
		}
		out["host"] = host
	}
	return out, nil
}

// bodyOf: the whole body, at most max bytes; else a *hostError: too large, not here in time (the read
// deadline of the server the front is on: host.Server's ReadTimeout), or not readable (cut short, or
// framed wrong).
func bodyOf(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, &hostError{http.StatusRequestEntityTooLarge, "ERR_TOO_LARGE", "the body is larger than this host takes"}
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, &hostError{http.StatusRequestTimeout, "ERR_BODY_TIMEOUT", "the body did not arrive in time; nothing was recorded"}
		}
		return nil, &hostError{http.StatusBadRequest, "ERR_BAD_REQUEST", "the body could not be read whole; nothing was recorded"}
	}
	return b, nil
}

// The texts of a record that is not UTF-8 text (the record holds text; dagcbor refuses anything
// else): one set for both carriers, so ServeHTTP and ServeRecord answer alike.
var (
	errPathText   = &hostError{http.StatusBadRequest, "ERR_BAD_REQUEST", "the path is not UTF-8 text"}
	errQueryText  = &hostError{http.StatusBadRequest, "ERR_BAD_REQUEST", "the query is not UTF-8 text"}
	errHeaderText = &hostError{http.StatusBadRequest, "ERR_BAD_REQUEST", "a header is not UTF-8 text"}
)

// Record: one request record (kernel-zig/src/log.zig:219-237 isRequest; SPEC 2) —
// {kind: "request", payload: {method, path, query, headers: {name: text}, body: bytes}, signature?}.
// ServeHTTP builds one per HTTP request; a caller other than HTTP (a host service) builds one and
// hands it to ServeRecord (H2).
type Record struct {
	Method string
	// Path: as the client sent (and signed) it (pathOf); InstanceOf's base is counted on it.
	Path string
	// Query: "" or "?" + the raw query, not decoded.
	Query string
	// Headers: names lower-case; nil = none.
	Headers map[string]string
	// Body: nil = empty.
	Body []byte
	// Signature: the record's signature part, embedded as it is — the default door's, dag-cbor
	// {sender, protocol, keyID, counterparty, signature} (package signed; kernel-zig/src/door.zig
	// signedPart); nil = none (the record has no `signature` key). Never read by the front: the
	// row's door verifies it.
	Signature dagcbor.Raw
}

// Payload: the record's payload exactly as the kernel gets it — {method, path, query, headers, body},
// nil Headers and Body as an empty map and empty bytes (what an HTTP request with none gives). A
// sender for the default door signs the dag-cbor of Payload() (package signed; kernel-zig/src/
// door.zig signedData).
func (r Record) Payload() map[string]any {
	hs := r.Headers
	if hs == nil {
		hs = map[string]string{}
	}
	body := r.Body
	if body == nil {
		body = []byte{}
	}
	return map[string]any{"method": r.Method, "path": r.Path, "query": r.Query, "headers": hs, "body": body}
}

// value: the record as the kernel reads it, so both carriers make the same record bytes.
func (r Record) value() map[string]any {
	m := map[string]any{"kind": "request", "payload": r.Payload()}
	if r.Signature != nil {
		m["signature"] = r.Signature
	}
	return m
}

// text: a record that is not UTF-8 text, refused as ServeHTTP refuses it (the path, the query, a
// header name or value); nil: text throughout.
func (r Record) text() *hostError {
	if !utf8.ValidString(r.Path) {
		return errPathText
	}
	if !utf8.ValidString(r.Query) {
		return errQueryText
	}
	for k, v := range r.Headers {
		if !utf8.ValidString(k) || !utf8.ValidString(v) {
			return errHeaderText
		}
	}
	return nil
}

// arrival: a request as skein_enter takes it, {request: {record, base}} (kernel-zig/src/scheduler.zig
// enterRequest).
func arrival(rec map[string]any, base int) map[string]any {
	return map[string]any{"request": map[string]any{"record": rec, "base": int64(base)}}
}
