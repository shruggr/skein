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

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/internal/apptest"
	"github.com/shruggr/skein/gohost/keys"
)

func wazeroOnly() enginetest.Backend { return enginetest.Backends()[0] }

// START on homes: no node and no image → started node-less (WP-H10); with the image → the node
// made; a second start keeps it (the image not used); a changed node setting with an image → the
// node not made beside the instance that holds the chain app, the message naming it; the same with
// no image → a node-less start with a Warn naming it; the released host's home → the same home:
// started on its key, its files left alone; a home holding a key and no store → started on that
// key; the store held by another host → refused.
func TestStartHomes(t *testing.T) {
	b := wazeroOnly()
	chainImg := image(t, apptest.Chain(t))
	home := filepath.Join(t.TempDir(), "home")
	cfg := Config{Home: home, Runtime: b.New, Kernels: 2, Log: quiet}
	h, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.Maker().Get("chain"); ok || h.Chain() != nil {
		t.Fatal("a node with no node image")
	}
	stop(t, h)
	cfg.NodeImage = chainImg
	h, err = Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if in, ok, err := h.Maker().Get("chain"); err != nil || !ok || !in.OwnChain {
		t.Fatalf("the node: %v %v %+v", ok, err, in)
	}
	// the store is held: a second host on the home is refused
	if _, err := Start(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "another host") {
		t.Fatalf("%v", err)
	}
	stop(t, h)
	cfg.NodeImage = filepath.Join(t.TempDir(), "nothing-here") // not used: the home has its node
	h, err = Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	stop(t, h)
	other := cfg
	other.Node = "node2"
	other.NodeImage = chainImg
	if _, err := Start(context.Background(), other); err == nil || !strings.Contains(err.Error(), `not making the node "node2"`) ||
		!strings.Contains(err.Error(), "chain") || !strings.Contains(err.Error(), "-node") {
		t.Fatalf("%v", err)
	}
	lb := &logBuf{}
	other.NodeImage, other.Log = "", lb.logger()
	h, err = Start(context.Background(), other)
	if err != nil {
		t.Fatal(err)
	}
	if h.Chain() != nil || !strings.Contains(lb.String(), "level=WARN") || !strings.Contains(lb.String(), "holders=chain") {
		t.Fatalf("%v\n%s", h.Chain(), lb)
	}
	if _, ok, _ := h.Maker().Get("node2"); ok {
		t.Fatal("node2 was made")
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
	rel.Home, rel.NodeImage = old, ""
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
	kc.Home, kc.NodeImage = keyed, ""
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
	if got, want := identity(h.Keys()), identity(keys.Master(mk, 0)); got != want {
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

// Recover failing for one instance at start (a block of its state removed while the host was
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
	ptr, closer, err := db.Get(append([]byte("pbad\x00"), "state"...))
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
	img := image(t, apptest.Overlay(t))
	r, err := adminPost(v.h.Socket(), "ov", img)
	if err != nil {
		t.Fatal(err)
	}
	var in map[string]any
	if err := json.Unmarshal(r, &in); err != nil || in["handle"] != "ov" {
		t.Fatalf("%s", r)
	}
	if r := v.get("/@ov/overlay/listTopicManagers"); r.status != 200 {
		t.Fatal(r)
	}
}
