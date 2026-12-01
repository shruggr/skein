package front

import (
	"context"
	"regexp"
	"strings"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/events"
	"github.com/shruggr/skein/host-go/internal/js"
)

// ArcRoute: Arcade's webhook is POST <ArcRoute>/callback (arc.ts ARC_ROUTE).
const ArcRoute = "/arc"

var syncFrameRe = regexp.MustCompile(`^/[^/@][^/]*/syncFrame$`)
var liveRe = regexp.MustCompile(`^/([^/]+)/\.live/([^/]+)$`)

// Dispatch is router.ts dispatch (:1701-1761): one request, whoever made it — a socket's (the HTTP listener's,
// or on a libp2p node's direct connection) or the host's own — the same routing for every interface; on only
// limits it to the instances the node carries and makes the one it carries the default. In the order built
// (build-http.md THE INTERFACE AS BUILT, items 1-5). Where Node's dispatch would reject (a `/@` segment that is
// no URI component), the answer is the one Node's handler then writes: 500 ERR_INTERNAL.
func (f *Front) Dispatch(ctx context.Context, req Request, on Interface) Response {
	r, err := f.dispatch(ctx, req, on)
	if err != nil {
		return internal(err)
	}
	return r
}

type target struct {
	handle, route string
	base          int
}

func (f *Front) dispatch(ctx context.Context, req Request, on Interface) (Response, error) {
	u := req.URL
	path := u.Pathname
	if req.Method == "GET" && path == "/.well-known/skein-host" {
		return jsonOf(200, door.Obj{{K: "origin", V: f.h.Origin()}, {K: "domain", V: f.h.Domain()}}), nil
	}
	n, err := f.targetOn(u, on)
	if err != nil {
		return Response{}, err
	}
	if n != nil && n.notHere {
		return problem(404, "ERR_NOT_FOUND", "no instance "+n.handle+" on this node"), nil
	}
	// The host's own paths at its own hostname stay the host's when the root instance takes that label.
	if n != nil && !strings.HasPrefix(path, "/@") && f.h.OwnLabelInstance(n.handle) {
		if req.Method == "GET" && path == "/skeins" {
			return f.skeinsHeldBy(u.Query.Get("key")), nil
		}
		if path == ArcRoute+"/callback" {
			return f.arcRequest(req, path), nil
		}
	}
	// An overlay request routed by its topic goes to the instance it names (#161), a host's sync read too.
	topical := path == "/submit" || path == "/lookup" || syncFrameRe.MatchString(path)
	if req.Method == "POST" && topical && (n == nil || n.route == path) {
		h, prob := f.OverlayTarget(path, req, on)
		if prob != "" {
			return problem(400, "ERR_BAD_REQUEST", prob), nil
		}
		if h != "" {
			if a, err := f.appRead(ctx, h, path, req); err != nil || a != nil {
				return deref(a), err
			}
			return f.forward(ctx, h, path, 0, req), nil // the route is the whole path
		}
	}
	if n != nil {
		return f.serve(ctx, target{n.handle, n.route, n.base}, req)
	}
	if req.Method == "GET" && path == "/skeins" {
		return f.skeinsHeldBy(u.Query.Get("key")), nil
	}
	if path == ArcRoute+"/callback" {
		return f.arcRequest(req, path), nil
	}
	// A node that carries one instance answers as it; then the root instance (SKEIN_ROOT_INSTANCE).
	if only := f.onlyOn(on); only != "" {
		return f.serve(ctx, target{only, path, 0}, req)
	}
	if root := f.h.RootInstance(); root != "" && f.enabled(root) && (on == nil || hasHandle(on, root)) {
		return f.serve(ctx, target{root, path, 0}, req)
	}
	return problem(404, "ERR_NOT_FOUND", "no instance here: an instance is at http://<handle>.localhost:<port>/ or /@<handle>/"), nil
}

func deref(r *Response) Response {
	if r == nil {
		return Response{}
	}
	return *r
}

func (f *Front) appRead(ctx context.Context, handle, route string, req Request) (*Response, error) {
	if f.o.AppRead == nil {
		return nil, nil
	}
	return f.o.AppRead(ctx, handle, route, req.URL, req)
}

// serve: a request at an instance — its card, the liveness read, the event index, an application host's
// hook, then the instance.
func (f *Front) serve(ctx context.Context, x target, req Request) (Response, error) {
	if req.Method == "GET" && x.route == "/.well-known/skein" {
		return f.instanceCard(x.handle), nil
	}
	if req.Method == "GET" {
		if m := liveRe.FindStringSubmatch(x.route); m != nil {
			app, err := js.DecodeURIComponent(m[1])
			if err != nil {
				return Response{}, err
			}
			topic, err := js.DecodeURIComponent(m[2])
			if err != nil {
				return Response{}, err
			}
			return f.liveRead(x.handle, app, topic), nil
		}
	}
	if _, _, _, ok := events.Path(x.route); req.Method == "GET" && ok {
		if strings.Contains(req.Headers["accept"], "text/event-stream") {
			return problem(400, "ERR_BAD_REQUEST", "an event stream (text/event-stream) is served on a connection of its own, not in process"), nil
		}
		return f.eventsRead(x.handle, x.route, req.URL)
	}
	if a, err := f.appRead(ctx, x.handle, x.route, req); err != nil || a != nil {
		return deref(a), err
	}
	return f.forward(ctx, x.handle, x.route, x.base, req), nil
}
