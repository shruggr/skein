// Package sse is the host's SSE client: feeds.ts SseStream (:44-150) ported. One subscription held
// open: it connects, parses the text/event-stream, hands each event to the handler — which returns
// before the next one is read and before its id counts as seen, so a caller that remembers LastID
// after it never skips an event — and reconnects with backoff (500 → 30 000 ms, doubling; back to the
// minimum once an event with data arrived), sending the last id seen as Last-Event-ID.
package sse

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Event is one event of a text/event-stream: its data lines joined, its `id` and `event` fields if it
// had them.
type Event struct {
	Data, ID, Event string
	HasID, HasEvent bool
}

// Backoff is the reconnect wait: Min, doubling to Max. The zero value is 500 ms → 30 s.
type Backoff struct{ Min, Max time.Duration }

// Options: Headers are request headers besides Accept and Last-Event-ID; LastID resumes after that id
// (the first connection sends it); Client nil = a client with no timeout; Log gets the stream's lines.
type Options struct {
	Headers map[string]string
	LastID  *string
	Backoff Backoff
	Client  *http.Client
	Log     func(string)
}

// Stream is one subscription.
type Stream struct {
	url string
	on  func(Event) error
	o   Options

	mu      sync.Mutex
	lastID  string
	hasLast bool
	stopped bool
	started bool
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
}

// Open makes the subscription; Start connects it.
func Open(url string, on func(Event) error, o Options) *Stream {
	s := &Stream{url: url, on: on, o: o, done: make(chan struct{})}
	if o.LastID != nil {
		s.lastID, s.hasLast = *o.LastID, true
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s
}

// Start connects (once; a second Start does nothing).
func (s *Stream) Start() {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.mu.Unlock()
	go func() { defer close(s.done); s.connect() }()
}

// Stop closes the connection, no reconnect; it returns once the loop has ended (an event being
// handled finishes first).
func (s *Stream) Stop() error {
	s.mu.Lock()
	s.stopped = true
	started := s.started
	s.mu.Unlock()
	s.cancel()
	if started {
		<-s.done
	}
	return nil
}

// LastID is the last event id seen, if any.
func (s *Stream) LastID() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastID, s.hasLast
}

func (s *Stream) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *Stream) say(line string) {
	if s.o.Log != nil {
		s.o.Log(line)
	}
}

func (s *Stream) connect() {
	min, max := s.o.Backoff.Min, s.o.Backoff.Max
	if min == 0 && max == 0 {
		min, max = 500*time.Millisecond, 30*time.Second
	}
	wait := min
	client := s.o.Client
	if client == nil {
		client = &http.Client{}
	}
	for !s.isStopped() {
		err := func() error {
			req, err := http.NewRequestWithContext(s.ctx, "GET", s.url, nil)
			if err != nil {
				return err
			}
			for k, v := range s.o.Headers {
				req.Header.Set(k, v)
			}
			req.Header.Set("accept", "text/event-stream")
			last, has := s.LastID()
			if has {
				req.Header.Set("last-event-id", last)
			}
			res, err := client.Do(req)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			if res.StatusCode < 200 || res.StatusCode > 299 {
				return fmt.Errorf("HTTP %d", res.StatusCode)
			}
			if has {
				s.say(fmt.Sprintf("connected (after event %s)", last))
			} else {
				s.say("connected")
			}
			s.read(res.Body, func() { wait = min })
			return nil
		}()
		if s.isStopped() {
			return
		}
		if err != nil {
			s.say(fmt.Sprintf("%s; reconnecting in %d ms", errText(err), wait.Milliseconds()))
		} else {
			s.say(fmt.Sprintf("closed; reconnecting in %d ms", wait.Milliseconds()))
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-s.ctx.Done():
			t.Stop()
		}
		if wait*2 < max {
			wait *= 2
		} else {
			wait = max
		}
	}
}

// errText: a transport error's text without Go's "Get \"<url>\": " wrapping.
func errText(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, "\": "); i >= 0 && strings.HasPrefix(msg, "Get \"") {
		return msg[i+3:]
	}
	return msg
}

