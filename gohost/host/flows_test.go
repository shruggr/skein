package host

import (
	"bytes"
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
)

// hostErr: the host's JSON error body.
func hostErr(t testing.TB, r reply) (status, code, desc string) {
	t.Helper()
	var b struct{ Status, Code, Description string }
	if err := json.Unmarshal(r.body, &b); err != nil {
		t.Fatalf("not the host's JSON (%v): %s", err, r)
	}
	return b.Status, b.Code, b.Description
}

func wantErr(t testing.TB, r reply, status int, code string) {
	t.Helper()
	if r.status != status {
		t.Fatalf("want %d %s, got %s", status, code, r)
	}
	if s, c, _ := hostErr(t, r); s != "error" || c != code {
		t.Fatalf("want %d %s, got %s", status, code, r)
	}
}

// The host's own answers: a path that names no instance, a leftover set, a signed request, and the
// node's register row from HTTP (the kernel's 403).
func TestHostAnswers(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		v.app("leftover", false) // a set with a state and no instance record
		wantErr(t, v.get("/nothing"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@nobody/x"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@app%2Fx/read"), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.get("/@leftover/read"), 404, "ERR_NO_INSTANCE")
		r, err := v.do(context.Background(), "GET", "/@app/read", nil, map[string]string{"X-Bsv-Auth-Nonce": "x"})
		if err != nil {
			t.Fatal(err)
		}
		wantErr(t, r, 400, "ERR_AUTH_MALFORMED") // WP-H9: the module gathers the x-bsv-auth-* headers; one alone is malformed
		r = v.post("/@chain/chain/register?watcher=app&callback=next/svc", v.spend())
		wantErr(t, r, 403, "ERR_SERVICE")
		// the kernel's own refusals, written in the host's shape
		wantErr(t, v.get("/@app/nothing"), 404, "ERR_NOT_FOUND")
	})
}

// A read row's answer, as the kernel gave it (status, type, body); a READY's committed answer; a
// waiting thread answered later by the `answered` notice; the same with no answer in time (202).
func TestReadAndReady(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 20 * time.Second})
		v.app("app", true)
		r := v.get("/@app/read?x=1")
		if r.status != 200 || r.header.Get("Content-Type") != "" {
			t.Fatalf("%s %v", r, r.header)
		}
		if m, err := dagcbor.Map(r.body); err != nil || m["read"] != "/read" {
			t.Fatalf("%v %v", m, err)
		}
		r = v.post("/@app/ping", []byte("hi"))
		if r.status != 200 || r.header.Get("Content-Type") != "application/cbor" {
			t.Fatalf("%s %v", r, r.header)
		}
		if m, err := dagcbor.Map(r.body); err != nil || m["path"] != "/ping" || !bytes.Equal(m["body"].([]byte), []byte("hi")) {
			t.Fatalf("%v %v", m, err)
		}
		// /await rests until /ping; its client is answered by `answered`.
		got := make(chan reply, 1)
		go func() { r, _ := v.do(context.Background(), "POST", "/@app/await", nil, nil); got <- r }()
		time.Sleep(500 * time.Millisecond)
		if r := v.post("/@app/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
		select {
		case r := <-got:
			m, err := dagcbor.Map(r.body)
			if r.status != 200 || err != nil || m["woke"] == nil {
				t.Fatalf("%s %v", r, m)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the awaiting request was not answered")
		}
	})
}

func TestReadyTimeout(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 300 * time.Millisecond})
		v.app("app", true)
		start := time.Now()
		r := v.post("/@app/await", nil)
		if r.status != 202 || time.Since(start) < 300*time.Millisecond {
			t.Fatalf("%s after %v", r, time.Since(start))
		}
		var acc struct{ Status, Description, Entry, Thread string }
		if err := json.Unmarshal(r.body, &acc); err != nil || acc.Status != "accepted" || acc.Entry == "" || acc.Thread == "" {
			t.Fatalf("%s %+v", r, acc)
		}
		if v.h.Front().Waiting() != 0 {
			t.Fatalf("a waiter left: %d", v.h.Front().Waiting())
		}
		// the late `answered` finds no waiter; the host goes on
		if r := v.post("/@app/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
	})
}

// A recheck's 409 at COMMIT: two /spend checked on one state; the first commits (next/spent), the
// second is refused by its recheck, as the kernel gave it.
func TestRecheckRefusal(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		release := hold(t, v, "app")
		var wg sync.WaitGroup
		got := make([]reply, 2)
		for i := range got {
			wg.Add(1)
			go func() { defer wg.Done(); got[i], _ = v.do(context.Background(), "POST", "/@app/spend", nil, nil) }()
		}
		time.Sleep(time.Second)
		release()
		wg.Wait()
		ok, refused := 0, 0
		for _, r := range got {
			switch r.status {
			case 200:
				ok++
			case 409:
				if _, c, d := hostErr(t, r); c == "ERR_SPENT" && d == "already spent" {
					refused++
				}
			}
		}
		if ok != 1 || refused != 1 {
			t.Fatalf("%v", got)
		}
	})
}

