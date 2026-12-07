package p2p

// Requests between hosts (BUILD-host H3; the owner's D5, 2026-12-03: go-libp2p's `libp2phttp` as it
// is, no protocol of our own around it). Every node serves the host's front, for the instances it
// carries, as the libp2phttp protocol FrontProtocol at FrontPath: an ordinary HTTP request whose path
// names the instance, `/@<handle>/…`, answered by the front exactly as over the host's own listener
// (the same flow, signed requests and refusals included). The host's node carries every running instance
// of the host — not a stopped one — as the HTTP listener does: read from the host at each request,
// nothing is kept. A handle the host does not run, or a path that names none: 404 ERR_NO_INSTANCE.
// Product code sends such requests with Client: an http.Client from the host's node to another node's
// front.

import (
	"encoding/json"
	"errors"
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
func (n *Node) front(w http.ResponseWriter, r *http.Request) {
	// The request as the client sent (and signed) it: the front reads the path from RequestURI.
	uri := strings.TrimPrefix(r.RequestURI, strings.TrimSuffix(FrontPath, "/"))
	path := uri
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	h, base, ok := n.s.h.Front().InstanceOf("", path) // the path's handle only: no host name names one here
	ok = ok && base > 0
	if !ok || !n.s.running(h) {
		what := "the request names no instance (/@<handle>/…)"
		if ok {
			what = fmt.Sprintf("no instance %s on this host", h)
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

// Client: an HTTP client from the host's node to the front of the node server (its peer ID, and its
// addresses when this node knows none) over libp2phttp: a request's path names the instance there,
// `/@<handle>/…` (FrontPath is put before it). The first client to a server reads its protocols
// (libp2phttp's well-known document). Errors: not started or closed; the server cannot be reached or
// serves no FrontProtocol. A request's own context bounds it.
func (s *Service) Client(server peer.AddrInfo) (*http.Client, error) {
	n := s.Node()
	if n == nil {
		return nil, errors.New("p2p: not started, or closed")
	}
	c, err := n.NamespacedClient(FrontProtocol, server)
	if err != nil {
		return nil, fmt.Errorf("p2p: the front of %s: %w", server.ID, err)
	}
	return &c, nil
}
