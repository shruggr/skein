// Package slice is the end-to-end proof of step 1 (step1-plan.md section C, wp/E1-plan.md): the
// whole host as host.Start makes it (the binary's own wiring), the real kernel, the real chain and
// overlay apps (SKEIN_CHAIN_DIR, SKEIN_OVERLAY_DIR), every request over real HTTP. Nothing here is a
// fixture or a recorded answer: every transaction, BEEF, merkle path and header is made in the test
// with go-sdk, and every answer is checked against what the test itself built. Test code only.
//
// Flags: SKEIN_E1_FULL=1 runs section C's counts (1,000 instances, 100 repetitions, the random
// kill rounds); SKEIN_E1_MEASURE=1 with -bench BenchmarkE1 runs the measurements; SKEIN_E1_SEED
// replays the random delays of a run; -short skips the child-process tests.
package slice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/internal/apptest"
	"github.com/shruggr/skein/gohost/internal/chaintest"
	"github.com/shruggr/skein/gohost/pool"
)

// The repository root (gohost/slice → ..).
var root = filepath.Join("..", "..")

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// The node's handle (host.Config.Node left empty → boot.DefaultNode).
const node = "chain"

// The overlay's callback event name (its manifest).
const callback = "overlay/chain"

// full: section C's counts (SKEIN_E1_FULL=1).
func full() bool { return os.Getenv("SKEIN_E1_FULL") == "1" }

// pick: the ordinary count, or the full one.
func pick(ordinary, fullCount int) int {
	if full() {
		return fullCount
	}
	return ordinary
}

// seeded: a random source whose seed is logged (SKEIN_E1_SEED replays it).
func seeded(t testing.TB) *rand.Rand {
	seed := time.Now().UnixNano()
	if s := os.Getenv("SKEIN_E1_SEED"); s != "" {
		seed, _ = strconv.ParseInt(s, 10, 64)
	}
	t.Logf("seed %d (SKEIN_E1_SEED replays it)", seed)
	return rand.New(rand.NewSource(seed))
}

// awaitsOverlay: sets a test aside until the overlay is rebuilt on facts (agent-env
// plans/skein-next/design-agreed-2026-12-01.md, "The overlay's sync summaries"). The overlay engine
// used here is the old shape, failing in two places, neither of them the host's:
//   - its anchor code computes BRC-136's chained anchor by reading the chain's headers inside a step
//     (skein-overlay src/state.zig settleAnchors); headers are the node's own now and a step reads only
//     its own set, so a mined topic transaction is not placed;
//   - its reads (lookup, /overlay/holds, the p2p `tx` and sync frames) load the node's chain state
//     record through the kernel's `chain` import {op: "state"} (skein-overlay src/vm.zig chainRoot,
//     engine_vm.zig load); plan-facts-index step 4 removed both — the chain state is the chain app's
//     facts — so those reads fail.
//
// The test comes back with the overlay's rebuild.
func awaitsOverlay(t *testing.T) {
	t.Helper()
	t.Skip("set aside until the overlay is rebuilt on facts: its old anchor code reads the node's headers inside a step, and its old reads load the chain state record step 4 removed")
}

// eachBackend: f on every engine backend of this build (wazero; + wasmtime under the tag).
func eachBackend(t *testing.T, f func(t *testing.T, b enginetest.Backend)) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) { f(t, b) })
	}
}

