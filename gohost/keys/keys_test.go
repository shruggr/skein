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
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/serializer"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
)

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
	k, err := Master(m, name, cacheSize)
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

// wire is the kernel's side of the `wallet` request for one instance: go-sdk's transceiver over it
// writes the request frames and reads the answers, so a test writes no frame of its own.
type wire struct {
	k      *Keys
	handle string
}

func (w wire) TransmitToWallet(ctx context.Context, frame []byte) ([]byte, error) {
	return w.k.Answer(ctx, w.handle, frame), nil
}

func client(k *Keys, handle string) *substrates.WalletWireTransceiver {
	return &substrates.WalletWireTransceiver{Wire: wire{k, handle}}
}

func identity(t testing.TB, k *Keys, handle string) []byte {
	t.Helper()
	w, err := k.Wallet(handle)
	if err != nil {
		t.Fatal(err)
	}
	r, err := w.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		t.Fatal(err)
	}
	return r.PublicKey.Compressed()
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
	if _, err := Master(m, strings.Repeat("x", 801), 0); err == nil {
		t.Fatal("a name over 800 bytes: want go-sdk's refusal")
	}
}

// All seven calls the kernel lets through (8, 11-16), through the wire both ways.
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
// the door's BRC-104 checks (kernel-zig/src/door.zig brc104) answered by the instance's wallet.
const (
	kernelCreateSignature     = "0f00021661757468206d657373616765207369676e6174757265056e31206e32031b8e29200689205b534f6199b73b2dc35d45d9623f8b8b188ff17ab37196e63000ff01137468652072657175657374207061796c6f616400"
	kernelVerifySignatureGood = "1000021661757468206d657373616765207369676e6174757265056e31206e3202466d7fcae563e5cb09a0d1870bb580344804617879a14949cf22285f1bae3f2700ffff473045022100a120193200f1cda8ca180d7968692ceb53c05eafd8aeaa3c7de637ec50fc7fd902207403089ae6d6ec22dcd95198d527611bcb98c5afab0f9087604010ff27bc7abb01137468652072657175657374207061796c6f616400"
	kernelVerifySignatureBad  = "1000021661757468206d657373616765207369676e6174757265056e31206e3202466d7fcae563e5cb09a0d1870bb580344804617879a14949cf22285f1bae3f2700ffff473045022100a120193200f1cda8ca180d7968692ceb53c05eafd8aeaa3c7de637ec50fc7fd902207403089ae6d6ec22dcd95198d527611bcb98c5afab0f9087604010ff27bc7abb01137468652072657175657374207061796c6f614400"
)

