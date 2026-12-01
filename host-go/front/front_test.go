package front

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/auth"
	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/events"
	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
)

// The routing and dispatch of router.ts against Go (fixtures/front-vectors.ts → testdata/front/routing.json):
// the same host.db rows, configs and stand-ins for the instances (a read answer naming the handle, the
// request record and the base), every answer byte-equal.

// stream is fixtures/pin-random.ts's stream.
type stream struct {
	seed    []byte
	counter uint64
	pool    []byte
}

func newStream(seed string) io.Reader { return &stream{seed: []byte(seed)} }

func (s *stream) Read(p []byte) (int, error) {
	for len(s.pool) < len(p) {
		var c [8]byte
		binary.BigEndian.PutUint64(c[:], s.counter)
		s.counter++
		h := sha256.Sum256(append(append([]byte{}, s.seed...), c[:]...))
		s.pool = append(s.pool, h[:]...)
	}
	n := copy(p, s.pool)
	s.pool = s.pool[n:]
	return n, nil
}

// fakeHost: the Node Router's own answers for its rows and config (instances.ts, router.ts origin/originOf/
// domain/ownLabelInstance, the 1Color token rule as Open Exchange's TopicResolver), and the fixture's
// stand-ins for the instances.
type fakeHost struct {
	rows                         []hostdb.Row
	origin, instanceOrigin, root string
	roots                        map[string][]string
	sync                         map[string][]string
	signer                       *keys.Signer
	stopping                     chan struct{}
	carried                      []machine.Arrival
	hydrateErr                   error
	carryFn                      func(handle string, a machine.Arrival) (door.Outcome, error)
}

func (h *fakeHost) Row(handle string) (hostdb.Row, bool) {
	for _, r := range h.rows {
		if r.Handle == handle {
			return r, true
		}
	}
	return hostdb.Row{}, false
}
func (h *fakeHost) Rows(status string) []hostdb.Row {
	var out []hostdb.Row
	for _, r := range h.rows {
		if status == "" || r.Status == status {
			out = append(out, r)
		}
	}
	return out
}
func (h *fakeHost) Origin() string { return h.origin }
func (h *fakeHost) OriginOf(handle string) string {
	if hostdb.TokenHandle.MatchString(handle) {
		return strings.TrimRight(h.origin, "/") + "/@" + handle
	}
	io := h.instanceOrigin
	if io == "" {
		io = "http://{handle}.localhost:{port}"
	}
	return strings.Replace(strings.Replace(io, "{handle}", handle, 1), "{port}", "8100", 1)
}
func (h *fakeHost) Domain() string {
	u, err := parseAbsolute(h.origin)
	if err != nil {
		return "localhost"
	}
	d := strings.ToLower(u.Hostname)
	if d == "127.0.0.1" || d == "::1" || d == "[::1]" || d == "" {
		return "localhost"
	}
	return d
}
func (h *fakeHost) OwnLabelInstance(handle string) bool {
	f := &Front{h: h}
	return handle == f.ownLabel() && handle == h.root
}
func (h *fakeHost) RootInstance() string { return h.root }

var colorRe = regexp.MustCompile(`^(?:tm|ls)_color_(.+)$`)

func (h *fakeHost) TopicName(name string) (string, bool) {
	m := colorRe.FindStringSubmatch(name)
	if m == nil || !hostdb.TokenHandle.MatchString(m[1]) {
		return "", false
	}
	if r, ok := h.Row(m[1]); ok && r.Status == "enabled" {
		return m[1], true
	}
	return "", false
}
func (h *fakeHost) Stopping() <-chan struct{} { return h.stopping }
func (h *fakeHost) Hydrate(handle string) (*host.Loaded, error) {
	if h.hydrateErr != nil {
		return nil, h.hydrateErr
	}
	r, _ := h.Row(handle)
	return &host.Loaded{Row: r, Identity: h.signer.Identity(handle), Wallet: h.signer.Wallet(handle, nil)}, nil
}
func (h *fakeHost) Carry(_ context.Context, handle string, a machine.Arrival) (door.Outcome, error) {
	h.carried = append(h.carried, a)
	if h.carryFn != nil {
		return h.carryFn(handle, a)
	}
	rec, err := cbor.Encode(a.Request)
	if err != nil {
		return door.Outcome{}, err
	}
	body := door.Stringify(door.Obj{{K: "handle", V: handle}, {K: "record", V: hex.EncodeToString(rec)}, {K: "base", V: a.Base}})
	return door.Outcome{Kind: "read", Answer: &machine.Answer{Status: 200, Type: "application/json", Body: body}}, nil
}
func (h *fakeHost) HeldAnswer(_ context.Context, _ string, body []byte) []byte { return body }
func (h *fakeHost) SyncRows(handle string) map[string]bool {
	m := map[string]bool{}
	for _, p := range h.sync[handle] {
		m[p] = true
	}
	return m
}
func (h *fakeHost) Roots(handle string) []string { return h.roots[handle] }
func (h *fakeHost) Callback(map[string]string, []byte) (door.HTTPAnswer, bool) {
	return door.HTTPAnswer{}, false
}

