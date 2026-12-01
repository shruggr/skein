package front

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/host-go/events"
)

var cors = map[string]string{
	"access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*", "access-control-expose-headers": "*",
}

// Handler is router.ts handler (:1914-1953): the ONE handler for every interface — the HTTP listener's (on
// nil) and each libp2p node's direct connection (on: the instances that node carries). CORS on every answer;
// OPTIONS 200; GET with Accept: text/event-stream at an instance's /events path → the stream; everything
// else → Dispatch, the client's connection going cancelling ctx.
func (f *Front) Handler(on Interface) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "OPTIONS" {
			write(w, 200, nil, nil)
			return
		}
		headers := requestHeaders(r)
		host, ok := headers["host"]
		if !ok {
			host = "127.0.0.1:" + localPort(r)
		}
		raw := Latin1(r.RequestURI)
		if r.Method == "GET" && strings.Contains(headers["accept"], "text/event-stream") {
			// Node: a URL that does not parse here throws out of the request listener (the process ends); the
			// Go host answers it as any other request does below.
			if u, err := ParseURL(host, raw); err == nil {
				if n, err := f.targetOn(u, on); err == nil {
					var t *target
					if n != nil && !n.notHere {
						t = &target{n.handle, n.route, n.base}
					} else if n == nil {
						if only := f.onlyOn(on); only != "" {
							t = &target{only, u.Pathname, 0}
						}
					}
					if t != nil {
						if _, _, _, ok := events.Path(t.route); ok {
							f.eventStream(w, r, t.handle, t.route, u, headers)
							return
						}
					}
				}
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return // the client went
		}
		u, err := ParseURL(host, raw)
		var resp Response
		if err != nil {
			// A request the host cannot parse is the CLIENT's error: 400 ERR_BAD_REQUEST before any routing, as the Node
			// host's listener answers it (the planner's ruling on build-G3 F3). Go's server already refuses a malformed
			// percent-escape and a Host with a space before this handler; what reaches here is a Host it accepts that
			// makes no URL (`a%zz`, `x:99999`) or a target that makes none with it.
			resp = unparseable(host)
		} else {
			resp = f.Dispatch(r.Context(), Request{Method: r.Method, URL: u, Headers: headers, Body: body}, on)
		}
		if resp.Stream == nil {
			write(w, resp.Status, resp.Headers, resp.Body)
			return
		}
		// A response held open (an AppRead's event stream): written as it comes, until either side ends it.
		if r.Context().Err() != nil {
			return
		}
		f.hold(w, r, resp.Status, resp.Headers, resp.Stream)
	})
}

func localPort(r *http.Request) string {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if _, p, err := net.SplitHostPort(a.String()); err == nil {
			return p
		}
	}
	return "0"
}

// setHeaders: the answer's headers as Node writes them — CORS, then the answer's own (names as given:
// lower-case); Go's automatic Content-Type sniffing kept off.
func setHeaders(w http.ResponseWriter, h map[string]string) {
	out := w.Header()
	for k, v := range cors {
		out[k] = []string{v}
	}
	for k, v := range h {
		out[k] = []string{v}
	}
	if _, ok := out["Content-Type"]; !ok {
		out["Content-Type"] = nil
	}
}

