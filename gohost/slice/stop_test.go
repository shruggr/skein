package slice

import (
	"context"
	"encoding/hex"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/deliver"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// The stop is placed with no hook in the binary or in a package: the instance's commit turn is
// held by a pool Job (a commit that lasts as long as the test wants), so the node's commit and its
// event are saved while the instance's callback cannot run. Then the host is stopped (in-process)
// or killed (a child process), and started again on the same home.

// C6 A1: a graceful stop between the node's commit and the instance's callback, resumed.
func TestStopResume(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{wait: 5 * time.Minute})
		e.overlays("ov1")
		f := e.fund(4)
		t0, t1, t2 := e.token(f, 0), e.token(f, 1), e.token(f, 2)
		sameJSON(t, e.submit("ov1", e.beef(t0)).body, tokenSteak)
		nO := e.tipN("ov1")

		hd := e.hold("ov1")
		ch1, ch2 := e.async("ov1", e.beef(t1)), e.async("ov1", e.beef(t2))
		eventually(t, time.Minute, "both registrations saved at the node", func() bool { return len(e.nodeEvents("ov1")) == 3 })
		if e.tipN("ov1") != nO {
			t.Fatal("ov1 committed while its turn was held")
		}
		last := e.nodeEvents("ov1")[2].place
		nN := e.tipN(node)
		waitErr := make(chan error, 1)
		go func() {
			_, err := e.h.Deliver().Wait(context.Background(), addr("ov1"), last)
			waitErr <- err
		}()
		h := e.h
		stopped := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			stopped <- h.Stop(ctx)
		}()
		for _, ch := range []<-chan reply{ch1, ch2} {
			r := <-ch
			if r.status != 202 || !has(r.body, "has not heard it yet") {
				t.Fatalf("a submission at the stop: %s", r)
			}
		}
		if err := <-waitErr; !errors.Is(err, deliver.ErrClosed) {
			t.Fatalf("the waiter at the stop: %v", err)
		}
		hd.release() // the Deliverer's loops have ended: nothing of the delivery runs now
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		if err := <-hd.done; err != nil {
			t.Fatal(err)
		}
		e.h = nil

		e.start() // Recover, delivery's Resume
		e.exactly("ov1")
		es := e.entriesAfter("ov1", nO)
		if len(es) != 2 {
			t.Fatalf("after the start ov1 logged %d entries, want the 2 missing", len(es))
		}
		for _, tk := range []*transaction.Transaction{t1, t2} {
			if v, _ := e.verdict("ov1", tk); v != "admitted" {
				t.Fatalf("verdict %q", v)
			}
		}
		n1 := e.tipN(node)
		for _, tk := range []*transaction.Transaction{t1, t2} {
			sameJSON(t, e.submit("ov1", e.beef(tk)).body, tokenSteak)
		}
		if e.tipN(node) != n1 || e.tipN("ov1") != nO+2 {
			t.Fatal("a resend after the start wrote something")
		}
		// The start writes nothing at the node (plan-facts-index step 3: no header holder's record to
		// tell it again, H6 Q4 gone).
		if n1 != nN {
			t.Fatalf("the node gained %d entries over the stop and start, want 0", n1-nN)
		}
		e.quiet()
	})
}

// ------------------------------------------------------------------ the child process

