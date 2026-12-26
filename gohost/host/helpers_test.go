package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/chain"
	chainstatus "github.com/shruggr/skein/gohost/chain/status"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/follow"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The repository root (gohost/host → ..).
var root = filepath.Join("..", "..")

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// identity: the identity key h's wallet answers as (the test app's genesis states it: the key the
// kernel verifies a default-door signature toward h with and signs h's handshake with).
func (v *env) identity(h string) []byte {
	v.t.Helper()
	id, err := v.h.Keys().Identity(h)
	if err != nil {
		v.t.Fatal(err)
	}
	return id
}

// eachBackend: f on every engine backend of this build (wazero; + wasmtime under the tag).
func eachBackend(t *testing.T, f func(t *testing.T, b enginetest.Backend)) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) { f(t, b) })
	}
}

// image: a folder images/default's etc/ + etc/apps.json installing the app folders (absolute), in
// order.
func image(t testing.TB, apps ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "image")
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"config.json", "routes.json"} {
		b, err := os.ReadFile(filepath.Join(root, "images", "default", "etc", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "etc", f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	install := make([]string, len(apps))
	for i, app := range apps {
		abs, err := filepath.Abs(app)
		if err != nil {
			t.Fatal(err)
		}
		install[i] = abs
	}
	b, err := json.Marshal(map[string]any{"install": install})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", "apps.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// recorder: a durable service on the instances' follow facts chain/tx/<txid> (as the broadcaster): a
// follow fact saved whose value is not the zero hash, of a transaction the chain holds no proof of,
// is kept with each unproven ancestor the chain holds (walked through the chain's transactions), each
// transaction once — the broadcaster's one row per transaction (never blocks). The chain is the
// running host's: a service is told from the host's start, the env's host is set when Start returns.
type recorder struct {
	mu   sync.Mutex
	cond *sync.Cond
	h    *Host
	got  []chainhash.Hash
	seen map[chainhash.Hash]bool
	err  error
}

func newRecorder() *recorder {
	r := &recorder{seen: map[chainhash.Hash]bool{}}
	r.cond = sync.NewCond(&r.mu)
	return r
}

// host: the running host (set by env.start, cleared by env.stop), waited for.
func (r *recorder) host() *Host {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.h == nil {
		r.cond.Wait()
	}
	return r.h
}

func (r *recorder) set(h *Host) {
	r.mu.Lock()
	r.h = h
	r.mu.Unlock()
	r.cond.Broadcast()
}

func (r *recorder) service() tell.Service {
	return tell.Service{Name: "recorder", Durable: true, Patterns: []tell.Pattern{{Prefix: store.ChainTxPrefix}},
		Handle: func(w *tell.Work) {
			h := r.host()
			for _, f := range w.Facts {
				if err := r.take(h, f); err != nil {
					r.mu.Lock()
					r.err = errors.Join(r.err, err)
					r.mu.Unlock()
				}
			}
			w.Done()
		}}
}

func (r *recorder) take(h *Host, f store.Fact) error {
	t, ok := strings.CutPrefix(f.Name, store.ChainTxPrefix)
	if !ok {
		return nil
	}
	id, err := chainhash.NewHashFromHex(t)
	if err != nil {
		return nil
	}
	c, err := store.FactCID(h.Store(), f)
	if err != nil || chain.IsZero(c) {
		return err
	}
	var walk func(id chainhash.Hash) error
	walk = func(id chainhash.Hash) error {
		proven, err := h.Chain().Proven(context.Background(), id)
		if err != nil || proven {
			return err
		}
		tx, err := h.Chain().Tx(context.Background(), id)
		if errors.Is(err, chain.ErrUnknown) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, in := range tx.Inputs {
			if in.SourceTransaction != nil {
				if err := walk(*in.SourceTXID); err != nil {
					return err
				}
			}
		}
		r.mu.Lock()
		if !r.seen[id] {
			r.seen[id] = true
			r.got = append(r.got, id)
		}
		r.mu.Unlock()
		return nil
	}
	return walk(*id)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

// settled: every save made so far, and every save those caused, handled by the services that act on
// an instance's saves — the chain-status service (its messages entered and written), the due
// service (the handler steps they made due) and the delivery service: their progress at the store's
// Low() as it is when they are read, so a save one of them made meanwhile is waited for too.
func (v *env) settled() {
	v.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		low := v.h.Store().Low()
		if v.h.Tool().Progress(chainstatus.Name) >= low && v.h.Tool().Progress(due.Name) >= low && v.h.Tool().Progress(follow.Name) >= low && v.h.Store().Low() == low {
			return
		}
		if time.Now().After(deadline) {
			v.t.Fatalf("not settled: Low %d, chain-status %d, due %d, follow %d", low, v.h.Tool().Progress(chainstatus.Name), v.h.Tool().Progress(due.Name), v.h.Tool().Progress(follow.Name))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// recorded: what the recorder kept once it handled every save made so far (its progress at the
// store's Low() as it was at the call).
func (v *env) recorded() int {
	v.t.Helper()
	low := v.h.Store().Low()
	deadline := time.Now().Add(10 * time.Second)
	for v.h.Tool().Progress("recorder") < low {
		if time.Now().After(deadline) {
			v.t.Fatalf("the recorder's progress %d below %d", v.h.Tool().Progress("recorder"), low)
		}
		time.Sleep(5 * time.Millisecond)
	}
	v.rec.mu.Lock()
	err := v.rec.err
	v.rec.mu.Unlock()
	if err != nil {
		v.t.Fatalf("the recorder: %v", err)
	}
	return v.rec.count()
}

// env: a started host in a temp home.
type env struct {
	t     testing.TB
	h     *Host
	cfg   Config
	rec   *recorder
	chain *chaintest.Chain
	base  string
	// started: the instances this env made and started: as a product's program it starts them again at
	// each start (after a restart nothing runs until the program starts it).
	started []string
}

type opt struct {
	answerWait time.Duration
	reqTimeout time.Duration // Config.RequestTimeout (0: the host's)
	home       string
	listen     string
	log        *slog.Logger      // nil → quiet
	services   []tell.Service    // Config.Services (a product's)
	hostNames  map[string]string // Config.HostNames (H2)
	dflt       string            // Config.DefaultInstance (K3)
	keyName    string            // Config.KeyName (a shared host's one name)
	images     map[string]string // Config.Images (the images a create may name)
	hostInst   string            // Config.HostInstance
	facts      bool              // Config.Facts
}

func newEnv(t testing.TB, b enginetest.Backend, o opt) *env {
	t.Helper()
	home := o.home
	if home == "" {
		home = filepath.Join(t.TempDir(), "home")
	}
	listen := o.listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	v := &env{t: t, rec: newRecorder(), chain: chaintest.New(t)}
	log := o.log
	if log == nil {
		log = quiet
	}
	v.cfg = Config{Home: home, Network: Regtest, Listen: listen, Runtime: b.New, Kernels: 4, Log: log,
		Services: append([]tell.Service{v.rec.service()}, o.services...), AnswerWait: o.answerWait, RequestTimeout: o.reqTimeout, HostNames: o.hostNames, DefaultInstance: o.dflt, KeyName: o.keyName,
		Images: o.images, HostInstance: o.hostInst, Facts: o.facts}
	v.start()
	t.Cleanup(func() { v.stop() })
	return v
}

func (v *env) start() {
	v.t.Helper()
	h, err := Start(context.Background(), v.cfg)
	if err != nil {
		v.t.Fatal(err)
	}
	v.h = h
	v.rec.set(h)
	v.base = "http://" + h.Addr().String()
	for _, hd := range v.started {
		if err := h.StartInstance(context.Background(), hd); err != nil {
			v.t.Fatal(err)
		}
	}
}

func (v *env) stop() {
	if v.h == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := v.h.Stop(ctx); err != nil {
		v.t.Errorf("stop: %v", err)
	}
	v.rec.set(nil)
	v.h = nil
}

// overlay: an overlay instance h (the chain app installed first, then the overlay) made through the
// Maker and set up (setUpDemo).
func (v *env) overlay(h string) {
	v.t.Helper()
	if _, err := v.h.Maker().Create(context.Background(), h, image(v.t, appCopy(v.t, fixture.Chain(), "chain"), apptest.Overlay(v.t))); err != nil {
		v.t.Fatal(err)
	}
	v.started = append(v.started, h)
	setUpDemo(v.t, v.h, h)
}

// overlayGuest: as overlay, with the test app guest (apptest.OverlayGuest) installed beside the
// overlay app, and root's registrations of the demo's and of guest's topic and lookup service.
func (v *env) overlayGuest(h string) {
	v.t.Helper()
	if _, err := v.h.Maker().Create(context.Background(), h, image(v.t, appCopy(v.t, fixture.Chain(), "chain"), apptest.Overlay(v.t), apptest.OverlayGuest(v.t))); err != nil {
		v.t.Fatal(err)
	}
	v.started = append(v.started, h)
	setUp(v.t, v.h, h, append(append([]apptest.Registration{}, apptest.DemoRegistrations...), apptest.GuestRegistrations...))
}

// overlayInside: as overlay, with the fixture app inside (fixture.Inside) installed after the overlay
// app: its row /inside/take hands a BEEF's transactions on to a route of the instance from a step.
func (v *env) overlayInside(h string) {
	v.t.Helper()
	if _, err := v.h.Maker().Create(context.Background(), h, image(v.t, appCopy(v.t, fixture.Chain(), "chain"), apptest.Overlay(v.t), appCopy(v.t, fixture.Inside(), "inside"))); err != nil {
		v.t.Fatal(err)
	}
	v.started = append(v.started, h)
	setUpDemo(v.t, v.h, h)
}

// overlayOpns: an OpNS instance h: the chain app, the overlay app and the OpNS app (apptest.OpNS)
// installed, and root's registrations of tm_opns and ls_opns (apptest.OpnsRegistrations).
func (v *env) overlayOpns(h string) {
	v.t.Helper()
	if _, err := v.h.Maker().Create(context.Background(), h, image(v.t, appCopy(v.t, fixture.Chain(), "chain"), apptest.Overlay(v.t), apptest.OpNS(v.t))); err != nil {
		v.t.Fatal(err)
	}
	v.started = append(v.started, h)
	setUp(v.t, v.h, h, apptest.OpnsRegistrations)
}

// latestRecord: the record of h's latest fact `name` (false: none).
func (v *env) latestRecord(h, name string) (map[string]any, bool) {
	v.t.Helper()
	var out map[string]any
	if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
		f, ok, err := store.Latest(s, name)
		if err != nil || !ok {
			return err
		}
		out = getMap(v.t, s, f.Record)
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out, out != nil
}

// setUpDemo: the demo overlay instance h set up as a product's set-up does it (skein-overlay serves
// only what root registered): claimed by a test key, its demo topics and lookup registered, each a
// BRC-104 request handed in as the HTTP carrier hands it.
func setUpDemo(t testing.TB, hst *Host, h string) {
	t.Helper()
	setUp(t, hst, h, apptest.DemoRegistrations)
}

// setUp: the overlay instance h claimed by a test key and regs registered (setUpDemo).
func setUp(t testing.TB, hst *Host, h string, regs []apptest.Registration) {
	t.Helper()
	id, err := hst.Keys().Identity(h)
	if err != nil {
		t.Fatal(err)
	}
	send := func(path string, hs map[string]string, body []byte) (int, []byte, error) {
		rw := httptest.NewRecorder()
		hst.Front().ServeRecord(context.Background(), rw, h, 0, front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: body})
		return rw.Code, rw.Body.Bytes(), nil
	}
	if err := apptest.SetUp(context.Background(), apptest.Root(t), id, send, regs); err != nil {
		t.Fatal(err)
	}
}

// reply: one HTTP answer.
type reply struct {
	status int
	header http.Header
	body   []byte
}

func (r reply) String() string { return fmt.Sprintf("%d %s", r.status, r.body) }

func (v *env) do(ctx context.Context, method, path string, body []byte, hd map[string]string) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, v.base+path, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	for k, x := range hd {
		req.Header.Set(k, x)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, b}, err
}

func (v *env) post(path string, body []byte) reply {
	v.t.Helper()
	r, err := v.do(context.Background(), "POST", path, body, nil)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

func (v *env) get(path string) reply {
	v.t.Helper()
	r, err := v.do(context.Background(), "GET", path, nil, nil)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

// headers: TakeHeaders of raws on the host's chain service, following its tip.
func (v *env) headers(raws ...[]byte) {
	v.t.Helper()
	if _, err := v.h.Chain().TakeHeaders(context.Background(), 0, raws); err != nil {
		v.t.Fatal(err)
	}
}

// ------------------------------------------------------------------ the test app `next`

// handshakeRow: BRC-103's handshake, the kernel's operation `kernel.session` (role anyone), as every
// image that takes BRC-104 carries it (images/default/etc/routes.json).
var handshakeRow = map[string]any{"kind": "request", "path": "/.well-known/auth", "role": "anyone", "handler": "kernel.session"}

// appRows: the test app's rows (kernel-zig/test/call/next.wasm as the app `next`) and the handshake's.
// The rows a wallet reaches name the brc104 door (`kernel.brc104`); /sping and /sread are the same
// rows at the default door (a record with a signature part, handed in by a host service).
var appRows = []any{
	handshakeRow,
	map[string]any{"kind": "read", "path": "/read", "role": "anyone", "door": "kernel.brc104", "handler": "next.main.read"},
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "door": "kernel.brc104", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/echo/", "prefix": true, "role": "anyone", "door": "kernel.brc104", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"}, // WP-H11: any route under /echo/, answered with the route as the kernel gave it
	map[string]any{"kind": "request", "path": "/spend", "role": "anyone", "door": "kernel.brc104", "checks": []any{"next.main.unspent"}, "handler": "next.main.handle"},
	map[string]any{"kind": "read", "path": "/sread", "role": "anyone", "handler": "next.main.read"},
	map[string]any{"kind": "request", "path": "/sping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
}

func rawCID(b []byte) cid.Cid {
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, h)
}

// app: an instance h of the test app made by the {image} arrival (gohost/testsupport/imagetest: the
// app `next`, the rows appRows) on the pool while it is written, as a boot's Booted does, then (start)
// started as a host program starts it (StartInstance).
func (v *env) app(h string, start bool) {
	t := v.t
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	im := imagetest.MustBuild(t, imagetest.Spec{Rows: appRows, Apps: []imagetest.App{imagetest.Next(wasm)}, Identity: v.identity(h), Handle: h})
	v.h.setRunning(h, true, nil)
	out, err := v.h.Pool().Image(context.Background(), h, im.Kernel, im.Given, im.Input, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Wrote {
		t.Fatalf("%s not made: %+v", h, out.Response)
	}
	v.h.setRunning(h, false, nil)
	if start {
		if err := v.h.StartInstance(context.Background(), h); err != nil {
			t.Fatal(err)
		}
		v.started = append(v.started, h)
	}
}

// getMap: the dag-cbor map block c of s.
func getMap(t testing.TB, s store.Store, c cid.Cid) map[string]any {
	t.Helper()
	b, ok, err := s.Get(c.Bytes())
	if err != nil || !ok {
		t.Fatalf("the block %s: %v %v", c, ok, err)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// versionsOf: every version of the fact name in s, oldest first.
func versionsOf(t testing.TB, s store.Store, name string) []store.FactAt {
	t.Helper()
	fs, err := store.Under(s, name)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.FactAt
	for _, f := range fs {
		if f.Name == name {
			out = append(out, f)
		}
	}
	return out
}

// spend: a p2pkh spend of a freshly funded, mined transaction (its header taken).
func (v *env) spend() []byte {
	v.t.Helper()
	f := v.chain.Fund(1)
	v.headers(v.chain.Mine(f))
	return chaintest.BEEF(v.t, v.chain.Spend(f, 0, 900, nil))
}

// tokens: n tm_demo tokens, each spending one output of one funding transaction (mined).
func (v *env) tokens(n int) [][]byte {
	v.t.Helper()
	f := v.chain.Fund(n)
	v.headers(v.chain.Mine(f))
	out := make([][]byte, n)
	for i := range out {
		out[i] = chaintest.BEEF(v.t, v.chain.Spend(f, uint32(i), 1, v.chain.DemoLock()))
	}
	return out
}

// tokenOf: a tm_demo token spending f:vout, amount sat.
func tokenOf(t testing.TB, v *env, f *transaction.Transaction, vout uint32, amount uint64) []byte {
	t.Helper()
	return chaintest.BEEF(t, v.chain.Spend(f, vout, amount, v.chain.DemoLock()))
}

// has: whether b holds every part (tests only).
func has(b []byte, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(string(b), p) {
			return false
		}
	}
	return true
}

// tipOf: h's newest settled step (nothing written leaves it as it was): its kernel/step version.
func (v *env) tipOf(h string) store.FactAt {
	v.t.Helper()
	var tip store.FactAt
	if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
		f, ok, err := store.Latest(s, store.StepFact)
		if err == nil && !ok {
			err = fmt.Errorf("%s has no step", h)
		}
		tip = f
		return err
	}); err != nil {
		v.t.Fatal(err)
	}
	return tip
}

// logBuf: a logger whose text lines the test reads.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuf) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// ------------------------------------------------------------------ the fixture app txstatus

// txstatusImage: images/default installing the chain app (fixture.Chain), then a clean copy (etc/,
// bin/) of the fixture app txstatus (kernel-zig/test/call/txstatus).
func txstatusImage(t testing.TB) string {
	t.Helper()
	return image(t, appCopy(t, fixture.Chain(), "chain"), appCopy(t, fixture.Txstatus(), "txstatus"))
}

// appCopy: a clean copy (etc/, bin/) of the app folder dir, named name.
func appCopy(t testing.TB, dir, name string) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), name)
	for _, sub := range []string{"etc", "bin"} {
		from := filepath.Join(dir, sub)
		ents, err := os.ReadDir(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(app, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			b, err := os.ReadFile(filepath.Join(from, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(app, sub, e.Name()), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return app
}

// txstatus: an instance h of the fixture app, made through the Maker.
func (v *env) txstatus(h string) {
	v.t.Helper()
	if _, err := v.h.Maker().Create(context.Background(), h, txstatusImage(v.t)); err != nil {
		v.t.Fatal(err)
	}
	v.started = append(v.started, h)
}

// statusOf: what h recorded of txid (GET /txstatus/tx/<hex>): {txid, submitted, followed, proof,
// heard} — followed: chain/tx/<txid>'s latest ("tx": the transaction's block; "zero": the zero hash);
// proof: chain/proof/<txid>'s latest ("bump", "zero"; nil: none); heard: the word the class status
// recorded of chain/tx's last restatement ("tx", "zero"; nil: none).
func (v *env) statusOf(h string, txid chainhash.Hash) map[string]any {
	v.t.Helper()
	r := v.get("/@" + h + "/txstatus/tx/" + txid.String())
	m, _ := dagcbor.Map(r.body)
	return m
}

// The states a test waits for, in what txstatus records of a transaction.
const (
	followed = "followed" // h holds it: chain/tx is the transaction its submit recorded, no proof
	proven   = "proven"   // the chain app stated its proof (chain/proof a BUMP record), chain/tx the transaction
	zeroed   = "zeroed"   // the chain app restated chain/tx with the zero hash (a rejection), heard
)

// stateOf: which of the states h's record of txid is ("" none).
func stateOf(m map[string]any) string {
	switch {
	case m["followed"] == "tx" && m["proof"] == nil && m["heard"] == nil:
		return followed
	case m["followed"] == "tx" && m["proof"] == "bump":
		return proven
	case m["followed"] == "zero" && m["heard"] == "zero":
		return zeroed
	}
	return ""
}

// wantStatus: within 10 s, h records txid in the state want.
// txHeld: h's latest chain/tx/<txid> is the transaction (its bitcoin-tx ID), as a passing submit
// records it.
func (v *env) txHeld(h string, txid chainhash.Hash) bool {
	v.t.Helper()
	held := false
	if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
		f, ok, err := store.Latest(s, "chain/tx/"+txid.String())
		held = ok && f.Record.Equals(chain.TxCID(txid))
		return err
	}); err != nil {
		v.t.Fatal(err)
	}
	return held
}

// waitProof: h's chain app has stated txid's proof (chain/proof/<txid> a BUMP record): the
// chain-status service's message for a transaction proven when it was recorded comes after the
// submit. A lookup's BEEF is built from what the instance holds, so it waits for the proofs.
func (v *env) waitProof(h string, txid chainhash.Hash) {
	v.t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if rec, ok := v.latestRecord(h, "chain/proof/"+txid.String()); ok && rec["root"] != nil {
			return
		}
		if time.Now().After(end) {
			v.t.Fatalf("%s: no chain/proof of %s", h, txid)
		}
	}
}

func (v *env) wantStatus(h string, txid chainhash.Hash, want string) {
	v.t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got := v.statusOf(h, txid)
		if stateOf(got) == want {
			return
		}
		if time.Now().After(end) {
			v.t.Fatalf("%s: %v, want %s", h, got, want)
		}
	}
}

// version: a fact's version in an instance's event index — the step number that stated it and its
// position in that step.
type version struct {
	tick, i int64
}
