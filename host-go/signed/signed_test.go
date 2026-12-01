package signed_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/signed"
	"github.com/shruggr/skein/host-go/wallet"
)

// keys.json's "signed" records: host-go/fixtures/keys-vectors.ts over raw.ts's requestPayload,
// signedPreimage, signRequest and signClaim (fixed nonces, or the seeded stream). Byte for byte.

type vectors struct {
	SDK     string `json:"sdk"`
	Signers []struct {
		Key string `json:"key"`
	} `json:"signers"`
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

// The test keys keys-vectors.ts makes: SHA-256("gh3 test key: <label>"); a sender is a master-key
// host's wallet for "a".
func senderWallet(t *testing.T, i int) *wallet.Wallet {
	h := sha256.Sum256([]byte(fmt.Sprintf("gh3 test key: sender %d", i+1)))
	return keys.Master(key(t, hex.EncodeToString(h[:]))).Wallet("a", nil)
}

// seedStream is fixtures/pin-random.ts's stream.
type seedStream struct {
	seed    []byte
	counter uint64
	pool    []byte
}

func newSeedStream(s string) *seedStream { return &seedStream{seed: []byte(s)} }

func (s *seedStream) Read(p []byte) (int, error) {
	for len(s.pool) < len(p) {
		c := make([]byte, 8)
		for i := 0; i < 8; i++ {
			c[7-i] = byte(s.counter >> (8 * i))
		}
		s.counter++
		h := sha256.Sum256(append(append([]byte{}, s.seed...), c...))
		s.pool = append(s.pool, h[:]...)
	}
	n := copy(p, s.pool)
	s.pool = s.pool[n:]
	return n, nil
}

func TestSigned(t *testing.T) {
	v := load(t)
	recipientHex := keys.Master(key(t, v.Signers[0].Key)).Identity("a")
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
