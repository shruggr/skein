package host

import (
	"net/http"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
)

// H1: Server gives a product's listener the limits of the host's own; the host's own listener is
// built by it (the same five limits, the front as its handler), for the default and a configured
// request timeout.
func TestServer(t *testing.T) {
	v := newEnv(t, enginetest.Backends()[0], opt{noNode: true})
	for _, c := range []struct {
		timeout, want time.Duration
	}{{0, front.DefaultRequestTimeout}, {7 * time.Second, 7 * time.Second}} {
		if c.timeout != 0 {
			v.stop()
			v.cfg.RequestTimeout = c.timeout
			v.start()
		}
		mine := v.h.Server(http.NotFoundHandler())
		own := v.h.web
		if own == nil || own.Handler != http.Handler(v.h.Front()) {
			t.Fatalf("the host's own server: %+v", own)
		}
		for _, s := range []*http.Server{mine, own} {
			if s.ReadHeaderTimeout != readHeaderTimeout || s.ReadTimeout != c.want || s.WriteTimeout != c.want+10*time.Second ||
				s.IdleTimeout != idleTimeout || s.MaxHeaderBytes != maxHeaderBytes || s.ErrorLog == nil {
				t.Fatalf("timeout %v: %+v", c.timeout, s)
			}
		}
		if mine.ReadHeaderTimeout != own.ReadHeaderTimeout || mine.ReadTimeout != own.ReadTimeout || mine.WriteTimeout != own.WriteTimeout ||
			mine.IdleTimeout != own.IdleTimeout || mine.MaxHeaderBytes != own.MaxHeaderBytes {
			t.Fatal("Server's limits are not the host's own")
		}
		if mine.Addr != "" {
			t.Fatalf("Server listens: %q", mine.Addr)
		}
	}
}
