package keys

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	hash "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/serializer"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/signer"
	"github.com/shruggr/skein/gohost/signerwasm"
)

// testSigner: skein's signer (the module the host runs) on the first engine backend, one for the
// package's tests.
var (
	signerOnce sync.Once
	theSigner  *signer.Signer
	signerErr  error
)

func testSigner(t testing.TB) *signer.Signer {
	t.Helper()
	signerOnce.Do(func() { theSigner, signerErr = signer.New(enginetest.Backends()[0].New(), signerwasm.Bytes()) })
	if signerErr != nil {
		t.Fatal(signerErr)
	}
	return theSigner
}

// aDraw: a kernel's draw stood in: n bytes of b.
func aDraw(b byte) func(int) ([]byte, error) {
	return func(n int) ([]byte, error) { return bytes.Repeat([]byte{b}, n), nil }
}

func key(t testing.TB, b string) *ec.PrivateKey {
	t.Helper()
	k, err := ec.PrivateKeyFromHex(strings.Repeat(b, 32))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// mkKeys: Master, its error a test failure.
func mkKeys(t testing.TB, m *ec.PrivateKey, name string, cacheSize int) *Keys {
	t.Helper()
	k, err := Master(m, name, cacheSize, testSigner(t))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// wire is the kernel's side of the `wallet` request for one instance (Call, with a draw stood in):
// go-sdk's transceiver over it writes the request frames and reads the answers, so a test writes no
// frame of its own.
type wire struct {
	k      *Keys
	handle string
}

func (w wire) TransmitToWallet(ctx context.Context, frame []byte) ([]byte, error) {
	return w.k.Call(ctx, w.handle, frame, aDraw(7))
}

func client(k *Keys, handle string) *substrates.WalletWireTransceiver {
	return &substrates.WalletWireTransceiver{Wire: wire{k, handle}}
}

func identity(t testing.TB, k *Keys, handle string) []byte {
	t.Helper()
	id, err := k.Identity(handle)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// answer: Answer, its error a test failure.
func answer(t testing.TB, k *Keys, handle string, frame []byte) []byte {
	t.Helper()
	a, err := k.Answer(context.Background(), handle, frame)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// wantRefused: a non-zero error frame, go-sdk's layout, code 1.
func wantRefused(t *testing.T, name string, a []byte) {
	t.Helper()
	_, err := serializer.ReadResultFrame(a)
	var we *wallet.Error
	if len(a) == 0 || a[0] == 0 || !errors.As(err, &we) || we.Code != 1 || we.Message == "" {
		t.Fatalf("%s: want an error frame with code 1, got %x (%v)", name, a, err)
	}
}

func TestMasterDerivation(t *testing.T) {
	m := key(t, "11")
	k := mkKeys(t, m, "", 0)
	for _, h := range []string{"ov", "tm"} {
		want, err := wallet.NewKeyDeriver(m).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, h, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
		if err != nil {
			t.Fatal(err)
		}
		if got := identity(t, k, h); !bytes.Equal(got, want.PubKey().Compressed()) {
			t.Fatalf("%s: identity %x, want %x", h, got, want.PubKey().Compressed())
		}
	}
	if bytes.Equal(identity(t, k, "ov"), identity(t, k, "tm")) {
		t.Fatal("two handles, one key")
	}
}

// Section 8, KEYS: a shared name gives every instance the master's child [2, "skein instance"] by
// that name, whatever its handle; with no name each instance's key is the child by its own handle, so
// the default is the shared name's key for the instance whose handle is that name.
func TestSharedName(t *testing.T) {
	m := key(t, "11")
	k := mkKeys(t, m, "exchange", 0)
	if k.Name() != "exchange" || mkKeys(t, m, "", 0).Name() != "" {
		t.Fatal("Name")
	}
	want, err := wallet.NewKeyDeriver(m).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, "exchange", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"ov", "tm"} {
		if got := identity(t, k, h); !bytes.Equal(got, want.PubKey().Compressed()) {
			t.Fatalf("%s: identity %x, want the name's key", h, got)
		}
	}
	if !bytes.Equal(identity(t, mkKeys(t, m, "", 0), "exchange"), want.PubKey().Compressed()) {
		t.Fatal("the default (each handle) is not the same derivation")
	}
	if _, err := Master(m, strings.Repeat("x", 801), 0, nil); err == nil {
		t.Fatal("a name over 800 bytes: want go-sdk's refusal")
	}
}

// All seven calls the kernel lets through (8, 11-16), through the wire both ways (skein's signer
// answering, go-sdk's client asking).
func TestSevenCallsThroughTheWire(t *testing.T) {
	ctx := context.Background()
	k := mkKeys(t, key(t, "11"), "", 0)
	c := client(k, "ov")
	args := wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 2, Protocol: "x proto"}, KeyID: "k", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}}

	pk, err := c.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil || !bytes.Equal(pk.PublicKey.Compressed(), identity(t, k, "ov")) {
		t.Fatalf("getPublicKey: %v", err)
	}
	enc, err := c.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: args, Plaintext: []byte("hello")}, "")
	if err != nil {
		t.Fatal(err)
	}
	dec, err := c.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: args, Ciphertext: enc.Ciphertext}, "")
	if err != nil || string(dec.Plaintext) != "hello" {
		t.Fatalf("decrypt: %q %v", dec, err)
	}
	hm, err := c.CreateHMAC(ctx, wallet.CreateHMACArgs{EncryptionArgs: args, Data: []byte("d")}, "")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.VerifyHMAC(ctx, wallet.VerifyHMACArgs{EncryptionArgs: args, Data: []byte("d"), HMAC: hm.HMAC}, ""); err != nil || !v.Valid {
		t.Fatalf("verifyHmac: %v", err)
	}
	sig, err := c.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: args, Data: []byte("m")}, "")
	if err != nil {
		t.Fatal(err)
	}
	forSelf := true
	if v, err := c.VerifySignature(ctx, wallet.VerifySignatureArgs{EncryptionArgs: args, Data: []byte("m"), Signature: sig.Signature, ForSelf: &forSelf}, ""); err != nil || !v.Valid {
		t.Fatalf("verifySignature: %v", err)
	}
}

