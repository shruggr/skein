package p2p

// Requests between hosts (BUILD-host H3; the owner's D5, 2026-12-03: go-libp2p's `libp2phttp` as it
// is, no protocol of our own around it). Every node serves the host's front, for the instances it
// carries, as the libp2phttp protocol FrontProtocol at FrontPath: an ordinary HTTP request whose path
// names the instance, `/@<handle>/…`, answered by the front exactly as over the host's own listener
// (the same flow, signed requests and refusals included). A handle the node does not carry, or a path
// that names none: 404 ERR_NO_INSTANCE (a stopped instance is the front's own 404). Product code sends
// such requests with Client: an http.Client from one of its instances' node to another node's front.
//
// Which instances a node carries (H6): with a key per instance, those that serve a topic or lookup on it
// (an instance that serves nothing has no node). On a shared-key host (keys.Shared) the host's ONE node,
// made at Start, carries every running instance of the host — not the chain node, not a stopped one —
// from the start, and as instances are made, stopped and started: it is read from the host's records
// at each request, nothing is kept.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// FrontProtocol and FrontPath: the libp2phttp protocol a node serves the host's front on, and its
// path (a request's own path after it: `/skein/front/@<handle>/…`).
const (
	FrontProtocol = protocol.ID("/skein/front/1")
	FrontPath     = "/skein/front/"
)

// front: the node's FrontProtocol handler (libp2phttp has stripped FrontPath from the URL's path).
func (n *node) front(w http.ResponseWriter, r *http.Request) {
	// The request as the client sent (and signed) it: the front reads the path from RequestURI.
	uri := strings.TrimPrefix(r.RequestURI, strings.TrimSuffix(FrontPath, "/"))
	path := uri
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	h, base, ok := n.s.h.Front().InstanceOf("", path) // the path's handle only: no host name names one here
	ok = ok && base > 0
	if !ok || !n.carries(h) {
		what := "the request names no instance (/@<handle>/…)"
		if ok {
			what = fmt.Sprintf("no instance %s on this node", h)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"status": "error", "code": "ERR_NO_INSTANCE", "description": what})
		return
	}
	r2 := r.Clone(r.Context())
	r2.RequestURI = uri
	n.s.h.Front().ServeHTTP(w, r2)
}

// carries: whether h is one of the node's instances — in shared-key mode every running instance of
// the host on its one node (H6); else the instances that serve a name on it.
func (n *node) carries(h string) bool {
	n.s.mu.Lock()
	one, mine := n.s.one, n.handles[h]
	n.s.mu.Unlock()
	if one != nil {
		return n == one && n.s.running(h)
	}
	return mine
}

// Client: an HTTP client from handle's node to the front of the node server (its peer ID, and its
// addresses when this node knows none) over libp2phttp: a request's path names the instance there,
// `/@<handle>/…` (FrontPath is put before it). The first client to a server reads its protocols
// (libp2phttp's well-known document). Errors: handle has no node (in shared-key mode: handle is not a
// running instance here); the server cannot be reached or serves no FrontProtocol. A request's own
// context bounds it.
func (s *Service) Client(handle string, server peer.AddrInfo) (*http.Client, error) {
	n := s.nodeOf(handle)
	if n == nil {
		return nil, fmt.Errorf("p2p: %s has no node", handle)
	}
	c, err := n.web.NamespacedClient(FrontProtocol, server)
	if err != nil {
		return nil, fmt.Errorf("p2p: the front of %s: %w", server.ID, err)
	}
	return &c, nil
}
