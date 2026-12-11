package pool

import (
	"context"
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
