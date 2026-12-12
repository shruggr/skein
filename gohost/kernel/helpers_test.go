package kernel

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuel"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The repository root (gohost/kernel → ..).
var root = filepath.Join("..", "..")

// The secp256k1 generator, compressed: a valid identity key (as kernel.test.js).
var identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

var row = map[string]any{"kind": "request", "path": "/kernel/head", "role": "root", "handler": "kernel.head"}

// One Engine per backend for the whole package (compiling the kernel takes ~0.5 s on wazero).
var (
	enginesOnce sync.Once
	engines     []*Engine
	engineNames []string
	enginesErr  error
)

func allEngines(t testing.TB) ([]*Engine, []string) {
	enginesOnce.Do(func() {
		for _, b := range enginetest.Backends() {
			e, err := NewEngine(b.New(), fuelwasm.Bytes())
			if err != nil {
				enginesErr = fmt.Errorf("%s: %w", b.Name, err)
				return
			}
			engines = append(engines, e)
			engineNames = append(engineNames, b.Name)
		}
	})
	if enginesErr != nil {
		t.Fatal(enginesErr)
	}
	return engines, engineNames
}

// eachEngine runs f once per backend.
func eachEngine(t *testing.T, f func(t *testing.T, e *Engine)) {
	es, names := allEngines(t)
	for i, e := range es {
		t.Run(names[i], func(t *testing.T) { f(t, e) })
	}
}

// eachStore: the real store, in memory and on Pebble (a temp dir).
func eachStore(t *testing.T, f func(t *testing.T, s store.Engine)) {
	t.Run("mem", func(t *testing.T) { f(t, mem.New()) })
	t.Run("pebble", func(t *testing.T) {
		p, err := pebble.Open(t.TempDir(), pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		f(t, p)
	})
}

// shipped: the shipped kernel as NewKernel takes it: its code (raw CID bytes) and bytes.
func shipped() ([]byte, func() ([]byte, error)) {
	return fuel.RawCID(kernelwasm.Bytes()), func() ([]byte, error) { return kernelwasm.Bytes(), nil }
}

func newKernel(t testing.TB, e *Engine) *Kernel {
	k, err := e.NewKernel(shipped())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Discard)
	return k
}

var quiet = Peers{Notify: func(string, []byte) {}}

func asMap(t testing.TB, v any) map[string]any {
	t.Helper()
	m, isMap := v.(map[string]any)
	if !isMap {
		t.Fatalf("not a map: %#v", v)
	}
	return m
}

func asCID(t testing.TB, v any) cid.Cid {
	t.Helper()
	c, isCID := v.(cid.Cid)
	if !isCID {
		t.Fatalf("not a CID: %#v", v)
	}
	return c
}

func toInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case uint64:
		return int64(n)
	case int:
		return int64(n)
	}
	return 0
}

