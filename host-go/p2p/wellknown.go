package p2p

import (
	"net/http"
	"strings"
	"sync/atomic"
)

// WellKnownProtocols is @libp2p/http's own path (routes/well-known.js): a node answers it itself.
const WellKnownProtocols = "/.well-known/libp2p/protocols"

type streamState struct{ requests atomic.Int64 }

// wellKnown is [P] (plan LP / misfit 2): the Node host's node answers `/.well-known/libp2p/protocols` itself —
// @libp2p/http's registrar, on the FIRST request of a stream only (registrar.js onStream/canHandle), then closes
// the stream; the router never sees it. The same here, with the JS library's answer: GET → 200 `{}`
// (application/json, content-length 2: the protocol map of a node serving no registered HTTP protocol); OPTIONS →
// 204; anything else 405; with its CORS headers (registrar.js addHeaders). Every other request: `next`.
func wellKnown(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, _ := r.Context().Value(stateKey{}).(*streamState)
		first := st == nil || st.requests.Add(1) == 1
		if !first || r.URL.Path != WellKnownProtocols {
			next.ServeHTTP(w, r)
			return
		}
		hd := w.Header()
		const allow = "OPTIONS, GET"
		if r.Header.Get("Access-Control-Request-Method") != "" {
			hd.Set("access-control-allow-methods", allow)
		}
		if v, ok := r.Header["Access-Control-Request-Headers"]; ok {
			hd.Set("access-control-allow-headers", strings.Join(v, ", "))
		}
		if o := r.Header.Get("Origin"); o != "" {
			hd.Set("access-control-allow-origin", o)
			hd.Set("vary", "Origin")
		}
		hd.Set("Connection", "close") // the JS registrar closes the stream after its answer
		switch r.Method {
		case http.MethodGet:
			hd.Set("content-type", "application/json")
			hd.Set("content-length", "2")
			w.WriteHeader(200)
			_, _ = w.Write([]byte("{}"))
		case http.MethodOptions:
			hd.Set("allow", allow)
			w.WriteHeader(204)
		default:
			w.WriteHeader(405)
		}
	})
}
