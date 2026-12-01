package sse

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type chunks struct{ c [][]byte }

func (r *chunks) Read(p []byte) (int, error) {
	if len(r.c) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.c[0])
	r.c[0] = r.c[0][n:]
	if len(r.c[0]) == 0 {
		r.c = r.c[1:]
	}
	return n, nil
}

// The parse against feeds.ts SseStream over the same chunk sequences (fixtures/headers-vectors.ts →
// testdata/headers/sse.json): the events handed over, in order, and the last id after.
func TestReadVectors(t *testing.T) {
	b, err := os.ReadFile("../testdata/headers/sse.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Name   string
		Chunks []string
		LastID *string
		Events []map[string]string
		After  *string
	}
	if err := json.Unmarshal(b, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		var cs [][]byte
		for _, h := range c.Chunks {
			x, _ := hex.DecodeString(h)
			cs = append(cs, x)
		}
		got := []map[string]string{}
		s := Open("http://x", func(ev Event) error {
			m := map[string]string{"data": ev.Data}
			if ev.HasID {
				m["id"] = ev.ID
			}
			if ev.HasEvent {
				m["event"] = ev.Event
			}
			got = append(got, m)
			if ev.Data == "bad" {
				return errors.New("no")
			}
			return nil
		}, Options{LastID: c.LastID})
		s.read(&chunks{cs}, func() {})
		if !reflect.DeepEqual(got, c.Events) {
			t.Errorf("%s: events %q, want %q", c.Name, got, c.Events)
		}
		last, has := s.LastID()
		if (c.After == nil) == has || (has && last != *c.After) {
			t.Errorf("%s: last id %q %v, want %v", c.Name, last, has, c.After)
		}
	}
	if len(cases) < 14 {
		t.Fatalf("%d cases", len(cases))
	}
}

// Over HTTP: Accept and Last-Event-ID sent, the id remembered across a reconnect, the backoff, a
// refused connection retried, Stop.
func TestStreamReconnects(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		k := n
		seen = append(seen, r.Header.Get("accept")+"|"+r.Header.Get("last-event-id")+"|"+r.Header.Get("x-extra"))
		mu.Unlock()
		if k == 2 {
			w.WriteHeader(503)
			return
		}
		w.Header().Set("content-type", "text/event-stream")
		fmt.Fprintf(w, "id: %d\ndata: hello %d\n\n", 10+k, k)
		w.(http.Flusher).Flush()
	}))
	defer srv.Close()
	var lines []string
	var events []string
	var lmu sync.Mutex
	got := make(chan struct{}, 10)
	start := "4"
	s := Open(srv.URL, func(ev Event) error {
		lmu.Lock()
		events = append(events, ev.ID+":"+ev.Data)
		lmu.Unlock()
		got <- struct{}{}
		return nil
	}, Options{Headers: map[string]string{"x-extra": "e"}, LastID: &start, Backoff: Backoff{Min: 10 * time.Millisecond, Max: 40 * time.Millisecond},
		Log: func(l string) { lmu.Lock(); lines = append(lines, l); lmu.Unlock() }})
	s.Start()
	for i := 0; i < 2; i++ {
		select {
		case <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
	}
	_ = s.Stop()
	mu.Lock()
	defer mu.Unlock()
	if seen[0] != "text/event-stream|4|e" || seen[1] != "text/event-stream|11|e" || seen[2] != "text/event-stream|11|e" {
		t.Errorf("requests %q", seen)
	}
	lmu.Lock()
	defer lmu.Unlock()
	if !reflect.DeepEqual(events, []string{"11:hello 1", "13:hello 3"}) {
		t.Errorf("events %q", events)
	}
	want := []string{"connected (after event 4)", "closed; reconnecting in 10 ms", "HTTP 503; reconnecting in 20 ms", "connected (after event 11)"}
	if len(lines) < 4 || !reflect.DeepEqual(lines[:4], want) {
		t.Errorf("lines %q", lines)
	}
	if last, _ := s.LastID(); last != "13" {
		t.Errorf("last %q", last)
	}
	if !strings.HasPrefix(seen[0], "text/event-stream") {
		t.Fail()
	}
}