func readFile(t testing.TB, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustWriter(t testing.TB, se store.Engine, h string) store.Store {
	t.Helper()
	w, err := se.Writer(h)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func mustView(t testing.TB, se store.Engine, h string) store.View {
	t.Helper()
	v, err := se.View(h)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// ------------------------------------------------------------------ one call, written as the host writes it

// frame: an arrival as skein_enter takes it, {arrival, time} (time: ns) — the pool's frame.
func frame(t testing.TB, arrival any, at time.Time) []byte {
	t.Helper()
	b, err := dagcbor.Encode(map[string]any{"arrival": arrival, "time": at.UnixNano()})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// write: ONE WRITE of one call's answer onto w, the way the pool's Writer.Commit makes it (package
// kernel cannot import the pool): Begin; what it put, its blocks then its keys; its step; held to
// every read it made; its chain half; Commit — Rollback on any error. An answer with no step:
// nothing written. store.ErrRefused passes through (a read it made changed).
func write(w store.Store, e Entered) error {
	if e.Step == nil {
		return nil
	}
	c, ok := w.(store.Conditional)
	if !ok {
		return fmt.Errorf("the store %T settles no step", w)
	}
	step, err := store.ParseStep(e.Step)
	if err != nil {
		return err
	}
	if err := w.Begin(); err != nil {
		return err
	}
	err = func() error {
		for _, b := range e.Writes.Blocks {
			if err := w.Put(b.Key, b.Value); err != nil {
				return err
			}
		}
		for _, kv := range e.Writes.Keys {
			if err := w.PutKey(kv.Key, kv.Value); err != nil {
				return err
			}
		}
		if err := c.Step(step); err != nil {
			return err
		}
		if len(e.Reads) > 0 {
			if err := c.Hold(e.Reads...); err != nil {
				return err
			}
		}
		if e.Half != nil {
			if err := c.Chain(*e.Half); err != nil {
				return err
			}
		}
		return w.Commit()
	}()
	if err != nil {
		w.Rollback()
	}
	return err
}

// errContended: run's bound reached (the pool's ErrContended).
var errContended = errors.New("the store kept changing under it")

// run: in called on k over the writer w and its answer written (write); a refused write: the call
// again, the same bytes, until written or max reruns (max < 0: no bound) — the pool's Writer.run.
// The answer and how often it ran again.
func run(k *Kernel, w store.Store, in []byte, given map[string][]byte, p Peers, max int) (Entered, int, error) {
	for reruns := 0; ; reruns++ {
		e, err := k.Enter(w, in, given, p)
		if err != nil {
			return Entered{}, reruns, err
		}
		err = write(w, e)
		if !errors.Is(err, store.ErrRefused) {
			return e, reruns, err
		}
		if max >= 0 && reruns >= max {
			return Entered{}, reruns, errContended
		}
	}
}

// enter: arrival at `at` on k over the writer w, its step written (run, at most 4 reruns: the
// pool's MaxReruns); the test fails on an error.
func enter(t testing.TB, k *Kernel, w store.Store, arrival any, at time.Time, p Peers) Entered {
	t.Helper()
	e, _, err := run(k, w, frame(t, arrival, at), nil, p, 4)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// pass: arrival at `at` on k over st (a view, or a writer) — nothing written: its answer.
func pass(t testing.TB, k *Kernel, st store.Store, arrival any, at time.Time, p Peers) Entered {
	t.Helper()
	e, err := k.Enter(st, frame(t, arrival, at), nil, p)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// request: the {request} arrival of an unsigned request record.
func request(method, path string, body []byte) map[string]any {
	if body == nil {
		body = []byte{}
	}
	return map[string]any{"request": map[string]any{"record": map[string]any{"kind": "request",
		"payload": map[string]any{"method": method, "path": path, "query": "", "headers": map[string]any{}, "body": body}}}}
}

// ------------------------------------------------------------------ instances (the {image} arrival)

// spec: a minimal instance: identity, handle, the system tree's rows, apps.
func spec(handle string, rows []any, apps ...imagetest.App) imagetest.Spec {
	return imagetest.Spec{Rows: rows, Apps: apps, Identity: identity, Handle: handle}
}

// made: the instance of s written through k onto the writer w (its {image} call at 1 s, its Entered
// written as the host writes it): its first step.
func made(t testing.TB, k *Kernel, w store.Store, s imagetest.Spec, p Peers) store.SettledStep {
	t.Helper()
	b := imagetest.MustBuild(t, s)
	e, _, err := run(k, w, frame(t, b.Arrival(), time.Unix(1, 0)), b.Given, p, 4)
	if err != nil {
		t.Fatal(err)
	}
	if e.Step == nil {
		t.Fatalf("the image made nothing: %+v %s", e.Response, bodyOf(e.Response))
	}
	first, ok, err := store.FirstStep(w)
	if err != nil || !ok {
		t.Fatalf("no first step: %v", err)
	}
	return first
}

func bodyOf(r *Response) string {
	if r == nil {
		return ""
	}
	if r.Type == "application/cbor" {
		if v, err := dagcbor.Decode(r.Body); err == nil {
			return fmt.Sprint(v)
		}
	}
	return string(r.Body)
}

// newest: the newest settled step (its latest `kernel/step`), read from s.
func newest(t testing.TB, s store.Store) cid.Cid {
	t.Helper()
	f, ok, err := store.Latest(s, store.StepFact)
	if err != nil || !ok {
		t.Fatalf("no kernel/step: %v", err)
	}
	return f.Record
}

// runDue: the host's due service over k and the writer w, as a test drives it (kernel-app stage 3;
// testsupport/duetest): every `kernel/thread/<T>` fact with a tick after `from`, in version order,
// one {due: T} call for T each, written (again until written, D-1), until no new fact is stated.
func runDue(t testing.TB, k *Kernel, w store.Store, p Peers, from int64) {
	t.Helper()
	seen := from
	for {
		fs, err := store.Under(w, store.ThreadFacts)
		if err != nil {
			t.Fatal(err)
		}
		var rows []store.FactAt
		for _, f := range fs {
			if f.Tick > seen {
				rows = append(rows, f)
			}
		}
		if len(rows) == 0 {
			return
		}
		sort.Slice(rows, func(a, b int) bool {
			return rows[a].Tick < rows[b].Tick || (rows[a].Tick == rows[b].Tick && rows[a].I < rows[b].I)
		})
		for _, r := range rows {
			if _, _, err := run(k, w, frame(t, map[string]any{"due": threadOf(t, r.Name)}, time.Now()), nil, p, -1); err != nil {
				t.Fatal(err)
			}
		}
		seen = rows[len(rows)-1].Tick
	}
}

// threadOf: the thread a `kernel/thread/<T>` fact names.
func threadOf(t testing.TB, name string) cid.Cid {
	t.Helper()
	c, err := cid.Decode(strings.TrimPrefix(name, store.ThreadFacts))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// answerOf: the client's answer of thread (its newest step's `client`, ThreadStep), decoded — nil:
// none yet.
func answerOf(t testing.TB, s store.Store, thread cid.Cid) map[string]any {
	t.Helper()
	st, ok, err := store.ThreadStep(s, thread)
	if err != nil || !ok {
		t.Fatalf("thread %s: no step (%v)", thread, err)
	}
	if !st.Client.Defined() {
		return nil
	}
	b, ok, err := s.Get(st.Client.Bytes())
	if err != nil || !ok {
		t.Fatalf("the client's answer %s: %v %v", st.Client, ok, err)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// record: the block c, decoded.
func record(t testing.TB, s store.Store, c cid.Cid) map[string]any {
	t.Helper()
	b, ok, err := s.Get(c.Bytes())
	if err != nil || !ok {
		t.Fatalf("%s: %v %v", c, ok, err)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// ------------------------------------------------------------------ files for an {image} of a folder (WP-K6b)

// gitBlob: b as a git blob, put in the given side.
func gitBlob(given map[string][]byte, b []byte) cid.Cid {
	obj := append([]byte(fmt.Sprintf("blob %d\x00", len(b))), b...)
	sum := sha1.Sum(obj)
	h, err := mh.Encode(sum[:], mh.SHA1)
	if err != nil {
		panic(err)
	}
	c := cid.NewCidV1(cid.GitRaw, h)
	given[string(c.Bytes())] = obj
	return c
}

// walk: every regular file under dir (`.git` skipped) as {path, mode, blob}, its blob in given.
func walk(t testing.TB, given map[string][]byte, dir string) []any {
	t.Helper()
	var paths []string
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	var out []any
	for _, p := range paths {
		info, _ := os.Stat(p)
		rel, _ := filepath.Rel(dir, p)
		mode := "100644"
		if info.Mode()&0o100 != 0 {
			mode = "100755"
		}
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": gitBlob(given, b)})
	}
	return out
}

// image: images/default plus an etc/apps.json installing `install`, its blobs in given.
func image(t testing.TB, given map[string][]byte, appsJSON string) []any {
	img := walk(t, given, filepath.Join(root, "images", "default"))
	if appsJSON != "" {
		img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(given, []byte(appsJSON))})
	}
	// The shipped kernel as etc/kernel.wasm, as the stock host's boot adds it (plan-ka-kernelcode A1).
	return append(img, map[string]any{"path": "etc/kernel.wasm", "mode": "100644", "blob": gitBlob(given, kernelwasm.Bytes())})
}

// bootInput: the boot input object {image, apps, identity, handle} put in given; its CID.
func bootInput(given map[string][]byte, image []any, apps map[string]any, handle string) cid.Cid {
	b := dagcbor.MustEncode(map[string]any{"image": image, "apps": apps, "identity": identity, "handle": handle})
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	c := cid.NewCidV1(cid.DagCBOR, h)
	given[string(c.Bytes())] = b
	return c
}

// refusalOf: a Response's refusal — the kernel's JSON body {"status":"error","code","description"}
// (D-11) — as {status, code?, reason}; nil: none.
func refusalOf(r *Response) map[string]any {
	if r == nil {
		return nil
	}
	var b struct{ Status, Code, Description string }
	if json.Unmarshal(r.Body, &b) != nil || b.Status != "error" {
		return nil
	}
	out := map[string]any{"status": r.Status, "reason": b.Description}
	if b.Code != "" {
		out["code"] = b.Code
	}
	return out
}
