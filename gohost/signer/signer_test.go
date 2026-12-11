package signer

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	aesgcm "github.com/bsv-blockchain/go-sdk/primitives/aesgcm"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/serializer"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"

	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/signerwasm"
)

// eachSigner runs f once per engine backend, on a Signer of the committed module.
func eachSigner(t *testing.T, f func(t *testing.T, s *Signer)) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			rt := b.New()
			defer rt.Close()
			s, err := New(rt, signerwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			f(t, s)
		})
	}
}

// A test key (never a real one): 32 bytes of b.
func keyOf(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func priv(t testing.TB, k []byte) *ec.PrivateKey {
	t.Helper()
	p, _ := ec.PrivateKeyFromBytes(k)
	return p
}

// captured: a wallet wire that keeps the request frame go-sdk's client makes (and answers nothing).
type captured struct{ frame []byte }

func (c *captured) TransmitToWallet(_ context.Context, m []byte) ([]byte, error) {
	c.frame = m
	return nil, errors.New("captured")
}

// frameOf: the request frame go-sdk's client makes for the call f makes.
func frameOf(t testing.TB, f func(w *substrates.WalletWireTransceiver)) []byte {
	t.Helper()
	c := &captured{}
	f(&substrates.WalletWireTransceiver{Wire: c})
	if c.frame == nil {
		t.Fatal("go-sdk made no frame")
	}
	return c.frame
}

// goSDK: go-sdk's answer to a frame for the wallet over k (keys.Keys.Answer's way today).
func goSDK(t testing.TB, k []byte, frame []byte) []byte {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(priv(t, k))
	if err != nil {
		t.Fatal(err)
	}
	out, err := substrates.NewWalletWireProcessor(w).TransmitToWallet(context.Background(), frame)
	if err != nil {
		return serializer.WriteResultFrame(nil, &wallet.Error{Code: 1, Message: err.Error()})
	}
	return out
}

// fixed: a draw that hands out d, counting the asks.
func fixed(d []byte, asked *atomic.Int64) Draw {
	return func(n int) ([]byte, error) {
		asked.Add(1)
		if n != len(d) {
			return nil, errors.New("not 32")
		}
		return append([]byte(nil), d...), nil
	}
}

// rule: encrypt's output by the rule, computed here with go-sdk's key derivation, Go's HMAC and
// go-sdk's AES-GCM — a second implementation the module must equal byte for byte.
func rule(t testing.TB, root []byte, p wallet.Protocol, keyID string, cp wallet.Counterparty, draw, plaintext []byte) []byte {
	t.Helper()
	sk, err := wallet.NewKeyDeriver(priv(t, root)).DeriveSymmetricKey(p, keyID, cp)
	if err != nil {
		t.Fatal(err)
	}
	m := hmac.New(sha256.New, sk.ToBytes())
	m.Write(draw)
	m.Write(plaintext)
	iv := m.Sum(nil)
	ct, tag, err := aesgcm.AESGCMEncrypt(plaintext, sk.ToBytes(), iv, []byte{})
	if err != nil {
		t.Fatal(err)
	}
	return append(append(append([]byte(nil), iv...), ct...), tag...)
}

var (
	level0 = wallet.Protocol{SecurityLevel: wallet.SecurityLevelSilent, Protocol: "open things"}
	level1 = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryApp, Protocol: "amm pool"}
	level2 = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate field encryption"}
)

// counterparties: none (the method's default), self, anyone, another key.
func counterparties(t testing.TB) map[string]wallet.Counterparty {
	return map[string]wallet.Counterparty{
		"none":   {},
		"self":   {Type: wallet.CounterpartyTypeSelf},
		"anyone": {Type: wallet.CounterpartyTypeAnyone},
		"other":  {Type: wallet.CounterpartyTypeOther, Counterparty: priv(t, keyOf(0x22)).PubKey()},
	}
}

