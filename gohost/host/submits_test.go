package host

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// S2-b: a submit from app code, through the whole host. The test app's step (/submitfact) states the
// fact next/submitting/<txid>/submit {beef}; the host submits the beef unsigned to the same instance's
// /next/submit row (checks chain.beef, callback next/svc, answer /read).

// submitFact: h's step states next/submitting/<txid>/<rest> with beef (none when nil).
func (v *env) submitFact(h, txid, rest string, beef []byte) string {
	v.t.Helper()
	body := map[string]any{"name": txid + "/" + rest}
	if beef != nil {
		body["beef"] = beef
	}
	if r := v.post("/@"+h+"/submitfact", dagcbor.MustEncode(body)); r.status != 200 {
		v.t.Fatalf("submitfact: %s", r)
	}
	return "next/submitting/" + txid + "/" + rest
}

// submitsSent: a Submits' sends (onSent).
type submitsSent struct {
	mu  sync.Mutex
	got []string // "<handle> <status> <code>"
}

func (s *submitsSent) hook(x submit, status int, code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, x.handle+" "+strconv.Itoa(status)+" "+code)
}

func (s *submitsSent) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.got...)
}

// quietSubmits: the host's own Submits closed (it sends nothing more) and a fresh one, not started, the
// test passes by hand (pass on its goroutine), its sends counted.
func (v *env) quietSubmits() (*Submits, *submitsSent) {
	v.t.Helper()
	v.h.sb.Close()
	s := newSubmits(v.h)
	got := &submitsSent{}
	s.onSent = got.hook
	v.t.Cleanup(s.Close)
	return s, got
}

// funded: a spend of a freshly funded, mined transaction (its header taken).
func (v *env) funded() (txid string, beef []byte) {
	v.t.Helper()
	f := v.chain.Fund(1)
	v.headers(v.chain.Mine(f))
	t1 := v.chain.Spend(f, 0, 900, nil)
	return t1.TxID().String(), chaintest.BEEF(v.t, t1)
}

func TestSubmitFromApp(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", false)
		v.appRecord("app")
		txid, beef := v.funded()
		v.submitFact("app", txid, "submit", beef)
		waitUntil(t, "the node holds the transaction", func() bool { return len(v.nodeFacts("chain/tx/"+txid)) > 0 })
		waitUntil(t, "the node's watcher fact of app", func() bool {
			return len(v.nodeFacts("chain/watcher/tx/"+txid+"/app/next/svc")) == 1
		})
		v.exactly("app", "next/svc", 10*time.Second)
		if n := len(v.doors("app", "next/svc")); n != 1 {
			t.Fatalf("app heard next/svc %d times", n)
		}
	})
}

func TestSubmitSeenTwice(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", false)
		v.appRecord("app")
		txid, beef := v.funded()
		name := v.submitFact("app", txid, "submit", beef)
		v.submitFact("app", txid, "submit", beef) // the same fact by a second step
		watcher := "chain/watcher/tx/" + txid + "/app/next/svc"
		waitUntil(t, "the node's watcher fact of app", func() bool { return len(v.nodeFacts(watcher)) > 0 })
		v.exactly("app", "next/svc", 10*time.Second)
		// A second notice of the same fact once it is done: nothing sent.
		v.h.sb.Notices("app", []pool.Notice{{Op: "emit", V: emitOf(name)}})
		time.Sleep(500 * time.Millisecond)
		if n := len(v.nodeFacts(watcher)); n != 1 {
			t.Fatalf("the node stated the watcher fact %d times", n)
		}
		if n := len(v.doors("app", "next/svc")); n != 1 {
			t.Fatalf("app heard next/svc %d times", n)
		}
	})
}

// emitOf: an `emit` notice's value for a fact named name.
func emitOf(name string) []byte {
	return dagcbor.MustEncode(map[string]any{"address": name, "message": map[string]any{"event": name}})
}

