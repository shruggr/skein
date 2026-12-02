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

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/internal/apptest"
)

func wazeroOnly() enginetest.Backend { return enginetest.Backends()[0] }

// START on homes: no node and no image → started node-less (WP-H10); with the image → the node
// made; a second start keeps it (the image not used); a changed node setting with an image → the
// node not made beside the instance that holds the chain app, the message naming it; the same with
// no image → a node-less start with a Warn naming it; the released host's home → refused with
// nothing written; the store held by another host → refused.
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
	// the released host's home: files and no store/
	old := filepath.Join(t.TempDir(), "old")
	os.MkdirAll(old, 0o700)
	os.WriteFile(filepath.Join(old, "host.db"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(old, "master.key"), []byte("y"), 0o600)
	rel := cfg
	rel.Home = old
	rel.NodeImage = chainImg
	if _, err := Start(context.Background(), rel); err == nil || !strings.Contains(err.Error(), "not this host's home") {
		t.Fatalf("%v", err)
	}
	if _, err := os.Stat(filepath.Join(old, StoreDir)); err == nil {
		t.Fatal("a store was written into the released host's home")
	}
	if b, _ := os.ReadFile(filepath.Join(old, "master.key")); string(b) != "y" {
		t.Fatal("the released host's key file was touched")
	}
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