// Every method, against go-sdk as the oracle: for frames go-sdk's own client makes — each call ×
// counterparty none/self/anyone/another key × security level 0/1/2 — the module's answer equals
// go-sdk's processor's byte for byte (getPublicKey derived and identity, decrypt, createHMAC,
// verifyHMAC, createSignature, verifySignature); what the module ENCRYPTS go-sdk decrypts, and it is
// the rule's bytes. The draw is asked once per encrypt, never for another call.
func TestEveryMethodAgainstGoSDK(t *testing.T) {
	eachSigner(t, func(t *testing.T, s *Signer) {
		ctx := context.Background()
		root := keyOf(0x11)
		me := priv(t, root)
		them := priv(t, keyOf(0x22))
		draw := bytes.Repeat([]byte{0x5a}, 32)
		var asked atomic.Int64
		d := fixed(draw, &asked)
		answer := func(frame []byte) []byte {
			t.Helper()
			out, err := s.Answer(root, frame, d, nil)
			if err != nil {
				t.Fatal(err)
			}
			return out
		}
		same := func(name string, frame []byte) []byte {
			t.Helper()
			got, want := answer(frame), goSDK(t, root, frame)
			if !bytes.Equal(got, want) {
				t.Fatalf("%s: the module answered %x, go-sdk %x", name, got, want)
			}
			if got[0] != 0 {
				t.Fatalf("%s: an error frame %q", name, got)
			}
			return got[1:]
		}
		// getPublicKey, the identity key.
		if k := same("identity", frameOf(t, func(w *substrates.WalletWireTransceiver) {
			_, _ = w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		})); !bytes.Equal(k, me.PubKey().Compressed()) {
			t.Fatalf("identity %x", k)
		}
		for _, p := range []wallet.Protocol{level0, level1, level2} {
			for cpName, cp := range counterparties(t) {
				name := func(m string) string { return m + " " + p.Protocol + " " + cpName }
				enc := wallet.EncryptionArgs{ProtocolID: p, KeyID: "k1", Counterparty: cp}
				for _, forSelf := range []bool{false, true} {
					same(name("getPublicKey"), frameOf(t, func(w *substrates.WalletWireTransceiver) {
						_, _ = w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: enc, ForSelf: &forSelf}, "")
					}))
				}
				mac := same(name("createHMAC"), frameOf(t, func(w *substrates.WalletWireTransceiver) {
					_, _ = w.CreateHMAC(ctx, wallet.CreateHMACArgs{EncryptionArgs: enc, Data: []byte("the data")}, "")
				}))
				same(name("verifyHMAC"), frameOf(t, func(w *substrates.WalletWireTransceiver) {
					_, _ = w.VerifyHMAC(ctx, wallet.VerifyHMACArgs{EncryptionArgs: enc, Data: []byte("the data"), HMAC: [32]byte(mac)}, "")
				}))
				sig := same(name("createSignature"), frameOf(t, func(w *substrates.WalletWireTransceiver) {
					_, _ = w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: enc, Data: []byte("the signed bytes")}, "")
				}))
				hash := sha256.Sum256([]byte("a hash"))
				same(name("createSignature hash"), frameOf(t, func(w *substrates.WalletWireTransceiver) {
					_, _ = w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: enc, HashToDirectlySign: hash[:]}, "")
				}))
				// verifySignature: our own signature, as the signer (forSelf) sees it under counterparty
				// anyone/none; verified under the same derivation it was made with.
				ds, err := ec.ParseSignature(sig)
				if err != nil {
					t.Fatal(err)
				}
				verifyCP := cp
				if cp.Type == wallet.CounterpartyUninitialized {
					verifyCP = wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone} // createSignature's default
				}
				venc := wallet.EncryptionArgs{ProtocolID: p, KeyID: "k1", Counterparty: verifyCP}
				fs := true
				same(name("verifySignature"), frameOf(t, func(w *substrates.WalletWireTransceiver) {
					_, _ = w.VerifySignature(ctx, wallet.VerifySignatureArgs{EncryptionArgs: venc, Data: []byte("the signed bytes"), Signature: ds, ForSelf: &fs}, "")
				}))
				// encrypt: the rule's bytes; go-sdk decrypts them; decrypt answers as go-sdk's.
				before := asked.Load()
				out := answer(frameOf(t, func(w *substrates.WalletWireTransceiver) {
					_, _ = w.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: enc, Plaintext: []byte("a field key")}, "")
				}))
				if out[0] != 0 {
					t.Fatalf("%s: %q", name("encrypt"), out)
				}
				if asked.Load() != before+1 {
					t.Fatalf("%s: the draw was asked %d times", name("encrypt"), asked.Load()-before)
				}
				ct := out[1:]
				ruleCP := cp
				if cp.Type == wallet.CounterpartyUninitialized {
					ruleCP = wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}
				}
				if want := rule(t, root, p, "k1", ruleCP, draw, []byte("a field key")); !bytes.Equal(ct, want) {
					t.Fatalf("%s: %x, the rule's %x", name("encrypt"), ct, want)
				}
				gw, _ := wallet.NewCompletedProtoWallet(me)
				back, err := gw.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: enc, Ciphertext: ct}, "")
				if err != nil || string(back.Plaintext) != "a field key" {
					t.Fatalf("%s: go-sdk decrypts %q %v", name("encrypt"), back, err)
				}
				same(name("decrypt"), frameOf(t, func(w *substrates.WalletWireTransceiver) {
					_, _ = w.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: enc, Ciphertext: ct}, "")
				}))
				// The counterparty decrypts it too (BRC-2), under our identity as its counterparty.
				if cp.Type == wallet.CounterpartyTypeOther {
					tw, _ := wallet.NewCompletedProtoWallet(them)
					back, err := tw.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: p, KeyID: "k1",
						Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: me.PubKey()}}, Ciphertext: ct}, "")
					if err != nil || string(back.Plaintext) != "a field key" {
						t.Fatalf("%s: the counterparty decrypts %q %v", name("encrypt"), back, err)
					}
				}
			}
		}
		if asked.Load() != 12 {
			t.Fatalf("the draw was asked %d times, want one per encrypt (12)", asked.Load())
		}
		// Refusals are error frames on both sides (the texts are each library's own).
		for name, frame := range map[string][]byte{
			"a protocol name BRC-43 refuses": frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 1, Protocol: "abc"}, KeyID: "k1"}, Data: []byte("x")}, "")
			}),
			"a ciphertext too short": frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: level1, KeyID: "k1"}, Ciphertext: []byte("short")}, "")
			}),
			"a wrong HMAC": frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.VerifyHMAC(ctx, wallet.VerifyHMACArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: level1, KeyID: "k1"}, Data: []byte("x"), HMAC: [32]byte{1}}, "")
			}),
			"a call that is no ProtoWallet call": {9, 0},
		} {
			got, want := answer(frame), goSDK(t, root, frame)
			if got[0] == 0 || want[0] == 0 {
				t.Fatalf("%s: the module %x, go-sdk %x", name, got, want)
			}
		}
	})
}

