// gohost is milestone G1's Go fixture host (plan-go-host-g1-g2.md G1): the composed Go host (package compose) over
// the config the Node fixture host reads (itest/config.json), with the two pins only a test sets — the clock
// (host.Options.Now: the value the fixture's control port sets) and the randomness (host.Options.Rand: the
// stream fixtures/pin-random.ts gives the Node process, SHA-256(seed ‖ u64be(i)), seed SKEIN_TEST_SEED) — and
// on first start the config's instances created (CreateInstance(handle, owner, {Image, Owned: true})).
// Milestone G2: the config's `defaults` (a new genesis's), and the chain services from the environment as
// skein-host reads them — SKEIN_ARC_URL / SKEIN_ARC_TOKEN / SKEIN_ARC_EVENTS_URL / SKEIN_ARC_CALLBACK_URL (the
// broadcaster, REMOTE: broadcast.FromVars; none unless SKEIN_ARC_URL is set, so no network's default Arcade is
// ever dialled) and SKEIN_HEADERS_URL (the header source, REMOTE).
//
//	gohost serve <config.json> <home> <port> <control port> <images dir> <sqlite|pebble>
//	gohost dump <store spec> <set> …        the sets as the Go index reader reads them (JSON on stdout)
//
// The fixture's own control port (127.0.0.1), as itest/nodehost.ts: GET /ready, POST /clock?ms=N,
// POST /settled, POST /stop, GET /tip?h=<handle>; G2: GET /chaintip (the host chain's tip), GET /holders?tx=
// (the holder map), GET /state?h= (the set's committed state: its log tip, the entry count, the heads).
package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/broadcast"
	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/compose"
	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/store"
)

type config struct {
	Keys      map[string]string `json:"keys"`
	T0        int64             `json:"t0"`
	Network   string            `json:"network"`
	Defaults  map[string]string `json:"defaults"`
	Status    bool              `json:"statusGrant"`
	IdleMs    int64             `json:"idleMs"`
	LedgerMs  int64             `json:"ledgerMs"`
	Bind      []string          `json:"bind"`
	Instances []struct {
		Handle string `json:"handle"`
		Image  string `json:"image"`
	} `json:"instances"`
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: gohost serve <config.json> <home> <port> <control port> <images dir> <sqlite|pebble> | gohost dump <spec> <set> …")
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = serve(os.Args[2:])
	case "dump":
		err = dump(os.Args[2:])
	default:
		err = errors.New("serve | dump")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gohost:", err)
		os.Exit(1)
	}
}

// seedStream is fixtures/pin-random.ts's stream: SHA-256(seed ‖ u64be(i)) for i = 0, 1, …, consumed in order.
type seedStream struct {
	seed    []byte
	counter uint64
	pool    []byte
}

func (s *seedStream) Read(p []byte) (int, error) {
	for len(s.pool) < len(p) {
		var c [8]byte
		binary.BigEndian.PutUint64(c[:], s.counter)
		s.counter++
		h := sha256.Sum256(append(append([]byte{}, s.seed...), c[:]...))
		s.pool = append(s.pool, h[:]...)
	}
	n := copy(p, s.pool)
	s.pool = s.pool[n:]
	return n, nil
}

func key(hexText string) (*ec.PrivateKey, error) { return ec.PrivateKeyFromHex(hexText) }