// The kernel's own request frames (kernel-zig/src/signer.zig), made by testdata/kernelframes.zig (the
// command is at its top) with the instance "ov" under master 11…11 and a client whose one key is 22…22:
// the client's request signature, and the door's one question for a BRC-104 request (kernel-zig/src/door.zig
// brc104): the client's key as derived for the instance, which the kernel then checks the signature with.
const (
	kernelCreateSignature = "0f00021661757468206d657373616765207369676e6174757265056e31206e32031b8e29200689205b534f6199b73b2dc35d45d9623f8b8b188ff17ab37196e63000ff0222d1c696c15f988becf75c07aff5e8cf135c90822d2dd2796eb05861c2441ef300"
	kernelPublicKey       = "080000021661757468206d657373616765207369676e6174757265056e31206e3202466d7fcae563e5cb09a0d1870bb580344804617879a14949cf22285f1bae3f2700ff0000"
)

func TestKernelFrames(t *testing.T) {
	ctx := context.Background()
	inst := mkKeys(t, key(t, "11"), "", 0)
	cw, err := wallet.NewCompletedProtoWallet(key(t, "22"))
	if err != nil {
		t.Fatal(err)
	}
	cl := substrates.NewWalletWireProcessor(cw) // the client: go-sdk's wallet over key 22…22
	id := identity(t, inst, "ov")
	if got := hex.EncodeToString(id); got != "031b8e29200689205b534f6199b73b2dc35d45d9623f8b8b188ff17ab37196e630" {
		t.Fatalf("the frames were made for another instance key: %s", got)
	}
	// The client signs the request's digest; the answer meets the SDK's brc100.signatureOf: 0, then DER.
	s, err := cl.TransmitToWallet(ctx, unhex(t, kernelCreateSignature))
	if err != nil {
		t.Fatal(err)
	}
	if len(s) < 9 || s[0] != 0 || s[1] != 0x30 {
		t.Fatalf("createSignature: %x", s)
	}
	// The kernel asks the instance's wallet for the client's derived key: 0, then the 33-byte key
	// (brc100.publicKeyOf) …
	a := answer(t, inst, "ov", unhex(t, kernelPublicKey))
	if len(a) != 34 || a[0] != 0 {
		t.Fatalf("getPublicKey: %x", a)
	}
	// … which is the key the client signed with: its own child toward the instance (forSelf true) …
	ip, err := ec.PublicKeyFromBytes(id)
	if err != nil {
		t.Fatal(err)
	}
	forSelf := true
	own, err := cw.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "auth message signature"},
		KeyID:        "n1 n2",
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: ip},
	}, ForSelf: &forSelf}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a[1:], own.PublicKey.Compressed()) {
		t.Fatalf("the instance derived %x; the client signs with %x", a[1:], own.PublicKey.Compressed())
	}
	// … so the signature verifies with it over the data and over nothing else (what the kernel's
	// bsvz verifySignature does: ECDSA over sha256).
	pk, err := ec.PublicKeyFromBytes(a[1:])
	if err != nil {
		t.Fatal(err)
	}
	sig, err := ec.ParseDERSignature(s[1:])
	if err != nil {
		t.Fatal(err)
	}
	if !sig.Verify(hash.Sha256([]byte("the request payload")), pk) {
		t.Fatal("the client's signature does not verify with the derived key")
	}
	if sig.Verify(hash.Sha256([]byte("the request payloaD")), pk) {
		t.Fatal("the signature verifies over other data")
	}
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	k := mkKeys(t, key(t, "11"), "", 0)
	ok := unhex(t, "08000100ff00") // getPublicKey, the identity key
	if a := answer(t, k, "ov", ok); a[0] != 0 {
		t.Fatalf("identity key: %x", a)
	}
	wantRefused(t, "trailing byte", answer(t, k, "ov", append(append([]byte{}, ok...), 0)))
	wantRefused(t, "empty frame", answer(t, k, "ov", nil))
	// createSignature, protocol "ab": BRC-43's rule (5 characters or more)
	wantRefused(t, "bad protocol", answer(t, k, "ov", unhex(t, "0f0002026162016b0b00ff01016d00")))
	// a wrong HMAC and a wrong signature, through go-sdk's transceiver
	c := client(k, "ov")
	args := wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 2, Protocol: "x proto"}, KeyID: "k", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}}
	if _, err := c.VerifyHMAC(ctx, wallet.VerifyHMACArgs{EncryptionArgs: args, Data: []byte("d")}, ""); err == nil {
		t.Fatal("a zero HMAC verified")
	}
	sig, err := c.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: args, Data: []byte("m")}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.VerifySignature(ctx, wallet.VerifySignatureArgs{EncryptionArgs: args, Data: []byte("n"), Signature: sig.Signature}, ""); err == nil {
		t.Fatal("a signature over other data verified")
	}
}

