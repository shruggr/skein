package host

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pdb "github.com/cockroachdb/pebble/v2"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/keys"
)

func wazeroOnly() enginetest.Backend { return enginetest.Backends()[0] }

// START on homes: a new home → started, its chain service made (every host has it); the store held
// by another host → refused; started again; the released host's home → the same home: started on its
// key, its files left alone; a home holding a key and no store → started on that key.
func TestStartHomes(t *testing.T) {
	b := wazeroOnly()
	home := filepath.Join(t.TempDir(), "home")
	cfg := Config{Home: home, Runtime: b.New, Kernels: 2, Log: quiet}
	h, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if h.Chain() == nil || h.Follower() == nil {
		t.Fatal("no chain service or follower")
	}
	// the store is held: a second host on the home is refused
	if _, err := Start(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("%v", err)
	}
	stop(t, h)
	h, err = Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	stop(t, h)
	// the released host's home (its files and no store/): the same home. The host starts in it, on
	// the key that is there; that host's files are left as they are and the store is made beside them.
	old := filepath.Join(t.TempDir(), "old")
	os.MkdirAll(old, 0o700)
	const oldKey = "1b2c3d4e5f60718293a4b5c6d7e8f90112233445566778899aabbccddeeff001\n"
	os.WriteFile(filepath.Join(old, "host.db"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(old, "host.env"), []byte("SKEIN_NETWORK=test\n"), 0o600)
	os.WriteFile(filepath.Join(old, keys.MasterKeyName), []byte(oldKey), 0o600)
	rel := cfg
	rel.Home = old
	h, err = Start(context.Background(), rel)
	if err != nil {
		t.Fatalf("the released host's home: %v", err)
	}
	stop(t, h)
	if st, err := os.Stat(filepath.Join(old, StoreDir)); err != nil || !st.IsDir() {
		t.Fatalf("no store was made in the released host's home: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(old, keys.MasterKeyName)); string(b) != oldKey {
		t.Fatal("the key file of the home was rewritten")
	}
	if b, _ := os.ReadFile(filepath.Join(old, "host.db")); string(b) != "x" {
		t.Fatal("the released host's file was touched")
	}
	// a key and no store: the key and the store have nothing to do with each other. A home holding
	// only a master key (brought from another host before the first start) starts: the key is used
	// as it is, never rewritten, and the store is made beside it.
	keyed := filepath.Join(t.TempDir(), "keyed")
	os.MkdirAll(keyed, 0o700)
	const brought = "3f9c1d2e4b5a69788796a5b4c3d2e1f00112233445566778899aabbccddeeff0\n"
	keyPath := filepath.Join(keyed, keys.MasterKeyName)
	os.WriteFile(keyPath, []byte(brought), 0o600)
	kc := cfg
	kc.Home = keyed
	h, err = Start(context.Background(), kc)
	if err != nil {
		t.Fatalf("a home with a key and no store: %v", err)
	}
	if b, _ := os.ReadFile(keyPath); string(b) != brought {
		t.Fatal("the key brought into the home was rewritten")
	}
	if st, err := os.Stat(filepath.Join(keyed, StoreDir)); err != nil || !st.IsDir() {
		t.Fatalf("no store was made beside the key: %v", err)
	}
	mk, err := keys.ReadKeyFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	identity := func(k *keys.Keys) string {
		w, err := k.Wallet("accounts")
		if err != nil {
			t.Fatal(err)
		}
		pk, err := w.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		if err != nil {
			t.Fatal(err)
		}
		return pk.PublicKey.ToDERHex()
	}
	if got, want := identity(h.Keys()), identity(mustKeys(t, mk)); got != want {
		t.Fatalf("the host's keys are not the brought key's: an instance's identity %s, want %s", got, want)
	}
	stop(t, h)
	// and a second start on it (now a key and a store) is the same home
	h, err = Start(context.Background(), kc)
	if err != nil {
		t.Fatal(err)
	}
	stop(t, h)
}

func stop(t testing.TB, h *Host) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

// STOP with requests in flight: a request waiting for its thread's answer is answered 202 at once;
// the admin socket is gone; a start on the home works and serves the instance.
func TestStopInFlight(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: time.Minute})
		v.app("app", true)
		got := make(chan reply, 1)
		go func() { r, _ := v.do(context.Background(), "POST", "/@app/await", nil, nil); got <- r }()
		time.Sleep(500 * time.Millisecond)
		start := time.Now()
		v.stop()
		select {
		case r := <-got:
			if s, _, _ := hostErr(t, r); r.status != 202 || s != "accepted" {
				t.Fatalf("%s", r)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the waiting request was not answered at the stop")
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("the stop took %v", time.Since(start))
		}
		if _, err := os.Stat(filepath.Join(v.cfg.Home, SocketName)); err == nil {
			t.Fatal("the admin socket is left")
		}
		v.start()
		if r := v.post("/@app/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
	})
}

// Recover failing for one instance at start (its log's tip block removed while the host was
// stopped): the host does not start, and says which instance.
func TestRecoverFails(t *testing.T) {
	v := newEnv(t, wazeroOnly(), opt{})
	v.app("good", true)
	v.app("bad", true)
	v.stop()
	db, err := pdb.Open(filepath.Join(v.cfg.Home, StoreDir), &pdb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ptr, closer, err := db.Get(append([]byte("pbad\x00"), "log"...))
	if err != nil {
		t.Fatal(err)
	}
	state := append([]byte{'b'}, ptr...)
	closer.Close()
	if err := db.Delete(state, pdb.Sync); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err = Start(context.Background(), v.cfg)
	if err == nil || !strings.Contains(err.Error(), "Recover failed for bad") || strings.Contains(err.Error(), "good") {
		t.Fatalf("%v", err)
	}
}

// The admin socket of a running host makes an instance (the shape cmd/skein create uses).
func TestAdminCreate(t *testing.T) {
	v := newEnv(t, wazeroOnly(), opt{})
	r, err := adminPost(v.h.Socket(), "ts", txstatusImage(t))
	if err != nil {
		t.Fatal(err)
	}
	var in map[string]any
	if err := json.Unmarshal(r, &in); err != nil || in["handle"] != "ts" {
		t.Fatalf("%s", r)
	}
	// the app answers its read row (it holds nothing of this txid: its own 404)
	if m := v.statusOf("ts", chainhash.Hash{}); m["txid"] != (chainhash.Hash{}).String() {
		t.Fatal(m)
	}
}

// mustKeys: the keys a home's master key gives with no key name.
func mustKeys(t testing.TB, mk *ec.PrivateKey) *keys.Keys {
	t.Helper()
	k, err := keys.Master(mk, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return k
}
