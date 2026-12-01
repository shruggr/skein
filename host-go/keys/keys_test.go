package keys

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/signed"
	"github.com/shruggr/skein/host-go/wallet"
)

// keys.json: host-go/fixtures/keys-vectors.ts over the Node host's signer.ts, hostenv.ts, raw.ts and
// @bsv/sdk 2.8.6's createNonce/verifyNonce. Every comparison is byte for byte (or text for text).

type result struct {
	OK    json.RawMessage `json:"ok"`
	Error *string         `json:"error"`
}

type vectors struct {
	SDK     string `json:"sdk"`
	Signers []struct {
		Mode        string            `json:"mode"`
		Key         string            `json:"key"`
		Shared      bool              `json:"shared"`
		HostPeerKey string            `json:"hostPeerKey"`
		HostPeerID  string            `json:"hostPeerId"`
		Providers   map[string]string `json:"providers"`
		Handles     []struct {
			Handle          string `json:"handle"`
			Identity        result `json:"identity"`
			InstanceKey     result `json:"instanceKey"`
			PeerKey         result `json:"peerKey"`
			PeerID          result `json:"peerId"`
			WalletIdentity  string `json:"walletIdentity"`
			PeerLookup      result `json:"peerLookup"`
			PeerLookupOther result `json:"peerLookupOther"`
		} `json:"handles"`
		Bad []struct {
			Handle      string `json:"handle"`
			InstanceKey result `json:"instanceKey"`
			PeerKey     result `json:"peerKey"`
		} `json:"bad"`
	} `json:"signers"`
	KeyFileText string `json:"keyFileText"`
	Vars        []struct {
		Name   string            `json:"name"`
		Vars   map[string]string `json:"vars"`
		Seed   string            `json:"seed"`
		Result result            `json:"result"`
		File   *string           `json:"file"`
	} `json:"vars"`
	Parse []struct {
		Text   string `json:"text"`
		Result result `json:"result"`
	} `json:"parse"`
	Signed []struct {
		Sender int    `json:"sender"`
		Name   string `json:"name"`
		Nonce  string `json:"nonce"`
		Args   *struct {
			Method  string            `json:"method"`
			Path    string            `json:"path"`
			Query   string            `json:"query"`
			Headers map[string]string `json:"headers"`
			Body    *struct {
				Bytes *string `json:"bytes"`
				Cbor  *string `json:"cbor"`
			} `json:"body"`
		} `json:"args"`
		Payload     string            `json:"payload"`
		Preimage    string            `json:"preimage"`
		Record      string            `json:"record"`
		Claim       map[string]string `json:"claim"`
		Seed        string            `json:"seed"`
		PayloadArgs []json.RawMessage `json:"payloadArgs"`
	} `json:"signed"`
	Nonces []struct {
		Wallet int      `json:"wallet"`
		First  string   `json:"first"`
		Nonce  string   `json:"nonce"`
		Verify *result  `json:"verify"`
		Seed   string   `json:"seed"`
		Stream []string `json:"stream"`
		Check  *string  `json:"check"`
	} `json:"nonces"`
}

func load(t *testing.T) *vectors {
	t.Helper()
	b, err := os.ReadFile("../testdata/keys/keys.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if v.SDK != "2.8.6" {
		t.Fatalf("vectors made with @bsv/sdk %s", v.SDK)
	}
	return &v
}

