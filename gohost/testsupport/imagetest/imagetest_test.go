package imagetest_test

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

var identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

func wasm(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "kernel-zig", "test", "call", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A Spec made through the {image} arrival: the instance is made (its first step installs the apps),
// a second image is refused (409), and a request on a system row reaching an app's program runs.
func TestImageMakesAnInstance(t *testing.T) {
	b := enginetest.Backends()[0]
	e, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	st := mem.New()
	p, err := pool.New(pool.Config{Engine: e, Store: st})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	spec := imagetest.Spec{
		Rows: []any{
			map[string]any{"kind": "request", "path": "/kernel/head", "role": "root", "handler": "kernel.head"},
			map[string]any{"kind": "read", "path": "/r", "role": "anyone", "handler": "next.main.read"},
		},
		Apps:     []imagetest.App{imagetest.Next(wasm(t, "next.wasm")), imagetest.Probe(wasm(t, "probe.wasm"))},
		Identity: identity,
		Handle:   "a",
	}
	im := imagetest.MustBuild(t, spec)
	out, err := p.Image(ctx, "a", im.Given, im.Input, time.Unix(1, 0))
	if err != nil || !out.Wrote {
		t.Fatalf("%+v %v", out, err)
	}
	var first store.SettledStep
	if err := p.View(ctx, "a", func(v store.View) error {
		var ok bool
		first, ok, err = store.FirstStep(v)
		if !ok {
			t.Fatal("no first step")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	heads := map[string]bool{}
	for _, f := range first.Facts {
		heads[f] = true
	}
	if !heads["kernel/head/next/app"] || !heads["kernel/head/probe/app"] {
		t.Fatalf("first step facts %v", first.Facts)
	}
	again, err := p.Image(ctx, "a", im.Given, im.Input, time.Unix(2, 0))
	if err != nil || again.Wrote || again.Response == nil || again.Response.Status != 409 {
		t.Fatalf("a second image: %+v %v", again, err)
	}
	rec := map[string]any{"kind": "request", "payload": map[string]any{"method": "GET", "path": "/r", "query": "", "headers": map[string]any{}, "body": []byte{}}}
	r, err := p.Enter(ctx, "a", map[string]any{"request": map[string]any{"record": rec}}, time.Unix(3, 0))
	if err != nil || r.Response == nil || r.Wrote {
		t.Fatalf("a read: %+v %v", r, err)
	}
	if r.Response.Status != 200 {
		t.Fatalf("a read: %d %s", r.Response.Status, r.Response.Body)
	}
}
