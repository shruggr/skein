package kernel

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/signer"
	"github.com/shruggr/skein/gohost/signerwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// drawCaptured: a wallet wire that keeps the request frame go-sdk's client makes (and answers nothing).
type drawCaptured struct{ frame []byte }

func (c *drawCaptured) TransmitToWallet(_ context.Context, m []byte) ([]byte, error) {
	c.frame = m
	return nil, errors.New("captured")
}

// plan-ka-signer C-2, THE RE-ENTRY: on every engine backend, a kernel suspended inside its `wallet`
// request (a signing thread's one step, `kernel.sign`, over an encrypt frame) while the host runs a
// second wasm module (skein's signer, gohost/signer) that calls back into the host, which re-enters
// the SAME suspended kernel instance through its export `skein_draw` — and everything unwinds: the
// signer gets the signing step's own stream (sha256(sha256(S) ‖ "") then block 0: the one random
// rule, scheduler.zig signStep), its IV is HMAC-SHA256(the derived symmetric key, draw ‖ plaintext),
// go-sdk and the counterparty decrypt it, the signing thread ends done (check "host"), the kernel is
// alive and goes on; a rerun on a fresh store answers the same bytes; a draw that fails fails the
// due call (the host's fault) and writes nothing, so the rerun after it answers those same bytes;
// outside a wallet call the kernel refuses the draw and stays alive.
func TestDrawReentersTheSuspendedKernel(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	key := bytes.Repeat([]byte{0x11}, 32)
	ik, _ := ec.PrivateKeyFromBytes(key)
	client, _ := ec.PrivateKeyFromBytes(bytes.Repeat([]byte{0x22}, 32))
	protocol := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate field encryption"}
	enc := wallet.EncryptionArgs{ProtocolID: protocol, KeyID: "name", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: client.PubKey()}}
	plaintext := []byte("a field key")
	c := &drawCaptured{}
	_, _ = (&substrates.WalletWireTransceiver{Wire: c}).Encrypt(context.Background(), wallet.EncryptArgs{EncryptionArgs: enc, Plaintext: plaintext}, "")
	encrypt := c.frame
	// The POST /sign arrival, signed by the client toward anyone (role "user": any proven sender; the
	// default door verifies it with public keys alone, no wallet asked).
	cw, _ := wallet.NewCompletedProtoWallet(client)
	payload := map[string]any{"method": "POST", "path": "/sign", "query": "", "headers": map[string]any{}, "body": encrypt}
	sig, err := signed.Signature(context.Background(), cw, nil, payload)
	if err != nil {
		t.Fatal(err)
	}
	arrival := map[string]any{"request": map[string]any{"record": map[string]any{"kind": "request", "payload": payload, "signature": sig}}}
	at := time.Unix(1764547301, 0)
	rows := []any{map[string]any{"kind": "request", "path": "/sign", "role": "user", "handler": "next.main.sign"}}
	nextApp := imagetest.Next(next)
	nextApp.Services = []string{"signer"}
	inst := imagetest.Spec{Rows: rows, Apps: []imagetest.App{nextApp}, Identity: ik.PubKey().Compressed(), Handle: "a"}

	eachEngine(t, func(t *testing.T, e *Engine) {
		sg, err := signer.New(e.rt, signerwasm.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		defer sg.Close()

		// sign: instance "a" on se, made; the POST /sign entered and written, then the due calls,
		// with the wallet the signer whose draw re-enters k. Its answer's frame, the draw the signer
		// got, the signing thread; failDraw: the draw fails instead (the due call's error).
		type ran struct {
			frame, drawn []byte
			signing      cid.Cid
			dueErr       error
		}
		sign := func(se store.Engine, failDraw bool) ran {
			t.Helper()
			k := newKernel(t, e)
			var out ran
			depth := 0
			peers := Peers{Notify: quiet.Notify, Wallet: func(f []byte, draw func(int) ([]byte, error)) ([]byte, error) {
				return sg.Answer(key, f, func(n int) ([]byte, error) {
					if failDraw {
						return nil, errors.New("the draw failed")
					}
					depth++
					d, err := draw(n) // k.draw: re-enters k, which is inside its `wallet` request now
					depth--
					out.drawn = d
					return d, err
				}, nil)
			}}
			w := mustWriter(t, se, "a")
			made(t, k, w, inst, peers)
			admitted := enter(t, k, w, arrival, at, peers)
			if admitted.Step == nil {
				t.Fatalf("not admitted: %+v %s", admitted, bodyOf(admitted.Response))
			}
			th := admitted.Thread
			// The test fixes the order itself: the handler's step (its own due call; it launches the
			// signing thread S and waits on it), then S's own due call.
			enter(t, k, w, map[string]any{"due": th}, time.Now(), peers)
			fs, err := store.Under(w, store.ThreadFacts)
			if err != nil {
				t.Fatal(err)
			}
			// S: the thread the handler's step launched (stated at its write), neither the image's
			// thread nor the request's.
			image, _, _ := store.FirstStep(w)
			for _, f := range fs {
				if id := threadOf(t, f.Name); !id.Equals(th) && !id.Equals(image.Thread) {
					out.signing = id
				}
			}
			if failDraw {
				_, err := k.Enter(w, frame(t, map[string]any{"due": out.signing}, time.Now()), nil, peers)
				if err == nil {
					t.Fatal("a failing draw: the due call answered")
				}
				out.dueErr = err
				if k.Dead() == nil { // the host's fault: the import failed, the kernel copy is discarded
					t.Fatal("a failing draw: the kernel is not dead")
				}
				if depth != 0 {
					t.Fatal("unwound unevenly")
				}
				return out
			}
			runDue(t, k, w, peers, 0)
			if depth != 0 {
				t.Fatal("unwound unevenly")
			}
			ans := answerOf(t, w, th)
			body, err := dagcbor.Map(ans["body"].([]byte))
			if err != nil || body["state"] != "finished" {
				t.Fatalf("the request's answer: %v %v", body, err)
			}
			res := asMap(t, body["result"])
			if res["check"] != "host" {
				t.Fatalf("the check %v", res["check"])
			}
			out.frame = res["frame"].([]byte)
			if k.Dead() != nil {
				t.Fatalf("the kernel died: %v", k.Dead())
			}
			return out
		}

		got := sign(mem.New(), false)
		if !got.signing.Defined() || got.frame[0] != 0 {
			t.Fatalf("signing thread %v, answer %x", got.signing, got.frame)
		}
		// The draw is the signing step's own stream: seeded(S, "") (S's one step is its first), block 0.
		seed := sha256.Sum256(got.signing.Bytes())
		want := sha256.Sum256(append(seed[:], 0, 0, 0, 0, 0, 0, 0, 0))
		if !bytes.Equal(got.drawn, want[:]) {
			t.Fatalf("the draw %x, the signing step's stream %x", got.drawn, want)
		}
		ct := got.frame[1:]
		sk, err := wallet.NewKeyDeriver(ik).DeriveSymmetricKey(protocol, "name", enc.Counterparty)
		if err != nil {
			t.Fatal(err)
		}
		m := hmac.New(sha256.New, sk.ToBytes())
		m.Write(got.drawn)
		m.Write(plaintext)
		if !bytes.Equal(ct[:32], m.Sum(nil)) {
			t.Fatalf("the IV %x is not HMAC(key, draw ‖ plaintext)", ct[:32])
		}
		iw, _ := wallet.NewCompletedProtoWallet(ik)
		if back, err := iw.Decrypt(context.Background(), wallet.DecryptArgs{EncryptionArgs: enc, Ciphertext: ct}, ""); err != nil || !bytes.Equal(back.Plaintext, plaintext) {
			t.Fatalf("go-sdk decrypts %v %v", back, err)
		}
		if back, err := cw.Decrypt(context.Background(), wallet.DecryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: protocol, KeyID: "name",
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: ik.PubKey()}}, Ciphertext: ct}, ""); err != nil || !bytes.Equal(back.Plaintext, plaintext) {
			t.Fatalf("the counterparty decrypts %v %v", back, err)
		}

		// A rerun on a fresh store: the same bytes.
		if again := sign(mem.New(), false); !bytes.Equal(again.frame, got.frame) || !again.signing.Equals(got.signing) {
			t.Fatalf("a rerun answered %x", again.frame)
		}

		// A draw that fails: the due call fails (the host's fault: the import fails, the kernel copy
		// is dead); nothing of it is written — the due call after it, on a fresh kernel with a draw
		// that works, answers the same bytes.
		se := mem.New()
		failed := sign(se, true)
		if failed.dueErr == nil {
			t.Fatal("no error")
		}
		t.Logf("a failing draw: %v", failed.dueErr)
		k := newKernel(t, e)
		var drawn []byte
		peers := Peers{Notify: quiet.Notify, Wallet: func(f []byte, draw func(int) ([]byte, error)) ([]byte, error) {
			return sg.Answer(key, f, func(n int) ([]byte, error) { d, err := draw(n); drawn = d; return d, err }, nil)
		}}
		// Outside a wallet call the kernel refuses the draw and stays alive.
		if d, err := k.draw(32); err == nil || k.Dead() != nil {
			t.Fatalf("a draw outside a wallet call: %x %v (dead: %v)", d, err, k.Dead())
		}
		runDue(t, k, mustWriter(t, se, "a"), peers, 0)
		if !bytes.Equal(drawn, got.drawn) {
			t.Fatalf("after the failed call: the draw %x", drawn)
		}
		// After the calls, none in progress: refused again, the kernel alive.
		if _, err := k.draw(32); err == nil || k.Dead() != nil {
			t.Fatalf("a draw with no call in progress: %v (dead: %v)", err, k.Dead())
		}
	})
}