// diskDir: a folder on the real disk (/var/tmp; /tmp is tmpfs on the build machine), removed when
// the test ends. Off linux: a temp dir.
func diskDir(t testing.TB) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		return t.TempDir()
	}
	d, err := os.MkdirTemp("/var/tmp", "skein-e1-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// image: a folder images/default's etc/ + etc/apps.json installing the app folder (absolute).
func image(t testing.TB, dir, app string) string {
	t.Helper()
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

// ------------------------------------------------------------------ the recorder

// stamped: a broadcast and when the node's turn handed it over (after the node's save).
type stamped struct {
	chain.Broadcast
	At time.Time
}

// recorder: a Broadcaster that keeps what it is handed, with the time (it never blocks).
type recorder struct {
	mu  sync.Mutex
	got []stamped
}

func (r *recorder) Broadcast(b chain.Broadcast) error {
	r.mu.Lock()
	r.got = append(r.got, stamped{b, time.Now()})
	r.mu.Unlock()
	return nil
}

func (r *recorder) all() []stamped {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stamped(nil), r.got...)
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

// ------------------------------------------------------------------ the env

type opts struct {
	home    string                  // "" → a new one (disk or temp dir)
	disk    bool                    // the home on the real disk
	kernels int                     // the pool's Size; 0 → the host's default
	wait    time.Duration           // AnswerWait and RequestTimeout; 0 → the host's defaults
	cache   int64                   // the store's block cache; 0 → the host's default
	images  string                  // where the images are written; "" → a temp dir
	answer  time.Duration           // AnswerWait alone (over wait); 0 → as wait
	app     func(testing.TB) string // the app the instances are made from; nil → apptest.Overlay
}

// env: a whole host started by host.Start, its chain builder and tracker, an HTTP client.
type env struct {
	t       testing.TB
	b       enginetest.Backend
	cfg     host.Config
	h       *host.Host
	rec     *recorder
	c       *chaintest.Chain
	tr      *tracker
	base    string
	client  *http.Client
	ovImage string
	// demo: the instances are the overlay's demo app, set up as a product's set-up does it
	// (apptest.SetUpDemo: claimed by root, tm_demo, tm_chain_demo and ls_demo registered; skein-overlay
	// 0.29.0 serves nothing unregistered).
	demo bool
	root *wallet.CompletedProtoWallet
}

func newEnv(t testing.TB, b enginetest.Backend, o opts) *env {
	t.Helper()
	e := prepare(t, b, o)
	e.start()
	return e
}

// prepare: the env with its Config, images and chain builder, the host not started.
func prepare(t testing.TB, b enginetest.Backend, o opts) *env {
	t.Helper()
	app := o.app
	if app == nil {
		app = apptest.Overlay
	}
	chainApp, ovApp := apptest.Chain(t), app(t)
	imgs := o.images
	if imgs == "" {
		imgs = t.TempDir()
	}
	home := o.home
	if home == "" {
		if o.disk {
			home = filepath.Join(diskDir(t), "home")
		} else {
			home = filepath.Join(t.TempDir(), "home")
		}
	}
	e := &env{t: t, b: b, rec: &recorder{}, c: chaintest.New(t), tr: newTracker(), demo: o.app == nil, root: apptest.Root(t),
		client:  &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}},
		ovImage: image(t, filepath.Join(imgs, "ov"), ovApp)}
	e.cfg = host.Config{Home: home, Listen: "127.0.0.1:0", NodeImage: image(t, filepath.Join(imgs, "node"), chainApp),
		Runtime: b.New, Broadcaster: e.rec, Log: quiet, Kernels: o.kernels, AnswerWait: answerOf(o), RequestTimeout: o.wait, Cache: o.cache}
	t.Cleanup(e.stop)
	return e
}

// start: host.Start on the env's home and Config.
func (e *env) start() {
	e.t.Helper()
	h, err := host.Start(context.Background(), e.cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.h = h
	e.base = "http://" + h.Addr().String()
}

// stop: host.Stop (a grace of 30 s); a no-op when stopped.
func (e *env) stop() {
	if e.h == nil {
		return
	}
	e.client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.h.Stop(ctx); err != nil {
		e.t.Errorf("stop: %v", err)
	}
	e.h = nil
}

// overlays: overlay instances made through the Maker, GOMAXPROCS at a time.
func (e *env) overlays(handles ...string) {
	e.t.Helper()
	work := make(chan string)
	errs := make(chan error, len(handles))
	var wg sync.WaitGroup
	for i := 0; i < runtime.GOMAXPROCS(0); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for hd := range work {
				if _, err := e.h.Maker().Create(context.Background(), hd, e.ovImage); err != nil {
					errs <- fmt.Errorf("%s: %w", hd, err)
				} else if e.demo {
					if err := e.setUp(hd); err != nil {
						errs <- err
					}
				}
			}
		}()
	}
	for _, hd := range handles {
		work <- hd
	}
	close(work)
	wg.Wait()
	close(errs)
	for err := range errs {
		e.t.Fatal(err)
	}
}