// A handle go-sdk derives no key for: no identity, and a frame for it is the host's fault (an error,
// no answer).
func TestBadHandle(t *testing.T) {
	k := mkKeys(t, key(t, "11"), "", 0)
	if _, err := k.Identity(""); err == nil {
		t.Fatal("handle \"\": want an error (a key ID is 1 to 800 characters)")
	}
	if a, err := k.Answer(context.Background(), "", unhex(t, "08000100ff00")); err == nil {
		t.Fatalf("handle \"\": answered %x", a)
	}
}

// A Keys with no signer (the arc token's) answers no frame: every one is the host's fault, the
// kernel's text for a host with no wallet; its identity keys are as any Keys'.
func TestNoSigner(t *testing.T) {
	m := key(t, "11")
	k, err := Master(m, "", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a, err := k.Call(context.Background(), "ov", unhex(t, "08000100ff00"), aDraw(1)); err == nil || err.Error() != "this host answers no wallet" {
		t.Fatalf("%x %v", a, err)
	}
	if !bytes.Equal(identity(t, k, "ov"), identity(t, mkKeys(t, m, "", 0), "ov")) {
		t.Fatal("the identity")
	}
}

func TestCacheEviction(t *testing.T) {
	k := mkKeys(t, key(t, "11"), "", 2)
	first := identity(t, k, "a")
	identity(t, k, "b")
	identity(t, k, "c")
	if n := k.cache.len(); n != 2 {
		t.Fatalf("cache holds %d, want 2", n)
	}
	if k.cache.get("a") != nil {
		t.Fatal("the least recently used key was kept")
	}
	if again := identity(t, k, "a"); !bytes.Equal(first, again) {
		t.Fatal("a key derived again is another key")
	}
	if n := k.cache.len(); n != 2 {
		t.Fatalf("cache holds %d, want 2", n)
	}
}

func TestConcurrent(t *testing.T) {
	ctx := context.Background()
	k := mkKeys(t, key(t, "11"), "", 4)
	ids := map[string][]byte{}
	for i := 0; i < 8; i++ {
		h := fmt.Sprintf("h%d", i)
		ids[h] = identity(t, mkKeys(t, key(t, "11"), "", 0), h)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for g := 0; g < 64; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				h := fmt.Sprintf("h%d", (g+i)%8)
				a, err := k.Answer(ctx, h, []byte{8, 0, 1, 0, 0xff, 0})
				if err != nil || !bytes.Equal(a, append([]byte{0}, ids[h]...)) {
					errs <- fmt.Errorf("%s: %x %v", h, a, err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := k.cache.len(); n > 4 {
		t.Fatalf("cache holds %d, over its size 4", n)
	}
}

func TestMasterKeyFile(t *testing.T) {
	dir := t.TempDir()
	k1, err := MasterKeyFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "master.key")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", st.Mode().Perm())
	}
	b, _ := os.ReadFile(path)
	if len(b) != 65 || b[64] != '\n' || string(b[:64]) != k1.Hex() {
		t.Fatalf("file %q", b)
	}
	k2, err := MasterKeyFile(dir)
	if err != nil || k2.Hex() != k1.Hex() {
		t.Fatalf("second read: %v", err)
	}
}

func TestReadKeyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "one.key")
	if _, err := ReadKeyFile(path); err == nil {
		t.Fatal("absent: want an error")
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("ReadKeyFile made the file")
	}
	good := strings.Repeat("ab", 32)
	for _, c := range []struct {
		text string
		ok   bool
	}{
		{good, true},
		{good + "\n", true},
		{strings.ToUpper(good) + "\n", true},
		{good[:62] + "\n", false},       // truncated
		{good + "ab\n", false},          // too long
		{good[:63] + "g\n", false},      // not hex
		{good + "\n\n", false},          // more than one newline
		{" " + good[:63] + "\n", false}, // spaces
		{"", false},
	} {
		if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		k, err := ReadKeyFile(path)
		if c.ok && (err != nil || !strings.EqualFold(k.Hex(), good)) {
			t.Fatalf("%q: %v", c.text, err)
		}
		if !c.ok && err == nil {
			t.Fatalf("%q: read, want refused", c.text)
		}
	}
}

