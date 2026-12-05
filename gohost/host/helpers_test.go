package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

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
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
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

// recorder: a Broadcaster that keeps what it is handed (it never blocks).
type recorder struct {
	mu  sync.Mutex
	got []chain.Broadcast
}

func (r *recorder) Broadcast(b chain.Broadcast) error {
	r.mu.Lock()
	r.got = append(r.got, b)
	r.mu.Unlock()
	return nil
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

// env: a started host in a temp home, its node made from images/default + the chain app (none
// with opt.noNode).
type env struct {
	t     testing.TB
	h     *Host
	cfg   Config
	rec   *recorder
	chain *chaintest.Chain
	base  string
}

type opt struct {
	answerWait time.Duration
	home       string
	listen     string
	noNode     bool                                  // no node image: the host starts node-less (WP-H10)
	log        *slog.Logger                          // nil → quiet
	notices    func(handle string, ns []pool.Notice) // Config.Notices (H1)
	hostNames  map[string]string                     // Config.HostNames (H2)
	dflt       string                                // Config.DefaultInstance (K3)
	keyFile    string                                // Config.KeyFile (H1: the shared-key mode)
}

func newEnv(t testing.TB, b enginetest.Backend, o opt) *env {
	t.Helper()
	nodeImage := ""
	if !o.noNode {
		nodeImage = image(t, apptest.Chain(t))
	}
	home := o.home
	if home == "" {
		home = filepath.Join(t.TempDir(), "home")
	}
	listen := o.listen
	if listen == "" {
		listen = "127.0.0.1:0"
	}
	v := &env{t: t, rec: &recorder{}, chain: chaintest.New(t)}
	log := o.log
	if log == nil {
		log = quiet
	}
	v.cfg = Config{Home: home, Listen: listen, NodeImage: nodeImage, Runtime: b.New, Kernels: 4, Log: log,
		Broadcaster: v.rec, AnswerWait: o.answerWait, Notices: o.notices, HostNames: o.hostNames, DefaultInstance: o.dflt, KeyFile: o.keyFile}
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

// headers: TakeHeaders of raws on the host's chain service, following the node's tip.
func (v *env) headers(raws ...[]byte) {
	v.t.Helper()
	if _, _, err := v.h.Chain().TakeHeaders(context.Background(), 0, raws); err != nil {
		v.t.Fatal(err)
	}
}

// ------------------------------------------------------------------ the test app `next`

// appRows: the test app's rows (kernel-zig/test/call/next.wasm as the app `next`).
var appRows = []any{
	map[string]any{"kind": "read", "path": "/read", "role": "anyone", "handler": "next.main.read"},
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/echo/", "prefix": true, "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"}, // WP-H11: any route under /echo/, answered with the route as the kernel gave it
	map[string]any{"kind": "request", "path": "/await", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.awaitname"},
	map[string]any{"kind": "request", "path": "/spend", "role": "anyone", "checks": []any{"next.main.pass"}, "recheck": "next.main.unspent", "handler": "next.main.handle"},
	map[string]any{"kind": "event", "name": "next/svc", "service": "chain", "handler": "next.main.event"},
	map[string]any{"kind": "event", "name": "next/no", "service": "chain", "checks": []any{"next.main.reject"}, "handler": "next.main.event"},
	map[string]any{"kind": "request", "path": "/submit", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/svc"},
	map[string]any{"kind": "request", "path": "/submit-ans", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/svc", "answer": "/read"},
	map[string]any{"kind": "request", "path": "/submit-no", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/no", "answer": "/read"},
	// plan-facts-index step 5: the app's code emits next/watching/<the body> (next.wasm `handle`).
	map[string]any{"kind": "request", "path": "/watch", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	// S1: the facts service (an instance granted it reads the facts of the instance the host wired to it).
	map[string]any{"kind": "read", "path": "/facts", "role": "anyone", "handler": "next.main.factsevents"},
	map[string]any{"kind": "request", "path": "/factscheck", "role": "anyone", "checks": []any{"next.main.factsevents"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/keep", "role": "anyone", "checks": []any{"next.main.factskeep"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/factsstep", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.factsstep"},
	// S2: a submit fact (next.wasm /submitfact) and the ordinary submit row it names (/next/submit).
	map[string]any{"kind": "request", "path": "/submitfact", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/next/submit", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/svc", "answer": "/read"},
}

func rawCID(b []byte) cid.Cid {
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, h)
}

// app: an instance h of the test app (granted the chain service) made with the `append` op, then
// Recover, and (record) its instance record — the shape deliver's tests use.
func (v *env) app(h string, record bool) { v.appWith(h, record, []any{"chain"}) }

// appGranted: an instance h of the test app (with its instance record) whose app holds services.
func (v *env) appGranted(h string, services []any) { v.appWith(h, true, services) }

func (v *env) appWith(h string, record bool, services []any) {
	t := v.t
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	ok := okv(t)
	err = v.h.Pool().Job(context.Background(), h, func(w *pool.Writer) error {
		put := func(x any) cid.Cid { return ok(w.Op("put", x)).(cid.Cid) }
		ok(w.Op("putblock", map[string]any{"cid": rawCID(wasm), "bytes": wasm}))
		prog := put(map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": rawCID(wasm)}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
		app := put(map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})
		g := put(map[string]any{"kind": "genesis", "identity": identity, "handle": h, "domain": "example.com", "routes": appRows,
			"heads": map[string]any{"next/app": app}, "services": map[string]any{"next": services}})
		ok(w.Op("append", map[string]any{"kind": "log", "prev": nil, "n": 0, "time": []any{1, 0}, "genesis": g}))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.h.Pool().Recover(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if record {
		if err := v.h.Store().PutRecords(store.KV{Key: store.InstanceKey(h), Value: dagcbor.MustEncode(map[string]any{"test": true})}); err != nil {
			t.Fatal(err)
		}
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

// ------------------------------------------------------------------ what was delivered

func placeOf(x any) (chain.Place, bool) {
	m, ok := x.(map[string]any)
	if !ok {
		return chain.Place{}, false
	}
	s, oks := m["s"].(int64)
	i, oki := m["i"].(int64)
	th, okt := m["thread"].(cid.Cid)
	return chain.Place{S: s, I: i, Thread: th}, oks && oki && okt
}

// doors: the places of h's log entries that logged a service event under name, in log order.
func (v *env) doors(h, name string) []chain.Place {
	v.t.Helper()
	var out []chain.Place
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		tip := okv(v.t)(c.Op("tip", nil))
		for tip != nil {
			e := okv(v.t)(c.Op("get", tip.(cid.Cid))).(map[string]any)
			if d, ok := e["door"].(map[string]any); ok && e["name"] == name {
				if p, ok := placeOf(d["place"]); ok {
					out = append(out, p)
				}
			}
			tip = e["prev"]
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// nodeEvents: the node's events of addr (places), oldest first.
func (v *env) nodeEvents(addr string) []chain.Place {
	v.t.Helper()
	var out []chain.Place
	if err := v.h.Pool().View(context.Background(), "chain", func(c *pool.Call) error {
		for _, x := range okv(v.t)(c.Op("events", map[string]any{"name": addr})).([]any) {
			p, _ := placeOf(x.(map[string]any)["place"])
			out = append(out, p)
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return out
}

// exactly: within d, h's log holds every node event of its callback's address once, in the node's
// order (after waiting for the newest to settle).
func (v *env) exactly(h, callback string, d time.Duration) {
	v.t.Helper()
	addr := chain.WatchAddress(h, callback)
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if _, err := v.h.Deliver().WaitLatest(ctx, addr); err != nil {
		v.t.Fatalf("%s: %v", addr, err)
	}
	got, want := v.doors(h, callback), v.nodeEvents(addr)
	if len(want) == 0 || !reflect.DeepEqual(got, want) {
		v.t.Fatalf("%s: logged %v, the node holds %v", addr, got, want)
	}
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

// adminPost: POST /instances over the admin socket at sock (what cmd/skein create sends).
func adminPost(sock, handle, image string) ([]byte, error) {
	return adminPostBody(sock, map[string]any{"handle": handle, "image": image})
}

// adminPostBody: POST /instances with body (JSON) over the admin socket at sock.
func adminPostBody(sock string, body map[string]any) ([]byte, error) {
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	resp, err := client.Post("http://skein/instances", "application/json", bytes.NewReader(req))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err == nil && resp.StatusCode != http.StatusCreated {
		err = fmt.Errorf("admin: %d %s", resp.StatusCode, b)
	}
	return b, err
}
