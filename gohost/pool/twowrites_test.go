package pool

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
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
		if got := lines.count() - before; got != plain {
			t.Fatalf("the handler's steps ran %d times; a commit that never lost runs %d", got, plain)
		}
		if logLen(t, p, "a") != n+1 {
			t.Fatal("not written once")
		}
	})
}

// A failure after write 1 (write 2, the entry's processing) is not "not appended": the entry is
// recorded; the COMMIT answers *NotProcessed naming it and is never committed again; nothing is
// answered yet. The instance's next job processes it first (its COMMIT kicks), once: the request's
// thread's fact (design 2d) is raised then.
func TestTwoWritesNotProcessed(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			f := &faulty{Engine: s}
			p, rec := newPool(t, e, f, Config{})
			makeInstance(t, p, "a")
			ready := check(t, p, "a", "/ping")
			n, before := logLen(t, p, "a"), len(rec.of("a"))
			f.set(failNth("a", 2, 1, errDisk), nil) // write 1 passes; write 2 fails
			var c Committed
			err := p.Job(context.Background(), "a", func(w *Writer) error {
				var err error
				c, err = ready.in(w)
				return err
			})
			f.set(nil, nil)
			var np *NotProcessed
			if !errors.Is(err, ErrNotProcessed) || errors.Is(err, ErrNotAppended) || !errors.As(err, &np) || !np.Entry.Defined() {
				t.Fatalf("%+v %v", c, err)
			}
			if logLen(t, p, "a") != n+1 {
				t.Fatal("the entry is not recorded once")
			}
			st := stateOf(t, p, "a")
			if lg, _ := st["log"].(cid.Cid); !lg.Equals(np.Entry) || processed(t, p, "a") != n {
				t.Fatalf("processed already: %v", st)
			}
			// Write 1's statements only: the commit step (kernel/step, kernel/thread/<T>) and its
			// request (kernel/request/ping); nothing of the handler.
			if got := rec.of("a")[before:]; len(got) != 3 || len(stepsIn(got)) != 1 || len(rec.emits("a")) != 0 {
				t.Fatalf("%v", got)
			}
			// The next job: its COMMIT processes the leftover first, then its own entry.
			commit(t, p, "a", "/c")
			if logLen(t, p, "a") != n+2 {
				t.Fatal("committed again, or the next not written")
			}
			if got := processed(t, p, "a"); got != n+2 {
				t.Fatalf("processed %d", got)
			}
			// The leftover's thread (its commit step, then its handler's) and the next request's (the
			// same two), the leftover's first, its thread's input the entry the COMMIT named.
			fs := stepsIn(rec.of("a")[before:])
			if len(fs) != 4 {
				t.Fatalf("%d steps of threads", len(fs))
			}
			var th map[string]any
			if err := p.View(context.Background(), "a", func(c *Call) error {
				r, err := c.Op("get", threadOfFact(fs[0]))
				if err == nil {
					th, err = dagcbor.Map(r.OK)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if in, _ := th["input"].(cid.Cid); !in.Equals(np.Entry) {
				t.Fatalf("the first fact's thread: %v", th)
			}
		})
	})
}

// O-7: a processing failure at kernel level stops that writer, and the entry is found again at the
// next start: here every write 2 fails, so Recover (the host's start of the instance) fails too — the
// host then does not start (host.go recoverAll). Once the store writes again, Recover processes it,
// and its facts, stated now for the first time, are reported (no replay: plan-host-events.md
// section 11).
func TestTwoWritesNotProcessedAtStart(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		f := &faulty{Engine: mem.New()}
		p, rec := newPool(t, e, f, Config{})
		makeInstance(t, p, "a")
		ready := check(t, p, "a", "/ping")
		n, before := logLen(t, p, "a"), len(rec.of("a"))
		f.set(failNth("a", 2, 0, errDisk), nil) // write 1 passes; every later write fails
		err := p.Job(context.Background(), "a", func(w *Writer) error {
			_, err := ready.in(w)
			return err
		})
		if !errors.Is(err, ErrNotProcessed) {
			t.Fatal(err)
		}
		rerr := p.Recover(context.Background(), "a")
		f.set(nil, nil)
		if rerr == nil || !strings.Contains(rerr.Error(), "pool: start a:") {
			t.Fatalf("Recover: %v", rerr)
		}
		t.Logf("Recover with the entry's processing failing: %v", rerr)
		if got := processed(t, p, "a"); got != n || logLen(t, p, "a") != n+1 {
			t.Fatalf("skipped or lost: processed %d", got)
		}
		emits := len(rec.emits("a"))
		if len(stepsIn(rec.of("a")[before:])) != 1 {
			t.Fatalf("%v", rec.of("a")[before:])
		}
		if err := p.Recover(context.Background(), "a"); err != nil {
			t.Fatal(err)
		}
		if got := processed(t, p, "a"); got != n+1 {
			t.Fatalf("processed %d", got)
		}
		if len(stepsIn(rec.of("a")[before:])) != 2 || len(rec.emits("a")) <= emits {
			t.Fatalf("the entry's facts not reported: %v", rec.of("a"))
		}
	})
}
