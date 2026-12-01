package wallet

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/cbor"
)

// wire.json: host-go/fixtures/wire-vectors.ts — request frames for every call answered by the
// Node host's wallets through @bsv/sdk 2.8.6's WalletWireProcessor. Each answer must be the same
// bytes from Wallet.Wire (and, wrapped, from KernelHook).

type wireVectors struct {
	SDK     string `json:"sdk"`
	Now     string `json:"now"`
	Wallets []struct {
		Mode, Key, Handle string
	} `json:"wallets"`
	Vectors []struct {
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Seed    string `json:"seed"`
		Frame   string `json:"frame"`
		Answers []struct {
			Answer *string `json:"answer"`
			Throws *string `json:"throws"`
		} `json:"answers"`
	} `json:"vectors"`
}

// seedStream is fixtures/pin-random.ts's stream.
type seedStream struct {
	seed    []byte
	counter uint64
	pool    []byte
}

func (s *seedStream) Read(p []byte) (int, error) {
	for len(s.pool) < len(p) {
		var c [8]byte
		binary.BigEndian.PutUint64(c[:], s.counter)
		s.counter++
		h := sha256.Sum256(append(append([]byte{}, s.seed...), c[:]...))
		s.pool = append(s.pool, h[:]...)
	}
	n := copy(p, s.pool)
	s.pool = s.pool[n:]
	return n, nil
}

// the wallets of signer.ts, over the vectors' keys (keys.Signer is not imported: it imports this
// package): master mode — the master's child [2, "skein instance"], key ID "a"; one-key mode — the
// key, the peer lookup answered with its child "libp2p".
func vectorWallets(t *testing.T, v *wireVectors, rnd io.Reader, now time.Time) []*Wallet {
	var out []*Wallet
	for _, w := range v.Wallets {
		k, err := ec.PrivateKeyFromHex(w.Key)
		if err != nil {
			t.Fatal(err)
		}
		inst := Protocol{2, "skein instance"}
		var wl *Wallet
		if w.Mode == "master" {
			ik, err := DerivePrivateKey(k, inst, w.Handle, "self")
			if err != nil {
				t.Fatal(err)
			}
			wl = New(ik, Options{Rand: rnd})
		} else {
			pk, err := DerivePrivateKey(k, inst, "libp2p", "self")
			if err != nil {
				t.Fatal(err)
			}
			wl = New(k, Options{PeerLookup: pk.PubKey(), Rand: rnd})
		}
		wl.now = func() time.Time { return now }
		out = append(out, wl)
	}
	return out
}

func TestWire(t *testing.T) { wireFile(t, "../testdata/wallet/wire.json") }

// TestWireGen: the larger corpus of `wire-vectors.ts --gen`, when it has been made.
func TestWireGen(t *testing.T) {
	const f = "../testdata/gen/wallet/wire.json"
	if _, err := os.Stat(f); err != nil {
		t.Skip("no " + f + " (node … host-go/fixtures/wire-vectors.ts --gen)")
	}
	wireFile(t, f)
}

func wireFile(t *testing.T, file string) {
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var v wireVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if v.SDK != "2.8.6" {
		t.Fatalf("vectors made with @bsv/sdk %s", v.SDK)
	}
	now, err := time.Parse(time.RFC3339Nano, v.Now)
	if err != nil {
		t.Fatal(err)
	}
	rnd := &seedStream{}
	ws := vectorWallets(t, &v, rnd, now)
	equal, failed := map[string]int{}, 0
	for _, vec := range v.Vectors {
		frame, _ := hex.DecodeString(vec.Frame)
		for i, w := range ws {
			want := vec.Answers[i]
			*rnd = seedStream{seed: []byte(vec.Seed)}
			if want.Throws != nil {
				t.Errorf("%s %q: Node threw %q (not a frame)", vec.Kind, vec.Name, *want.Throws)
				continue
			}
			got := hex.EncodeToString(w.Wire(frame))
			if got != *want.Answer {
				failed++
				if failed <= 40 {
					t.Errorf("%s %q wallet %d:\n frame %s\n got  %s\n want %s", vec.Kind, vec.Name, i, short(vec.Frame), short(got), short(*want.Answer))
				}
				continue
			}
			// the kernel's form: a dag-cbor byte string each way
			*rnd = seedStream{seed: []byte(vec.Seed)}
			req, _ := cbor.Encode(frame)
			ans, err := w.KernelHook()(req)
			wantAns, _ := hex.DecodeString(*want.Answer)
			wantCbor, _ := cbor.Encode(wantAns)
			if err != nil || hex.EncodeToString(ans) != hex.EncodeToString(wantCbor) {
				t.Errorf("%s %q wallet %d: KernelHook %x %v", vec.Kind, vec.Name, i, ans, err)
				continue
			}
			equal[vec.Kind]++
		}
	}
	if failed > 0 {
		t.Errorf("%d answers differ", failed)
	}
	t.Logf("answers byte-equal: %v", equal)
}

func short(s string) string {
	if len(s) > 400 {
		return s[:400] + "…"
	}
	return s
}
