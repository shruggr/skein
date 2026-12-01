package headers

// The REMOTE filling: headers-source.ts:102-171 (HttpHeaders). SKEIN_HEADERS_URL: an SSE stream of block
// headers (chaintracks' `…/v2/tip/stream`, Arcade's `…/chaintracks/v2/tip/stream`), each event's headers
// (HeadersOf) into the intake at its parent's height + 1. History: when the stream's URL has a history
// endpoint beside it (HistoryOf: `?height=<h>&count=<n>`, whole 80-byte headers), the host chain is
// brought up to it once at Start — from a little below the host chain's tip (from 0 when empty) —
// before any instance is hydrated, and again whenever a streamed header links to no header known;
// without one such a header is dropped with a line. Nothing per instance: the intake tells them.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/shruggr/skein/host-go/sse"
)

// RemoteConfig: URL the SSE stream (SKEIN_HEADERS_URL); Page headers per history request (0 = 2016 ×
// 50); Backoff the stream's reconnect wait; Client nil = a client with no timeout; Log the source's lines.
type RemoteConfig struct {
	URL     string
	Page    int
	Backoff sse.Backoff
	Client  *http.Client
	Log     func(string)
}

type remote struct {
	c       RemoteConfig
	in      Intake
	history string
	hasHist bool
	client  *http.Client

	serial sync.Mutex // one header (or history fill) at a time, in the order they came
	mu     sync.Mutex
	stream *sse.Stream
	stats  struct{ taken, dropped, filled int }
}

// Remote is the HTTP header source over the intake.
func Remote(c RemoteConfig, in Intake) Source {
	r := &remote{c: c, in: in, client: c.Client}
	r.history, r.hasHist = HistoryOf(c.URL)
	if r.client == nil {
		r.client = &http.Client{}
	}
	return r
}

func (r *remote) say(line string) {
	if r.c.Log != nil {
		r.c.Log(line)
	}
}

// Start: the history fill (when the service has one), awaited; then the stream, connected.
func (r *remote) Start(ctx context.Context) error {
	r.serial.Lock()
	err := r.fill(ctx)
	r.serial.Unlock()
	if err != nil {
		r.say(fmt.Sprintf("headers %s: the history fill failed: %s", r.c.URL, err.Error()))
	}
	s := sse.Open(r.c.URL, func(ev sse.Event) error {
		r.serial.Lock()
		defer r.serial.Unlock()
		return r.event(context.Background(), ev.Data)
	}, sse.Options{Backoff: r.c.Backoff, Client: r.c.Client, Log: func(l string) { r.say(fmt.Sprintf("headers %s: %s", r.c.URL, l)) }})
	r.mu.Lock()
	r.stream = s
	r.mu.Unlock()
	s.Start()
	return nil
}

// Stop closes the stream once the header being taken is done.
func (r *remote) Stop() error {
	r.mu.Lock()
	s := r.stream
	r.mu.Unlock()
	if s != nil {
		_ = s.Stop()
	}
	r.serial.Lock()
	r.serial.Unlock() // (waits for the header in hand)
	return nil
}

// event: one SSE event's headers, each at its parent's height + 1; a header linking to none known: the
// history fill, else dropped.
func (r *remote) event(ctx context.Context, data string) error {
	dropped := false
	hs := HeadersOf(data, func(why string) { dropped = true; r.say(fmt.Sprintf("headers %s: %s", r.c.URL, why)) })
	if len(hs) == 0 {
		if !dropped {
			r.say(fmt.Sprintf("headers %s: an event with no header in it: ignored", r.c.URL))
		}
		return nil
	}
	for _, raw := range hs {
		if _, held, err := r.in.FindHeader(hashOf(raw)); err != nil {
			return err
		} else if held {
			continue
		}
		parent, known := int64(-1), true
		if prevOf(raw) != zero {
			p, ok, err := r.in.FindHeader(prevOf(raw))
			if err != nil {
				return err
			}
			parent, known = p, ok
		}
		if known {
			take := parent >= 0
			if !take {
				tip, err := r.in.HostTip()
				if err != nil {
					return err
				}
				take = tip == nil
			}
			if take {
				if err := r.in.TakeHeaders([][]byte{raw}, parent+1); err != nil {
					return err
				}
				r.stats.taken++
				continue
			}
		}
		if !r.hasHist {
			r.stats.dropped++
			r.say(fmt.Sprintf("headers %s: %s links to no header known, and the service has no history: dropped", r.c.URL, hashOf(raw)))
			continue
		}
		if err := r.fill(ctx); err != nil {
			return err
		}
	}
	return nil
}

// fill: the history from a little below the host chain's tip (from 0 when empty) to the service's end,
// in pages, through the intake.
func (r *remote) fill(ctx context.Context) error {
	if !r.hasHist {
		return nil
	}
	page := r.c.Page
	if page <= 0 {
		page = 50 * 2016
	}
	t0 := time.Now()
	start, err := r.in.HostTip()
	if err != nil {
		return err
	}
	from := int64(0)
	if start != nil && start.Height-6 > 0 {
		from = start.Height - 6
	}
	n := 0
	for {
		raws, err := r.page(ctx, from, page)
		if err != nil {
			return err
		}
		if len(raws) == 0 {
			break
		}
		if err := r.in.TakeHeaders(raws, from); err != nil {
			return err
		}
		n += len(raws)
		from += int64(len(raws))
		if len(raws) < page {
			break
		}
	}
	r.stats.filled += n
	tip, err := r.in.HostTip()
	if err != nil {
		return err
	}
	if tip != nil && (start == nil || tip.Height != start.Height) {
		was := "from genesis"
		if start != nil {
			was = fmt.Sprintf("from %d", start.Height)
		}
		r.say(fmt.Sprintf("headers: the history of %s into the host chain: %s to %d (%d headers, %d ms)", r.history, was, tip.Height, n, time.Since(t0).Milliseconds()))
	}
	return nil
}

func (r *remote) page(ctx context.Context, from int64, count int) ([][]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s?height=%d&count=%d", r.history, from, count), nil)
	if err != nil {
		return nil, err
	}
	res, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return nil, fmt.Errorf("%s: HTTP %d", r.history, res.StatusCode)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	if len(b)%size != 0 {
		return nil, fmt.Errorf("%s: %d bytes, not whole headers", r.history, len(b))
	}
	raws := make([][]byte, 0, len(b)/size)
	for o := 0; o < len(b); o += size {
		raws = append(raws, b[o:o+size])
	}
	return raws, nil
}
