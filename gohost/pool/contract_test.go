package pool

import (
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// THE STEP IS THE CONTRACT (plan-ka-step-contract): two writers on one instance that share no queue,
// the race fixed by the test itself — B's handler step reads next/spent absent; just before its
// write, A's handler's due call lands on the other writer (writes next/spent); B's write is refused
// on that read and the host calls again. Each settled step holds what the host handed in and what
// it counted: B's handler step's `at` is the time its due call was given (the call again is told
// the same time), A's its own; each handler step's arrival is {due: null}, its fuel counted; each
// admitting step's arrival links its own stored request record — the block its kernel part's
// `request` links, stored once — its fuel 0; B's handler step settled after A's (its parent).
func TestStepContractTwoWriters(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p, _ := newPool(t, e, ws, Config{})
			makeInstanceWith(t, p, "a", guardRows)
			if err := runDue(p, "a"); err != nil {
				t.Fatal(err)
			}
			x, y := request("/spend", []byte("x")), request("/spend", []byte("y"))
			cx, err := enter(t, p, "a", x)
			if err != nil || !committed(cx) {
				t.Fatalf("%+v %v", cx, err)
			}
			cy, err := enter(t, p, "a", y)
			if err != nil || !committed(cy) {
				t.Fatalf("%+v %v", cy, err)
			}
			tx, ty := threadOf(cx), threadOf(cy)
			atA, atB := time.Unix(1_800_000_001, 0), time.Unix(1_800_000_000, 0)
			below(t, p, "a", func(wa *Writer) {
				below(t, p, "a", func(wb *Writer) {
					from := ws.count()
					fired := false
					ws.setBefore(func(set string) {
						if set != "a" || fired {
							return
						}
						fired = true
						if d, err := wa.due(tx, atA); err != nil || !d.Stepped {
							t.Fatalf("A's handler: %+v %v", d, err)
						}
					})
					if d, err := wb.due(ty, atB); err != nil || !d.Stepped {
						t.Fatalf("B's handler: %+v %v", d, err)
					}
					ws.setBefore(nil)
					cs := ws.since(from)
					if len(cs) != 3 || cs[0].err != nil || cs[2].err != nil {
						t.Fatalf("%d commits, want 3 (A's, B's refused, B's again): %+v", len(cs), cs)
					}
					refusedOn(t, cs[1].err, "next/spent")
				})
			})
			onView(t, p, "a", func(v store.View) {
				steps := func(th cid.Cid) []store.SettledStep {
					var out []store.SettledStep
					for _, f := range versionsOf(t, v, store.ThreadFacts+th.String()) {
						if f.I != 0 {
							continue
						}
						st, err := store.ReadStep(v, f.Record)
						if err != nil {
							t.Fatal(err)
						}
						out = append(out, st)
					}
					if len(out) != 2 {
						t.Fatalf("thread %s: %d steps, want its admitting step and its handler step", th, len(out))
					}
					return out
				}
				sa, sb := steps(tx), steps(ty)
				for i, w := range []struct {
					s  []store.SettledStep
					at time.Time
				}{{sa, atA}, {sb, atB}} {
					adm, h := w.s[0], w.s[1]
					req, ok := kernelPartOf(t, v, readMap(t, v, adm.CID))["request"].(cid.Cid)
					if got, _ := adm.Arrival["request"].(cid.Cid); !ok || got != req || adm.Fuel != 0 {
						t.Fatalf("writer %d's admitting step: arrival %v, its kernel part's request %v, fuel %d", i, adm.Arrival, req, adm.Fuel)
					}
					if d, there := h.Arrival["due"]; !there || d != nil || len(h.Arrival) != 1 {
						t.Fatalf("writer %d's handler step: arrival %v", i, h.Arrival)
					}
					if h.At != w.at.UnixMilli() || h.Fuel <= 0 {
						t.Fatalf("writer %d's handler step: at %d (want %d), fuel %d", i, h.At, w.at.UnixMilli(), h.Fuel)
					}
				}
				if sb[1].Parent != sa[1].CID {
					t.Fatalf("B's handler step's parent %s, want A's handler step %s", sb[1].Parent, sa[1].CID)
				}
			})
		})
	})
}