// The meeting (I.12): the instance manager as built satisfies Host.
var (
	_ Host = (*fakeHost)(nil)
	_ Host = (*host.Host)(nil)
)

type nodeOn []string

func (n nodeOn) Handles() []string { return n }

type routingV struct {
	Config struct {
		Name, Origin, RootInstance, InstanceOrigin string
		Port                                       int
	}
	Rows []struct {
		Handle, Store, Status, Domain         string
		CreatedAt                             string `json:"created_at"`
		Identity, Tree, Source, Knows, Topics *string
		Libp2p, Announced                     *string
	}
	Roots  map[string][]string
	Sync   map[string][]string
	Master string
	Target []struct {
		Host, Target, Handle, Route, Error string
		Base                               int
		None                               bool
	}
	Overlay []struct {
		On              []string
		Path, Body      string
		Headers         map[string]string
		Handle, Problem string
	}
	Dispatch []struct {
		On     []string
		Seed   string
		Req    reqV
		Answer answerV
	}
	Sequences []struct {
		Name, Seed string
		Steps      []struct {
			Forget bool
			Req    reqV
			Answer answerV
		}
	}
}

type reqV struct {
	Method, Host, Target, Body, BodyHex string
	Headers                             map[string]string
}

type answerV struct {
	Status  int
	Headers map[string]string
	Body    string
	Error   string
}

const T = "bafyreigh2akiscaildcqabsyg3dfr6chu3fgpregiymsck7e7aqa4s52zy"

func hostOf(t *testing.T, v routingV) *fakeHost {
	m, err := ec.PrivateKeyFromHex(v.Master)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{root: v.Config.RootInstance, instanceOrigin: v.Config.InstanceOrigin, roots: v.Roots, sync: v.Sync, signer: keys.Master(m), stopping: make(chan struct{})}
	h.origin = v.Config.Origin
	if h.origin == "" {
		h.origin = "http://127.0.0.1:{port}"
	}
	h.origin = strings.Replace(h.origin, "{port}", fmt.Sprint(v.Config.Port), 1)
	if v.Config.InstanceOrigin == "" {
		h.instanceOrigin = ""
	}
	for _, r := range v.Rows {
		h.rows = append(h.rows, hostdb.Row{Handle: r.Handle, Domain: r.Domain, Identity: r.Identity, Store: r.Store, Status: r.Status, CreatedAt: r.CreatedAt, Topics: r.Topics})
	}
	return h
}

// OriginOf's port: the fixture's configs differ in port; the fake fills it from the config.
func (h *fakeHost) withPort(port int) *fakeHost {
	io := h.instanceOrigin
	if io == "" {
		io = "http://{handle}.localhost:{port}"
	}
	h.instanceOrigin = strings.Replace(io, "{port}", fmt.Sprint(port), 1)
	return h
}

func streamsFor() *events.Streams {
	thread, _ := cbor.Parse(T)
	return events.NewStreams(func(handle string, q index.EventsQuery) ([]events.Delivered, error) {
		var after any
		if q.After != nil {
			after = events.IDOf(host.Place(*q.After))
		}
		data := door.Stringify(door.Obj{{K: "name", V: q.Name}, {K: "prefix", V: q.Prefix}, {K: "after", V: after}, {K: "limit", V: q.Limit}, {K: "latest", V: q.Latest}})
		return []events.Delivered{{ID: events.IDOf(host.Place{S: 1, I: 0, Thread: thread}), Event: "next/ping", Data: string(data)}}, nil
	})
}