func TestKernelFrames(t *testing.T) {
	ctx := context.Background()
	inst := mkKeys(t, key(t, "11"), "", 0)
	cw, err := wallet.NewCompletedProtoWallet(key(t, "22"))
	if err != nil {
		t.Fatal(err)
	}
	cl := substrates.NewWalletWireProcessor(cw) // the client: go-sdk's wallet over key 22…22
	if got := hex.EncodeToString(identity(t, inst, "ov")); got != "031b8e29200689205b534f6199b73b2dc35d45d9623f8b8b188ff17ab37196e630" {
		t.Fatalf("the frames were made for another instance key: %s", got)
	}
	// The client signs the request; the answer meets the kernel's signatureOf (signer.zig): 0, then DER.
	s, err := cl.TransmitToWallet(ctx, unhex(t, kernelCreateSignature))
	if err != nil {
		t.Fatal(err)
	}
	if len(s) < 9 || s[0] != 0 || s[1] != 0x30 {
		t.Fatalf("createSignature: %x", s)
	}
	if !strings.Contains(kernelVerifySignatureGood, hex.EncodeToString(s[1:])) {
		t.Fatalf("the signature is not the one the frames were made with: %x", s[1:])
	}
	if a := inst.Answer(ctx, "ov", unhex(t, kernelVerifySignatureGood)); !bytes.Equal(a, []byte{0}) {
		t.Fatalf("verifySignature good: %x", a)
	}
	wantRefused(t, "verifySignature bad", inst.Answer(ctx, "ov", unhex(t, kernelVerifySignatureBad)))
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	k := mkKeys(t, key(t, "11"), "", 0)
	ok := unhex(t, "08000100ff00") // getPublicKey, the identity key
	if a := k.Answer(ctx, "ov", ok); a[0] != 0 {
		t.Fatalf("identity key: %x", a)
	}
	wantRefused(t, "trailing byte", k.Answer(ctx, "ov", append(append([]byte{}, ok...), 0)))
	wantRefused(t, "empty frame", k.Answer(ctx, "ov", nil))
	// createSignature, protocol "ab": go-sdk's BRC-43 rule (5 characters or more)
	wantRefused(t, "bad protocol", k.Answer(ctx, "ov", unhex(t, "0f0002026162016b0b00ff01016d00")))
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

func TestBadHandle(t *testing.T) {
	k := mkKeys(t, key(t, "11"), "", 0)
	if _, err := k.Wallet(""); err == nil {
		t.Fatal("handle \"\": want an error (a key ID is 1 to 800 characters)")
	}
	wantRefused(t, "handle \"\"", k.Answer(context.Background(), "", unhex(t, "08000100ff00")))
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
		t.Fatal("the least recently used wallet was kept")
	}
	if again := identity(t, k, "a"); !bytes.Equal(first, again) {
		t.Fatal("a rebuilt wallet has another key")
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
				a := k.Answer(ctx, h, []byte{8, 0, 1, 0, 0xff, 0})
				if !bytes.Equal(a, append([]byte{0}, ids[h]...)) {
					errs <- fmt.Errorf("%s: %x", h, a)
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

// N2: an instance's peer key is the key its own wallet answers for getPublicKey([2, "skein
// instance"], "libp2p:<handle>", self) — what skein-amm's amm-p2p computes its peer ID from — and
// differs per instance. A host service's key (ProviderKey) is the master's child [2, "skein provider"]
// <the service's name>, self.
func TestPeerAndProviderKeys(t *testing.T) {
	master, _ := ec.NewPrivateKey()
	k := mkKeys(t, master, "", 0)
	ctx := context.Background()
	for _, h := range []string{"ov", "tm"} {
		pk, err := k.PeerKey(h)
		if err != nil {
			t.Fatal(err)
		}
		w, _ := k.Wallet(h)
		r, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein instance"},
			KeyID:      "libp2p:" + h, Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}}}, "")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(r.PublicKey.Compressed(), pk.PubKey().Compressed()) {
			t.Fatalf("%s: the peer key is not the one the instance's wallet answers", h)
		}
	}
	a, _ := k.PeerKey("ov")
	b, _ := k.PeerKey("tm")
	if bytes.Equal(a.Serialize(), b.Serialize()) {
		t.Fatal("two instances, one peer key")
	}
	st, err := ProviderKey(master, "certifier")
	if err != nil {
		t.Fatal(err)
	}
	want, _ := wallet.NewKeyDeriver(master).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein provider"}, "certifier", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	if !bytes.Equal(st.Serialize(), want.Serialize()) {
		t.Fatal("the service key")
	}
}

// H1 under a shared name: the peer key is the name's key's child [2, "skein instance"] `libp2p`, self,
// for every handle (signer.ts peerKey); the one wallet — go-sdk's over the name's key, as Wallet gives
// it and as the kernel's `wallet` request reaches it — answers getPublicKey([2, "skein instance"],
// "libp2p:<handle>", self) with it, whatever the handle; every other getPublicKey is go-sdk's (the
// identity is the name's key; another key ID, protocol or counterparty derives as usual).
func TestSharedNamePeerKey(t *testing.T) {
	mk, _ := ec.NewPrivateKey()
	k := mkKeys(t, mk, "exchange", 0)
	one, _ := wallet.NewKeyDeriver(mk).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, "exchange", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	ctx := context.Background()
	want, _ := wallet.NewKeyDeriver(one).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, "libp2p", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
	peerArgs := func(h string, cp wallet.Counterparty) wallet.GetPublicKeyArgs {
		return wallet.GetPublicKeyArgs{EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein instance"},
			KeyID:      "libp2p:" + h, Counterparty: cp}}
	}
	self := wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}
	for _, h := range []string{"ov", "tm"} {
		pk, err := k.PeerKey(h)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(pk.Serialize(), want.Serialize()) {
			t.Fatalf("%s: the peer key is not the key's child `libp2p`", h)
		}
		w, _ := k.Wallet(h)
		for _, cp := range []wallet.Counterparty{self, {}} {
			r, err := w.GetPublicKey(ctx, peerArgs(h, cp), "")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(r.PublicKey.Compressed(), want.PubKey().Compressed()) {
				t.Fatalf("%s: the wallet's peer lookup", h)
			}
		}
		r, err := client(k, h).GetPublicKey(ctx, peerArgs(h, self), "")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(r.PublicKey.Compressed(), want.PubKey().Compressed()) {
			t.Fatalf("%s: the kernel's wallet request's peer lookup", h)
		}
		if id := identity(t, k, h); !bytes.Equal(id, one.PubKey().Compressed()) {
			t.Fatalf("%s: the identity is not the name's key", h)
		}
	}
	// not a peer lookup: go-sdk's derivation (another counterparty; another key ID)
	w, _ := k.Wallet("ov")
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
	// the peer keys by handle are not the shared one
	m, _ := mkKeys(t, mk, "", 0).PeerKey("ov")
	if bytes.Equal(m.Serialize(), want.Serialize()) {
		t.Fatal("by handle: the shared peer key")
	}
}