// Follow-up A: with no name the host's node key is the master's host service key `libp2p` (ProviderKey:
// [2, "skein provider"] `libp2p`, self), one for the host. A host service's key (ProviderKey) is the
// master's child [2, "skein provider"] <the service's name>, self.
func TestNodeAndProviderKeys(t *testing.T) {
	master, _ := ec.NewPrivateKey()
	k := mkKeys(t, master, "", 0)
	want, _ := wallet.NewKeyDeriver(master).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein provider"}, "libp2p", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if !bytes.Equal(k.NodeKey().Serialize(), want.Serialize()) {
		t.Fatal("the node key is not the master's provider key `libp2p`")
	}
	if again := mkKeys(t, master, "", 0); !bytes.Equal(again.NodeKey().Serialize(), want.Serialize()) {
		t.Fatal("the node key differs for the same master key")
	}
	st, err := ProviderKey(master, "status")
	if err != nil {
		t.Fatal(err)
	}
	sw, _ := wallet.NewKeyDeriver(master).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein provider"}, "status", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if !bytes.Equal(st.Serialize(), sw.Serialize()) {
		t.Fatal("the service key")
	}
}

// Under a shared name the host's node key is the name's key's host service key `libp2p` ([2, "skein
// provider"] `libp2p`, self); the instances' wallet — skein's signer over the name's key, handed the
// node key's public half, as the kernel's `wallet` request reaches it — answers getPublicKey([2,
// "skein instance"], "libp2p:<handle>", self or none) with it, whatever the handle; every other
// getPublicKey is the derivation (the identity is the name's key; another key ID, protocol or
// counterparty derives as usual); with no name, the lookup is the derivation.
func TestSharedNamePeerKey(t *testing.T) {
	mk, _ := ec.NewPrivateKey()
	k := mkKeys(t, mk, "exchange", 0)
	one, _ := wallet.NewKeyDeriver(mk).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, "exchange", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	ctx := context.Background()
	want, _ := wallet.NewKeyDeriver(one).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein provider"}, "libp2p", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	peerArgs := func(h string, cp wallet.Counterparty) wallet.GetPublicKeyArgs {
		return wallet.GetPublicKeyArgs{EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein instance"},
			KeyID:      "libp2p:" + h, Counterparty: cp}}
	}
	self := wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}
	if !bytes.Equal(k.NodeKey().Serialize(), want.Serialize()) {
		t.Fatal("the node key is not the name's key's provider key `libp2p`")
	}
	for _, h := range []string{"ov", "tm"} {
		for _, cp := range []wallet.Counterparty{self, {}} {
			r, err := client(k, h).GetPublicKey(ctx, peerArgs(h, cp), "")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(r.PublicKey.Compressed(), want.PubKey().Compressed()) {
				t.Fatalf("%s: the kernel's wallet request's peer lookup", h)
			}
		}
		if id := identity(t, k, h); !bytes.Equal(id, one.PubKey().Compressed()) {
			t.Fatalf("%s: the identity is not the name's key", h)
		}
	}
	// not a peer lookup: the derivation (another counterparty; another key ID)
	w := client(k, "ov")
	anyone := peerArgs("ov", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone})
	r, err := w.GetPublicKey(ctx, anyone, "")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(r.PublicKey.Compressed(), want.PubKey().Compressed()) {
		t.Fatal("a lookup for counterparty anyone was answered with the peer key")
	}
	other := peerArgs("ov", self)
	other.KeyID = "libp2q:ov"
	r, err = w.GetPublicKey(ctx, other, "")
	if err != nil {
		t.Fatal(err)
	}
	d, _ := wallet.NewKeyDeriver(one).DerivePublicKey(other.ProtocolID, other.KeyID, self, true)
	if !bytes.Equal(r.PublicKey.Compressed(), d.Compressed()) {
		t.Fatal("another key ID: not go-sdk's derivation")
	}
	// no name: the lookup is the derivation by the handle's key, not the node key
	nn := mkKeys(t, mk, "", 0)
	r, err = client(nn, "ov").GetPublicKey(ctx, peerArgs("ov", self), "")
	if err != nil || bytes.Equal(r.PublicKey.Compressed(), nn.NodeKey().PubKey().Compressed()) {
		t.Fatalf("no name: the node key (%v)", err)
	}
	// with no name: the master's, not the name's
	if bytes.Equal(mkKeys(t, mk, "", 0).NodeKey().Serialize(), want.Serialize()) {
		t.Fatal("no name: the name's node key")
	}
}

