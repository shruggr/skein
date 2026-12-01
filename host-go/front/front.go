// Package front is the host's ONE request handler (src/host/router.ts, the HTTP half :1662-1984): CORS on
// every answer, OPTIONS 200, an event stream held open, every other request through Dispatch — the same
// routing for every interface: the HTTP listener (on nil) and, later, each libp2p node's direct connection
// carrying real HTTP (on: the instances that node carries). Instance routing: the Host's first label, a
// `/@<handle>` path prefix (the host names where the route starts: base), the bare-host overlay paths by
// their topic (X-Topics, the lookup body), a node's one instance, the root instance. BRC-104 on the request
// itself (auth); a connection's own proof of its peer is never a sender. The host's own reads (the instance
// card, /skeins, /events, .live) answer without the kernel.
package front

import (
	"context"
	"crypto/rand"
	"io"

	"github.com/shruggr/skein/host-go/auth"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/events"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/wallet"
)

// Interface is a libp2p node a request arrived on (NodeInterface): the instances it carries. nil: the HTTP
// listener (or the host's own call).
type Interface interface{ Handles() []string }

// Request is a request as the front takes it (RouterRequest): its URL as Node's `new URL` gives it, the
// headers lower-cased (HeaderMap), the body.
type Request struct {
	Method  string
	URL     *URL
	Headers map[string]string
	Body    []byte
}

// Response is an answer (RouterResponse). Stream: a response held open (an AppRead's event stream): on a
// socket the status and headers are written, then Stream is called with send (writes a chunk) and end
// (closes it); the function it returns is called once when the client goes. Body is then not written.
type Response struct {
	Status  int
	Headers map[string]string
	Body    []byte
	Stream  func(send func(chunk string), end func()) (forget func())
}

// AppRead is an application host's requests (RouterOptions.appRead): asked after the host's own reads at an
// instance and before the instance's program. nil Response: not the host's.
type AppRead func(ctx context.Context, handle, route string, u *URL, req Request) (*Response, error)

// Beat is one liveness beat kept (liveness.ts LiveBeat).
type Beat struct {
	Sender string
	At     int64
	Body   []byte
	From   string
}

// Host is what the front asks of the host (the instance manager, GH5's *host.Host).
type Host interface {
	Row(handle string) (hostdb.Row, bool)
	Rows(status string) []hostdb.Row
	Origin() string
	OriginOf(handle string) string
	Domain() string
	OwnLabelInstance(handle string) bool
	RootInstance() string
	TopicName(name string) (handle string, ok bool)
	Stopping() <-chan struct{}
	// Wallet hydrates the instance (its load; an error is the 503's description) and gives its signer's
	// wallet — the one part of a load the front uses. (I.12 wrote Hydrate(string) (*host.Loaded, error):
	// a type of the package built beside this one; see the build log.)
	Wallet(handle string) (*wallet.Wallet, error)
	Carry(ctx context.Context, handle string, a machine.Arrival) (door.Outcome, error)
	HeldAnswer(ctx context.Context, handle string, body []byte) []byte
	SyncRows(handle string) map[string]bool
	Roots(handle string) []string
	// Callback: Arcade's webhook; false when the host has no broadcaster (404).
	Callback(headers map[string]string, body []byte) (door.HTTPAnswer, bool)
}

// Options are the front's settings.
type Options struct {
	AppRead AppRead
	// Live: an app's liveness beats on a topic (GH8); nil: 404, as Node with no libp2p.
	Live     func(handle, app, topic string) ([]Beat, bool)
	Events   *events.Streams
	Sessions *auth.Sessions
	// Rand: the handshakes' server nonces (16 bytes each) and the signed replies' nonces (32); nil: crypto/rand.
	Rand io.Reader
}

// Front is the one handler.
type Front struct {
	h        Host
	o        Options
	sessions *auth.Sessions
	rand     io.Reader
}

// New: the front over h.
func New(h Host, o Options) *Front {
	f := &Front{h: h, o: o, sessions: o.Sessions, rand: o.Rand}
	if f.sessions == nil {
		f.sessions = &auth.Sessions{}
	}
	if f.rand == nil {
		f.rand = rand.Reader
	}
	return f
}

// Sessions: the BRC-103 sessions the front keeps (memory only).
func (f *Front) Sessions() *auth.Sessions { return f.sessions }

func (f *Front) stopped() bool {
	select {
	case <-f.h.Stopping():
		return true
	default:
		return false
	}
}

func fromHTTP(a door.HTTPAnswer) Response {
	return Response{Status: a.Status, Headers: a.Headers, Body: a.Body}
}

func problem(status int, code, description string) Response {
	return fromHTTP(door.JSON(status, door.Obj{{K: "status", V: "error"}, {K: "code", V: code}, {K: "description", V: description}}))
}

// internal: what Node's handler answers when dispatch rejects (router.ts:1950): 500 ERR_INTERNAL, the text.
func internal(err error) Response { return problem(500, "ERR_INTERNAL", err.Error()) }

func jsonOf(status int, v any) Response { return fromHTTP(door.JSON(status, v)) }

func hasHandle(on Interface, h string) bool {
	for _, x := range on.Handles() {
		if x == h {
			return true
		}
	}
	return false
}
