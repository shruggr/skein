package p2p

import (
	"fmt"
	"net/http"
	"sort"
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
		hd := map[string]string{"connection": "close"} // the JS registrar closes the stream after its answer
		const allow = "OPTIONS, GET"
		if r.Header.Get("Access-Control-Request-Method") != "" {
			hd["access-control-allow-methods"] = allow
		}
		if v, ok := r.Header["Access-Control-Request-Headers"]; ok {
			hd["access-control-allow-headers"] = strings.Join(v, ", ")
		}
		if o := r.Header.Get("Origin"); o != "" {
			hd["access-control-allow-origin"] = o
			hd["vary"] = "Origin"
		}
		status, body := 405, ""
		switch r.Method {
		case http.MethodGet:
			status, body = 200, "{}"
			hd["content-type"] = "application/json"
			hd["content-length"] = "2"
		case http.MethodOptions:
			status = 204
			hd["allow"] = allow
		}
		// The registrar's bytes (http-utils responseToStream): `HTTP/1.1 <status> ` (a Response's empty statusText),
		// the headers as a Fetch Headers object lists them (lowercase, sorted), the body; then the stream closes.
		names := make([]string, 0, len(hd))
		for k := range hd {
			names = append(names, k)
		}
		sort.Strings(names)
		var b strings.Builder
		fmt.Fprintf(&b, "HTTP/1.1 %d \r\n", status)
		for _, k := range names {
			b.WriteString(k + ": " + hd[k] + "\r\n")
		}
		b.WriteString("\r\n" + body)
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		_, _ = rw.WriteString(b.String())
		_ = rw.Flush()
		_ = c.Close()
	})
}
