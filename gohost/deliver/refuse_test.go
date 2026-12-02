package deliver

import (
	"context"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// A refusal by the watcher's own check is FINAL (Q2): nothing written, the marker unmoved, Wait
// says Refused with the refusal; it is not retried. A later loop (a Wait, a start) reads from the
// marker and offers it again — once per loop start — and it is refused again, nothing written.
func TestFinalRefusal(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		txs := v.spends(2)
		evs := v.register("ov", "/submit-no", txs[0])
		r := v.wait(evs, Refused)
		if r.Status != 418 || r.Code != "ERR_NO" || r.Reason != "no" {
			t.Fatalf("%+v", r)
		}
		if !v.settledAll(5 * time.Second) {
			t.Fatal("a loop still runs")
		}
		d := v.current()
		offers, retries := d.cost.offers.Load(), d.cost.retries.Load()
		if offers != 1 || retries != 0 {
			t.Fatalf("offered %d times, %d retries", offers, retries)
		}
		if m := v.marker("ov", "next/no"); m != nil || len(v.doors("ov", "next/no")) != 0 {
			t.Fatalf("something was written: marker %v", m)
		}
		// Asked again: a loop from the marker offers it once more.
		v.wait(evs, Refused)
		if n := d.cost.offers.Load(); n != 2 {
			t.Fatalf("offered %d times", n)
		}
		// A later event of the same callback: the loop offers the refused one first, then it.
		evs2 := v.register("ov", "/submit-no", txs[1])
		v.wait(evs2, Refused)
		if m := v.marker("ov", "next/no"); m != nil {
			t.Fatalf("marker %v", m)
		}
		// A new process's start offers both again (no host record of a refusal).
		v.renew()
		if !v.settledAll(10 * time.Second) {
			t.Fatal("a loop still runs")
		}
		if n := v.current().cost.offers.Load(); n != 2 {
			t.Fatalf("the start offered %d", n)
		}
	})
}

// A refusal that depends on the watcher's state (409 ERR_SPENT from next.main.unspent once the
// instance's next/spent head exists) is final too: not retried, the next offered.
func TestStateRefusal(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov", true)
		v.start()
		txs := v.spends(3)
		first := v.register("ov", "/submit-once", txs[0])
		v.wait(first, Delivered)
		// /spend: the instance's own request sets next/spent.
		var ready dagcbor.Raw
		if err := v.p.View(context.Background(), "ov", func(c *pool.Call) error {
			r, err := c.Check(request("/spend", nil))
			if err != nil {
				return err
			}
			fs, _ := dagcbor.Fields(r.OK)
			ready = fs["ready"]
			return nil
		}); err != nil || ready == nil {
			t.Fatalf("/spend: %v", err)
		}
		if err := v.p.Job(context.Background(), "ov", func(w *pool.Writer) error {
			_, err := w.Commit(ready)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		second := v.register("ov", "/submit-once", txs[1])
		r := v.wait(second, Refused)
		if r.Status != 409 || r.Code != "ERR_SPENT" {
			t.Fatalf("%+v", r)
		}
		third := v.register("ov", "/submit-once", txs[2])
		v.wait(third, Refused)
		if !v.settledAll(5 * time.Second) {
			t.Fatal("a loop still runs")
		}
		if n := v.current().cost.retries.Load(); n != 0 {
			t.Fatalf("%d retries", n)
		}
		got := v.doors("ov", "next/once")
		if len(got) != 1 || order(got[0], *first[0].Place) != 0 || order(*v.marker("ov", "next/once"), *first[0].Place) != 0 {
			t.Fatalf("delivered %v", got)
		}
	})
}
