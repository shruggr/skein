package kernel

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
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
			e, err := NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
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

func newKernel(t testing.TB, e *Engine) *Kernel {
	k, err := e.NewKernel()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Discard)
	return k
}

var quiet = Peers{Notify: func(string, []byte) {}}

// ok: the frame answered ok; its value. Used as ok(t)(k.Op(...)).
func ok(t testing.TB) func(Reply, error) any {
	return func(r Reply, err error) any {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if r.Error != "" {
			t.Fatalf("frame error %q (rejected %q, failed %+v)", r.Error, r.Rejected, r.Failed)
		}
		v, err := r.Value()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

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

func rawCID(b []byte) cid.Cid {
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, h)
}

func cborCID(v any) cid.Cid {
	h, _ := mh.Sum(dagcbor.MustEncode(v), mh.SHA2_256, -1)
	return cid.NewCidV1(cid.DagCBOR, h)
}

// genesis: a minimal instance (no apps beyond what `extra` puts) written through k (open on it):
// the image record put, the first step made from it (the `image` op). Its first step.
func genesis(t testing.TB, k *Kernel, handle string, routes []any, extra map[string]any) cid.Cid {
	t.Helper()
	g := map[string]any{"kind": "genesis", "identity": identity, "handle": handle, "routes": routes}
	for key, v := range extra {
		g[key] = v
	}
	gc := asCID(t, ok(t)(k.Op("put", g)))
	ok(t)(k.Op("image", map[string]any{"image": gc, "time": []any{1, 0}}))
	return newest(t, k)
}

// newest: the newest settled step (its latest `kernel/step`), read through k.
func newest(t testing.TB, k *Kernel) cid.Cid {
	t.Helper()
	rows := ok(t)(k.Events(map[string]any{"name": "kernel/step", "latest": true})).([]any)
	if len(rows) != 1 {
		t.Fatalf("%d kernel/step rows", len(rows))
	}
	return asCID(t, asMap(t, rows[0])["id"])
}

// runDue: the host's due service over k (a writer), as a test drives it (kernel-app stage 3): every
// `kernel/thread/<T>` row with a tick after `from`, in version order, one `due` call for T each, until
// no new row is stated.
func runDue(t testing.TB, k *Kernel, from int64) {
	t.Helper()
	seen := from
	for {
		type row struct {
			tick, i int64
			thread  cid.Cid
		}
		var rows []row
		for _, x := range ok(t)(k.Op("events", map[string]any{"prefix": "kernel/thread/"})).([]any) {
			m := asMap(t, x)
			v := asMap(t, m["version"])
			tick, i := toInt(v["tick"]), toInt(v["i"])
			if tick <= seen {
				continue
			}
			th := asCID(t, m["id"])
			if i == 0 {
				th = asCID(t, asMap(t, m["record"])["thread"])
			}
			rows = append(rows, row{tick, i, th})
		}
		if len(rows) == 0 {
			return
		}
		sort.Slice(rows, func(a, b int) bool {
			return rows[a].tick < rows[b].tick || (rows[a].tick == rows[b].tick && rows[a].i < rows[b].i)
		})
		for _, r := range rows {
			ok(t)(k.Op("due", dueArg(r.thread)))
		}
		seen = rows[len(rows)-1].tick
	}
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

// putProgram: a program record for wasm (its module block put first).
func putProgram(t testing.TB, k *Kernel, name string, wasm []byte, extra map[string]any) cid.Cid {
	t.Helper()
	c := rawCID(wasm)
	if err := k.PutBlock(c.Bytes(), wasm); err != nil {
		t.Fatal(err)
	}
	p := map[string]any{"kind": "program", "name": name, "description": "", "code": map[string]any{"wasm": c}, "inputs": map[string]any{}, "services": []any{}}
	for key, v := range extra {
		p[key] = v
	}
	return asCID(t, ok(t)(k.Op("put", p)))
}

func readFile(t testing.TB, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ------------------------------------------------------------------ files for skein_boot (WP-K6b)

func gitBlob(t testing.TB, src store.Store, b []byte) cid.Cid {
	t.Helper()
	obj := append([]byte(fmt.Sprintf("blob %d\x00", len(b))), b...)
	sum := sha1.Sum(obj)
	h, err := mh.Encode(sum[:], mh.SHA1)
	if err != nil {
		t.Fatal(err)
	}
	c := cid.NewCidV1(cid.GitRaw, h)
	if err := src.Put(c.Bytes(), obj); err != nil {
		t.Fatal(err)
	}
	return c
}

// walk: every regular file under dir (`.git` skipped) as {path, mode, blob}, put into src.
func walk(t testing.TB, src store.Store, dir string) []any {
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
		out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": gitBlob(t, src, b)})
	}
	return out
}

// image: images/default plus an etc/apps.json installing `install`.
func image(t testing.TB, src store.Store, appsJSON string) []any {
	img := walk(t, src, filepath.Join(root, "images", "default"))
	if appsJSON != "" {
		img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": gitBlob(t, src, []byte(appsJSON))})
	}
	return img
}

func bootArgs(image []any, apps map[string]any, handle string) []byte {
	return dagcbor.MustEncode(map[string]any{"image": image, "apps": apps, "identity": identity, "handle": handle, "time": []any{1764547200, 0}})
}

// dueArg: the `due` op's argument, {thread, time} (the host's clock for the call).
func dueArg(thread cid.Cid) map[string]any {
	return map[string]any{"thread": thread, "time": []any{time.Now().Unix(), int64(time.Now().Nanosecond())}}
}

// refusalIn: the refusal an answer carries — its {response}, the kernel's JSON body
// {"status":"error","code","description"} (D-11) — as {status, code?, reason}; nil: none.
func refusalIn(m map[string]any) map[string]any {
	r, ok := m["response"].(map[string]any)
	if !ok {
		return nil
	}
	var b struct{ Status, Code, Description string }
	body, _ := r["body"].([]byte)
	if json.Unmarshal(body, &b) != nil || b.Status != "error" {
		return nil
	}
	out := map[string]any{"status": r["status"], "reason": b.Description}
	if b.Code != "" {
		out["code"] = b.Code
	}
	return out
}