func TestSubmitAfterRestart(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", false)
		v.appRecord("app")
		txid, beef := v.funded()
		v.h.sb.Close() // the host stops before it sends: the fact is saved, nothing sent
		v.submitFact("app", txid, "submit", beef)
		time.Sleep(300 * time.Millisecond)
		watcher := "chain/watcher/tx/" + txid + "/app/next/svc"
		if n := len(v.nodeFacts(watcher)); n != 0 {
			t.Fatalf("sent by a closed Submits: %d", n)
		}
		v.stop()
		v.start() // the start's whole read finds it
		waitUntil(t, "sent at the start", func() bool { return len(v.nodeFacts(watcher)) == 1 })
		v.exactly("app", "next/svc", 10*time.Second)

		// A second start sends nothing: done at the node (whole read on this goroutine).
		tip := v.tipOf("chain")
		s, got := v.quietSubmits()
		s.all = true
		if !s.pass() {
			t.Fatal("pass")
		}
		v.stop()
		v.start()
		time.Sleep(500 * time.Millisecond)
		if g := got.all(); len(g) != 0 || v.tipOf("chain") != tip {
			t.Fatalf("a second start submitsSent %v (node tip moved: %v)", g, v.tipOf("chain") != tip)
		}
		if n := len(v.doors("app", "next/svc")); n != 1 {
			t.Fatalf("app heard next/svc %d times", n)
		}
	})
}

func TestSubmitRefused(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		lb := &logBuf{}
		v := newEnv(t, b, opt{log: lb.logger()})
		v.app("app", false)
		v.appRecord("app")
		s, got := v.quietSubmits()
		// A parent mined at a height the node has no header for: the node's door refuses the BEEF.
		f := v.chain.Fund(1)
		v.chain.Mine(f)
		t1 := v.chain.Spend(f, 0, 900, nil)
		txid := t1.TxID().String()
		name := v.submitFact("app", txid, "submit", chaintest.BEEF(t, t1))
		s.pending[submit{handle: "app", name: name}] = struct{}{}
		if !s.pass() {
			t.Fatal("a refusal kept")
		}
		g := got.all()
		t.Logf("the front answered: %v", g)
		if len(g) != 1 || !strings.HasPrefix(g[0], "app 4") || strings.HasSuffix(g[0], "ERR_KNOWN") {
			t.Fatalf("submitsSent %v", g)
		}
		if n := strings.Count(lb.String(), "an app's submit refused"); n != 1 {
			t.Fatalf("%d refusal lines:\n%s", n, lb.String())
		}
		if len(s.pending) != 0 {
			t.Fatal("kept")
		}
		if !s.pass() || len(got.all()) != 1 {
			t.Fatalf("tried again: %v", got.all())
		}
		if len(v.nodeFacts("chain/tx/"+txid)) != 0 || len(v.doors("app", "next/svc")) != 0 {
			t.Fatal("something recorded")
		}

		// A fact with no beef: logged, dropped, nothing sent.
		name = v.submitFact("app", strings.Repeat("ab", 32), "submit", nil)
		s.pending[submit{handle: "app", name: name}] = struct{}{}
		if !s.pass() || len(got.all()) != 1 {
			t.Fatalf("submitsSent %v", got.all())
		}
		if n := strings.Count(lb.String(), "holds no beef"); n != 1 {
			t.Fatalf("%d no-beef lines", n)
		}
	})
}

func TestSubmitSkips(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		s, got := v.quietSubmits()
		// The node's own notices: ignored.
		s.Notices(v.h.Node(), []pool.Notice{{Op: "failed"}, {Op: "emit", V: emitOf("next/submitting/ab/submit")}})
		if len(s.pending) != 0 || len(s.full) != 0 {
			t.Fatalf("the node's notices kept: %v %v", s.pending, s.full)
		}
		// An instance holding its own chain app, and a stopped one: skipped; app (the control): submitsSent.
		v.app("own", false)
		c := rawCID([]byte("own"))
		if err := v.h.Store().PutRecords(store.KV{Key: store.InstanceKey("own"), Value: dagcbor.MustEncode(map[string]any{"entry": c, "genesis": c, "tree": c, "own_chain": true, "apps": []any{"next"}})}); err != nil {
			t.Fatal(err)
		}
		v.app("st", false)
		v.appRecord("st")
		v.app("app", false)
		v.appRecord("app")
		for _, h := range []string{"own", "st", "app"} {
			txid, beef := v.funded()
			name := v.submitFact(h, txid, "submit", beef)
			if h == "st" {
				s.pending[submit{handle: h, name: name}] = struct{}{}
			}
		}
		if err := v.h.StopInstance(context.Background(), "st"); err != nil {
			t.Fatal(err)
		}
		s.all = true
		if !s.pass() {
			t.Fatal("pass")
		}
		if g := got.all(); len(g) != 1 || !strings.HasPrefix(g[0], "app ") {
			t.Fatalf("submitsSent %v", g)
		}
	})
}
