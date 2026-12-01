package chain

import (
	"context"
	"sync"
	"testing"

	"github.com/shruggr/skein/gohost/kernel"
)

// race: the submissions run at the same moment; their outcomes in order.
func (v *env) race(subs ...func() submitted) []submitted {
	out := make([]submitted, len(subs))
	var start, wg sync.WaitGroup
	start.Add(1)
	for i, f := range subs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start.Wait()
			out[i] = f()
		}()
	}
	start.Done()
	wg.Wait()
	return out
}

func (v *env) sub(h string, body []byte) func() submitted {
	return func() submitted { return v.submit(context.Background(), h, "/submit", body) }
}

// One transaction registered at once by two instances: both commit, each hears its own event. By
// one instance twice at once: one commits, the other is 409 ERR_KNOWN.
func TestSameTransaction(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov1")
		v.instance("ov2")
		f := v.funded(2)
		body := beefOf(t, v.chain.spend(f, 0, 900))
		got := v.race(v.sub("ov1", body), v.sub("ov2", body))
		for i, h := range []string{"ov1", "ov2"} {
			v.one(got[i])
			if ev := got[i].regs[0].Events; len(ev) != 1 || ev[0].Address != WatchAddress(h, "next/svc") {
				t.Fatalf("%s: %+v", h, ev)
			}
		}
		body = beefOf(t, v.chain.spend(f, 1, 900))
		got = v.race(v.sub("ov1", body), v.sub("ov1", body))
		won := 0
		for _, s := range got {
			if s.err != nil || len(s.regs) != 1 {
				t.Fatalf("%+v", s)
			}
			if committed(s.regs[0].Committed) != nil {
				won++
			} else {
				v.expectRefused(s.regs[0].Committed.Reply, 409, "ERR_KNOWN")
			}
		}
		if won != 1 {
			t.Fatalf("%d committed", won)
		}
	})
}

// Two conflicting spends registered at the same moment, through two instances and through one:
// exactly one is recorded; the other is 409 ERR_SPENT and its watcher hears nothing (Pebble).
func TestConflictingSpends(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		st := pebbleStore(t, t.TempDir())
		t.Cleanup(func() { st.Close() })
		v := newEnv(t, e, envOpt{st: st})
		v.instance("ov1")
		v.instance("ov2")
		const rounds = 20
		f := v.funded(rounds)
		for i := 0; i < rounds; i++ {
			a := v.chain.spend(f, uint32(i), 900)
			b := v.chain.spend(f, uint32(i), 800)
			hb := "ov2"
			if i%2 == 1 {
				hb = "ov1" // through one instance
			}
			got := v.race(v.sub("ov1", beefOf(t, a)), v.sub(hb, beefOf(t, b)))
			won := -1
			for j, s := range got {
				if s.err != nil || len(s.regs) != 1 || s.regs[0].Err != nil {
					t.Fatalf("round %d: %+v", i, s)
				}
				if committed(s.regs[0].Committed) != nil {
					if won >= 0 {
						t.Fatalf("round %d: both recorded", i)
					}
					won = j
					continue
				}
				v.expectRefused(s.regs[0].Committed.Reply, 409, "ERR_SPENT")
				if len(s.regs[0].Events) != 0 {
					t.Fatalf("round %d: the loser heard %+v", i, s.regs[0].Events)
				}
			}
			if won < 0 {
				t.Fatalf("round %d: neither recorded", i)
			}
			winner, loser := a, b
			if won == 1 {
				winner, loser = b, a
			}
			if len(v.facts("chain/tx/"+winner.TxID().String())) == 0 || len(v.facts("chain/tx/"+loser.TxID().String())) != 0 {
				t.Fatalf("round %d: the node's facts", i)
			}
		}
	})
}