func serve(args []string) error {
	if len(args) != 6 {
		return errors.New("serve <config.json> <home> <port> <control port> <images dir> <sqlite|pebble>")
	}
	b, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	var cfg config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return err
	}
	home, err := filepath.Abs(args[1])
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(args[2])
	if err != nil {
		return err
	}
	controlPort, err := strconv.Atoi(args[3])
	if err != nil {
		return err
	}
	imagesDir, err := filepath.Abs(args[4])
	if err != nil {
		return err
	}
	var spec string
	switch args[5] {
	case "sqlite":
		spec = "sqlite:" + filepath.Join(home, "store.sqlite")
	case "pebble":
		spec = "pebble:" + filepath.Join(home, "store.pebble")
	default:
		return errors.New("the engine: sqlite | pebble")
	}
	master, err := key(cfg.Keys["master"])
	if err != nil {
		return err
	}
	ownerKey, err := key(cfg.Keys["owner"])
	if err != nil {
		return err
	}
	owner := hex.EncodeToString(ownerKey.PubKey().Compressed())
	seed := os.Getenv("SKEIN_TEST_SEED")
	if seed == "" {
		seed = "skein"
	}
	var ms atomic.Int64
	ms.Store(cfg.T0)
	verbose := os.Getenv("VERBOSE") != ""
	var arc *broadcast.Config
	if os.Getenv("SKEIN_ARC_URL") != "" {
		vars := map[string]string{"SKEIN_NETWORK": cfg.Network}
		for _, k := range []string{"SKEIN_ARC_URL", "SKEIN_ARC_TOKEN", "SKEIN_ARC_EVENTS_URL", "SKEIN_ARC_CALLBACK_URL"} {
			vars[k] = os.Getenv(k)
		}
		if arc, err = broadcast.FromVars(vars, home, nil, nil); err != nil {
			return err
		}
	}
	h, err := compose.Open(compose.Config{
		Home: home, Store: spec, Keys: keys.Master(master), ImagesDir: imagesDir,
		Network: cfg.Network, Defaults: cfg.Defaults, StatusGrant: cfg.Status, Port: port, Bind: cfg.Bind,
		Arc: arc, HeadersURL: os.Getenv("SKEIN_HEADERS_URL"),
		IdleMs: cfg.IdleMs, LedgerMs: cfg.LedgerMs,
		Now:  func() machine.Stamp { return machine.MsStamp(ms.Load()) },
		Rand: &seedStream{seed: []byte(seed)},
		Log: func(s, l string) {
			if verbose {
				fmt.Printf("[%s] %s\n", s, l)
			}
		},
	})
	if err != nil {
		return err
	}
	if err := h.Serve(context.Background()); err != nil {
		h.Close()
		return err
	}
	created := map[string]any{}
	for _, i := range cfg.Instances {
		if _, ok := h.Row(i.Handle); ok {
			created[i.Handle] = nil
			continue
		}
		hd, id, url, err := h.CreateInstance(i.Handle, owner, host.CreateOptions{Image: i.Image, Owned: true})
		if err != nil {
			created[i.Handle] = map[string]any{"error": err.Error()}
			continue
		}
		created[i.Handle] = map[string]any{"handle": hd, "identity": id, "url": url}
	}
	if err := h.Settled(context.Background()); err != nil {
		return err
	}

	done := make(chan struct{})
	var stopOnce sync.Once
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, r *http.Request) { reply(w, map[string]any{"created": created}) })
	mux.HandleFunc("POST /clock", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.ParseInt(r.URL.Query().Get("ms"), 10, 64)
		if err != nil {
			w.WriteHeader(400)
			reply(w, map[string]any{"error": err.Error()})
			return
		}
		ms.Store(n)
		reply(w, map[string]any{"ms": n})
	})
	mux.HandleFunc("POST /settled", func(w http.ResponseWriter, r *http.Request) {
		if err := h.Settled(r.Context()); err != nil {
			w.WriteHeader(500)
			reply(w, map[string]any{"error": err.Error()})
			return
		}
		reply(w, map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /tip", func(w http.ResponseWriter, r *http.Request) {
		l, err := h.Hydrate(r.URL.Query().Get("h"))
		if err != nil {
			w.WriteHeader(500)
			reply(w, map[string]any{"error": err.Error()})
			return
		}
		tip, err := l.Machine.Tip()
		if err != nil {
			w.WriteHeader(500)
			reply(w, map[string]any{"error": err.Error()})
			return
		}
		t := ""
		if tip != nil {
			t = cbor.CID(tip).String()
		}
		reply(w, map[string]any{"tip": t})
	})
	mux.HandleFunc("GET /chaintip", func(w http.ResponseWriter, r *http.Request) {
		t, err := h.HostTip()
		if err != nil {
			w.WriteHeader(500)
			reply(w, map[string]any{"error": err.Error()})
			return
		}
		if t == nil {
			reply(w, map[string]any{"tip": nil})
			return
		}
		reply(w, map[string]any{"tip": map[string]any{"height": t.Height, "hash": t.Hash}})
	})
	mux.HandleFunc("GET /holders", func(w http.ResponseWriter, r *http.Request) {
		hs := h.HoldersOf(r.URL.Query().Get("tx"))
		if hs == nil {
			hs = []string{}
		}
		reply(w, map[string]any{"holders": hs})
	})
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, r *http.Request) {
		st, err := stateOf(h.Store, r.URL.Query().Get("h"))
		if err != nil {
			w.WriteHeader(500)
			reply(w, map[string]any{"error": err.Error()})
			return
		}
		reply(w, st)
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, r *http.Request) {
		var err error
		stopOnce.Do(func() { err = h.Close(); close(done) })
		if err != nil {
			reply(w, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		reply(w, map[string]any{"ok": true})
	})
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(controlPort)))
	if err != nil {
		h.Close()
		return err
	}
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	fmt.Println("ready")
	<-done
	time.Sleep(50 * time.Millisecond) // the stop's answer written
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	return nil
}

