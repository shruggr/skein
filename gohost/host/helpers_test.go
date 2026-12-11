package host

import (
	"bytes"
	"context"
	"encoding/hex"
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
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

// The repository root (gohost/host → ..).
var root = filepath.Join("..", "..")

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// The secp256k1 generator, compressed: a valid identity key (the test app's genesis).
var identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

// eachBackend: f on every engine backend of this build (wazero; + wasmtime under the tag).
func eachBackend(t *testing.T, f func(t *testing.T, b enginetest.Backend)) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) { f(t, b) })
	}
}

// image: a folder images/default's etc/ + etc/apps.json installing the app folder (absolute).
func image(t testing.TB, app string) string {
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
	abs, err := filepath.Abs(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", "apps.json"), []byte(fmt.Sprintf(`{"install": [%q]}`, abs)), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// recorder: a durable service on the chain's transaction facts (as the broadcaster): it keeps each
// transaction whose status is saved pending, once per version (never blocks).
type recorder struct {
	mu   sync.Mutex
	got  []chainhash.Hash
	seen map[string]bool
}

func (r *recorder) service() tell.Service {
	return tell.Service{Name: "recorder", Durable: true, Patterns: []tell.Pattern{{Chain: true, Prefix: chain.App + "/tx/"}},
		Handle: func(w *tell.Work) {
			for _, f := range w.Facts {
				rec, err := w.Record(f)
				if err != nil || rec["status"] != "pending" {
					continue
				}
				h, err := chainhash.NewHashFromHex(strings.TrimPrefix(f.Name, chain.App+"/tx/"))
				if err != nil {
					continue
				}
				r.mu.Lock()
				if k := f.Name + "\x00" + string(f.Version); !r.seen[k] {
					r.seen[k] = true
					r.got = append(r.got, *h)
				}
				r.mu.Unlock()
			}
			w.Done()
		}}
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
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
	home       string
	listen     string
	log        *slog.Logger      // nil → quiet
	services   []tell.Service    // Config.Services (a product's)
	hostNames  map[string]string // Config.HostNames (H2)
	dflt       string            // Config.DefaultInstance (K3)
	keyName    string            // Config.KeyName (a shared host's one name)
	images     map[string]string // Config.Images (the images a create may name)
	hostInst   string            // Config.HostInstance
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
	v := &env{t: t, rec: &recorder{seen: map[string]bool{}}, chain: chaintest.New(t)}
	log := o.log
	if log == nil {
		log = quiet
	}
	v.cfg = Config{Home: home, Network: Regtest, Listen: listen, Runtime: b.New, Kernels: 4, Log: log,
		Services: append([]tell.Service{v.rec.service()}, o.services...), AnswerWait: o.answerWait, HostNames: o.hostNames, DefaultInstance: o.dflt, KeyName: o.keyName,
		Images: o.images, HostInstance: o.hostInst}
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
	v.h = nil
}

// overlay: an overlay instance h made through the Maker and set up (setUpDemo).
func (v *env) overlay(h string) {
	v.t.Helper()
	if _, err := v.h.Maker().Create(context.Background(), h, image(v.t, apptest.Overlay(v.t))); err != nil {
		v.t.Fatal(err)
	}
	v.started = append(v.started, h)
	setUpDemo(v.t, v.h, h)
}

// setUpDemo: the demo overlay instance h set up as a product's set-up does it (skein-overlay 0.29.0
// serves only what root registered): claimed by a test key, its demo topics and lookup registered.
func setUpDemo(t testing.TB, hst *Host, h string) {
	t.Helper()
	w, err := hst.Keys().Wallet(h)
	if err != nil {
		t.Fatal(err)
	}
	id, err := w.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	send := func(path string, hs map[string]string, body []byte, sig dagcbor.Raw) (int, []byte, error) {
		rw := httptest.NewRecorder()
		hst.Front().ServeRecord(context.Background(), rw, h, 0, front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: body, Signature: sig})
		return rw.Code, rw.Body.Bytes(), nil
	}
	if err := apptest.SetUpDemo(context.Background(), apptest.Root(t), id.PublicKey.Compressed(), send); err != nil {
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

// appRows: the test app's rows (kernel-zig/test/call/next.wasm as the app `next`).
var appRows = []any{
	map[string]any{"kind": "read", "path": "/read", "role": "anyone", "handler": "next.main.read"},
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/echo/", "prefix": true, "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"}, // WP-H11: any route under /echo/, answered with the route as the kernel gave it
	map[string]any{"kind": "request", "path": "/spend", "role": "anyone", "checks": []any{"next.main.unspent"}, "handler": "next.main.handle"},
}

func rawCID(b []byte) cid.Cid {
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, h)
}

// app: an instance h of the test app made by hand with the `append` op (run while it is written, as a
// boot's Booted does), then (start) started as a host program starts it (StartInstance).
func (v *env) app(h string, start bool) {
	t := v.t
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	ok := okv(t)
	v.h.setRunning(h, true, nil)
	err = v.h.Pool().Job(context.Background(), h, func(w *pool.Writer) error {
		put := func(x any) cid.Cid { return ok(w.Op("put", x)).(cid.Cid) }
		ok(w.Op("putblock", map[string]any{"cid": rawCID(wasm), "bytes": wasm}))
		prog := put(map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": rawCID(wasm)}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
		app := put(map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})
		g := put(map[string]any{"kind": "genesis", "identity": identity, "handle": h, "routes": appRows,
			"heads": map[string]any{"next/app": app}})
		ok(w.Op("image", map[string]any{"image": g, "time": []any{1, 0}}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	v.h.setRunning(h, false, nil)
	if start {
		if err := v.h.StartInstance(context.Background(), h); err != nil {
			t.Fatal(err)
		}
		v.started = append(v.started, h)
	}
}

func okv(t testing.TB) func(kernel.Reply, error) any {
	return func(r kernel.Reply, err error) any {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if r.Error != "" {
			t.Fatalf("frame error %q", r.Error)
		}
		x, err := r.Value()
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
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

// spendOf: a p2pkh spend of f:vout.
func spendOf(t testing.TB, v *env, f *transaction.Transaction, vout uint32) []byte {
	t.Helper()
	return chaintest.BEEF(t, v.chain.Spend(f, vout, 900, nil))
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

// tipOf: h's newest settled step (nothing written leaves it as it was).
func (v *env) tipOf(h string) any {
	v.t.Helper()
	var tip any
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		rows := okv(v.t)(c.Op("events", map[string]any{"name": "kernel/step", "latest": true})).([]any)
		tip = rows[0].(map[string]any)["id"]
		return nil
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

// txstatusImage: images/default installing a clean copy (etc/, bin/) of the fixture app txstatus
// (kernel-zig/test/call/txstatus).
func txstatusImage(t testing.TB) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "txstatus")
	for _, sub := range []string{"etc", "bin"} {
		from := filepath.Join(fixture.Txstatus(), sub)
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
	return image(t, app)
}

// txstatus: an instance h of the fixture app, made through the Maker.
func (v *env) txstatus(h string) {
	v.t.Helper()
	if _, err := v.h.Maker().Create(context.Background(), h, txstatusImage(v.t)); err != nil {
		v.t.Fatal(err)
	}
	v.started = append(v.started, h)
}

// statusOf: what h recorded of txid (GET /txstatus/tx/<hex>): {txid, submitted, status, height}.
func (v *env) statusOf(h string, txid chainhash.Hash) map[string]any {
	v.t.Helper()
	r := v.get("/@" + h + "/txstatus/tx/" + txid.String())
	m, _ := dagcbor.Map(r.body)
	return m
}

// wantStatus: within 10 s, h records txid with status want.
func (v *env) wantStatus(h string, txid chainhash.Hash, want string) {
	v.t.Helper()
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		got := v.statusOf(h, txid)
		if got["status"] == want {
			return
		}
		if time.Now().After(end) {
			v.t.Fatalf("%s: %v, want status %q", h, got, want)
		}
	}
}

// version: a fact's version in an instance's event index — the step number that stated it and its
// position in that step.
type version struct {
	tick, i int64
}

// versionOf: {tick, i} decoded (exactly those two).
func versionOf(x any) (version, bool) {
	m, ok := x.(map[string]any)
	if !ok || len(m) != 2 {
		return version{}, false
	}
	tick, okt := m["tick"].(int64)
	i, oki := m["i"].(int64)
	return version{tick, i}, okt && oki
}