// encryptVector: one row of kernel-zig/test/signer/encrypt.json.
type encryptVector struct {
	Root         string `json:"root"`
	Level        int    `json:"level"`
	Protocol     string `json:"protocol"`
	KeyID        string `json:"keyID"`
	Counterparty string `json:"counterparty"`
	Draw         string `json:"draw"`
	Plaintext    string `json:"plaintext"`
	Ciphertext   string `json:"ciphertext"`
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (v encryptVector) counterparty(t testing.TB) wallet.Counterparty {
	switch v.Counterparty {
	case "self":
		return wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}
	case "anyone":
		return wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}
	}
	k, err := ec.PublicKeyFromBytes(unhex(t, v.Counterparty))
	if err != nil {
		t.Fatal(err)
	}
	return wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: k}
}

func (v encryptVector) protocol() wallet.Protocol {
	return wallet.Protocol{SecurityLevel: wallet.SecurityLevel(v.Level), Protocol: v.Protocol}
}

// THE COMMITTED VECTORS (kernel-zig/test/signer/encrypt.json; the Zig tests answer the same, and
// 1sat-accounts' ts-sdk test decrypts them): each is the rule's bytes as computed here with go-sdk,
// the module answers exactly them, and go-sdk decrypts them.
func TestEncryptVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "kernel-zig", "test", "signer", "encrypt.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Vectors []encryptVector `json:"vectors"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Vectors) < 3 {
		t.Fatalf("%d vectors", len(doc.Vectors))
	}
	eachSigner(t, func(t *testing.T, s *Signer) {
		ctx := context.Background()
		for i, v := range doc.Vectors {
			root, draw, pt, ct := unhex(t, v.Root), unhex(t, v.Draw), unhex(t, v.Plaintext), unhex(t, v.Ciphertext)
			if want := rule(t, root, v.protocol(), v.KeyID, v.counterparty(t), draw, pt); !bytes.Equal(want, ct) {
				t.Fatalf("vector %d: the file's ciphertext is not the rule's", i)
			}
			var asked atomic.Int64
			out, err := s.Answer(root, frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: v.protocol(), KeyID: v.KeyID, Counterparty: v.counterparty(t)}, Plaintext: pt}, "")
			}), fixed(draw, &asked), nil)
			if err != nil || out[0] != 0 || !bytes.Equal(out[1:], ct) {
				t.Fatalf("vector %d: %x %v", i, out, err)
			}
			gw, _ := wallet.NewCompletedProtoWallet(priv(t, root))
			back, err := gw.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: v.protocol(), KeyID: v.KeyID, Counterparty: v.counterparty(t)}, Ciphertext: ct}, "")
			if err != nil || !bytes.Equal(back.Plaintext, pt) {
				t.Fatalf("vector %d: go-sdk decrypts %v %v", i, back, err)
			}
		}
	})
}