// stateOf: a set's committed state as the index reader reads it — the log's tip, the number of entries, the
// heads (name → root CID).
func stateOf(e store.Engine, name string) (map[string]any, error) {
	s, err := e.Set(name, true)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"tip": "", "entries": 0, "heads": map[string]string{}}
	if _, ok, err := s.Pointer(index.Pointer); err != nil || !ok {
		return out, err
	}
	r := index.Open(s)
	if t, ok, err := r.Tip(); err != nil {
		return nil, err
	} else if ok {
		out["tip"] = cbor.CID(t).String()
	}
	log, err := r.Log()
	if err != nil {
		return nil, err
	}
	out["entries"] = len(log)
	heads, err := r.Heads()
	if err != nil {
		return nil, err
	}
	hs := map[string]string{}
	for k, v := range heads {
		hs[k] = cbor.CID(v).String()
	}
	out["heads"] = hs
	return out, nil
}

type setDump struct {
	State  string            `json:"state"`
	Tip    string            `json:"tip"`
	Log    []entryDump       `json:"log"`
	Heads  map[string]string `json:"heads"`
	Events []eventDump       `json:"events"`
	Bundle string            `json:"bundle"` // sha256 of store.WriteBundle (the set's blocks + the chain set's, and its pointers)
}
type entryDump struct {
	N   int64  `json:"n"`
	CID string `json:"cid"`
}
type eventDump struct {
	Name   string `json:"name"`
	Place  string `json:"place"`
	Record string `json:"record"`
}

// dump: each named set as the Go index reader reads it.
func dump(args []string) error {
	if len(args) < 2 {
		return errors.New("dump <spec> <set> …")
	}
	e, err := store.Open(args[0])
	if err != nil {
		return err
	}
	defer e.Close()
	out := map[string]*setDump{}
	for _, name := range args[1:] {
		s, err := e.Set(name, true)
		if err != nil {
			return err
		}
		d := &setDump{Heads: map[string]string{}, Log: []entryDump{}, Events: []eventDump{}}
		p, ok, err := s.Pointer(index.Pointer)
		if err != nil {
			return err
		}
		if !ok {
			out[name] = nil
			continue
		}
		d.State = cbor.CID(p).String()
		r := index.Open(s)
		if t, ok, err := r.Tip(); err != nil {
			return err
		} else if ok {
			d.Tip = cbor.CID(t).String()
		}
		log, err := r.Log()
		if err != nil {
			return err
		}
		for _, x := range log {
			d.Log = append(d.Log, entryDump{N: x.N, CID: cbor.CID(x.CID).String()})
		}
		heads, err := r.Heads()
		if err != nil {
			return err
		}
		for k, v := range heads {
			d.Heads[k] = cbor.CID(v).String()
		}
		evs, err := r.Events(index.EventsQuery{Prefix: true})
		if err != nil {
			return err
		}
		for _, x := range evs {
			d.Events = append(d.Events, eventDump{Name: x.Name, Place: fmt.Sprintf("%d.%d.%s", x.Place.S, x.Place.I, cbor.CID(x.Place.Thread)), Record: cbor.CID(x.Record).String()})
		}
		b, err := store.WriteBundle(e, name)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		d.Bundle = hex.EncodeToString(sum[:])
		out[name] = d
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	return enc.Encode(out)
}

var _ io.Reader = (*seedStream)(nil)