// hold: a job holding h's turn until the returned func is called.
func hold(t testing.TB, v *env, h string) func() {
	t.Helper()
	in, out := make(chan struct{}), make(chan struct{})
	go v.h.Pool().Job(context.Background(), h, func(*pool.Writer) error { close(in); <-out; return nil })
	<-in
	var once sync.Once
	return func() { once.Do(func() { close(out) }) }
}

// Submissions through the real overlay: the STEAK after the callback; a repeat (the node's
// ERR_KNOWN) gets the same STEAK and nothing more is written; the node's broadcast reached the
// recorder; a conflicting spend gets the node's 409 ERR_SPENT; a body that is not a BEEF the gate's
// refusal; a root row unsigned the kernel's 401.
func TestOverlaySubmit(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlay("ov")
		f := v.chain.Fund(1)
		v.headers(v.chain.Mine(f))
		token := tokenOf(t, v, f, 0, 1)
		r := v.post("/@ov/overlay/submit", token)
		if r.status != 200 || r.header.Get("Content-Type") != "application/json" || !has(r.body, "tm_demo", `"outputsToAdmit":[0]`) {
			t.Fatalf("%s", r)
		}
		t.Logf("STEAK %s", r.body)
		if v.rec.count() != 1 {
			t.Fatalf("broadcasts %d", v.rec.count())
		}
		v.exactly("ov", "overlay/chain", 10*time.Second)
		before := len(v.doors("ov", "overlay/chain"))
		again := v.post("/@ov/overlay/submit", token)
		if again.status != 200 || !bytes.Equal(again.body, r.body) {
			t.Fatalf("repeat %s", again)
		}
		if n := len(v.doors("ov", "overlay/chain")); n != before || v.rec.count() != 1 {
			t.Fatalf("the repeat wrote: %d entries, %d broadcasts", n, v.rec.count())
		}
		other := tokenOf(t, v, f, 0, 2) // the same output, spent again
		wantErr(t, v.post("/@ov/overlay/submit", other), 409, "ERR_SPENT")
		r = v.post("/@ov/overlay/submit", []byte("not a beef"))
		if r.status != 422 && r.status != 400 {
			t.Fatalf("%s", r)
		}
		if _, c, _ := hostErr(t, r); c != "ERR_NOT_ADMITTED" {
			t.Fatalf("%s", r)
		}
		wantErr(t, v.post("/@ov/overlay/register", nil), 401, "ERR_UNAUTHORIZED")
		// a read row of the overlay
		if r := v.get("/@ov/overlay/listTopicManagers"); r.status != 200 || !has(r.body, "tm_demo") {
			t.Fatalf("%s", r)
		}
	})
}

// The hand-off rows of the test app: no `answer` → the node's registration answer at once; a
// watcher that refuses its event → the answer read's answer; the wait past AnswerWait → 202, then
// the event is delivered (waited for) and a repeat (ERR_KNOWN) is answered from the instance.
func TestHandOffRows(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 500 * time.Millisecond})
		v.app("app", true)
		r := v.post("/@app/submit", v.spend())
		if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["txids"] == nil {
			t.Fatalf("%s", r)
		}
		r = v.post("/@app/submit-no", v.spend())
		if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["read"] != "/read" {
			t.Fatalf("%s", r)
		}
		beef := v.spend()
		heard := len(v.doors("app", "next/svc"))
		release := hold(t, v, "app")
		r = v.post("/@app/submit-ans", beef)
		release()
		if s, _, _ := hostErr(t, r); r.status != 202 || s != "accepted" {
			t.Fatalf("%s", r)
		}
		// The event is delivered once the instance's turn is free: waited for as the event, not on a
		// clock (F1b: the repeat's own 500 ms is the instance's to hear it in, and a loaded machine
		// may take longer to commit it after the hold).
		for deadline := time.Now().Add(10 * time.Second); len(v.doors("app", "next/svc")) == heard; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the instance did not hear the event within 10 s")
			}
		}
		r = v.post("/@app/submit-ans", beef)
		if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["read"] != "/read" {
			t.Fatalf("repeat %s", r)
		}
		v.exactly("app", "next/svc", 10*time.Second)
	})
}

