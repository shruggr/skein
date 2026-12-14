package front

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// wantCORS: the four headers, as H2 sends them.
func wantCORS(t testing.TB, h http.Header) {
	t.Helper()
	for _, c := range cors {
		if h.Get(c[0]) != "*" {
			t.Fatalf("%s: %q (headers %v)", c[0], h.Get(c[0]), h)
		}
	}
}

// H2: a browser's preflight is answered 204 by the front with the CORS headers and goes no further:
// this Front has no Stopped, so anything past the preflight would panic (500). An OPTIONS that is not
// a preflight goes on as before (here: to the instance lookup, 500).
func TestCORSPreflight(t *testing.T) {
	f := newTestFront()
	for _, c := range []struct{ target, host string }{{"/@ov/x", "example.com"}, {"/.well-known/auth", "id.localhost"}} {
		r := httptest.NewRequest("OPTIONS", c.target, nil)
		r.Host = c.host
		r.Header.Set("Origin", "https://accounts.localhost")
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "content-type,x-bsv-auth-nonce,x-bsv-auth-signature")
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		if w.Code != 204 || w.Body.Len() != 0 {
			t.Fatalf("%s: %d %q", c.target, w.Code, w.Body)
		}
		wantCORS(t, w.Header())
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, httptest.NewRequest("OPTIONS", "/@ov/x", nil))
	if w.Code != 500 {
		t.Fatalf("a plain OPTIONS: %d (want it to reach the store)", w.Code)
	}
	wantCORS(t, w.Header())
}

// H2: every answer the front writes carries the CORS headers: a host 404, a recovered panic's 500
// (a request with auth headers among them: the front refuses none).
func TestCORSEveryAnswer(t *testing.T) {
	f := newTestFront()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/x", nil)
	r.Host = "127.0.0.1"
	f.ServeHTTP(w, r)
	if w.Code != 404 {
		t.Fatalf("%d", w.Code)
	}
	wantCORS(t, w.Header())
	w = httptest.NewRecorder()
	r = httptest.NewRequest("GET", "/@ov/x", nil)
	r.Header.Set("X-Bsv-Auth-Nonce", "n")
	f.ServeHTTP(w, r)
	if w.Code != 500 {
		t.Fatalf("%d", w.Code)
	}
	wantCORS(t, w.Header())
	w = httptest.NewRecorder()
	f.ServeHTTP(w, httptest.NewRequest("GET", "/@ov/x", nil))
	if w.Code != 500 {
		t.Fatalf("%d", w.Code)
	}
	wantCORS(t, w.Header())
}