// TestE1Child: the child of the kill tests. A whole host on $SKEIN_E1_CHILD/home made from the
// images named by the environment, headers from $SKEIN_E1_CHILD/headers, the overlays named by
// SKEIN_E1_OVERLAYS made when absent, its address written to $SKEIN_E1_CHILD/addr. On the file
// `hold` (holding a count k) it holds ov1's commit turn, writes `held`, and writes `recorded` when
// the node's index holds k events for ov1. Then it serves until killed.
func TestE1Child(t *testing.T) {
	dir := os.Getenv("SKEIN_E1_CHILD")
	if dir == "" {
		t.Skip("the child of the kill tests")
	}
	var b enginetest.Backend
	for _, x := range enginetest.Backends() {
		if x.Name == os.Getenv("SKEIN_E1_BACKEND") {
			b = x
		}
	}
	if b.New == nil {
		t.Fatalf("no backend %q", os.Getenv("SKEIN_E1_BACKEND"))
	}
	ctx := context.Background()
	h, err := host.Start(ctx, host.Config{Home: filepath.Join(dir, "home"), Listen: "127.0.0.1:0", NodeImage: os.Getenv("SKEIN_E1_NODE_IMAGE"),
		Runtime: b.New, Log: quiet, AnswerWait: 5 * time.Minute, RequestTimeout: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for _, ov := range strings.Fields(os.Getenv("SKEIN_E1_OVERLAYS")) {
		if _, ok, _ := h.Maker().Get(ov); !ok {
			if _, err := h.Maker().Create(ctx, ov, os.Getenv("SKEIN_E1_OVERLAY_IMAGE")); err != nil {
				t.Fatal(err)
			}
			w, _ := h.Keys().Wallet(ov)
			id, _ := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
			if err := apptest.SetUpDemo(ctx, apptest.Root(t), id.PublicKey.Compressed(), serveTo(h, ov)); err != nil {
				t.Fatal(err)
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	var raws [][]byte
	for _, l := range strings.Fields(string(raw)) {
		r, _ := hex.DecodeString(l)
		raws = append(raws, r)
	}
	if _, _, err := h.Chain().TakeHeaders(ctx, 1, raws); err != nil { // the file's headers from height 1: known after a restart
		t.Fatal(err)
	}
	put(t, dir, "addr", h.Addr().String())
	for {
		k, err := os.ReadFile(filepath.Join(dir, "hold"))
		if err != nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		want, _ := strconv.Atoi(strings.TrimSpace(string(k)))
		entered := make(chan struct{})
		go h.Pool().Job(ctx, "ov1", func(*pool.Writer) error { close(entered); select {} })
		<-entered
		put(t, dir, "held", "")
		for {
			n := 0
			h.Pool().View(ctx, node, func(c *pool.Call) error {
				r, err := c.Op("events", map[string]any{"name": addr("ov1")})
				if err == nil && r.Error == "" {
					if v, err := r.Value(); err == nil {
						if xs, ok := v.([]any); ok {
							n = len(xs)
						}
					}
				}
				return nil
			})
			if n >= want {
				put(t, dir, "recorded", "")
				select {}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// put: a file written whole (through a rename).
func put(t testing.TB, dir, name, s string) {
	if err := os.WriteFile(filepath.Join(dir, name+".tmp"), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, name+".tmp"), filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

// waitFile: the file's contents once it exists.
func waitFile(t testing.TB, cmd *exec.Cmd, dir, name string, d time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			return string(b)
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatalf("the child wrote no %s in %v", name, d)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// spawn: the test binary re-run as TestE1Child on dir, for backend b, making the overlays.
func (e *env) spawn(dir string, overlays ...string) *exec.Cmd {
	e.t.Helper()
	for _, f := range []string{"addr", "hold", "held", "recorded"} {
		os.Remove(filepath.Join(dir, f))
	}
	cmd := exec.Command(os.Args[0], "-test.run", "^TestE1Child$", "-test.count=1")
	cmd.Env = append(os.Environ(), "SKEIN_E1_CHILD="+dir, "SKEIN_E1_BACKEND="+e.b.Name, "SKEIN_E1_NODE_IMAGE="+e.cfg.NodeImage,
		"SKEIN_E1_OVERLAY_IMAGE="+e.ovImage, "SKEIN_E1_OVERLAYS="+strings.Join(overlays, " "))
	if err := cmd.Start(); err != nil {
		e.t.Fatal(err)
	}
	e.base = "http://" + waitFile(e.t, cmd, dir, "addr", 2*time.Minute)
	return cmd
}

// headersFile: the headers made so far, for the child.
func headersFile(t testing.TB, dir string, raws ...[]byte) {
	var hs []string
	for _, r := range raws {
		hs = append(hs, hex.EncodeToString(r))
	}
	put(t, dir, "headers", strings.Join(hs, "\n"))
}

// C6 A2: a crash at the same point — the child SIGKILLed after the node saved the events and
// before ov1's callback — then a start on the same home (real disk).
func TestKillBeforeCallback(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		dir := diskDir(t)
		e := prepare(t, b, opts{home: filepath.Join(dir, "home"), wait: 5 * time.Minute})
		f := e.c.Fund(4)
		headersFile(t, dir, e.mine(f))
		t0, t1, t2 := e.token(f, 0), e.token(f, 1), e.token(f, 2)
		cmd := e.spawn(dir, "ov1")
		defer cmd.Process.Kill()
		sameJSON(t, e.submit("ov1", e.beef(t0)).body, tokenSteak)
		put(t, dir, "hold", "3")
		waitFile(t, cmd, dir, "held", time.Minute)
		e.async("ov1", e.beef(t1))
		e.async("ov1", e.beef(t2))
		waitFile(t, cmd, dir, "recorded", 2*time.Minute)
		cmd.Process.Signal(syscall.SIGKILL)
		cmd.Wait()

		e.start()
		e.exactly("ov1")
		if d := e.doors("ov1"); len(d) != 3 {
			t.Fatalf("ov1 logged %d events, want 3", len(d))
		}
		for _, tk := range []*transaction.Transaction{t0, t1, t2} {
			if v, _ := e.verdict("ov1", tk); v != "admitted" {
				t.Fatalf("verdict %q", v)
			}
		}
		nN := e.tipN(node)
		for _, tk := range []*transaction.Transaction{t1, t2} {
			sameJSON(t, e.submit("ov1", e.beef(tk)).body, tokenSteak)
		}
		if e.tipN(node) != nN {
			t.Fatal("a resend after the start wrote something at the node")
		}
		e.exactly("ov1")
		e.quiet()
	})
}

// C6 B, C: random kills while registrations and callbacks commit (the stops inside a commit,
// between its two saves, at the node and at the instance, are reached only this way; which point a
// kill hit is not observable and not claimed). SKEIN_E1_FULL only.
func TestKillRandom(t *testing.T) {
	if testing.Short() {
		t.Skip("short")
	}
	if !full() {
		t.Skip("SKEIN_E1_FULL=1 runs the random kill rounds")
	}
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		dir := diskDir(t)
		e := prepare(t, b, opts{home: filepath.Join(dir, "home"), wait: 5 * time.Minute})
		const rounds, per = 20, 4
		f := e.c.Fund(rounds * per)
		headersFile(t, dir, e.mine(f))
		toks := make([]*transaction.Transaction, rounds*per)
		to := make([]string, len(toks))
		rng := rand.New(rand.NewSource(1))
		for i := range toks {
			toks[i] = e.token(f, uint32(i))
			to[i] = []string{"ov1", "ov2"}[rng.Intn(2)]
		}
		answered := 0
		for round := 0; round < rounds; round++ {
			cmd := e.spawn(dir, "ov1", "ov2")
			done := make(chan bool, per)
			for k := 0; k < per; k++ {
				i := round*per + k
				go func() {
					r, err := e.do(context.Background(), "POST", "/@"+to[i]+"/overlay/submit", "application/octet-stream", e.beef(toks[i]))
					done <- err == nil && r.status == 200
				}()
			}
			time.Sleep(time.Duration(200+rng.Intn(2800)) * time.Millisecond)
			cmd.Process.Signal(syscall.SIGKILL)
			cmd.Wait()
			for k := 0; k < per; k++ {
				if <-done {
					answered++
				}
			}
		}
		t.Logf("%d of %d submissions answered before a kill", answered, len(toks))
		e.start()
		nN := e.tipN(node)
		for i, tk := range toks {
			sameJSON(t, e.submit(to[i], e.beef(tk)).body, tokenSteak)
		}
		e.exactly("ov1")
		e.exactly("ov2")
		// One register entry per token over the whole run (the resends of recorded ones wrote none).
		regs := len(e.registers(e.entriesAfter(node, -1)))
		if regs != len(toks) {
			t.Fatalf("%d register entries for %d tokens", regs, len(toks))
		}
		_ = nN
		e.quiet()
	})
}
