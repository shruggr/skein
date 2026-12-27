package front

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// H1: Record.value is the record the HTTP path builds for the same parts (dag-cbor bytes equal).
func TestRecordValue(t *testing.T) {
	want := func(hs map[string]any, body []byte, sig dagcbor.Raw) []byte {
		m := map[string]any{"kind": "request", "payload": map[string]any{
			"method": "POST", "path": "/@a/x", "query": "?q", "headers": hs, "body": body}}
		if sig != nil {
			m["signature"] = sig
		}
		return dagcbor.MustEncode(m)
	}
	// none: an empty map and empty bytes, as an HTTP request with no headers and no body gives them
	got := dagcbor.MustEncode(Record{Method: "POST", Path: "/@a/x", Query: "?q"}.value())
	if !bytes.Equal(got, want(map[string]any{}, []byte{}, nil)) {
		t.Fatalf("empty: %x", got)
	}
	// the headers HTTP gathers (headersOf), and a signature embedded as it is
	h := http.Header{}
	h.Add("X-A", "1")
	h.Add("X-A", "2")
	h.Add("Content-Type", "text/plain")
	hs, err := headersOf(h, "")
	if err != nil {
		t.Fatal(err)
	}
	sig := dagcbor.Raw(dagcbor.MustEncode(map[string]any{"sender": []byte{2}, "x": []byte{1}}))
	got = dagcbor.MustEncode(Record{Method: "POST", Path: "/@a/x", Query: "?q", Headers: hs, Body: []byte("hi"), Signature: sig}.value())
	if !bytes.Equal(got, want(map[string]any{"x-a": "1, 2", "content-type": "text/plain"}, []byte("hi"), sig)) {
		t.Fatalf("full: %x", got)
	}
	m, _ := dagcbor.Map(got)
	if _, ok := m["signature"]; !ok {
		t.Fatal("no signature")
	}
	if m, _ := dagcbor.Map(dagcbor.MustEncode(Record{Method: "GET", Path: "/"}.value())); m["signature"] != nil {
		t.Fatal("an unsigned record holds a signature key")
	}
	// text: the same refusals as HTTP's
	for _, r := range []Record{{Path: "/\xff"}, {Path: "/", Query: "?\xff"}, {Path: "/", Headers: map[string]string{"x": "\xff"}}, {Path: "/", Headers: map[string]string{"\xff": "x"}}} {
		if he := r.text(); he == nil || he.status != 400 || he.code != "ERR_BAD_REQUEST" {
			t.Errorf("%+v: %v", r, he)
		}
	}
	if he := (Record{Path: "/é", Query: "?é", Headers: map[string]string{"a": "é"}}).text(); he != nil {
		t.Fatal(he)
	}
}

// H1: ServeRecord recovers a panic as ServeHTTP does (this Front has no Stopped: the lookup panics).
func TestServeRecordPanic(t *testing.T) {
	f := newTestFront()
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		f.ServeRecord(context.Background(), w, "ov", 3, Record{Method: "GET", Path: "/@ov/x"})
		if w.Code != 500 || !strings.Contains(w.Body.String(), "ERR_HOST") {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
}