// The draw: the same draw and text give the same bytes; two texts under one draw two IVs; no draw
// (a caller with no kernel) answers encrypt's error frame (C-3) and every other call as usual; the
// draw's own failure is the host's fault (an error, no answer).
func TestTheDraw(t *testing.T) {
	eachSigner(t, func(t *testing.T, s *Signer) {
		ctx := context.Background()
		root := keyOf(0x11)
		draw := bytes.Repeat([]byte{7}, 32)
		enc := func(pt string) []byte {
			return frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: level2, KeyID: "name",
					Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: priv(t, keyOf(0x22)).PubKey()}}, Plaintext: []byte(pt)}, "")
			})
		}
		var asked atomic.Int64
		a1, err1 := s.Answer(root, enc("one"), fixed(draw, &asked), nil)
		a2, err2 := s.Answer(root, enc("one"), fixed(draw, &asked), nil)
		b1, err3 := s.Answer(root, enc("two"), fixed(draw, &asked), nil)
		if err := errors.Join(err1, err2, err3); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(a1, a2) {
			t.Fatal("the same draw and text: two answers")
		}
		if bytes.Equal(a1[1:33], b1[1:33]) {
			t.Fatal("two texts under one draw: one IV")
		}
		out, err := s.Answer(root, enc("one"), nil, nil)
		if err != nil || out[0] == 0 || !strings.Contains(string(out), "encrypt: NoDraw") {
			t.Fatalf("no draw: %q %v", out, err)
		}
		hm := frameOf(t, func(w *substrates.WalletWireTransceiver) {
			_, _ = w.CreateHMAC(ctx, wallet.CreateHMACArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: level1, KeyID: "k"}, Data: []byte("d")}, "")
		})
		if out, err := s.Answer(root, hm, nil, nil); err != nil || !bytes.Equal(out, goSDK(t, root, hm)) {
			t.Fatalf("createHMAC with no draw: %x %v", out, err)
		}
		boom := errors.New("the kernel refused the draw")
		if out, err := s.Answer(root, enc("one"), func(int) ([]byte, error) { return nil, boom }, nil); !errors.Is(err, boom) || out != nil {
			t.Fatalf("a failing draw: %x %v", out, err)
		}
		if out, err := s.Answer(root, enc("one"), func(n int) ([]byte, error) { return make([]byte, n-1), nil }, nil); err == nil {
			t.Fatalf("a short draw: %x", out)
		}
		if _, err := s.Answer(root[:31], hm, nil, nil); err == nil {
			t.Fatal("a 31-byte key")
		}
	})
}

