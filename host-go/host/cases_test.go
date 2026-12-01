package host

// The GH5 cases (plan-go-host-g1-g2.md D "GH5"): fixtures/manager-cases.ts drove the Node host's instance
// manager step by step (fixed keys, a fixed clock, the pinned randomness) and kept each step's result,
// host.db's rows and the log lines, and at the end its store and host.db. Here the Go host runs the same
// steps through its API with the same pins: every result, every row (created_at aside), the lines (as a
// multiset per step; the worker number aside), the fuel ledger (updated_at aside), and every set of the
// store byte for byte (store.WriteBundle), the state pointers with them.
//
//   SKEIN_CASES_DIR=host-go/testdata/gen/manager node --experimental-strip-types --no-warnings \
//     --import ./host-go/fixtures/pin-random.ts host-go/fixtures/manager-cases.ts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/imagesdefault"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/kernel"
	"github.com/shruggr/skein/host-go/kernelwasm"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/store"
)

const casesDir = "../testdata/gen/manager"

type caseFile struct {
	Config struct {
		Key struct {
			Mode string `json:"mode"`
			Hex  string `json:"hex"`
		} `json:"key"`
		Network        string            `json:"network"`
		Defaults       map[string]string `json:"defaults"`
		Origin         string            `json:"origin"`
		InstanceOrigin string            `json:"instanceOrigin"`
		Port           int               `json:"port"`
		RootInstance   string            `json:"rootInstance"`
		FuelPerStep    string            `json:"fuelPerStep"`
		P2P            bool              `json:"p2p"`
	} `json:"config"`
	Steps []struct {
		Op     string          `json:"op"`
		Args   map[string]any  `json:"args"`
		Result json.RawMessage `json:"result"`
		Rows   json.RawMessage `json:"rows"`
		Lines  []string        `json:"lines"`
		Calls  json.RawMessage `json:"calls"`
	} `json:"steps"`
}

var (
	engineOnce sync.Once
	engine     *kernel.Engine
	engineErr  error
)

func testEngine(t *testing.T) *kernel.Engine {
	engineOnce.Do(func() { engine, engineErr = kernel.NewEngine(kernelwasm.Bytes(), kernel.EngineOptions{}) })
	if engineErr != nil {
		t.Fatal(engineErr)
	}
	return engine
}

func TestManagerCases(t *testing.T) {
	ents, err := os.ReadDir(casesDir)
	if err != nil || len(ents) == 0 {
		t.Skip("no cases: run host-go/fixtures/manager-cases.ts (SKEIN_CASES_DIR=host-go/testdata/gen/manager)")
	}
	n := 0
	for _, e := range ents {
		if _, err := os.Stat(filepath.Join(casesDir, e.Name(), "case.json")); err != nil {
			continue
		}
		n++
		name := e.Name()
		t.Run(name, func(t *testing.T) { runCase(t, name, "sqlite") })
		t.Run(name+"/pebble", func(t *testing.T) { runCase(t, name, "pebble") })
	}
	if n == 0 {
		t.Fatal("no case.json under " + casesDir)
	}
}

// run is one case's Go host and what the comparison needs of it.
type run struct {
	t       *testing.T
	name    string
	caseDir string
	home    string
	o       Options
	h       *Host
	ms      int64
	mu      sync.Mutex
	lines   []string
	pending map[string]chan carried
	engine  store.Engine
	db      *hostdb.DB
	alias   string // a pebble spec, read as Node's SQLite spec
	rec     *recorder // GHW (case p2p): the P2P and Sync stand-ins
}

type carried struct {
	o   door.Outcome
	err error
}

