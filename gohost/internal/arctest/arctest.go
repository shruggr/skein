// Package arctest is a stand-in Arcade (github.com/bsv-blockchain/broadcaster) over httptest for the
// host's tests: its API listener (POST /tx, GET /tx/:txid) and its separate status-stream listener
// (GET /events?callbackToken=, Server-Sent Events with Last-Event-ID). Written from Arcade's wire
// (services/api_server/handlers.go handleSubmitTransaction, respondSubmitError, rejectAtIntake,
// handleGetTransaction; services/sse/manager.go buildStatusFrame; models/transaction.go), not from
// any earlier host's fake. The test says what the network did (Mined, Reject) and how a post is
// answered (Answer). Test code only.
package arctest

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

// An answer to a POST /tx.
type Answer int

const (
	// Accept: 202 RECEIVED (a known txid: 202 with its current status), the status stored, RECEIVED
	// on the stream.
	Accept Answer = iota
	// Busy: 503 {error} with Retry-After: 1 (Arcade's backpressure): nothing stored.
	Busy
	// NotFinal: 400 with ARC code 476 (Arcade's finality gate): nothing stored, nothing on the stream.
	NotFinal
	// Invalid: 400 with ARC code 461 (a validator failure): a REJECTED row stored and REJECTED on the
	// stream.
	Invalid
)

// Status: a stored status (Arcade's models.TransactionStatus, the fields read here).
type Status struct {
	Txid        string `json:"txid"`
	TxStatus    string `json:"txStatus"`
	StatusCode  int    `json:"status,omitempty"`
	Timestamp   string `json:"timestamp"`
	BlockHash   string `json:"blockHash,omitempty"`
	BlockHeight uint64 `json:"blockHeight,omitempty"`
	MerklePath  string `json:"merklePath,omitempty"`
	ExtraInfo   string `json:"extraInfo,omitempty"`
}

type event struct {
	id    int64
	token string
	data  []byte
}

// Post: one POST /tx as received.
type Post struct {
	Txid  string
	Token string
	EF    bool   // the body's transaction was in Extended Format
	Raw   []byte // the bytes of the rawTx
	Code  int    // the HTTP status answered
}

// Arcade: the stand-in. API and Events are its two listeners.
type Arcade struct {
	API    *httptest.Server
	Events *httptest.Server

	mu       sync.Mutex
	statuses map[string]*Status
	tokens   map[string]string // txid → the token it was submitted under
	answers  map[string]Answer
	posts    []Post
	events   []event
	subs     map[chan event]string
	drop     int
	clock    int64
}

// New: both listeners started; closed at the test's end.
func New(t testing.TB) *Arcade {
	a := &Arcade{statuses: map[string]*Status{}, tokens: map[string]string{}, answers: map[string]Answer{}, subs: map[chan event]string{}}
	api := http.NewServeMux()
	api.HandleFunc("POST /tx", a.submit)
	api.HandleFunc("GET /tx/{txid}", a.get)
	a.API = httptest.NewServer(api)
	ev := http.NewServeMux()
	ev.HandleFunc("GET /events", a.stream)
	a.Events = httptest.NewServer(ev)
	t.Cleanup(func() {
		a.mu.Lock()
		for ch := range a.subs {
			close(ch)
			delete(a.subs, ch)
		}
		a.mu.Unlock()
		a.Events.CloseClientConnections()
		a.Events.Close()
		a.API.Close()
	})
	return a
}

// Answer: how the next posts of txid are answered (Accept by default).
func (a *Arcade) Answer(txid string, ans Answer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.answers[txid] = ans
}

// Posts: every POST /tx received, in order.
func (a *Arcade) Posts() []Post {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Post(nil), a.posts...)
}

// PostsOf: the posts of txid.
func (a *Arcade) PostsOf(txid string) []Post {
	var out []Post
	for _, p := range a.Posts() {
		if p.Txid == txid {
			out = append(out, p)
		}
	}
	return out
}

// Drop: the next n published events are lost (never streamed, never replayed); the stored status
// still changes.
func (a *Arcade) Drop(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.drop += n
}

// Mined: txid MINED in a block at height, with its merkle path (BRC-74 bytes); extraInfo as Arcade
// sends it ("reorg_reanchor" for a re-anchor after a reorg, else "").
func (a *Arcade) Mined(txid string, path []byte, height uint32, extraInfo string) {
	a.set(txid, func(s *Status) {
		s.TxStatus, s.MerklePath, s.BlockHeight, s.ExtraInfo = "MINED", hex.EncodeToString(path), uint64(height), extraInfo
	})
}

// Reject: txid REJECTED by the network (on the stream, as Arcade's propagation does).
func (a *Arcade) Reject(txid string) {
	a.set(txid, func(s *Status) { s.TxStatus, s.StatusCode, s.ExtraInfo = "REJECTED", 461, "rejected by the network" })
}

// StatusOf: txid's stored status (nil: none).
func (a *Arcade) StatusOf(txid string) *Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.statuses[txid]; s != nil {
		c := *s
		return &c
	}
	return nil
}

func (a *Arcade) set(txid string, f func(*Status)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.statuses[txid]
	if s == nil {
		s = &Status{Txid: txid}
		a.statuses[txid] = s
	}
	f(s)
	a.publishLocked(txid, s)
}