// A shared-name host hands its node key's public half: an instance's peer-key lookup by handle
// answers it (gohost/keys sharedWallet's answer, byte for byte); anything else is the derivation.
func TestPeerLookup(t *testing.T) {
	eachSigner(t, func(t *testing.T, s *Signer) {
		ctx := context.Background()
		root := keyOf(0x11)
		node := priv(t, keyOf(0x33)).PubKey().Compressed()
		look := func(p wallet.Protocol, keyID string, cp wallet.Counterparty) []byte {
			return frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: p, KeyID: keyID, Counterparty: cp}}, "")
			})
		}
		inst := wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}
		for _, f := range [][]byte{look(inst, "libp2p:alice", wallet.Counterparty{}), look(inst, "libp2p:bob", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}),
			look(wallet.Protocol{SecurityLevel: 2, Protocol: " Skein Instance "}, "libp2p:x", wallet.Counterparty{})} {
			out, err := s.Answer(root, f, nil, node)
			if err != nil || !bytes.Equal(out, append([]byte{0}, node...)) {
				t.Fatalf("the lookup: %x %v", out, err)
			}
			if out, _ := s.Answer(root, f, nil, nil); !bytes.Equal(out, goSDK(t, root, f)) {
				t.Fatal("no peer: not the derivation")
			}
		}
		for _, f := range [][]byte{look(inst, "libp2q:alice", wallet.Counterparty{}), look(inst, "libp2p:alice", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}),
			look(wallet.Protocol{SecurityLevel: 1, Protocol: "skein instance"}, "libp2p:alice", wallet.Counterparty{})} {
			if out, _ := s.Answer(root, f, nil, node); !bytes.Equal(out, goSDK(t, root, f)) {
				t.Fatalf("not the lookup: %x", out)
			}
		}
	})
}

// counting: a Runtime whose module's instances are counted made and closed.
type counting struct {
	engine.Runtime
	made, closed *atomic.Int64
}

func (c counting) Compile(w []byte) (engine.Module, error) {
	m, err := c.Runtime.Compile(w)
	return countingModule{m, c.made, c.closed}, err
}

type countingModule struct {
	engine.Module
	made, closed *atomic.Int64
}

func (m countingModule) Instantiate(h engine.Hosts, data any) (engine.Instance, error) {
	in, err := m.Module.Instantiate(h, data)
	if err == nil {
		m.made.Add(1)
	}
	return countingInstance{in, m.closed}, err
}

type countingInstance struct {
	engine.Instance
	closed *atomic.Int64
}

func (i countingInstance) Close() error { i.closed.Add(1); return i.Instance.Close() }

// One FRESH module instance per call, closed when the call returns — an answer, an error frame, the
// host's fault alike: no instance (so no key in its memory) outlives a call.
func TestFreshInstancePerCall(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			var made, closed atomic.Int64
			rt := counting{Runtime: b.New(), made: &made, closed: &closed}
			defer rt.Close()
			s, err := New(rt, signerwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			ctx := context.Background()
			id := frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
			})
			for i, k := range [][]byte{keyOf(0x11), keyOf(0x22), keyOf(0x11)} {
				out, err := s.Answer(k, id, nil, nil)
				if err != nil || !bytes.Equal(out[1:], priv(t, k).PubKey().Compressed()) {
					t.Fatalf("call %d: %x %v", i, out, err)
				}
			}
			_, _ = s.Answer(keyOf(0x11), []byte{9, 0}, nil, nil)
			_, _ = s.Answer(keyOf(0x11), frameOf(t, func(w *substrates.WalletWireTransceiver) {
				_, _ = w.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: level1, KeyID: "k"}, Plaintext: []byte("x")}, "")
			}), func(int) ([]byte, error) { return nil, errors.New("fault") }, nil)
			if made.Load() != 5 || closed.Load() != 5 {
				t.Fatalf("%d instances made, %d closed; want 5 and 5", made.Load(), closed.Load())
			}
		})
	}
}
