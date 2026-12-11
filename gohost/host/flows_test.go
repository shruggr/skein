package host

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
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

// The host's own answers: a path that names no instance, a made instance the host was not told to run,
// a signed request.
func TestHostAnswers(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		v.app("leftover", false) // made, not started: the host does not run it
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
		// the kernel's own refusals, written in the host's shape
		wantErr(t, v.get("/@app/nothing"), 404, "ERR_NOT_FOUND")
	})
}

// A read row's answer, as the kernel gave it (status, type, body); a READY's committed answer; a
// waiting thread answered later, once its fact `kernel/thread/<thread>` is handed over (design 2d):
// it waits on a signing thread the host's own answerer answers (D2); the same with no answer in time
// (202).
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
		// A request waits on the signing thread its step started; the host's answerer hands the answer
		// in; its client is answered once its thread's fact is handed over.
		v.waitApp("sg")
		waited(t, v.post("/@sg/fieldsrun-sign", waitFrame))
	})
}

func TestReadyTimeout(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 300 * time.Millisecond})
		v.app("app", true)
		id, root := v.waitAppNoRow("sg")
		start := time.Now()
		r := v.post("/@sg/fieldsrun-sign", waitFrame)
		if r.status != 202 || time.Since(start) < 300*time.Millisecond {
			t.Fatalf("%s after %v", r, time.Since(start))
		}
		var acc map[string]any
		if err := json.Unmarshal(r.body, &acc); err != nil || acc["status"] != "accepted" || acc["thread"] == "" || acc["thread"] == nil || acc["entry"] != nil {
			t.Fatalf("%s %+v", r, acc)
		}
		if v.h.Front().Waiting() != 0 {
			t.Fatalf("a waiter left: %d", v.h.Front().Waiting())
		}
		// the late fact (root adds the row: the answerer's next try answers) finds no waiter; the host
		// goes on
		th, err := cid.Decode(acc["thread"].(string))
		if err != nil {
			t.Fatal(err)
		}
		v.addSignRow("sg", id, root)
		until(t, "the request's thread finished", func() bool { return v.answerOf("sg", th)["answer"] != nil })
		if v.h.Front().Waiting() != 0 {
			t.Fatalf("a waiter left: %d", v.h.Front().Waiting())
		}
		if r := v.post("/@app/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
	})
}

// No recheck, one step at a time (design-agreed-2026-12-05 2b, 2b-2; plan-ka-onestep): two /spend
// checked on one state (the row's check `unspent` reads next/spent: absent for both) both commit —
// the held turn fixes that order: both COMMITs wait behind it and land before either handler's due
// call — and the handlers decide over the state each reads: one writes next/spent and answers 200,
// the other reads it and answers 409 {code: ERR_SPENT}, writing nothing. Each client is answered
// from its own thread's ending step; next/spent is written once. Which request gets which is not
// fixed here.
func TestSpendAgain(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		release := hold(t, v, "app")
		var wg sync.WaitGroup
		got := make([]reply, 2)
		// Two requests, each its own body (the same request twice is one thread, kernel-app stage 1).
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[i], _ = v.do(context.Background(), "POST", "/@app/spend", []byte(fmt.Sprint(i)), nil)
			}()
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
				if m, err := dagcbor.Map(r.body); err == nil && m["code"] == "ERR_SPENT" {
					refused++
				}
			}
		}
		if ok != 1 || refused != 1 {
			t.Fatalf("%v", got)
		}
		if err := v.h.Pool().View(context.Background(), "app", func(c *pool.Call) error {
			r, err := c.Op("events", map[string]any{"name": "kernel/head/next/spent"})
			if err != nil || r.Error != "" {
				return fmt.Errorf("%v %s", err, r.Error)
			}
			if rows, _ := dagcbor.Decode(r.OK); len(rows.([]any)) != 1 {
				t.Fatalf("next/spent written %d times", len(rows.([]any)))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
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

// Submissions through the real overlay: the STEAK; a repeat (the same request: kernel-app stage 1,
// one thread) gets the same STEAK, is not logged again and not broadcast again; the chain's broadcast reached the recorder; a conflicting spend gets the chain's 409
// ERR_SPENT; a body that is not a BEEF the gate's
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
		if v.recorded() != 1 {
			t.Fatalf("broadcasts %d", v.recorded())
		}
		before := v.logOf("ov")
		again := v.post("/@ov/overlay/submit", token)
		if again.status != 200 || !bytes.Equal(again.body, r.body) {
			t.Fatalf("repeat %s", again)
		}
		if v.logOf("ov") != before {
			t.Fatal("the repeat was logged")
		}
		if v.recorded() != 1 {
			t.Fatalf("the repeat broadcast: %d", v.recorded())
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

// Many requests at once (-race): reads of one instance overlapping its commits; commits of one
// instance one at a time; submissions to many instances of the fixture app txstatus, each written,
// each pinged by the follower.
func TestConcurrent(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		const apps = 8
		names := make([]string, apps)
		for i := range names {
			names[i] = "ts" + string(rune('a'+i))
			v.txstatus(names[i])
		}
		txs := make([]*transaction.Transaction, 4*apps)
		f := v.chain.Fund(len(txs))
		v.headers(v.chain.Mine(f))
		for i := range txs {
			txs[i] = v.chain.Spend(f, uint32(i), 900, nil)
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
		for i, tx := range txs {
			cw.Add(1)
			go func() {
				defer cw.Done()
				r, err := v.do(context.Background(), "POST", "/@"+names[i%apps]+"/txstatus/submit", chaintest.BEEF(t, tx), nil)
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
		for i, tx := range txs {
			v.wantStatus(names[i%apps], *tx.TxID(), "pending")
		}
		if v.recorded() != len(txs) {
			t.Fatalf("%d broadcasts, want %d", v.recorded(), len(txs))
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
		for _, p := range v.logged("app") {
			if p["path"] == "/@app/ping" {
				got = p["headers"].(map[string]any)
				break
			}
		}
		want := map[string]any{"content-type": "text/plain; charset=x", "x-bsv-topic": "T"}
		if len(got) != len(want) || got["content-type"] != want["content-type"] || got["x-bsv-topic"] != want["x-bsv-topic"] {
			t.Fatalf("the logged record's headers: %v, want %v", got, want)
		}
	})
}
