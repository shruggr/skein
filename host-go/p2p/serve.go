package p2p

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/net/gostream"
)

// HTTPProtocol is the label a direct connection between nodes states (p2p.ts HTTP_PROTOCOL; @libp2p/http's and
// go-libp2p p2p/http's `/http/1.1`): real HTTP/1.1 on the stream, nothing of ours around it.
const HTTPProtocol protocol.ID = "/http/1.1"

// server is a node's HTTP service (p2p.ts start: `http({server: nodeServer(createServer(serve(on)))})`): every
// inbound /http/1.1 stream is one connection of a plain net/http server running the ONE handler. NOT go-libp2p's
// libp2phttp.Host (it forces `Connection: close` and strips prefixes: plan LP); gostream with IgnoreEOF, as
// libp2phttp itself listens, so a client's half-close does not end its request.
type server struct {
	srv *http.Server
	l   net.Listener
}

type streamKey struct{}

type stateKey struct{}

// streamOf is the libp2p stream a request on a node's HTTP service arrived on (nil over any other listener).
func streamOf(ctx context.Context) network.Stream {
	s, _ := ctx.Value(streamKey{}).(network.Stream)
	return s
}

// serveHTTP starts h's HTTP service on HTTPProtocol over `handler`. Keep-alive 65 s and headers 66 s, as
// Router.listen and the node's server (p2p.ts:813-815).
func serveHTTP(h host.Host, handler http.Handler) (*server, error) {
	return serveHTTPWith(context.Background(), h, handler)
}

// serveHTTPWith: every request's context also ends with base (the node's: its stop ends every handler still
// running — an event stream held open — as Node's closeAllConnections does; gostream's IgnoreEOF hides a
// closed stream's EOF from net/http's own background read).
func serveHTTPWith(base context.Context, h host.Host, handler http.Handler) (*server, error) {
	l, err := gostream.Listen(h, HTTPProtocol, gostream.IgnoreEOF())
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           handler,
		IdleTimeout:       65 * time.Second,
		ReadHeaderTimeout: 66 * time.Second,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			ctx = context.WithValue(ctx, stateKey{}, &streamState{})
			if s, ok := c.(network.Stream); ok {
				return context.WithValue(ctx, streamKey{}, s)
			}
			return ctx
		},
		ErrorLog:    quietLog,
		BaseContext: func(net.Listener) context.Context { return base },
	}
	go func() {
		if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.Canceled) {
			_ = err // the listener closed with the node
		}
	}()
	return &server{srv: srv, l: l}, nil
}

// close stops the service: the handler removed, every connection (its stream) closed (p2p.ts closeHttp:
// `server.closeAllConnections()`).
func (s *server) close() error {
	return s.srv.Close()
}