// A client gone while the node's turn is held: nothing at the node. A client gone while waiting for
// the instance: the event is still delivered.
func TestClientGone(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		addr := "chain/watch/app/next/svc"
		first, second := v.spend(), v.spend() // the headers taken before the node's turn is held
		release := hold(t, v, "chain")
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_, err := v.do(ctx, "POST", "/@app/submit-ans", first, nil)
		cancel()
		if err == nil {
			t.Fatal("the request was answered while the node's turn was held")
		}
		time.Sleep(200 * time.Millisecond)
		release()
		time.Sleep(300 * time.Millisecond)
		if n := len(v.nodeEvents(addr)); n != 0 {
			t.Fatalf("the node registered %d", n)
		}
		release = hold(t, v, "app")
		ctx, cancel = context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, err = v.do(ctx, "POST", "/@app/submit-ans", second, nil)
		cancel()
		if err == nil {
			t.Fatal("answered while the instance's turn was held")
		}
		release()
		v.exactly("app", "next/svc", 10*time.Second)
	})
}

// Many requests at once (-race): reads of one instance overlapping its commits; commits of one
// instance one at a time; submissions to many instances, each watcher exactly once.
func TestConcurrent(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		const apps = 8
		names := make([]string, apps)
		for i := range names {
			names[i] = "app" + string(rune('a'+i))
			v.app(names[i], true)
		}
		beefs := make([][]byte, 4*apps)
		f := v.chain.Fund(len(beefs))
		v.headers(v.chain.Mine(f))
		for i := range beefs {
			beefs[i] = spendOf(t, v, f, uint32(i))
		}
		var wg sync.WaitGroup
		errs := make(chan string, 1000)
		stopReads := make(chan struct{})
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stopReads:
						return
					default:
					}
					r, err := v.do(context.Background(), "GET", "/@appa/read", nil, nil)
					if err != nil || r.status != 200 {
						errs <- "read " + r.String()
						return
					}
				}
			}()
		}
		var cw sync.WaitGroup
		for g := 0; g < 16; g++ {
			cw.Add(1)
			go func() {
				defer cw.Done()
				if r, err := v.do(context.Background(), "POST", "/@appa/ping", nil, nil); err != nil || r.status != 200 {
					errs <- "ping " + r.String()
				}
			}()
		}
		for i, beef := range beefs {
			cw.Add(1)
			go func() {
				defer cw.Done()
				r, err := v.do(context.Background(), "POST", "/@"+names[i%apps]+"/submit-ans", beef, nil)
				if err != nil || r.status != 200 {
					errs <- "submit " + r.String()
				}
			}()
		}
		cw.Wait()
		close(stopReads)
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Error(e)
		}
		for _, n := range names {
			v.exactly(n, "next/svc", 10*time.Second)
		}
	})
}

func TestConcurrentOverlay(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.overlay("ov")
		toks := v.tokens(6)
		var wg sync.WaitGroup
		errs := make(chan string, 100)
		for _, tok := range toks {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := v.do(context.Background(), "POST", "/@ov/overlay/submit", tok, nil)
				if err != nil || r.status != 200 || !has(r.body, `"outputsToAdmit":[0]`) {
					errs <- r.String()
				}
			}()
			wg.Add(1)
			go func() {
				defer wg.Done()
				if r, err := v.do(context.Background(), "GET", "/@ov/overlay/listTopicManagers", nil, nil); err != nil || r.status != 200 {
					errs <- r.String()
				}
			}()
		}
		wg.Wait()
		close(errs)
		for e := range errs {
			t.Error(e)
		}
		v.exactly("ov", "overlay/chain", 10*time.Second)
	})
}

// WP-K10: whatever headers the front passes, the logged request record keeps only those a request
// signs (content-type, authorization, x-bsv-* but x-bsv-auth*), names lower-cased, values as given;
// the kernel drops the rest (Go's client adds User-Agent and Accept-Encoding of its own).
func TestRecordKeepsSignedHeaders(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		r, err := v.do(context.Background(), "POST", "/@app/ping", []byte("hi"), map[string]string{
			"Cookie": "a=1", "User-Agent": "k10", "X-Aggregation": "yes", "If-None-Match": `"e"`,
			"Content-Type": "text/plain; charset=x", "X-Bsv-Topic": "T",
		})
		if err != nil || r.status != 200 {
			t.Fatalf("%v %v", r, err)
		}
		var got map[string]any
		if err := v.h.Pool().View(context.Background(), "app", func(c *pool.Call) error {
			for tip := okv(t)(c.Op("tip", nil)); tip != nil; {
				e := okv(t)(c.Op("get", tip.(cid.Cid))).(map[string]any)
				if rc, ok := e["request"].(cid.Cid); ok {
					rec := okv(t)(c.Op("get", rc)).(map[string]any)
					if p := rec["payload"].(map[string]any); p["path"] == "/@app/ping" {
						got = p["headers"].(map[string]any)
						break
					}
				}
				tip = e["prev"]
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"content-type": "text/plain; charset=x", "x-bsv-topic": "T"}
		if len(got) != len(want) || got["content-type"] != want["content-type"] || got["x-bsv-topic"] != want["x-bsv-topic"] {
			t.Fatalf("the logged record's headers: %v, want %v", got, want)
		}
	})
}