// publishLocked: the status on the stream of the token txid was submitted under (none: nowhere).
func (a *Arcade) publishLocked(txid string, s *Status) {
	a.clock = max(a.clock+1, time.Now().UnixNano())
	s.Timestamp = time.Unix(0, a.clock).UTC().Format(time.RFC3339Nano)
	if a.drop > 0 {
		a.drop--
		return
	}
	data, _ := json.Marshal(s)
	ev := event{id: a.clock, token: a.tokens[txid], data: data}
	a.events = append(a.events, ev)
	for ch, tok := range a.subs {
		if tok == ev.token {
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// submit: POST /tx — the JSON {rawTx: hex} body go-sdk's ARC client sends (octet-stream and
// text/plain taken too, as Arcade takes them).
func (a *Arcade) submit(w http.ResponseWriter, r *http.Request) {
	var raw []byte
	ct := r.Header.Get("Content-Type")
	var body bytes.Buffer
	body.ReadFrom(r.Body)
	switch {
	case strings.Contains(ct, "octet-stream"):
		raw = body.Bytes()
	case strings.Contains(ct, "text/plain"):
		raw, _ = hex.DecodeString(strings.TrimSpace(body.String()))
	default:
		var req struct {
			RawTx string `json:"rawTx"`
		}
		if json.Unmarshal(body.Bytes(), &req) != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request"})
			return
		}
		raw, _ = hex.DecodeString(req.RawTx)
	}
	tx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil || len(raw) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "failed to parse transaction"})
		return
	}
	txid := tx.TxID().String()
	token := r.Header.Get("X-CallbackToken")
	ef := len(raw) > 10 && bytes.Equal(raw[4:10], []byte{0, 0, 0, 0, 0, 0xef})
	a.mu.Lock()
	defer a.mu.Unlock()
	p := Post{Txid: txid, Token: token, EF: ef, Raw: raw}
	defer func() { a.posts = append(a.posts, p) }()
	switch a.answers[txid] {
	case Busy:
		p.Code = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "1")
		writeJSON(w, p.Code, map[string]any{"error": "service overloaded, retry shortly"})
		return
	case NotFinal:
		p.Code = http.StatusBadRequest
		writeJSON(w, p.Code, map[string]any{"error": "transaction failed validation", "txid": txid, "reason": "not final",
			"status": 476, "title": "Not final", "detail": "transaction is not final", "type": "https://arc.bitcoinsv.com/errors/476"})
		return
	case Invalid:
		p.Code = http.StatusBadRequest
		if token != "" {
			a.tokens[txid] = token
		}
		s := &Status{Txid: txid, TxStatus: "REJECTED", StatusCode: 461, ExtraInfo: "script failed"}
		a.statuses[txid] = s
		a.publishLocked(txid, s)
		writeJSON(w, p.Code, map[string]any{"error": "transaction failed validation", "txid": txid, "reason": "script failed",
			"status": 461, "title": "Malformed transaction", "detail": "script failed", "type": "https://arc.bitcoinsv.com/errors/461"})
		return
	}
	p.Code = http.StatusAccepted
	if token != "" {
		a.tokens[txid] = token
	}
	if s := a.statuses[txid]; s != nil {
		writeJSON(w, p.Code, map[string]any{"txid": txid, "status": 202, "txStatus": s.TxStatus})
		return
	}
	s := &Status{Txid: txid, TxStatus: "RECEIVED"}
	a.statuses[txid] = s
	a.publishLocked(txid, s)
	writeJSON(w, p.Code, map[string]any{"txid": txid, "status": 202, "txStatus": "RECEIVED"})
}

// get: GET /tx/:txid — the stored status, or 404.
func (a *Arcade) get(w http.ResponseWriter, r *http.Request) {
	s := a.StatusOf(r.PathValue("txid"))
	if s == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "transaction not found"})
		return
	}
	writeJSON(w, http.StatusOK, s)
}

// stream: GET /events?callbackToken= — the token's events after Last-Event-ID (all of them with
// none), then live ones, as `id: <ns>\nevent: status\ndata: <json>\n\n` frames.
func (a *Arcade) stream(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("callbackToken")
	after, _ := strconv.ParseInt(r.Header.Get("Last-Event-ID"), 10, 64)
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	ch := make(chan event, 256)
	a.mu.Lock()
	var replay []event
	for _, e := range a.events {
		if e.token == token && e.id > after {
			replay = append(replay, e)
		}
	}
	a.subs[ch] = token
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		if _, ok := a.subs[ch]; ok {
			delete(a.subs, ch)
		}
		a.mu.Unlock()
	}()
	write := func(e event) bool {
		if _, err := fmt.Fprintf(w, "id: %d\nevent: status\ndata: %s\n\n", e.id, e.data); err != nil {
			return false
		}
		if fl != nil {
			fl.Flush()
		}
		return true
	}
	for _, e := range replay {
		if !write(e) {
			return
		}
		after = e.id
	}
	if fl != nil {
		fl.Flush()
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case e, ok := <-ch:
			if !ok {
				return
			}
			if e.id > after && !write(e) {
				return
			}
		}
	}
}