func requestOf(t *testing.T, q reqV) (Request, error) {
	u, err := ParseURL(q.Host, q.Target)
	if err != nil {
		return Request{}, err
	}
	body := []byte(q.Body)
	if q.BodyHex != "" {
		body, _ = hex.DecodeString(q.BodyHex)
	}
	h := q.Headers
	if h == nil {
		h = map[string]string{}
	}
	return Request{Method: q.Method, URL: u, Headers: h, Body: body}, nil
}

func sameResponse(t *testing.T, what string, got Response, want answerV) bool {
	t.Helper()
	if want.Error != "" {
		// Node's dispatch rejected: the handler's 500 ERR_INTERNAL with the text
		w := internal(errors.New(want.Error))
		want = answerV{Status: w.Status, Headers: w.Headers, Body: hex.EncodeToString(w.Body)}
	}
	if got.Status != want.Status || !reflect.DeepEqual(got.Headers, want.Headers) || hex.EncodeToString(got.Body) != want.Body {
		wb, _ := hex.DecodeString(want.Body)
		t.Errorf("%s:\n Go   %d %v %s\n Node %d %v %s", what, got.Status, got.Headers, got.Body, want.Status, want.Headers, wb)
		return false
	}
	return true
}

func TestRouting(t *testing.T) {
	var configs []routingV
	load(t, "routing.json", &configs)
	targets, overlays, dispatches, steps := 0, 0, 0, 0
	for _, v := range configs {
		h := hostOf(t, v).withPort(v.Config.Port)
		f := New(h, Options{Events: streamsFor()})
		for _, c := range v.Target {
			u, err := ParseURL(c.Host, c.Target)
			if err != nil {
				if err.Error() != c.Error {
					t.Errorf("%s %s: %v, Node %q", c.Host, c.Target, err, c.Error)
				}
				targets++
				continue
			}
			hd, route, base, ok, err := f.target(u)
			what := fmt.Sprintf("%s: target(%s%s)", v.Config.Name, c.Host, c.Target)
			switch {
			case c.Error != "":
				if err == nil || err.Error() != c.Error {
					t.Errorf("%s: %v, Node threw %s", what, err, c.Error)
				}
			case c.None:
				if ok || err != nil {
					t.Errorf("%s: %s %s %d %v, Node none", what, hd, route, base, err)
				}
			default:
				if !ok || hd != c.Handle || route != c.Route || base != c.Base {
					t.Errorf("%s: %q %q %d %v, Node %q %q %d", what, hd, route, base, ok, c.Handle, c.Route, c.Base)
				}
			}
			targets++
		}
		for _, c := range v.Overlay {
			var on Interface
			if c.On != nil {
				on = nodeOn(c.On)
			}
			hd, prob := f.OverlayTarget(c.Path, Request{Method: "POST", Headers: c.Headers, Body: []byte(c.Body)}, on)
			if hd != c.Handle || prob != c.Problem {
				t.Errorf("%s: overlayTarget(%s %v %q, on %v) = %q %q, Node %q %q", v.Config.Name, c.Path, c.Headers, c.Body, c.On, hd, prob, c.Handle, c.Problem)
			}
			overlays++
		}
		for i, c := range v.Dispatch {
			var on Interface
			if c.On != nil {
				on = nodeOn(c.On)
			}
			f := New(h, Options{Events: streamsFor(), Rand: newStream(c.Seed)})
			what := fmt.Sprintf("%s: dispatch %d %s %s%s on %v", v.Config.Name, i, c.Req.Method, c.Req.Host, c.Req.Target, c.On)
			req, err := requestOf(t, c.Req)
			if err != nil {
				if c.Answer.Error != err.Error() {
					t.Errorf("%s: %v, Node %v", what, err, c.Answer)
				}
				continue
			}
			sameResponse(t, what, f.Dispatch(context.Background(), req, on), c.Answer)
			dispatches++
		}
		for _, sq := range v.Sequences {
			f := New(h, Options{Events: streamsFor(), Rand: newStream(sq.Seed)})
			for j, st := range sq.Steps {
				if st.Forget {
					f.Sessions().Forget("a")
				}
				req, err := requestOf(t, st.Req)
				if err != nil {
					t.Fatal(err)
				}
				sameResponse(t, fmt.Sprintf("%s: %s step %d", v.Config.Name, sq.Name, j), f.Dispatch(context.Background(), req, nil), st.Answer)
				steps++
			}
		}
	}
	t.Logf("%d configs: %d target decisions, %d overlayTarget decisions, %d dispatch answers, %d sequence steps — equal", len(configs), targets, overlays, dispatches, steps)
}

var _ = auth.Version