// Follow-up A: the node key is no instance's identity key, with and without a name, for any handle —
// `libp2p` (the handle whose identity the earlier rule gave the node), the name itself and others; and
// a Keys of the same master key and name gives the same node key (the same peer ID after a restart).
func TestNodeKeyIsNoIdentity(t *testing.T) {
	mk, _ := ec.NewPrivateKey()
	for _, name := range []string{"", "exchange", "libp2p"} {
		k := mkKeys(t, mk, name, 0)
		node := k.NodeKey().PubKey().Compressed()
		for _, h := range []string{"libp2p", "exchange", "ov", "a", "libp2p:ov"} {
			if bytes.Equal(identity(t, k, h), node) {
				t.Fatalf("name %q: the node key is %q's identity key", name, h)
			}
			if bytes.Equal(identity(t, mkKeys(t, mk, "", 0), h), node) {
				t.Fatalf("name %q: the node key is %q's identity key on a host with no name", name, h)
			}
		}
		if !bytes.Equal(mkKeys(t, mk, name, 0).NodeKey().Serialize(), k.NodeKey().Serialize()) {
			t.Fatalf("name %q: another node key from the same keys", name)
		}
	}
}

// Kernel-app stage 8, plan-ka-signer: the kernel's key function answers the seven ProtoWallet calls
// (8, 11-16) through skein's signer — each as Answer does (encrypt aside: Answer has no kernel to draw
// from, and answers its error frame); encrypt's bytes are the same for the same draw and differ for
// another; the verify calls answer the 0 alone; any other call (the linkage reveals 9 and 10, an
// action call) and an empty frame get an error frame; a draw that fails is the host's fault.
func TestCallTheSevenOnly(t *testing.T) {
	ctx := context.Background()
	m := key(t, "11")
	k := mkKeys(t, m, "", 0)
	id := identity(t, k, "ov")
	frame := append([]byte{8, 0, 1}, 0xff, 0xff, 0) // identityKey: privileged none, no reason, seekPermission false
	ans, err := k.Call(ctx, "ov", frame, nil)
	if err != nil || len(ans) != 34 || ans[0] != 0 || !bytes.Equal(ans[1:], id) {
		t.Fatalf("getPublicKey: %x %v", ans, err)
	}
	if !bytes.Equal(ans, answer(t, k, "ov", frame)) {
		t.Fatal("Call and Answer differ on getPublicKey")
	}
	ik, _ := wallet.NewKeyDeriver(m).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, "ov", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	w, err := wallet.NewCompletedProtoWallet(ik) // go-sdk over the instance's key: the oracle
	if err != nil {
		t.Fatal(err)
	}
	proto := wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "call test"}
	self := wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}
	enc := wallet.EncryptionArgs{ProtocolID: proto, KeyID: "k1", Counterparty: self}
	data := []byte("the data")
	ct, err := w.Encrypt(ctx, wallet.EncryptArgs{EncryptionArgs: enc, Plaintext: data}, "")
	if err != nil {
		t.Fatal(err)
	}
	hm, err := w.CreateHMAC(ctx, wallet.CreateHMACArgs{EncryptionArgs: enc, Data: data}, "")
	if err != nil {
		t.Fatal(err)
	}
	sig, err := w.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: enc, Data: data}, "")
	if err != nil {
		t.Fatal(err)
	}
	frames := map[string][]byte{}
	put := func(name string, call substrates.Call, f []byte, err error) {
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		frames[name] = serializer.WriteRequestFrame(serializer.RequestFrame{Call: byte(call), Params: f})
	}
	f, err := serializer.SerializeEncryptArgs(&wallet.EncryptArgs{EncryptionArgs: enc, Plaintext: data})
	put("encrypt", substrates.CallEncrypt, f, err)
	f, err = serializer.SerializeDecryptArgs(&wallet.DecryptArgs{EncryptionArgs: enc, Ciphertext: ct.Ciphertext})
	put("decrypt", substrates.CallDecrypt, f, err)
	f, err = serializer.SerializeCreateHMACArgs(&wallet.CreateHMACArgs{EncryptionArgs: enc, Data: data})
	put("createHMAC", substrates.CallCreateHMAC, f, err)
	f, err = serializer.SerializeVerifyHMACArgs(&wallet.VerifyHMACArgs{EncryptionArgs: enc, Data: data, HMAC: hm.HMAC})
	put("verifyHMAC", substrates.CallVerifyHMAC, f, err)
	f, err = serializer.SerializeCreateSignatureArgs(&wallet.CreateSignatureArgs{EncryptionArgs: enc, Data: data})
	put("createSignature", substrates.CallCreateSignature, f, err)
	f, err = serializer.SerializeVerifySignatureArgs(&wallet.VerifySignatureArgs{EncryptionArgs: enc, Data: data, Signature: sig.Signature})
	put("verifySignature", substrates.CallVerifySignature, f, err)
	oracle := substrates.NewWalletWireProcessor(w)
	for name, fr := range frames {
		got, err := k.Call(ctx, "ov", fr, aDraw(5))
		if err != nil || len(got) == 0 || got[0] != 0 {
			t.Fatalf("%s: not answered: %x %v", name, got, err)
		}
		if name == "encrypt" {
			again, _ := k.Call(ctx, "ov", fr, aDraw(5))
			other, _ := k.Call(ctx, "ov", fr, aDraw(6))
			if !bytes.Equal(got, again) || bytes.Equal(got, other) {
				t.Fatal("encrypt: not the draw's bytes")
			}
			back, err := w.Decrypt(ctx, wallet.DecryptArgs{EncryptionArgs: enc, Ciphertext: got[1:]}, "")
			if err != nil || !bytes.Equal(back.Plaintext, data) {
				t.Fatalf("encrypt: go-sdk decrypts %v %v", back, err)
			}
			wantRefused(t, "encrypt with no draw", answer(t, k, "ov", fr))
			if _, err := k.Call(ctx, "ov", fr, func(int) ([]byte, error) { return nil, errors.New("the draw failed") }); err == nil {
				t.Fatal("a failing draw: no error")
			}
			continue
		}
		if !bytes.Equal(got, answer(t, k, "ov", fr)) {
			t.Fatalf("%s: Call and Answer differ", name)
		}
		if want, _ := oracle.TransmitToWallet(ctx, fr); !bytes.Equal(got, want) {
			t.Fatalf("%s: %x, go-sdk %x", name, got, want)
		}
	}
	for _, name := range []string{"verifyHMAC", "verifySignature"} {
		if got, _ := k.Call(ctx, "ov", frames[name], nil); !bytes.Equal(got, []byte{0}) {
			t.Fatalf("%s: %x, want the 0 alone", name, got)
		}
	}
	for _, code := range []byte{9, 10, 1, 2} {
		got, err := k.Call(ctx, "ov", []byte{code, 0}, aDraw(5))
		if err != nil {
			t.Fatal(err)
		}
		wantRefused(t, fmt.Sprintf("call %d", code), got)
	}
	got, err := k.Call(ctx, "ov", nil, aDraw(5))
	if err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "an empty frame", got)
}