// write: one answer, whole (Node's writeHead + end: content-length set). A status Node's writeHead refuses
// (below 100, above 999) is the handler's 500 with Node's text.
func write(w http.ResponseWriter, status int, h map[string]string, body []byte) {
	if status < 100 || status > 999 {
		r := internal(errors.New("Invalid status code: " + strconv.Itoa(status)))
		status, h, body = r.Status, r.Headers, r.Body
	}
	setHeaders(w, h)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

// queue: what a held response writes, in order, never blocking the sender (Node's res.write buffers).
type queue struct {
	mu     sync.Mutex
	chunks []string
	ended  bool
	wake   chan struct{}
}

func newQueue() *queue { return &queue{wake: make(chan struct{}, 1)} }

func (q *queue) push(s string) {
	q.mu.Lock()
	if !q.ended {
		q.chunks = append(q.chunks, s)
	}
	q.mu.Unlock()
	q.poke()
}

func (q *queue) end() {
	q.mu.Lock()
	q.ended = true
	q.mu.Unlock()
	q.poke()
}

func (q *queue) poke() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// drain writes what is queued until the queue ends (true) or the client goes (false).
func (q *queue) drain(ctx context.Context, w http.ResponseWriter) bool {
	fl, _ := w.(http.Flusher)
	for {
		q.mu.Lock()
		chunks, ended := q.chunks, q.ended
		q.chunks = nil
		q.mu.Unlock()
		for _, c := range chunks {
			if _, err := io.WriteString(w, c); err != nil {
				return false
			}
		}
		if len(chunks) > 0 && fl != nil {
			fl.Flush()
		}
		if ended {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-q.wake:
		}
	}
}

func flush(w http.ResponseWriter) {
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

// hold: an AppRead's response held open (router.ts:1939-1948).
func (f *Front) hold(w http.ResponseWriter, r *http.Request, status int, h map[string]string, stream func(send func(string), end func()) func()) {
	setHeaders(w, h)
	w.WriteHeader(status)
	flush(w)
	q := newQueue()
	forget := stream(q.push, q.end)
	if !q.drain(r.Context(), w) && forget != nil {
		forget()
	}
}

// eventStream is router.ts eventStream (:1536-1557): the read as Server-Sent Events, then each matching event
// as it is handed over, held open until the client goes or the instance stops.
func (f *Front) eventStream(w http.ResponseWriter, r *http.Request, handle, route string, u *URL, headers map[string]string) {
	q, prob, ok := events.Query(route, u.Query, headers["last-event-id"])
	switch {
	case !ok:
		p := problem(404, "ERR_NOT_FOUND", "no route "+route)
		write(w, p.Status, p.Headers, p.Body)
		return
	case prob != "":
		p := problem(400, "ERR_BAD_REQUEST", prob)
		write(w, p.Status, p.Headers, p.Body)
		return
	case f.stopped():
		p := problem(503, "ERR_UNAVAILABLE", "the host is shutting down")
		write(w, p.Status, p.Headers, p.Body)
		return
	}
	if _, err := f.h.Hydrate(handle); err != nil {
		p := problem(503, "ERR_UNAVAILABLE", err.Error())
		write(w, p.Status, p.Headers, p.Body)
		return
	}
	setHeaders(w, map[string]string{"content-type": "text/event-stream", "cache-control": "no-cache"})
	w.WriteHeader(200)
	flush(w)
	if f.o.Events == nil {
		return
	}
	qu := newQueue()
	forget, err := f.o.Events.Subscribe(handle, q, func(d events.Delivered) { qu.push(events.SSE(d)) }, qu.end)
	if err != nil {
		return // Node: logged, the response ended
	}
	if !qu.drain(r.Context(), w) {
		forget()
	}
}

// unparseable: the 400 of a request whose URL does not parse — its Host makes none, else its target (router.ts
// unparseable's descriptions).
func unparseable(host string) Response {
	if _, err := ParseURL(host, "/"); err != nil {
		return problem(400, "ERR_BAD_REQUEST", "the request's Host makes no URL")
	}
	return problem(400, "ERR_BAD_REQUEST", "the request's target makes no URL")
}

// Servers are the HTTP listeners (router.ts listen).
type Servers struct {
	Port    int
	servers []*http.Server
}

// Listen is router.ts listen (:1959-1984): port (0: any) at each of hosts (nil: the IPv4 and IPv6 loopbacks);
// the first must listen, a later one that cannot is logged ("not listening on <host>: <why>") and skipped,
// and listens on the first's port. A client's idle connection is the client's to close: 65 s keep-alive,
// 66 s to read the headers (Node's settings, router.ts:1966-1967).
func (f *Front) Listen(port int, hosts []string, log func(line string)) (*Servers, error) {
	if hosts == nil {
		hosts = []string{"127.0.0.1", "::1"}
	}
	s := &Servers{}
	for i, host := range hosts {
		p := s.Port
		if i == 0 {
			p = port
		}
		ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(p)))
		if err != nil {
			if i == 0 {
				return nil, err
			}
			if log != nil {
				log("not listening on " + host + ": " + err.Error())
			}
			continue
		}
		if i == 0 {
			s.Port = ln.Addr().(*net.TCPAddr).Port
		}
		srv := &http.Server{Handler: f.Handler(nil), IdleTimeout: 65 * time.Second, ReadHeaderTimeout: 66 * time.Second}
		s.servers = append(s.servers, srv)
		go srv.Serve(ln)
	}
	return s, nil
}

// Close stops listening and waits for the requests in flight to be answered (the host's stopping answers a
// waiting one 503) or ctx to end.
func (s *Servers) Close(ctx context.Context) error {
	var first error
	for _, srv := range s.servers {
		if err := srv.Shutdown(ctx); err != nil && first == nil {
			first = err
		}
	}
	return first
}