func key(t *testing.T, h string) *ec.PrivateKey {
	t.Helper()
	k, err := ec.PrivateKeyFromHex(h)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// try runs f, a panic becoming the error text (signer.ts lets the deriver throw).
func try(f func() string) (out string, errText string) {
	defer func() {
		if v := recover(); v != nil {
			if e, isErr := v.(error); isErr {
				errText = e.Error()
			} else {
				errText = fmt.Sprint(v)
			}
		}
	}()
	return f(), ""
}

func check(t *testing.T, what string, want result, got string, gotErr string) {
	t.Helper()
	if want.Error != nil {
		if gotErr != *want.Error {
			t.Errorf("%s: error %q, want %q (got value %q)", what, gotErr, *want.Error, got)
		}
		return
	}
	var w string
	if err := json.Unmarshal(want.OK, &w); err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if gotErr != "" || got != w {
		t.Errorf("%s: %q (error %q), want %q", what, got, gotErr, w)
	}
}

func TestSigners(t *testing.T) {
	v := load(t)
	n := 0
	for _, sv := range v.Signers {
		k := key(t, sv.Key)
		s := Master(k)
		if sv.Mode == "onekey" {
			s = OneKey(k)
		}
		if s.Shared() != sv.Shared {
			t.Errorf("%s: shared %v", sv.Mode, s.Shared())
		}
		if got := s.HostPeerKey().Hex(); got != sv.HostPeerKey {
			t.Errorf("hostPeerKey %s, want %s", got, sv.HostPeerKey)
		}
		if got := PeerID(s.HostPeerKey().PubKey()); got != sv.HostPeerID {
			t.Errorf("host peer id %s, want %s", got, sv.HostPeerID)
		}
		for name, want := range sv.Providers {
			if got := s.ProviderKey(name).Hex(); got != want {
				t.Errorf("providerKey(%q) %s, want %s", name, got, want)
			}
			n++
		}
		for _, h := range sv.Handles {
			id := h.Handle
			checkF(t, "identity "+id, h.Identity, func() string { return s.Identity(id) })
			checkF(t, "instanceKey "+id, h.InstanceKey, func() string { return s.InstanceKey(id).Hex() })
			checkF(t, "peerKey "+id, h.PeerKey, func() string { return s.PeerKey(id).Hex() })
			checkF(t, "peerId "+id, h.PeerID, func() string { return PeerID(s.PeerKey(id).PubKey()) })
			w := s.Wallet(id, nil)
			if w.IdentityKey() != h.WalletIdentity {
				t.Errorf("wallet identity %s: %s, want %s", id, w.IdentityKey(), h.WalletIdentity)
			}
			got, err := w.PublicKey(InstanceProtocol, "libp2p:"+id, "self", false)
			check(t, "peer lookup "+id, h.PeerLookup, got, errText(err))
			got, err = w.PublicKey(wallet.Protocol{Level: 2, Name: "Skein Instance "}, "libp2p:zz", "", false)
			check(t, "peer lookup other "+id, h.PeerLookupOther, got, errText(err))
			n += 7
		}
		for _, b := range sv.Bad {
			id := b.Handle
			checkF(t, "bad instanceKey", b.InstanceKey, func() string { return s.InstanceKey(id).Hex() })
			checkF(t, "bad peerKey", b.PeerKey, func() string { return s.PeerKey(id).Hex() })
			n += 2
		}
	}
	t.Logf("%d signer values equal", n)
}

func checkF(t *testing.T, what string, want result, f func() string) {
	t.Helper()
	got, e := try(f)
	check(t, what, want, got, e)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// normalized: Node prints a key from a negative hex value with a sign; the key is that value mod n.
func normalized(h string) string {
	if !strings.HasPrefix(h, "-") {
		return h
	}
	v, _ := new(big.Int).SetString(h[1:], 16)
	n := ec.S256().N
	v.Mod(v, n)
	v.Sub(n, v).Mod(v, n)
	return fmt.Sprintf("%064x", v)
}

func TestFromVars(t *testing.T) {
	v := load(t)
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "one.key"), []byte(v.KeyFileText), 0o600); err != nil {
		t.Fatal(err)
	}
	for i, c := range v.Vars {
		h := filepath.Join(home, fmt.Sprintf("home-%d", i))
		vars := map[string]string{}
		for k, x := range c.Vars {
			x = strings.ReplaceAll(x, "<home>", home)
			if k == "SKEIN_MASTER_KEY_FILE" && !strings.HasPrefix(x, "/") {
				x = filepath.Join(h, x)
			}
			vars[k] = x
		}
		var rnd *seedStream
		if c.Seed != "" {
			rnd = newSeedStream(c.Seed).(*seedStream)
		}
		var s *Signer
		var err error
		if rnd != nil {
			s, err = FromVars(vars, h, rnd)
		} else {
			s, err = FromVars(vars, h, nil)
		}
		if c.Result.Error != nil {
			want := strings.ReplaceAll(*c.Result.Error, "<home>", home)
			if err == nil || err.Error() != want {
				t.Errorf("%s: error %v, want %q", c.Name, err, want)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", c.Name, err)
			continue
		}
		var want struct {
			Shared    bool   `json:"shared"`
			Key       string `json:"key"`
			IdentityA string `json:"identityA"`
		}
		_ = json.Unmarshal(c.Result.OK, &want)
		if s.Shared() != want.Shared || s.master.Hex() != normalized(want.Key) || s.Identity("a") != want.IdentityA {
			t.Errorf("%s: shared %v key %s identity(a) %s, want %+v", c.Name, s.Shared(), s.master.Hex(), s.Identity("a"), want)
		}
		if c.File != nil {
			f := vars["SKEIN_MASTER_KEY_FILE"]
			if f == "" {
				f = filepath.Join(h, "master.key")
			}
			b, err := os.ReadFile(f)
			if err != nil || string(b) != *c.File {
				t.Errorf("%s: master.key %q (%v), want %q", c.Name, b, err, *c.File)
			}
			if st, err := os.Stat(f); err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("%s: master.key mode %v", c.Name, st.Mode())
			}
		}
	}
	for _, p := range v.Parse {
		k, err := ParseKey(p.Text, "/x/operator.key")
		got := ""
		if k != nil {
			got = k.Hex()
		}
		check(t, fmt.Sprintf("parseKey(%q)", p.Text), p.Result, got, errText(err))
	}
}

