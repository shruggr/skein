package pool

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// Design 2c (format 16): a COMMIT saves its entry alone (write 1), then processes it (write 2).

// stepLines: a pool log that counts the kernel's step lines (`say`, at Debug; each, ended or
// failed, carries the step's fuel: " · fuel <n>", scheduler.zig timing): how often a handler ran,
// whether or not its write was saved.
type stepLines struct {
	mu sync.Mutex
	n  int
}

func (h *stepLines) Enabled(context.Context, slog.Level) bool { return true }
func (h *stepLines) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, " · fuel ") {
		h.mu.Lock()
		h.n++
		h.mu.Unlock()
	}
	return nil
}
func (h *stepLines) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *stepLines) WithGroup(string) slog.Handler      { return h }
func (h *stepLines) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.n
}

// On a lost condition only the CHECK runs again: the store refuses the COMMIT's write 1 (its -3,
// the kernel's `again`, kind store); the handler has not run; the CHECK runs again, the commit
// lands, and the handler runs as often as on a commit that never lost (once).
func TestTwoWritesRerunRunsHandlerOnce(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New()}
		lines := &stepLines{}
		p, _ := newPool(t, e, f, Config{Log: slog.New(lines)})
		makeInstance(t, p, "a")
		// A commit that never lost: its handler's step lines.
		before := lines.count()
		commit(t, p, "a", "/ping")
		plain := lines.count() - before
		if plain < 1 {
			t.Fatalf("%d step lines for a plain commit", plain)
		}
		a := request("/ping", []byte("x"))
		r := checkOn(t, p, "a", a)
		n := logLen(t, p, "a")
		before = lines.count()
		f.set(failNth("a", 1, 1, &store.Refused{Key: []byte("k")}), nil)
		c, err := commitOn(t, p, "a", a, r)
		f.set(nil, nil)
		if err != nil || committed(c) == nil || c.Reruns != 1 {
			t.Fatalf("%+v %v", c, err)
		}
		if err := runDue(p, "a"); err != nil { // the handler's step: the due service's call
			t.Fatal(err)
		}
		if got := lines.count() - before; got != plain {
			t.Fatalf("the handler's steps ran %d times; a commit that never lost runs %d", got, plain)
		}
		if logLen(t, p, "a") != n+1 {
			t.Fatal("not written once")
		}
	})
}

// A COMMIT's write is its entry and commit step alone (kernel-app stage 3); the handler's step is its
// due call, a job of its own (the due service's). That due call failing (its write refused) writes
// nothing and the writer is made fresh; the COMMIT answered committed already: the entry is
// recorded, nothing of the handler ran; the thread stays due, and the due call made again (the
// durable due service's) processes it, once: the request's thread's step (design 2d) is stated
// then, its first step's entry the one the COMMIT named.
func TestTwoWritesNotProcessed(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, rec := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			ready := check(t, p, "a", "/ping")
			n, before := logLen(t, p, "a"), len(rec.of("a"))
			var c Committed
			err := p.Job(context.Background(), "a", func(w *Writer) error {
				var err error
				c, err = ready.in(w)
				return err
			})
			if err != nil || committed(c) == nil {
				t.Fatalf("%+v %v", c, err)
			}
			f.set(failNth("a", 1, 1, errDisk), nil) // the handler's due call: its write fails
			if err := runDue(p, "a"); err == nil {
				t.Fatal("the failed due call answered no error")
			}
			f.set(nil, nil)
			admitted, _, _ := admittedOf(t, p, "a", threadOf(c))
			if _, has := committed(c)["answer"]; has {
				t.Fatalf("the COMMIT answered the thread: %v", committed(c))
			}
			if logLen(t, p, "a") != n+1 {
				t.Fatal("the entry is not recorded once")
			}
			if tip := tipOn(t, p, "a"); !tip.Equals(admitted) || processed(t, p, "a") != n {
				t.Fatalf("processed already: the newest step %v", tip)
			}
			// The COMMIT's statements only: the commit step (kernel/step, kernel/thread/<T>) and its
			// request (kernel/request/ping); nothing of the handler.
			if got := rec.of("a")[before:]; len(got) != 3 || len(stepsIn(got)) != 1 || len(rec.emits("a")) != 0 {
				t.Fatalf("%v", got)
			}
			// Made again, as the due service is told the COMMIT's save (twice: a repeat is nothing):
			// processed, once.
			for i := 0; i < 2; i++ {
				if err := runDue(p, "a"); err != nil {
					t.Fatal(err)
				}
				rec.mu.Lock()
				rec.told = nil
				rec.mu.Unlock()
			}
			if logLen(t, p, "a") != n+1 || processed(t, p, "a") != n+1 {
				t.Fatalf("log %d, processed %d", logLen(t, p, "a"), processed(t, p, "a"))
			}
			fs := stepsIn(rec.of("a")[before:])
			if len(fs) != 2 {
				t.Fatalf("%d steps of threads", len(fs))
			}
			// Both steps carry the door COMMIT admitted the request by (kernel-app stage 4).
			var door any
			for i, f := range fs {
				k := rec.kernelOf(t, "a", rec.record(t, "a", f))
				if i == 0 {
					door = k["door"]
				}
				if _, ok := k["door"].(cid.Cid); !ok || k["door"] != door {
					t.Fatalf("step %d's door: %v", i, k)
				}
			}
		})
	})
}
