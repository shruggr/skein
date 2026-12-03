package chaintest

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/bsv-blockchain/go-chaintracks/chaintracks"
	"github.com/bsv-blockchain/go-sdk/block"
)

// RegtestGenesisHeader: the regtest genesis block's 80-byte header (hex), height 0.
const RegtestGenesisHeader = "0100000000000000000000000000000000000000000000000000000000000000000000003ba3edfd7a7b12b27ac72c3e67768f617fc81bc3888a51323a9fb8aa4b1e5e4adae5494dffff7f2002000000"

// Tracks: a stand-in chaintracks service over httptest, speaking what go-chaintracks' client reads
// (its /v2 paths: headers, tip, tip/stream, reorg/stream, network): the headers the test puts, by
// height, from the regtest genesis. Test code only; nothing here judges a header.
type Tracks struct {
	t   testing.TB
	srv *httptest.Server

	mu     sync.Mutex
	raws   [][]byte // index = height
	tips   map[chan []byte]struct{}
	reorgs map[chan []byte]struct{}
	gets   int // /v2/headers requests served
}

// NewTracks: a Tracks holding the regtest genesis, serving until the test ends. Its URL is what
// go-chaintracks' client.New takes.
func NewTracks(t testing.TB) *Tracks {
	t.Helper()
	g, _ := hex.DecodeString(RegtestGenesisHeader)
	s := &Tracks{t: t, raws: [][]byte{g}, tips: map[chan []byte]struct{}{}, reorgs: map[chan []byte]struct{}{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/headers", s.headers)
	mux.HandleFunc("GET /v2/tip", s.tip)
	mux.HandleFunc("GET /v2/tip/stream", func(w http.ResponseWriter, r *http.Request) { s.stream(w, r, s.tips, true) })
	mux.HandleFunc("GET /v2/reorg/stream", func(w http.ResponseWriter, r *http.Request) { s.stream(w, r, s.reorgs, false) })
	mux.HandleFunc("GET /v2/network", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"network":"regtest"}`)) })
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// URL: the base go-chaintracks' client.New takes.
func (s *Tracks) URL() string { return s.srv.URL }

// Close: the server, and every open stream.
func (s *Tracks) Close() {
	s.mu.Lock()
	for ch := range s.tips {
		close(ch)
		delete(s.tips, ch)
	}
	for ch := range s.reorgs {
		close(ch)
		delete(s.reorgs, ch)
	}
	s.mu.Unlock()
	s.srv.CloseClientConnections()
	s.srv.Close()
}

// Put: raw as the header at height; every header above it is dropped (a branch replaces ours from
// there). Nobody is told (Notify does that).
func (s *Tracks) Put(height uint32, raw []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if height == 0 || int(height) > len(s.raws) {
		s.t.Fatalf("chaintest: Put at %d on a chain of height %d", height, len(s.raws)-1)
	}
	s.raws = append(s.raws[:height], append([]byte(nil), raw...))
}

// Height: the tip's height.
func (s *Tracks) Height() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return uint32(len(s.raws) - 1)
}

// Gets: how many /v2/headers requests were served.
func (s *Tracks) Gets() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets
}

// TipHeader: the tip as go-chaintracks' JSON gives it.
func (s *Tracks) TipHeader() *chaintracks.BlockHeader {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.headerAt(uint32(len(s.raws) - 1))
}

func (s *Tracks) headerAt(height uint32) *chaintracks.BlockHeader {
	h, err := block.NewHeaderFromBytes(s.raws[height])
	if err != nil {
		s.t.Errorf("chaintest: the header at %d: %v", height, err)
		return nil
	}
	return &chaintracks.BlockHeader{Header: h, Height: height, Hash: h.Hash()}
}

// Notify: the tip to every tip stream.
func (s *Tracks) Notify() {
	b, _ := json.Marshal(s.TipHeader())
	s.send(s.tips, b)
}

// NotifyReorg: a reorg event (the common ancestor's height, depth) to every reorg stream.
func (s *Tracks) NotifyReorg(ancestor, depth uint32) {
	s.mu.Lock()
	ev := chaintracks.ReorgEvent{CommonAncestor: s.headerAt(ancestor), NewTip: s.headerAt(uint32(len(s.raws) - 1)), Depth: depth}
	s.mu.Unlock()
	b, _ := json.Marshal(ev)
	s.send(s.reorgs, b)
}

func (s *Tracks) send(set map[chan []byte]struct{}, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range set {
		select {
		case ch <- b:
		default:
		}
	}
}

func (s *Tracks) headers(w http.ResponseWriter, r *http.Request) {
	height, err1 := strconv.ParseUint(r.URL.Query().Get("height"), 10, 32)
	count, err2 := strconv.ParseUint(r.URL.Query().Get("count"), 10, 32)
	if err1 != nil || err2 != nil {
		http.Error(w, "height and count", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.gets++
	var out []byte
	for h := height; h < height+count && h < uint64(len(s.raws)); h++ {
		out = append(out, s.raws[h]...)
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(out)
}

func (s *Tracks) tip(w http.ResponseWriter, _ *http.Request) {
	b, _ := json.Marshal(s.TipHeader())
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

func (s *Tracks) stream(w http.ResponseWriter, r *http.Request, set map[chan []byte]struct{}, sendTip bool) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flusher", http.StatusInternalServerError)
		return
	}
	ch := make(chan []byte, 16)
	s.mu.Lock()
	set[ch] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if _, open := set[ch]; open {
			delete(set, ch)
		}
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	if sendTip { // as go-chaintracks' server: the current tip on connect
		b, _ := json.Marshal(s.TipHeader())
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	fl.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case b, ok := <-ch:
			if !ok {
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		}
	}
}