// Wallet: a host service's go-sdk wallet over the instance's key (its own key per handle, or the shared
// name's), with or without a signer; its signature is the one the signer makes over the same key.
func TestWalletForHostServices(t *testing.T) {
	ctx := context.Background()
	m := key(t, "11")
	for _, name := range []string{"", "exchange"} {
		for _, sg := range []*signer.Signer{testSigner(t), nil} {
			k, err := Master(m, name, 0, sg)
			if err != nil {
				t.Fatal(err)
			}
			w, err := k.Wallet("ov")
			if err != nil {
				t.Fatal(err)
			}
			id, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
			if err != nil || !bytes.Equal(id.PublicKey.Compressed(), identity(t, k, "ov")) {
				t.Fatalf("name %q: the wallet's identity %v %v", name, id, err)
			}
			args := wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{ProtocolID: wallet.Protocol{SecurityLevel: 2, Protocol: "a host service"}, KeyID: "1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}, Data: []byte("beat")}
			s, err := w.CreateSignature(ctx, args, "")
			if err != nil {
				t.Fatal(err)
			}
			if sg == nil {
				continue
			}
			got, err := client(k, "ov").CreateSignature(ctx, args, "")
			if err != nil || !bytes.Equal(got.Signature.Serialize(), s.Signature.Serialize()) {
				t.Fatalf("name %q: the signer's signature differs: %v", name, err)
			}
		}
	}
	if _, err := mkKeys(t, m, "", 0).Wallet(""); err == nil {
		t.Fatal("a bad handle: want an error")
	}
}
