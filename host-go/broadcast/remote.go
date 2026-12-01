package broadcast

// The REMOTE filling: one Arcade (bsv-blockchain/arcade) per host (arc.ts Broadcaster, :282-575). Out:
// the durable queue (queue.go). In: one SSE session per host — Arcade's `/events?callbackToken=<the host
// token>`, resumed with Last-Event-ID (the last event id taken, host.db `stream_cursor`, written once the
// event is routed), reconnecting with backoff — and Arcade's webhooks (Callback), both into deliver
// (deliver.go).

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/sse"
)

type waiter struct{ ch chan outcome }

type outcome struct {
	taken  bool
	reason string
}

type remote struct {
	c      Config
	db     Store
	h      Hooks
	client *http.Client

	mu       sync.Mutex
	holds    map[string]map[*waiter]struct{} // held answers (rule 10): txid → its waiters
	inflight map[string]*routing             // statuses being routed now (txid + key)
	stream   *sse.Stream
	timer    *time.Timer
	pumping  bool
	pumpDone chan struct{}
	again    bool
	stopped  bool

	stats struct{ routed, duplicates, admitted, proofs, statuses, posted int }
}

type routing struct {
	done chan struct{}
}

func openRemote(c Config, s Store, h Hooks) (*remote, error) {
	if c.URL == "" {
		return nil, errors.New("the broadcaster needs Arcade's URL")
	}
	r := &remote{c: c, db: s, h: h, client: c.Client, holds: map[string]map[*waiter]struct{}{}, inflight: map[string]*routing{}}
	if r.client == nil {
		r.client = &http.Client{}
	}
	return r, nil
}

func (r *remote) say(source, line string) {
	if r.h.Log != nil {
		r.h.Log(source, line)
	}
}

func (r *remote) now() int64 {
	if r.c.Now != nil {
		return r.c.Now()
	}
	return time.Now().UnixMilli()
}

// eventsURL: Arcade's SSE service for the host's token (the stream_cursor key).
func (r *remote) eventsURL() string {
	if r.c.Events != "" {
		return r.c.Events
	}
	return r.c.URL + "/events"
}

func (r *remote) holders(txid string) []string {
	if r.h.Holders == nil {
		return nil
	}
	return r.h.Holders(strings.ToLower(txid))
}

// Start opens the subscription (resuming after the last event id taken) and takes up the queue where it
// was.
func (r *remote) Start() error {
	r.mu.Lock()
	r.stopped = false
	r.mu.Unlock()
	r.kick()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stream != nil {
		return nil
	}
	key := r.eventsURL()
	u, err := withParam(key, "callbackToken", r.c.Token)
	if err != nil {
		return err
	}
	last, has, err := r.db.Cursor(key)
	if err != nil {
		return err
	}
	o := sse.Options{Backoff: r.c.Backoff, Client: r.c.Client, Log: func(l string) { r.say("router", "arcade events "+key+": "+l) }}
	if has {
		o.LastID = &last
	}
	r.stream = sse.Open(u, func(ev sse.Event) error {
		if !ev.HasEvent || ev.Event == "status" || ev.Event == "message" {
			v, err := parseJSON([]byte(ev.Data))
			if err != nil {
				r.say("router", "arcade: an event that is not JSON: ignored: "+jsSlice(ev.Data, 200))
			} else if _, err := r.deliver(v, "stream", nil); err != nil {
				return err
			}
		}
		if ev.HasID {
			return r.db.SetCursor(key, ev.ID)
		}
		return nil
	}, o)
	r.stream.Start()
	return nil
}

// Stop: no more posts; the one under way (and the routing of its answer) finished; the subscription
// closed.
func (r *remote) Stop() error {
	r.mu.Lock()
	r.stopped = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	var wait chan struct{}
	if r.pumping {
		wait = r.pumpDone
	}
	r.mu.Unlock()
	if wait != nil {
		<-wait
	}
	r.mu.Lock()
	s := r.stream
	r.stream = nil
	r.mu.Unlock()
	if s != nil {
		return s.Stop()
	}
	return nil
}

// Busy: whether a post (and the routing of its answer) is under way.
func (r *remote) Busy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pumping
}

