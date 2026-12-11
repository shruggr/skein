package kernel

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"testing"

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
	frame := c.frame
	// The POST /sign arrival, signed by the client to the instance (role "user": any proven sender).
	cw, _ := wallet.NewCompletedProtoWallet(client)
	payload := map[string]any{"method": "POST", "path": "/sign", "query": "", "headers": map[string]any{}, "body": frame}
	sig, err := signed.Signature(context.Background(), cw, ik.PubKey().Compressed(), payload)
	if err != nil {
		t.Fatal(err)
	}
	arrival := map[string]any{"request": map[string]any{"kind": "request", "payload": payload, "signature": sig}, "time": []any{1764547301, 0}}
	rows := []any{map[string]any{"kind": "request", "path": "/sign", "role": "user", "handler": "next.main.sign"}}

	eachEngine(t, func(t *testing.T, e *Engine) {
		sg, err := signer.New(e.rt, signerwasm.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		defer sg.Close()

		// run: instance "a" on se, made if new; the POST /sign through CHECK, COMMIT and the due
		// calls, with the wallet the signer whose draw re-enters k. Its answer's frame, the draw the
		// signer got, the signing thread; failDraw: the draw fails instead (the due calls' error).
		type ran struct {
			frame, drawn []byte
			signing      cid.Cid
			dueErr       error
		}
		run := func(se store.Engine, fresh, failDraw bool) ran {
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
			w, _ := se.Writer("a")
			if err := k.Open(w, peers); err != nil {
				t.Fatal(err)
			}
			var th cid.Cid
			if fresh {
				put := func(v any) cid.Cid { return asCID(t, ok(t)(k.Op("put", v))) }
				ok(t)(k.Op("putblock", map[string]any{"cid": rawCID(next), "bytes": next}))
				prog := put(map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": rawCID(next)}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
				app := put(map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})
				g := put(map[string]any{"kind": "genesis", "identity": ik.PubKey().Compressed(), "handle": "a", "routes": rows,
					"heads": map[string]any{"next/app": app}, "services": map[string]any{"next": []any{"signer"}}})
				ok(t)(k.Op("image", map[string]any{"image": g, "time": []any{1, 0}}))
				r, err := k.Check(arrival)
				if err != nil {
					t.Fatal(err)
				}
				fs, _ := dagcbor.Fields(r.OK)
				if fs["ready"] == nil {
					t.Fatalf("not ready: %v %q", asMap(t, ok(t)(r, nil)), r.Error)
				}
				th = asCID(t, asMap(t, asMap(t, ok(t)(k.Commit(fs["ready"])))["committed"])["thread"])
			}
			// The test fixes the order itself: the handler's step (its own due call; it launches the
			// signing thread S and waits on it), then S's own due call.
			if fresh {
				ok(t)(k.Op("due", dueArg(th)))
			}
			for _, x := range ok(t)(k.Op("events", map[string]any{"prefix": "kernel/thread/"})).([]any) {
				m := asMap(t, x)
				id := asCID(t, m["id"])
				if toInt(asMap(t, m["version"])["i"]) == 0 {
					id = asCID(t, asMap(t, m["record"])["thread"])
				}
				if !id.Equals(th) && fresh {
					out.signing = id
				}
			}
			if failDraw {
				r, err := k.Op("due", dueArg(out.signing))
				if err == nil && r.Error == "" {
					t.Fatalf("a failing draw: the due call answered %v", r)
				}
				out.dueErr = errors.Join(err, errors.New(r.Error))
				if k.Dead() == nil { // the host's fault: the import failed, the kernel copy is discarded
					t.Fatal("a failing draw: the kernel is not dead")
				}
				if depth != 0 {
					t.Fatal("unwound unevenly")
				}
				k.Close()
				return out
			}
			runDue(t, k, 0)
			if depth != 0 {
				t.Fatal("unwound unevenly")
			}
			if fresh {
				body := asMap(t, ok(t)(k.Op("answer", th)))["answer"]
				ans, err := dagcbor.Map(asMap(t, body)["body"].([]byte))
				if err != nil || ans["state"] != "finished" {
					t.Fatalf("the request's answer: %v %v", ans, err)
				}
				res := asMap(t, ans["result"])
				if res["check"] != "host" {
					t.Fatalf("the check %v", res["check"])
				}
				out.frame = res["frame"].([]byte)
			}
			if k.Dead() != nil {
				t.Fatalf("the kernel died: %v", k.Dead())
			}
			if err := k.Close(); err != nil {
				t.Fatal(err)
			}
			return out
		}

		got := run(mem.New(), true, false)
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
		if again := run(mem.New(), true, false); !bytes.Equal(again.frame, got.frame) || !again.signing.Equals(got.signing) {
			t.Fatalf("a rerun answered %x", again.frame)
		}

		// A draw that fails: the due call fails (the host's fault: the import fails, the kernel copy
		// is dead); nothing of it is written — the due call after it, on a fresh kernel with a draw
		// that works, answers the same bytes.
		se := mem.New()
		failed := run(se, true, true)
		if failed.dueErr == nil {
			t.Fatal("no error")
		}
		t.Logf("a failing draw: %v", failed.dueErr)
		k := newKernel(t, e)
		var drawn []byte
		if err := k.Open(mustWriter(t, se, "a"), Peers{Notify: quiet.Notify, Wallet: func(f []byte, draw func(int) ([]byte, error)) ([]byte, error) {
			return sg.Answer(key, f, func(n int) ([]byte, error) { d, err := draw(n); drawn = d; return d, err }, nil)
		}}); err != nil {
			t.Fatal(err)
		}
		// Outside a wallet call the kernel refuses the draw and stays alive.
		if d, err := k.draw(32); err == nil || k.Dead() != nil {
			t.Fatalf("a draw outside a wallet call: %x %v (dead: %v)", d, err, k.Dead())
		}
		runDue(t, k, 0)
		if !bytes.Equal(drawn, got.drawn) {
			t.Fatalf("after the failed call: the draw %x", drawn)
		}
		if err := k.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := k.draw(32); err == nil || k.Dead() != nil {
			t.Fatalf("a draw with nothing open: %v (dead: %v)", err, k.Dead())
		}
	})
}

