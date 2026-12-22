package pool

import (
	"context"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// A thread's opening names its program and each step finds it through the app's record, so an app's
// update landing under a continuation refuses that step's write and it runs again on the new program.
// TWO WRITERS SHARING NO QUEUE: pools p1 and p2 over one store; the fixture app `updated`
// (kernel-zig/test/call/updated), its old version installed. THE INTERLEAVING (fixed): a thread R of
// the class `rest` rests on its `gate`, which ends; R's due call on p1 reads the app's record (old)
// and runs the old program; before its write lands, root's install of the new version lands whole on
// p2 (objects and head, each with its handler step). R's write: refused (its read of
// kernel/head/updated/app changed); the call again reads the new record and runs the new program; its
// step lands once, its fact stated once, by the new version.
func TestAppUpdatedUnderAContinuation(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p1, _ := newPool(t, e, ws, Config{})
			p2 := secondPool(t, p1)
			rows := append([]any{}, kcRows...)
			for _, n := range []string{"rest", "open"} {
				rows = append(rows, map[string]any{"kind": "request", "path": "/" + n, "role": "anyone", "checks": []any{"updated.pass"}, "handler": "updated." + n})
			}
			old := readFile(t, "kernel-zig/test/call/updated/old/bin/updated.wasm")
			makeImage(t, p1, "a", imagetest.Spec{Rows: rows, Identity: identity, Handle: "a", Apps: []imagetest.App{
				imagetest.Next(readFile(t, "kernel-zig/test/call/next.wasm")),
				imagetest.Probe(readFile(t, "kernel-zig/test/call/probe.wasm")),
				{Name: "updated", Programs: []imagetest.Program{{Role: "updated", Wasm: old}}},
			}})
			root := newKey(t)
			landOn(t, p1, "a", signedReq(t, root, "/claim", nil))
			objects, head := installOf(t, p1, "a", root, "updated", readFile(t, "kernel-zig/test/call/updated/new/bin/updated.wasm"))

			r, err := enter(t, p1, "a", request("/rest", []byte("a note")))
			if err != nil || !committed(r) {
				t.Fatalf("rest: %+v %v", r, err)
			}
			due := func(what string, x Entered) DueOut {
				t.Helper()
				d, err := p1.Due(context.Background(), "a", x.Thread, tick())
				if err != nil || !d.Stepped {
					t.Fatalf("%s: %+v %v", what, d, err)
				}
				return d
			}
			due("rest's first step", r)
			var gate Entered
			onView(t, p1, "a", func(v store.View) {
				st := lastStep(t, p1, "a", r.Thread)
				gate.Thread = kernelPartOf(t, v, st)["launched"].([]any)[0].(cid.Cid)
			})
			landOn(t, p1, "a", request("/open", nil))
			due("the gate", gate)

			fired := false
			ws.setBefore(func(set string) {
				if set != "a" || fired {
					return
				}
				fired = true
				landOn(t, p2, "a", objects)
				landOn(t, p2, "a", head)
			})
			from := ws.count()
			due("rest's continuation", r)
			ws.setBefore(nil)
			if !fired {
				t.Fatal("the install did not fire")
			}
			var refused []seen
			for _, sn := range ws.since(from) {
				if sn.err != nil {
					refused = append(refused, sn)
				}
			}
			if len(refused) != 1 {
				t.Fatalf("refused writes: %+v, want the continuation's one", refused)
			}
			refusedOn(t, refused[0].err, "kernel/head/updated/app")
			if a := answerOf(t, p1, "a", r.Thread)["answer"]; a == nil || string(asMap(t, a)["body"].([]byte)) != "new" {
				t.Fatalf("rest's answer: %v, want the new version's", a)
			}
			onView(t, p1, "a", func(v store.View) {
				fs := versionsOf(t, v, "updated/woken")
				if len(fs) != 1 || readMap(t, v, fs[0].Record)["version"] != "new" {
					t.Fatalf("updated/woken: %+v", fs)
				}
				if n := len(versionsOf(t, v, "kernel/thread/"+r.Thread.String())); n != 4 { // admitted, its first step, the gate's marker, this one
					t.Fatalf("rest's thread has %d rows, want 4", n)
				}
			})
			stepInvariant(t, p1, "a")
		})
	})
}
