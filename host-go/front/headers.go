package front

import (
	"net/http"
	"strings"
)

// discardDuplicates: the request headers Node's IncomingMessage keeps the first of (a later one is dropped;
// _http_incoming.js matchKnownFields) — checked by fixtures/url-vectors.ts's wire corpus.
var discardDuplicates = map[string]bool{
	"content-type": true, "content-length": true, "user-agent": true, "referer": true, "host": true,
	"authorization": true, "proxy-authorization": true, "if-modified-since": true, "if-unmodified-since": true,
	"from": true, "location": true, "max-forwards": true, "retry-after": true, "etag": true,
	"last-modified": true, "server": true, "age": true, "expires": true,
}

// Latin1 is a header value or a request target as Node's HTTP parser hands it to JavaScript: each byte
// one code unit (latin1), so a byte 0x80-0xFF is that code point.
func Latin1(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}

// HeaderMap is headerMap(req.headers) (door.ts:52-58) over the headers as Node's IncomingMessage gives
// them: names lower-cased; of the single-value headers Node discards the duplicates of, the first;
// `cookie` joined "; "; every other one joined ", "; each value latin1 as Node decodes it. Go's server
// keeps Host and Transfer-Encoding out of http.Header: the handler adds them (Handler).
func HeaderMap(h http.Header) map[string]string {
	out := map[string]string{}
	for k, vs := range h {
		if len(vs) == 0 {
			continue
		}
		name := strings.ToLower(k)
		var v string
		switch {
		case discardDuplicates[name]:
			v = vs[0]
		case name == "cookie":
			v = strings.Join(vs, "; ")
		default:
			v = strings.Join(vs, ", ")
		}
		if prev, ok := out[name]; ok { // two spellings of one name (Go keeps a non-canonical key apart)
			if discardDuplicates[name] {
				continue
			}
			sep := ", "
			if name == "cookie" {
				sep = "; "
			}
			v = prev + sep + v
		}
		out[name] = Latin1(v)
	}
	return out
}

// requestHeaders: the request's headers as the Node handler hands them on (headerMap(req.headers)):
// HeaderMap, with Host and Transfer-Encoding put back (Go's server keeps them out of http.Header).
func requestHeaders(r *http.Request) map[string]string {
	h := HeaderMap(r.Header)
	if r.Host != "" || r.ProtoAtLeast(1, 1) {
		h["host"] = Latin1(r.Host)
	}
	if len(r.TransferEncoding) > 0 {
		h["transfer-encoding"] = strings.Join(r.TransferEncoding, ", ")
	}
	return h
}