func mustWriter(t testing.TB, se store.Engine, h string) store.Store {
	t.Helper()
	w, err := se.Writer(h)
	if err != nil {
		t.Fatal(err)
	}
	return w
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

// A re-entrant export call does not release the op's sources (the coordinator's ruling, plan-ka-signer
// C-2): inside an `events` op over another instance's facts, while the kernel reads the source it
// bound, the host calls the kernel's `skein_draw` (refused there: no wallet call is drawing; the
// kernel unharmed) — the source stays bound and open through it, the op answers exactly what it
// answers with no re-entry, and the source is closed once, when the op returns.
func TestReentryKeepsTheOpsSources(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			for _, h := range []string{"a", "b"} {
				if err := k.Open(mustWriter(t, se, h), quiet); err != nil {
					t.Fatal(err)
				}
				genesis(t, k, h, []any{row}, nil)
				k.Close()
			}
			q := map[string]any{"source": "b", "prefix": "kernel/"}
			read := func(reenter bool) ([]any, *reentrantView) {
				t.Helper()
				var rv *reentrantView
				src := sourcesOf(se)
				av, _ := se.View("a")
				defer av.Close()
				if err := k.OpenView(av, Peers{Notify: quiet.Notify, Source: func(name string) (store.View, error) {
					v, err := src(name)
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
				}}); err != nil {
					t.Fatal(err)
				}
				defer k.Close()
				rows := ok(t)(k.Events(q)).([]any)
				if rv == nil || rv.closed != 1 || len(k.sources) != 0 {
					t.Fatalf("after the op: the source %+v, %d bound", rv, len(k.sources))
				}
				return rows, rv
			}
			plain, _ := read(false)
			got, rv := read(true)
			if rv.onRead != nil {
				t.Fatal("the re-entry did not run")
			}
			if len(plain) == 0 || !bytes.Equal(dagcbor.MustEncode(plain), dagcbor.MustEncode(got)) {
				t.Fatalf("with the re-entry %v, without %v", got, plain)
			}
		})
	})
}
