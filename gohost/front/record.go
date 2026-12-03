package front

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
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

// signedPrefix: the BRC-104 headers (the kernel's own prefix, kernel-zig/src/authfetch.zig:47).
// A request with any of them is a signed request (signed.go): it reaches the kernel only through the
// session gate (WP-H9).
const signedPrefix = "x-bsv-auth"

// signed: whether any request header is a BRC-104 auth header.
func signed(h http.Header) bool {
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), signedPrefix) {
			return true
		}
	}
	return false
}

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

// headersOf: every request header as net/http gives it (Host is r.Host, not a header), its name
// lower-cased; repeated field lines joined in arrival order with ", " (RFC 9110 §5.3), `cookie` with
// "; " (RFC 6265 §5.4). A name or value that is not UTF-8 text: refused (the record holds text).
func headersOf(h http.Header) (map[string]string, error) {
	out := make(map[string]string, len(h))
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
	return out, nil
}

// bodyOf: the whole body, at most max bytes.
func bodyOf(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, &hostError{http.StatusRequestEntityTooLarge, "ERR_TOO_LARGE", "the body is larger than this host takes"}
		}
		return nil, err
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
	// Signature: the record's `signature`, embedded as it is: the module's bytes for brc104; for
	// `signed`, dag-cbor {scheme: "signed", sender, recipient, nonce, signature} (kernel-zig/src/
	// log.zig:28-45); nil = an unsigned request (the record has no `signature` key). Never read by
	// the front: the kernel's check verifies it.
	Signature dagcbor.Raw
}

// Payload: the record's payload exactly as the kernel gets it — {method, path, query, headers, body},
// nil Headers and Body as an empty map and empty bytes (what an HTTP request with none gives). A
// `signed` sender signs dag-cbor {sender, recipient, nonce, payload: Payload()} (kernel-zig/src/
// door.zig signedPreimage).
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

// withPath: the record with another path (the answer read: the base + the row's answer path).
func withPath(rec map[string]any, path string) map[string]any {
	p := rec["payload"].(map[string]any)
	q := make(map[string]any, len(p))
	for k, v := range p {
		q[k] = v
	}
	q["path"] = path
	return map[string]any{"kind": "request", "payload": q}
}

// arrival: the CHECK arrival of a request (kernel-zig/src/scheduler.zig:624-633).
func arrival(rec map[string]any, base int, now time.Time) map[string]any {
	return map[string]any{"request": rec, "time": stamp(now), "base": int64(base)}
}

func stamp(t time.Time) []any { return []any{t.Unix(), int64(t.Nanosecond())} }