// runCase runs one case on the Go host over engine (sqlite, or pebble: the same steps, the same sets —
// host.db's store column and the lines naming it read as the SQLite spec Node's rows hold).
func runCase(t *testing.T, name, engine string) {
	caseDir, _ := filepath.Abs(filepath.Join(casesDir, name))
	b, err := os.ReadFile(filepath.Join(caseDir, "case.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cf caseFile
	if err := json.Unmarshal(b, &cf); err != nil {
		t.Fatal(err)
	}
	r := &run{t: t, name: name, caseDir: caseDir, home: t.TempDir(), pending: map[string]chan carried{}}
	spec := "sqlite:" + filepath.Join(r.home, "store.sqlite")
	if engine == "pebble" {
		spec = "pebble:" + filepath.Join(r.home, "store")
		r.alias = spec
	}
	if r.engine, err = store.Open(spec); err != nil {
		t.Fatal(err)
	}
	defer r.engine.Close()
	if r.db, err = hostdb.Open(filepath.Join(r.home, "host.db"), false); err != nil {
		t.Fatal(err)
	}
	defer r.db.Close()
	k, err := keys.ParseKey(cf.Config.Key.Hex, "the case's key")
	if err != nil {
		t.Fatal(err)
	}
	signer := keys.Master(k)
	if cf.Config.Key.Mode == "one" {
		signer = keys.OneKey(k)
	}
	port := cf.Config.Port
	if port == 0 {
		port = 8100
	}
	r.o = Options{
		DB: r.db, Store: r.engine, Spec: spec, Kernel: testEngine(t), Keys: signer,
		Images:  images.Named(imagesdefault.Source(), filepath.Join(caseDir, "images")),
		Network: cf.Config.Network, Defaults: cf.Config.Defaults, FuelPerStep: cf.Config.FuelPerStep, StatusGrant: true,
		Origin: cf.Config.Origin, InstanceOrigin: cf.Config.InstanceOrigin, Port: port, RootInstance: cf.Config.RootInstance,
		LedgerMs: 3_600_000,
		Now:      func() machine.Stamp { return machine.MsStamp(r.ms) },
		Rand:     newSeedStream("gh5 " + name),
		Log: func(s, l string) {
			r.mu.Lock()
			r.lines = append(r.lines, fmt.Sprintf("[%s] %s", s, l))
			r.mu.Unlock()
			if os.Getenv("VERBOSE") != "" {
				fmt.Printf("  [%s] %s\n", s, l)
			}
		},
	}
	if cf.Config.P2P {
		r.rec = &recorder{fail: map[string]bool{}}
		r.o.P2P, r.o.Sync = r.rec.p2p(), r.rec
	}
	if r.h, err = New(r.o); err != nil {
		t.Fatal(err)
	}
	var allGo, allNode []string
	for i, s := range cf.Steps {
		r.mu.Lock()
		r.lines = nil
		r.mu.Unlock()
		if r.rec != nil {
			r.rec.take()
		}
		res := r.do(s.Op, s.Args)
		if err := r.h.Settled(context.Background()); err != nil {
			t.Fatal(err)
		}
		where := fmt.Sprintf("step %d %s %s", i, s.Op, argsText(s.Args))
		if r.rec != nil {
			r.sameCalls(where+": calls", r.rec.take(), s.Calls)
		}
		same(t, where+": result", r.norm(res), s.Result)
		same(t, where+": rows", r.rows(), s.Rows)
		r.mu.Lock()
		allGo = append(allGo, r.normLines(r.lines)...)
		r.mu.Unlock()
		allNode = append(allNode, s.Lines...)
	}
	// The lines as one multiset for the case: a line Node's settled() did not wait for (the pointer event an
	// install sends, router.ts:1400 — not among what settled() follows) lands in its next step there.
	sameLines(t, "the case's lines", allGo, allNode)
	if err := r.h.Close(); err != nil {
		t.Fatal(err)
	}
	r.compareLedger()
	r.compareStore()
}

func argsText(a map[string]any) string {
	out := map[string]any{}
	for k, v := range a {
		if s, ok := v.(string); ok && len(s) > 40 {
			v = s[:40] + "…"
		}
		out[k] = v
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (r *run) norm(v any) any {
	b, err := json.Marshal(v)
	if err != nil {
		r.t.Fatal(err)
	}
	s := string(b)
	if r.alias != "" {
		s = strings.ReplaceAll(s, r.alias, "sqlite:"+filepath.Join(r.home, "store.sqlite"))
	}
	s = strings.ReplaceAll(s, r.home, "<home>")
	s = strings.ReplaceAll(s, r.caseDir, "<case>")
	return json.RawMessage(s)
}

var (
	reWorker = regexp.MustCompile(` · wasm kernel(, worker \d+)? · `)
	reMs     = regexp.MustCompile(` · [0-9.]+ ms · `) // a step's duration: the kernel's clock
)

func normLine(l string) string {
	return reMs.ReplaceAllString(reWorker.ReplaceAllString(l, " · wasm kernel · "), " · <ms> · ")
}

func (r *run) normLines(ls []string) []string {
	out := make([]string, len(ls))
	for i, l := range ls {
		if r.alias != "" {
			l = strings.ReplaceAll(l, r.alias, "sqlite:"+filepath.Join(r.home, "store.sqlite"))
		}
		l = strings.ReplaceAll(l, r.home, "<home>")
		out[i] = normLine(strings.ReplaceAll(l, r.caseDir, "<case>"))
	}
	return out
}

func same(t *testing.T, where string, got any, want json.RawMessage) {
	t.Helper()
	gb, _ := json.Marshal(got)
	var g, w any
	_ = json.Unmarshal(gb, &g)
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("%s: %v", where, err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\n  go:   %s\n  node: %s", where, cut(string(gb)), cut(string(want)))
	}
}

func sameLines(t *testing.T, where string, got, want []string) {
	t.Helper()
	g := append([]string{}, got...)
	w := make([]string, len(want))
	for i, l := range want {
		w[i] = normLine(l)
	}
	sort.Strings(g)
	sort.Strings(w)
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s: lines\n  go:   %q\n  node: %q", where, g, w)
	}
}

func cut(s string) string {
	if len(s) > 1500 {
		return s[:1500] + "…"
	}
	return s
}

func (r *run) rows() any {
	rows, err := r.db.List("")
	if err != nil {
		r.t.Fatal(err)
	}
	out := []map[string]any{}
	p := func(s *string) any {
		if s == nil {
			return nil
		}
		return *s
	}
	for _, x := range rows {
		out = append(out, map[string]any{
			"handle": x.Handle, "domain": x.Domain, "identity": p(x.Identity), "store": x.Store, "tree": p(x.Tree),
			"source": p(x.Source), "knows": p(x.Knows), "status": x.Status, "topics": p(x.Topics), "libp2p": p(x.Libp2p),
			"announced": p(x.Announced),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["handle"].(string) < out[j]["handle"].(string) })
	return r.norm(out)
}

func str(a map[string]any, k string) string { s, _ := a[k].(string); return s }

func unhex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func decodeMap(t *testing.T, s string) map[string]any {
	v, err := cbor.Decode(unhex(t, s))
	if err != nil {
		t.Fatal(err)
	}
	m, _ := v.(map[string]any)
	return m
}

func errorOf(err error) map[string]any {
	out := map[string]any{"error": err.Error()}
	var r *door.Refused
	if errors.As(err, &r) {
		out["refused"] = map[string]any{"status": r.Answer.Status, "code": nullable(r.Answer.Code), "reason": nullable(r.Answer.Reason)}
	}
	return out
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func answerOf(a machine.Answer) map[string]any {
	return map[string]any{"status": a.Status, "type": nullable(a.Type), "body": hex.EncodeToString(a.Body)}
}

func cidText(b []byte) any {
	if b == nil {
		return nil
	}
	return cbor.CID(b).String()
}

// do runs one step's op on the Go host; its result in the fixture's JSON shape.
func (r *run) do(op string, a map[string]any) any {
	t, h := r.t, r.h
	switch op {
	case "clock":
		r.ms = int64(a["ms"].(float64))
		return nil
	case "start":
		if err := h.Start(context.Background()); err != nil {
			return errorOf(err)
		}
		return nil
	case "restart":
		if err := h.Close(); err != nil {
			return errorOf(err)
		}
		var err error
		if r.rec != nil {
			r.o.P2P = r.rec.p2p() // Node: a new router, a new stand-in (no node yet), the same record
		}
		if r.h, err = New(r.o); err != nil {
			t.Fatal(err)
		}
		if err := r.h.Start(context.Background()); err != nil {
			return errorOf(err)
		}
		return nil
	case "create":
		o := CreateOptions{Image: str(a, "image"), Domain: str(a, "domain")}
		o.Owned, _ = a["owned"].(bool)
		o.NeedsClaim, _ = a["needsClaim"].(bool)
		if v, ok := a["publish"].(bool); ok {
			o.Publish = &v
		}
		if v, ok := a["libp2p"].(bool); ok {
			o.Libp2p = &v
		}
		if c, ok := a["claim"].(string); ok {
			o.Claim = decodeMap(t, c)
		}
		if ts, ok := a["topics"].([]any); ok {
			for _, x := range ts {
				o.Topics = append(o.Topics, x.(string))
			}
		}
		hd, id, url, err := h.CreateInstance(str(a, "handle"), str(a, "owner"), o)
		if err != nil {
			return errorOf(err)
		}
		return map[string]any{"handle": hd, "identity": id, "url": url}
	case "startInstance":
		var topics []string
		if ts, ok := a["topics"].([]any); ok {
			topics = []string{}
			for _, x := range ts {
				topics = append(topics, x.(string))
			}
		}
		url, err := h.StartInstance(str(a, "handle"), topics)
		if err != nil {
			return errorOf(err)
		}
		return map[string]any{"url": url}
	case "stopInstance":
		if err := h.StopInstance(str(a, "handle")); err != nil {
			return errorOf(err)
		}
		return nil
	case "message":
		entry, ans, err := h.MessageLocal(str(a, "handle"), unhex(t, str(a, "record")))
		if err != nil {
			out := errorOf(err)
			if entry != nil {
				out["entry"] = cidText(entry)
				out["answer"] = answerOf(ans)
			}
			return out
		}
		return map[string]any{"entry": cidText(entry), "answer": answerOf(ans)}
	case "admitEvent":
		e, err := h.AdmitEvent(str(a, "handle"), str(a, "name"), decodeMap(t, str(a, "event")))
		if err != nil {
			return errorOf(err)
		}
		return map[string]any{"entry": cidText(e)}
	case "submitBeef":
		v := h.SubmitBeef(str(a, "handle"), str(a, "path"), unhex(t, str(a, "beef")))
		return map[string]any{"verdict": v.Verdict, "reason": nullable(v.Reason), "code": nullable(v.Code), "entry": cidText(v.Entry)}
	case "statusRequest":
		e, err := h.StatusRequest(str(a, "handle"), decodeMap(t, str(a, "body")))
		if err != nil {
			return errorOf(err)
		}
		return map[string]any{"entry": cidText(e)}
	case "offerProof":
		e, err := h.OfferProof(str(a, "handle"), decodeMap(t, str(a, "proof")))
		if err != nil {
			return errorOf(err)
		}
		return map[string]any{"entry": cidText(e)}
	case "takeHeaders":
		var raws [][]byte
		for _, x := range a["raws"].([]any) {
			raws = append(raws, unhex(t, x.(string)))
		}
		if err := h.TakeHeaders(raws, int64(a["at"].(float64))); err != nil {
			return errorOf(err)
		}
		return nil
	case "hostTip":
		tip, err := h.HostTip()
		if err != nil {
			return errorOf(err)
		}
		if tip == nil {
			return nil
		}
		return map[string]any{"root": cidText(tip.Root), "height": tip.Height, "hash": tip.Hash}
	case "findHeader":
		n, ok, err := h.FindHeader(str(a, "hash"))
		if err != nil {
			return errorOf(err)
		}
		if !ok {
			return nil
		}
		return n
	case "holdersOf":
		return h.HoldersOf(str(a, "txid"))
	case "roots":
		return h.Roots(str(a, "handle"))
	case "grants":
		l, err := h.Hydrate(str(a, "handle"))
		if err != nil {
			return errorOf(err)
		}
		out := map[string]any{}
		g, _ := l.Genesis["grants"].(map[string]any)
		for role, ks := range g {
			list := []string{}
			for _, k := range ks.([]any) {
				list = append(list, hex.EncodeToString(k.([]byte)))
			}
			out[role] = list
		}
		return out
	case "events":
		prefix, _ := a["prefix"].(bool)
		rows, err := h.Events(str(a, "handle"), index.EventsQuery{Name: str(a, "name"), Prefix: prefix})
		if err != nil {
			return errorOf(err)
		}
		out := []map[string]any{}
		for _, x := range rows {
			out = append(out, map[string]any{"id": idOf(Place(x.Place)), "event": x.Name})
		}
		return out
	case "logTip":
		l, err := h.Hydrate(str(a, "handle"))
		if err != nil {
			return errorOf(err)
		}
		tip, err := l.Machine.Tip()
		if err != nil {
			return errorOf(err)
		}
		return cbor.CID(tip).String()
	case "carryAsync":
		handle := str(a, "handle")
		before := r.tip(handle)
		ch := make(chan carried, 1)
		r.pending[str(a, "id")] = ch
		rec := decodeMap(t, str(a, "record"))
		done := make(chan struct{})
		go func() {
			o, err := h.Carry(context.Background(), handle, machine.Arrival{Request: rec})
			ch <- carried{o, err}
			close(done)
		}()
		for i := 0; i < 2000; i++ {
			select {
			case <-done:
				return nil
			default:
			}
			if !bytes.Equal(r.tip(handle), before) {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	case "carryWait":
		c := <-r.pending[str(a, "id")]
		if c.err != nil {
			return errorOf(c.err)
		}
		out := map[string]any{"kind": c.o.Kind, "entry": cidText(c.o.Entry), "answer": nil}
		if c.o.Answer != nil {
			out["answer"] = answerOf(*c.o.Answer)
		}
		return out
	}
	if res, ok := r.doP2P(op, a); ok {
		return res
	}
	t.Fatalf("op %s: not known here", op)
	return nil
}

func (r *run) tip(handle string) []byte {
	set, err := r.engine.Set(handle, true)
	if err != nil {
		return nil
	}
	c, _, _ := index.Open(set).Tip()
	return c
}

// compareLedger: host.db's fuel ledger, Node's and Go's (updated_at aside).
func (r *run) compareLedger() {
	node, err := hostdb.Open(filepath.Join(r.caseDir, "host.db"), true)
	if err != nil {
		r.t.Fatal(err)
	}
	defer node.Close()
	strip := func(ls []hostdb.Ledger) []hostdb.Ledger {
		for i := range ls {
			ls[i].UpdatedAt = ""
		}
		return ls
	}
	nl, err := node.Ledger("")
	if err != nil {
		r.t.Fatal(err)
	}
	gl, err := r.db.Ledger("")
	if err != nil {
		r.t.Fatal(err)
	}
	if !reflect.DeepEqual(strip(gl), strip(nl)) {
		r.t.Errorf("ledger:\n  go:   %+v\n  node: %+v", gl, nl)
	}
}

// compareStore: every set of the two stores, byte for byte (WriteBundle: blocks and pointers).
func (r *run) compareStore() {
	nodeFile := filepath.Join(r.caseDir, "store.sqlite")
	var nodeSets []string
	var ne store.Engine
	if _, err := os.Stat(nodeFile); err == nil {
		cp := filepath.Join(r.t.TempDir(), "node.sqlite")
		b, err := os.ReadFile(nodeFile)
		if err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(cp, b, 0o600); err != nil {
			r.t.Fatal(err)
		}
		if ne, err = store.Open("sqlite:" + cp); err != nil {
			r.t.Fatal(err)
		}
		defer ne.Close()
		if nodeSets, err = ne.Sets(); err != nil {
			r.t.Fatal(err)
		}
	}
	goSets, err := r.engine.Sets()
	if err != nil {
		r.t.Fatal(err)
	}
	if !reflect.DeepEqual(goSets, nodeSets) && !(len(goSets) == 0 && len(nodeSets) == 0) {
		r.t.Errorf("sets: go %q, node %q", goSets, nodeSets)
	}
	for _, s := range nodeSets {
		nb, err := store.WriteBundle(ne, s)
		if err != nil {
			r.t.Fatal(err)
		}
		gb, err := store.WriteBundle(r.engine, s)
		if err != nil {
			r.t.Fatal(err)
		}
		if !bytes.Equal(nb, gb) {
			r.t.Errorf("set %s: the bundles differ (go %d bytes, node %d)", s, len(gb), len(nb))
		} else {
			r.t.Logf("set %s: %d bytes, equal", s, len(gb))
		}
	}
}

// seedStream is fixtures/pin-random.ts's stream: SHA-256(seed ‖ u64be(i)), i = 0, 1, …, in order.
type seedStream struct {
	seed    []byte
	counter uint64
	pool    []byte
}

func newSeedStream(seed string) io.Reader { return &seedStream{seed: []byte(seed)} }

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
