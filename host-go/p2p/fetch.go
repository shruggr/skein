package p2p

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/p2p/net/gostream"
)

// connectTimeout is p2p.ts CONNECT_MS: how long a connection to a peer, and a stream on it, get to open.
const connectTimeout = 10 * time.Second

// errStopped is the reason every dial, stream and request in flight on a node ends when it stops (p2p.ts
// closeHttp: "the node stopped").
var errStopped = errors.New("the node stopped")

var quietLog = log.New(io.Discard, "", 0)

// fetcher is a node's outbound HTTP (p2p.ts fetch): one net/http client per peer whose connections are
// /http/1.1 streams (gostream.Dial), kept alive between requests as undici's are. NOT go-libp2p's
// streamRoundTripper (a stream per request, `connection: close`, no cancellation but a deadline: plan LP).
type fetcher struct {
	h       host.Host
	closing context.Context
	stop    context.CancelCauseFunc
	mu      sync.Mutex
	clients map[peer.ID]*http.Client
	wrap    func(http.RoundTripper) http.RoundTripper // Options.Wrap: an observing transport (nil none)
}

func newFetcher(h host.Host, wrap func(http.RoundTripper) http.RoundTripper) *fetcher {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &fetcher{h: h, closing: ctx, stop: cancel, clients: map[peer.ID]*http.Client{}, wrap: wrap}
}

// bound is ctx also ended by the node's stop (cause errStopped); release frees it.
func (f *fetcher) bound(ctx context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(f.closing, func() { cancel(errStopped) })
	return ctx, func() { stop(); cancel(context.Canceled) }
}

// connect is the awaited dial (p2p.ts fetch: `node.dial(target, {signal: caller's + stop + CONNECT_MS})`): its
// failure is this request's.
func (f *fetcher) connect(ctx context.Context, ai peer.AddrInfo) error {
	if len(ai.Addrs) > 0 {
		f.h.Peerstore().AddAddrs(ai.ID, ai.Addrs, peerstore.TempAddrTTL)
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := f.h.Connect(ctx, peer.AddrInfo{ID: ai.ID}); err != nil {
		return stopped(ctx, err)
	}
	return nil
}

// stopped names the node's stop as the error when it is why ctx ended.
func stopped(ctx context.Context, err error) error {
	if c := context.Cause(ctx); errors.Is(c, errStopped) {
		return errStopped
	}
	return err
}

func (f *fetcher) client(ai peer.AddrInfo) *http.Client {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.clients[ai.ID]; c != nil {
		return c
	}
	id := ai.ID
	t := &http.Transport{
		// p2p.ts openStream: the connection and the /http/1.1 stream under the node's stop and CONNECT_MS.
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			ctx, release := f.bound(ctx)
			defer release()
			ctx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			if err := f.h.Connect(ctx, peer.AddrInfo{ID: id}); err != nil {
				return nil, stopped(ctx, err)
			}
			c, err := gostream.Dial(ctx, f.h, id, HTTPProtocol)
			if err != nil {
				return nil, stopped(ctx, err)
			}
			return &watchedConn{Conn: c, dead: make(chan struct{})}, nil
		},
		DisableCompression:  true, // the request as the caller wrote it: no Accept-Encoding added
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     65 * time.Second,
		ForceAttemptHTTP2:   false,
	}
	var rt http.RoundTripper = t
	if f.wrap != nil {
		rt = f.wrap(t)
	}
	c := &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	f.clients[id] = c
	return c
}

// fetch is p2p.ts P2PHost.fetch: an ordinary HTTP request to `p` (a peer ID or a multiaddr with /p2p/<id>). A
// request whose URL has no host (a path with its query) is sent to http://<PeerHost(p)>/…; a whole URL states
// its own host. Every failure is this call's error (or its body's), never the process's.
func (f *fetcher) fetch(ctx context.Context, p string, req *http.Request) (*http.Response, error) {
	ai, err := peerTarget(p)
	if err != nil {
		return nil, err
	}
	if f.closing.Err() != nil {
		return nil, errStopped
	}
	ctx, release := f.bound(ctx)
	if err := f.connect(ctx, ai); err != nil {
		release()
		return nil, err
	}
	var kb *killableBody
	if req.Body != nil && req.Body != http.NoBody {
		// net/http's Transport does not return, on cancellation or on its connection failing, while it is blocked
		// reading a request body that has not ended (it waits for its write loop): the body is closed when ctx
		// ends or when the stream it is being written to fails, which ends that read with that reason.
		kb = &killableBody{rc: req.Body}
		done := make(chan struct{})
		bctx := ctx
		stopClose := context.AfterFunc(ctx, func() { kb.kill(stopped(bctx, context.Cause(bctx))) })
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			if wc, ok := info.Conn.(*watchedConn); ok {
				go func() {
					select {
					case <-wc.dead:
						kb.kill(wc.cause)
					case <-done:
					}
				}()
			}
		}})
		prev := release
		var once sync.Once
		release = func() { stopClose(); once.Do(func() { close(done) }); prev() }
	}
	r := req.Clone(ctx)
	if kb != nil {
		r.Body = kb
	}
	if r.URL.Host == "" {
		r.URL.Scheme, r.URL.Host = "http", PeerHost(p)
	}
	if r.URL.Scheme == "" {
		r.URL.Scheme = "http"
	}
	res, err := f.client(ai).Do(r)
	if err != nil {
		release()
		return nil, stopped(ctx, err)
	}
	res.Body = &releasing{ReadCloser: res.Body, ctx: ctx, release: release}
	return res, nil
}

// watchedConn is a /http/1.1 stream as the Transport's connection; `dead` closes at its first failed read or
// write, or its close.
type watchedConn struct {
	net.Conn
	dead  chan struct{}
	once  sync.Once
	cause error
}

func (c *watchedConn) die(err error) {
	c.once.Do(func() { c.cause = err; close(c.dead) })
}

func (c *watchedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.die(err)
	}
	return n, err
}

func (c *watchedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		c.die(err)
	}
	return n, err
}

func (c *watchedConn) Close() error {
	c.die(net.ErrClosed)
	return c.Conn.Close()
}

// killableBody is a request body whose read ends with a reason when it is killed (its source closed).
type killableBody struct {
	rc   io.ReadCloser
	mu   sync.Mutex
	err  error
	once sync.Once
}

func (b *killableBody) kill(err error) {
	if err == nil {
		err = net.ErrClosed
	}
	b.once.Do(func() {
		b.mu.Lock()
		b.err = err
		b.mu.Unlock()
		_ = b.rc.Close()
	})
}

func (b *killableBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err != nil && err != io.EOF {
		b.mu.Lock()
		if b.err != nil {
			err = b.err
		}
		b.mu.Unlock()
	}
	return n, err
}

func (b *killableBody) Close() error { return b.rc.Close() }

// releasing frees a request's bound when its body is closed, and names the node's stop as a read's error.
type releasing struct {
	io.ReadCloser
	ctx     context.Context
	release func()
	once    sync.Once
}

func (b *releasing) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		err = stopped(b.ctx, err)
	}
	return n, err
}

func (b *releasing) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.release)
	return err
}

// close ends the fetcher with its node: every request in flight aborted ("the node stopped"), the clients' idle
// connections closed.
func (f *fetcher) close() {
	f.stop(errStopped)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.clients {
		c.CloseIdleConnections()
	}
	f.clients = map[peer.ID]*http.Client{}
}