// read parses the event stream as feeds.ts read() does: the text decoded as UTF-8 (TextDecoder,
// streaming, lossy, a leading BOM dropped), lines split at the first of \r\n, \n or \r in what is
// buffered; `data:` lines until a blank line make one event, `id:` and `event:` go with it.
func (s *Stream) read(body io.Reader, onData func()) {
	var dec decoder
	var buf strings.Builder
	pending := ""
	var data []string
	var id, event string
	var hasID, hasEvent bool
	chunk := make([]byte, 32*1024)
	for {
		n, err := body.Read(chunk)
		if n > 0 {
			buf.Reset()
			buf.WriteString(pending)
			dec.write(&buf, chunk[:n])
			pending = buf.String()
			for {
				nl := strings.IndexAny(pending, "\r\n")
				if nl < 0 {
					break
				}
				line := pending[:nl]
				if strings.HasPrefix(pending[nl:], "\r\n") {
					pending = pending[nl+2:]
				} else {
					pending = pending[nl+1:]
				}
				if line == "" {
					if len(data) > 0 {
						onData()
						ev := Event{Data: strings.Join(data, "\n"), ID: id, HasID: hasID, Event: event, HasEvent: hasEvent}
						if herr := s.on(ev); herr != nil {
							s.say("an event not taken: " + herr.Error())
						}
					}
					if s.isStopped() {
						return
					}
					if hasID {
						s.mu.Lock()
						s.lastID, s.hasLast = id, true
						s.mu.Unlock()
					}
					data, id, event, hasID, hasEvent = nil, "", "", false, false
					continue
				}
				if strings.HasPrefix(line, ":") {
					continue
				}
				field, v := line, ""
				if c := strings.IndexByte(line, ':'); c >= 0 {
					field, v = line[:c], strings.TrimPrefix(line[c+1:], " ")
				}
				switch field {
				case "data":
					data = append(data, v)
				case "id":
					id, hasID = v, true
				case "event":
					event, hasEvent = v, true
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// decoder is WHATWG's UTF-8 decoder in streaming mode (TextDecoder with {stream: true}): a maximal
// invalid subpart becomes one U+FFFD; an incomplete sequence at a chunk's end waits for the next; the
// BOM at the very start is dropped.
type decoder struct {
	cp, seen, needed int
	lower, upper     byte
	started          bool
}

func (d *decoder) write(out *strings.Builder, b []byte) {
	emit := func(r rune) {
		if !d.started {
			d.started = true
			if r == 0xFEFF {
				return
			}
		}
		out.WriteRune(r)
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if d.needed == 0 {
			switch {
			case c <= 0x7F:
				emit(rune(c))
			case c >= 0xC2 && c <= 0xDF:
				d.needed, d.cp = 1, int(c&0x1F)
			case c >= 0xE0 && c <= 0xEF:
				if c == 0xE0 {
					d.lower = 0xA0
				}
				if c == 0xED {
					d.upper = 0x9F
				}
				d.needed, d.cp = 2, int(c&0xF)
			case c >= 0xF0 && c <= 0xF4:
				if c == 0xF0 {
					d.lower = 0x90
				}
				if c == 0xF4 {
					d.upper = 0x8F
				}
				d.needed, d.cp = 3, int(c&0x7)
			default:
				emit(0xFFFD)
			}
			continue
		}
		lo, hi := byte(0x80), byte(0xBF)
		if d.lower != 0 {
			lo = d.lower
		}
		if d.upper != 0 {
			hi = d.upper
		}
		if c < lo || c > hi {
			d.cp, d.needed, d.seen, d.lower, d.upper = 0, 0, 0, 0, 0
			emit(0xFFFD)
			i-- // the byte is read again
			continue
		}
		d.lower, d.upper = 0, 0
		d.cp = d.cp<<6 | int(c&0x3F)
		d.seen++
		if d.seen == d.needed {
			r := rune(d.cp)
			d.cp, d.needed, d.seen = 0, 0, 0
			emit(r)
		}
	}
}