// setUp: the demo instance h claimed by the env's root and its demo topics and lookup registered.
func (e *env) setUp(h string) error {
	return apptest.SetUpDemo(context.Background(), e.root, e.identity(h), serveTo(e.h, h))
}

// serveTo: apptest's Send through h's Front.ServeRecord to the instance handle.
func serveTo(h *host.Host, handle string) apptest.Send {
	return func(path string, hs map[string]string, body []byte, sig dagcbor.Raw) (int, []byte, error) {
		rw := httptest.NewRecorder()
		h.Front().ServeRecord(context.Background(), rw, handle, 0, front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: body, Signature: sig})
		return rw.Code, rw.Body.Bytes(), nil
	}
}

// identity: instance h's identity key (33 bytes).
func (e *env) identity(h string) []byte {
	w, err := e.h.Keys().Wallet(h)
	if err != nil {
		panic(err)
	}
	r, err := w.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		panic(err)
	}
	return r.PublicKey.Compressed()
}

// names: ov0 … ov<n-1>.
func names(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = "ov" + strconv.Itoa(i)
	}
	return out
}

// ------------------------------------------------------------------ HTTP

// reply: one HTTP answer, with when it was sent and received.
type reply struct {
	status int
	typ    string
	body   []byte
	sent   time.Time
	got    time.Time
}

func (r reply) String() string { return fmt.Sprintf("%d %s", r.status, r.body) }

func (e *env) do(ctx context.Context, method, path, typ string, body []byte) (reply, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.base+path, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	if typ != "" {
		req.Header.Set("Content-Type", typ)
	}
	sent := time.Now()
	resp, err := e.client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header.Get("Content-Type"), b, sent, time.Now()}, err
}

// post: POST body to path (the test fails on a transport error).
func (e *env) post(path string, body []byte) reply {
	e.t.Helper()
	r, err := e.do(context.Background(), "POST", path, "application/octet-stream", body)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// get: GET path.
func (e *env) get(path string) reply {
	e.t.Helper()
	r, err := e.do(context.Background(), "GET", path, "", nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// submit: POST /@h/overlay/submit with the BEEF.
func (e *env) submit(h string, beef []byte) reply {
	e.t.Helper()
	return e.post("/@"+h+"/overlay/submit", beef)
}

// lookupJSON: POST /@h/overlay/lookup with {service: ls_demo, query}.
func (e *env) lookupJSON(h string, query any) reply {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"service": "ls_demo", "query": query})
	r, err := e.do(context.Background(), "POST", "/@"+h+"/overlay/lookup", "application/json", b)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// ------------------------------------------------------------------ holding a turn

// held: a commit turn held by a pool Job that runs until release is called (a commit as long as
// the test wants). The Job has entered its function when held returns.
type held struct {
	release func()
	done    chan error
}

func (e *env) hold(handle string) *held {
	e.t.Helper()
	entered := make(chan struct{})
	rel := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- e.h.Pool().Job(context.Background(), handle, func(*pool.Writer) error {
			close(entered)
			<-rel
			return nil
		})
	}()
	select {
	case <-entered:
	case err := <-done:
		e.t.Fatalf("hold %s: %v", handle, err)
	case <-time.After(60 * time.Second):
		e.t.Fatalf("hold %s: the turn was not had in 60 s", handle)
	}
	var once sync.Once
	release := func() { once.Do(func() { close(rel) }) }
	e.t.Cleanup(release) // runs before the host's stop (cleanups run last first): a failed test never hangs the stop
	return &held{release: release, done: done}
}

// eventually: f within d, polled.
func eventually(t testing.TB, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %v: %s", d, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func answerOf(o opts) time.Duration {
	if o.answer != 0 {
		return o.answer
	}
	return o.wait
}