// Idle: until the posts under way, and the routing of their answers, are done.
func (r *remote) Idle(ctx context.Context) error {
	for {
		r.mu.Lock()
		if !r.pumping {
			r.mu.Unlock()
			return nil
		}
		ch := r.pumpDone
		r.mu.Unlock()
		if ctx == nil {
			<-ch
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Taken: until this host's broadcast of txid is taken by Arcade (its 2xx to the post, or any status of it
// but a rejection) or refused as invalid (a REJECTED). A status already seen (host.db status_seen)
// answers at once: any taken one, else a REJECTED. The hold is registered before the read is let go of
// (no status between the read and the hold is missed). ctx done: ok false and the hold dropped. Nothing
// else ends it.
func (r *remote) Taken(ctx context.Context, txid string) (bool, string, bool) {
	t := strings.ToLower(txid)
	r.mu.Lock()
	seen, _ := r.db.StatusesOf(t)
	if len(seen) > 0 {
		r.mu.Unlock()
		for _, k := range seen {
			if first, _, _ := strings.Cut(k, " "); first != "REJECTED" {
				return true, "", true
			}
		}
		return false, "REJECTED", true
	}
	var done <-chan struct{}
	if ctx != nil {
		if ctx.Err() != nil {
			r.mu.Unlock()
			return false, "", false
		}
		done = ctx.Done()
	}
	w := &waiter{ch: make(chan outcome, 1)}
	s := r.holds[t]
	if s == nil {
		s = map[*waiter]struct{}{}
		r.holds[t] = s
	}
	s[w] = struct{}{}
	r.mu.Unlock()
	select {
	case o := <-w.ch:
		return o.taken, o.reason, true
	case <-done:
		r.mu.Lock()
		if s := r.holds[t]; s != nil {
			delete(s, w)
			if len(s) == 0 {
				delete(r.holds, t)
			}
		}
		r.mu.Unlock()
		return false, "", false
	}
}

// held: the answers held on txid (tests, the log).
func (r *remote) held(txid string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.holds[strings.ToLower(txid)])
}

// Callback: POST /arc/callback, Arcade's webhook with the host token as bearer; answered once the status
// is routed (Arcade retries otherwise).
func (r *remote) Callback(headers map[string]string, body []byte) door.HTTPAnswer {
	if headers["authorization"] != "Bearer "+r.c.Token {
		return door.JSON(401, door.Obj{{K: "status", V: "error"}, {K: "code", V: "ERR_UNAUTHORIZED"}})
	}
	v, err := parseJSON(body)
	if err != nil {
		return door.JSON(400, door.Obj{{K: "status", V: "error"}, {K: "code", V: "ERR_BAD_BODY"}, {K: "description", V: "not JSON"}})
	}
	if _, why := StatusOf(v); why != "" {
		return door.JSON(400, door.Obj{{K: "status", V: "error"}, {K: "code", V: "ERR_BAD_CALLBACK"}, {K: "description", V: why}})
	}
	if _, err := r.deliver(v, "webhook", nil); err != nil {
		r.say("router", "arcade webhook: "+err.Error())
		return door.JSON(500, door.Obj{{K: "status", V: "error"}, {K: "code", V: "ERR_INTERNAL"}, {K: "description", V: err.Error()}})
	}
	return door.JSON(200, door.Obj{{K: "status", V: "success"}})
}

// withParam is `new URL(base)` with searchParams.set(name, value), as WHATWG's URL serialises it: the
// query re-serialised application/x-www-form-urlencoded, the parameter's first occurrence set, the others
// removed, appended when absent.
func withParam(base, name, value string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("Invalid URL: " + base)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	if p := u.Port(); (p == "80" && u.Scheme == "http") || (p == "443" && u.Scheme == "https") {
		u.Host = strings.TrimSuffix(u.Host, ":"+p)
	}
	type kv struct{ k, v string }
	var pairs []kv
	if u.RawQuery != "" {
		for _, part := range strings.Split(u.RawQuery, "&") {
			if part == "" {
				continue
			}
			k, v, _ := strings.Cut(part, "=")
			pairs = append(pairs, kv{formDecode(k), formDecode(v)})
		}
	}
	out := pairs[:0:0]
	set := false
	for _, p := range pairs {
		if p.k == name {
			if set {
				continue
			}
			p.v, set = value, true
		}
		out = append(out, p)
	}
	if !set {
		out = append(out, kv{name, value})
	}
	q := make([]string, len(out))
	for i, p := range out {
		q[i] = formEncode(p.k) + "=" + formEncode(p.v)
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	s := u.Scheme + "://"
	if u.User != nil {
		s += u.User.String() + "@"
	}
	s += u.Host + path + "?" + strings.Join(q, "&")
	if u.Fragment != "" || u.RawFragment != "" {
		s += "#" + u.EscapedFragment()
	}
	return s, nil
}

func formDecode(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	if d, err := url.PathUnescape(s); err == nil {
		return d
	}
	return s
}

// formEncode: the application/x-www-form-urlencoded byte serializer (WHATWG URL).
func formEncode(s string) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ':
			b.WriteByte('+')
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
	return b.String()
}
