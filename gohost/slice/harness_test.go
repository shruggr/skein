// Package slice is the end-to-end proof of the host (step1-plan.md section C, wp/E1-plan.md; since
// plan-chain-slice-go.md G5 on the host's chain service): the whole host as host.Start makes it (the
// binary's own wiring), the real kernel, the apps (the chain slice's fixture app txstatus; messagebox
// and onboard; the overlay's tests skipped until step 5 ports it: apptest.NotPorted), every request
// over real HTTP. Every transaction, BEEF, merkle path and header is made in the test with go-sdk, and
// every answer is checked against what the test itself built. Test code only.
package slice

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

// The repository root (gohost/slice → ..).
var root = filepath.Join("..", "..")

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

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

// image: a folder images/default's etc/ + etc/apps.json installing the app folders (absolute), in
// order.
func image(t testing.TB, dir string, apps ...string) string {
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

// ------------------------------------------------------------------ the env

type opts struct {
	disk   bool                    // the home on the real disk
	answer time.Duration           // AnswerWait; 0 → the host's default
	app    func(testing.TB) string // the app the instances are made from; nil → apptest.Overlay
	chain  bool                    // the chain app (fixture.Chain) installed first (an app naming chain.beef); always with the overlay
}

// env: a whole host started by host.Start, its chain builder and tracker, an HTTP client.
type env struct {
	t       testing.TB
	b       enginetest.Backend
	cfg     host.Config
	h       *host.Host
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
	// made: the instances this env made: as a product's program it starts them at each start (after a
	// restart nothing runs until the program starts it).
	mu   sync.Mutex
	made []string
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
	ovApp := app(t)
	home := filepath.Join(t.TempDir(), "home")
	if o.disk {
		home = filepath.Join(diskDir(t), "home")
	}
	e := &env{t: t, b: b, c: chaintest.New(t), tr: newTracker(), demo: o.app == nil, root: apptest.Root(t),
		client:  &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256}},
		ovImage: image(t, filepath.Join(t.TempDir(), "ov"), apps(o, ovApp)...)}
	e.cfg = host.Config{Home: home, Network: host.Regtest, Listen: "127.0.0.1:0",
		Runtime: b.New, Log: quiet, AnswerWait: o.answer}
	t.Cleanup(e.stop)
	return e
}

// apps: what the instances' image installs: the chain app first when o asks for it (or the app is the
// overlay), then app.
func apps(o opts, app string) []string {
	if o.chain || o.app == nil {
		return []string{fixture.Chain(), app}
	}
	return []string{app}
}

// start: host.Start on the env's home and Config, then the instances the env made started.
func (e *env) start() {
	e.t.Helper()
	h, err := host.Start(context.Background(), e.cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.h = h
	e.base = "http://" + h.Addr().String()
	e.mu.Lock()
	made := append([]string(nil), e.made...)
	e.mu.Unlock()
	for _, hd := range made {
		if err := h.StartInstance(context.Background(), hd); err != nil {
			e.t.Fatal(err)
		}
	}
}

// madeHere: hd is one of the env's instances (started at each start).
func (e *env) madeHere(hd string) {
	e.mu.Lock()
	e.made = append(e.made, hd)
	e.mu.Unlock()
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

// overlays: overlay instances made through the Maker, GOMAXPROCS at a time, each granting
// chain.status to the chain instance's key as the stock host's make does (its signed rejections pass
// the chain app's row /chain/rejected/).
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
				grants := map[string][]string{host.RejectRole: {hex.EncodeToString(e.identity(host.ChainInstance))}}
				if _, err := e.h.Maker().CreateGranting(context.Background(), hd, e.ovImage, grants); err != nil {
					errs <- fmt.Errorf("%s: %w", hd, err)
				} else if e.madeHere(hd); e.demo {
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
	pk, err := e.h.Keys().Identity(h)
	if err != nil {
		panic(err)
	}
	return pk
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