func TestSigned(t *testing.T) {
	v := load(t)
	recipientHex := Master(key(t, v.Signers[0].Key)).Identity("a")
	recipient, _ := hex.DecodeString(recipientHex)
	senders := map[int]*wallet.Wallet{}
	for i, label := range []string{"sender 1", "sender 2"} {
		_ = label
		_ = i
	}
	n := 0
	for _, sv := range v.Signed {
		w := senders[sv.Sender]
		if w == nil {
			w = senderWallet(t, sv.Sender)
			senders[sv.Sender] = w
		}
		var rec map[string]any
		var err error
		switch {
		case sv.Args != nil:
			var body any
			if sv.Args.Body != nil {
				if sv.Args.Body.Bytes != nil {
					body, _ = hex.DecodeString(*sv.Args.Body.Bytes)
				} else {
					b, _ := hex.DecodeString(*sv.Args.Body.Cbor)
					body, err = cbor.Decode(b)
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			payload := signed.Payload(sv.Args.Method, sv.Args.Path, body, sv.Args.Query, sv.Args.Headers)
			pb, _ := cbor.Encode(payload)
			if hex.EncodeToString(pb) != sv.Payload {
				t.Errorf("%s payload %x, want %s", sv.Name, pb, sv.Payload)
			}
			nonce, _ := hex.DecodeString(sv.Nonce)
			sender, _ := hex.DecodeString(w.IdentityKey())
			if got := hex.EncodeToString(signed.Preimage(sender, recipient, nonce, payload)); got != sv.Preimage {
				t.Errorf("%s preimage %s, want %s", sv.Name, got, sv.Preimage)
			}
			rec, err = signed.Request(w, recipient, payload, nonce, nil)
		case sv.Claim != nil:
			rec, err = signed.Claim(w, recipient, sv.Claim["handle"], sv.Claim["domain"], newSeedStream(sv.Seed))
		default:
			var m, p string
			_ = json.Unmarshal(sv.PayloadArgs[0], &m)
			_ = json.Unmarshal(sv.PayloadArgs[1], &p)
			rec, err = signed.Request(w, recipient, signed.Payload(m, p, map[string]any{"n": int64(sv.Sender)}, "", nil), nil, newSeedStream(sv.Seed))
		}
		if err != nil {
			t.Errorf("%s: %v", sv.Name, err)
			continue
		}
		b, err := cbor.Encode(rec)
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(b) != sv.Record {
			t.Errorf("%s: record %x\nwant %s", sv.Name, b, sv.Record)
		}
		n++
	}
	t.Logf("%d signed records equal", n)
}

// The test keys keys-vectors.ts makes: SHA-256("gh3 test key: <label>").
func testKey(t *testing.T, label string) *ec.PrivateKey {
	h := sha256hex("gh3 test key: " + label)
	return key(t, h)
}

func senderWallet(t *testing.T, i int) *wallet.Wallet {
	return Master(testKey(t, fmt.Sprintf("sender %d", i+1))).Wallet("a", nil)
}

func TestNonces(t *testing.T) {
	v := load(t)
	ws := []*wallet.Wallet{Master(key(t, v.Signers[0].Key)).Wallet("a", nil), OneKey(key(t, v.Signers[2].Key)).Wallet("a", nil)}
	n := 0
	for _, nv := range v.Nonces {
		w := ws[nv.Wallet]
		switch {
		case nv.First != "":
			first, _ := hex.DecodeString(nv.First)
			got, err := CreateNonce(w, &fixedReader{first})
			if err != nil || got != nv.Nonce {
				t.Errorf("createNonce(%s) %s %v, want %s", nv.First, got, err, nv.Nonce)
			}
			verifyCheck(t, w, nv.Nonce, nv.Verify)
			n++
		case nv.Seed != "":
			r := newSeedStream(nv.Seed)
			for i, want := range nv.Stream {
				got, err := CreateNonce(w, r)
				if err != nil || got != want {
					t.Errorf("stream %s #%d: %s %v, want %s", nv.Seed, i, got, err, want)
				}
				n++
			}
		case nv.Check != nil:
			verifyCheck(t, w, *nv.Check, nv.Verify)
			n++
		}
	}
	t.Logf("%d nonce values equal", n)
}

func verifyCheck(t *testing.T, w *wallet.Wallet, nonce string, want *result) {
	t.Helper()
	got, err := VerifyNonce(w, nonce)
	if want.Error != nil {
		if err == nil || err.Error() != *want.Error {
			t.Errorf("verifyNonce(%q): %v %v, want error %q", nonce, got, err, *want.Error)
		}
		return
	}
	var w2 bool
	_ = json.Unmarshal(want.OK, &w2)
	if err != nil || got != w2 {
		t.Errorf("verifyNonce(%q): %v %v, want %v", nonce, got, err, w2)
	}
}
