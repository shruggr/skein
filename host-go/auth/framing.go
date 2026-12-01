package auth

import (
	"encoding/binary"
	"sort"
	"strings"
	"unicode/utf16"

	"github.com/shruggr/skein/host-go/internal/js"
)

// SimplifiedFetchTransport's framing (brc104.ts:33-94): a request signs requestId ‖ method ‖ path ‖ query ‖
// the x-bsv-* (not x-bsv-auth-*), content-type (its media type) and authorization headers ‖ body; a reply
// signs requestId ‖ status ‖ the x-bsv-* (not x-bsv-auth-*) and authorization headers ‖ body. An absent or
// empty field is varint -1.

type w struct{ b []byte }

func (x *w) varint(v int64) {
	switch {
	case v < 0:
		x.b = append(x.b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	case v < 0xfd:
		x.b = append(x.b, byte(v))
	case v <= 0xffff:
		x.b = append(x.b, 0xfd, byte(v), byte(v>>8))
	case v <= 0xffffffff:
		x.b = append(x.b, 0xfe)
		x.b = binary.LittleEndian.AppendUint32(x.b, uint32(v))
	default:
		x.b = append(x.b, 0xff)
		x.b = binary.LittleEndian.AppendUint64(x.b, uint64(v))
	}
}

func (x *w) field(b []byte) {
	if len(b) == 0 {
		x.varint(-1)
		return
	}
	x.varint(int64(len(b)))
	x.b = append(x.b, b...)
}

func (x *w) pairs(hs [][2]string) {
	x.varint(int64(len(hs)))
	for _, kv := range hs {
		x.varint(int64(len(kv[0])))
		x.b = append(x.b, kv[0]...)
		x.varint(int64(len(kv[1])))
		x.b = append(x.b, kv[1]...)
	}
}

// keysInOrder: a Go map has no insertion order; the names in byte order stand in for it (it decides only
// between two names that differ in case alone).
func keysInOrder(h map[string]string) []string {
	ks := make([]string, 0, len(h))
	for k := range h {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// signedRequestHeaders: x-bsv-* (not x-bsv-auth-*), content-type (its media type), authorization;
// lower-cased, sorted (stable) by name.
func signedRequestHeaders(h map[string]string) [][2]string {
	var out [][2]string
	for _, k0 := range keysInOrder(h) {
		k, v := strings.ToLower(k0), h[k0]
		if k == "content-type" {
			v = js.Trim(strings.SplitN(v, ";", 2)[0])
		}
		if (strings.HasPrefix(k, "x-bsv-") || k == "content-type" || k == "authorization") && !strings.HasPrefix(k, "x-bsv-auth") {
			out = append(out, [2]string{k, v})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return utf16Less(out[i][0], out[j][0]) })
	return out
}

// RequestPayload is the payload a request signs (authfetch.zig requestPayload; brc104.ts:61-72).
func RequestPayload(rid []byte, method, path, query string, h map[string]string, body []byte) []byte {
	x := &w{}
	x.b = append(x.b, rid...)
	x.varint(int64(len(method)))
	x.b = append(x.b, method...)
	x.field([]byte(path))
	x.field([]byte(query))
	x.pairs(signedRequestHeaders(h))
	x.field(body)
	return x.b
}

// signedResponseHeaders: x-bsv-* but x-bsv-auth-*, and authorization; lower-cased (a later spelling of a
// name wins), sorted by name.
func signedResponseHeaders(h map[string]string) [][2]string {
	m := map[string]string{}
	for _, k0 := range keysInOrder(h) {
		k := strings.ToLower(k0)
		if (strings.HasPrefix(k, "x-bsv-") && !strings.HasPrefix(k, "x-bsv-auth")) || k == "authorization" {
			m[k] = h[k0]
		}
	}
	out := make([][2]string, 0, len(m))
	for k, v := range m {
		out = append(out, [2]string{k, v})
	}
	sort.Slice(out, func(i, j int) bool { return utf16Less(out[i][0], out[j][0]) })
	return out
}

// ResponsePayload is the payload a reply signs: request id, status, the signed headers sorted, the body
// (brc104.ts:85-94).
func ResponsePayload(rid []byte, status int, h map[string]string, body []byte) []byte {
	x := &w{}
	x.b = append(x.b, rid...)
	x.varint(int64(status))
	x.pairs(signedResponseHeaders(h))
	x.field(body)
	return x.b
}

// utf16Less: JavaScript's `<` on strings (UTF-16 code units).
func utf16Less(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}