// reentrantView: a source's view that, at its first key read, runs onRead (from inside the kernel's
// read: a re-entrant call), and counts its Close.
type reentrantView struct {
	store.View
	onRead func()
	closed int
}

func (v *reentrantView) read() {
	if f := v.onRead; f != nil {
		v.onRead = nil
		f()
	}
}

func (v *reentrantView) Key(k []byte) ([]byte, bool, error) { v.read(); return v.View.Key(k) }

func (v *reentrantView) Keys(lo, hi []byte, limit int, reverse bool) ([]store.KV, error) {
	v.read()
	return v.View.Keys(lo, hi, limit, reverse)
}

func (v *reentrantView) Close() error { v.closed++; return v.View.Close() }

// A re-entrant export call does not release the call's sources (the coordinator's ruling,
// plan-ka-signer C-2): inside one call — a read row whose program reads another instance's facts
// (next.wasm `srcevents`) — while the kernel reads the source it bound, the host calls the kernel's
// `skein_draw` (refused there: no wallet call is drawing; the kernel unharmed) — the source stays
// bound and open through it, the call answers exactly what it answers with no re-entry, and the
// source is closed once, when the call returns.
func TestReentryKeepsTheOpsSources(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			src := map[string]any{"kind": "read", "path": "/src", "role": "anyone", "handler": "next.main.srcevents",
				"frame": map[string]any{"source": "chain", "prefix": "chain/"}}
			chainOn(t, e, se) // the chain area: its facts to read
			made(t, k, mustWriter(t, se, "a"), spec("a", []any{row, src}, imagetest.Next(next)), quiet)
			read := func(reenter bool) ([]byte, *reentrantView) {
				t.Helper()
				var rv *reentrantView
				sources := sourcesOf(se)
				av := mustView(t, se, "a")
				defer av.Close()
				peers := Peers{Notify: quiet.Notify, Source: func(name string) (store.View, error) {
					v, err := sources(name)
					if v == nil || err != nil {
						return v, err
					}
					rv = &reentrantView{View: v}
					if reenter {
						rv.onRead = func() {
							if len(k.sources) != 1 || rv.closed != 0 {
								t.Errorf("before the re-entry: %d sources bound, closed %d", len(k.sources), rv.closed)
							}
							if d, err := k.draw(32); err == nil || k.Dead() != nil {
								t.Errorf("a draw in a read: %x %v (dead: %v)", d, err, k.Dead())
							}
							if len(k.sources) != 1 || rv.closed != 0 {
								t.Errorf("after the re-entry: %d sources bound, closed %d", len(k.sources), rv.closed)
							}
						}
					}
					return rv, nil
				}}
				r := pass(t, k, av, request("GET", "/src", nil), time.Unix(2, 0), peers)
				if rv == nil || rv.closed != 1 || len(k.sources) != 0 {
					t.Fatalf("after the call: the source %+v, %d bound", rv, len(k.sources))
				}
				if r.Response == nil || r.Response.Status != 200 {
					t.Fatalf("%+v", r)
				}
				return r.Response.Body, rv
			}
			plain, _ := read(false)
			got, rv := read(true)
			if rv.onRead != nil {
				t.Fatal("the re-entry did not run")
			}
			rows, _ := dagcbor.Map(plain)
			if l, _ := rows["rows"].([]any); len(l) == 0 || !bytes.Equal(plain, got) {
				t.Fatalf("with the re-entry %v, without %v", got, rows)
			}
		})
	})
}
