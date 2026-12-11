package pool

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuel"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store/mem"
)

// fuelRows: the test instance's rows, the claim and root's fuel declaration (kernel.fuel).
var fuelRows = append(append([]any{}, rows...),
	map[string]any{"kind": "request", "path": "/claim", "role": "user", "handler": "kernel.claim"},
	map[string]any{"kind": "request", "path": "/kernel/fuel", "role": "root", "handler": "kernel.fuel"},
)

// Kernel-app fuel stage: root re-declares the instance's fuel compiler (kernel/fuel) to A' — skein's
// compiler with a custom section appended: another name, the same rules. The code of the next step
// is counted with A': a host that has only A cannot run it (its kernel call fails, the kernel copy
// is dead, nothing is written: the instance stalls there), and a host that has A' runs it.
func TestFuelCompilerRedeclared(t *testing.T) {
	// A custom section "skein-test", one byte of payload.
	other := append(append([]byte(nil), fuelwasm.Bytes()...), 0, 12, 10, 's', 'k', 'e', 'i', 'n', '-', 't', 'e', 's', 't', 1)
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			both, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes(), other)
			if err != nil {
				t.Fatal(err)
			}
			defer both.Close()
			onlyA, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			defer onlyA.Close()
			s := mem.New()
			p, _ := newPool(t, both, s, Config{})
			makeInstanceWith(t, p, "a", fuelRows)
			root := newKey(t)
			if c := commitSigned(t, p, "a", signedReq(t, root, "/claim", nil)); committed(c) == nil {
				t.Fatalf("the claim: %+v", c)
			}
			commit(t, p, "a", "/c") // counted with A
			body := dagcbor.MustEncode(map[string]any{"compiler": fuel.RawCID(other)})
			c := commitSigned(t, p, "a", signedReq(t, root, "/kernel/fuel", body))
			if committed(c) == nil {
				t.Fatalf("kernel.fuel: %+v", c)
			}
			n := logLen(t, p, "a")
			p.Close()

			// A host with A only: the check (next.main.pass) cannot be counted; nothing written.
			pa, _ := newPool(t, onlyA, s, Config{})
			err = pa.View(context.Background(), "a", func(c *Call) error {
				_, err := c.Check(request("/c", []byte("x")))
				return err
			})
			if err == nil || !strings.Contains(err.Error(), "this host does not have the declared fuel compiler") {
				t.Fatalf("a host without A': %v", err)
			}
			pa.Close()

			// A host with A': the same request runs.
			pb, _ := newPool(t, both, s, Config{})
			if logLen(t, pb, "a") != n {
				t.Fatal("written by the host without the compiler")
			}
			commit(t, pb, "a", "/c")
		})
	}
}

// Two hosts, one count (kernel-app fuel stage): two Engines — each its own fuel compiler and cache of
// counted programs — over two stores made alike, the same request: the same step record, its fuel
// included (but for its `at`: each due call its own time), on every backend.
func TestTwoHostsOneCount(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			arrival := request("/c", []byte("two hosts"))
			var steps, parts []map[string]any
			for range 2 {
				e, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
				if err != nil {
					t.Fatal(err)
				}
				defer e.Close()
				p, _ := newPool(t, e, mem.New(), Config{})
				makeInstance(t, p, "a")
				c, err := commitOn(t, p, "a", arrival, checkOn(t, p, "a", arrival))
				if err != nil || committed(c) == nil {
					t.Fatalf("%+v %v", c, err)
				}
				if err := runDue(p, "a"); err != nil { // the handler's step: the due service's call
					t.Fatal(err)
				}
				if err := p.View(context.Background(), "a", func(c *Call) error {
					rows, _ := ok(t)(c.Op("events", map[string]any{"name": "kernel/step", "latest": true})).([]any)
					if len(rows) != 1 {
						t.Fatalf("%d kernel/step rows", len(rows))
					}
					steps = append(steps, asMap(t, rows[0]))
					parts = append(parts, kernelPartOf(t, c, asMap(t, asMap(t, rows[0])["record"])))
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			rec := parts[0]
			if f, _ := rec["fuel"].(int64); f <= 0 {
				t.Fatalf("the step ran no counted code: %v", rec)
			}
			// Each host's due call tells its own time (kernel-app stage 4: a step's `at` is its call's):
			// the kernel parts are the same but for `at`, the fuel included.
			for _, p := range parts {
				delete(p, "at")
			}
			if !reflect.DeepEqual(parts[0], parts[1]) {
				t.Fatalf("the two hosts recorded other steps:\n%v\n%v", parts[0], parts[1])
			}
		})
	}
}
