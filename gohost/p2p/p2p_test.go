package p2p

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// txstatusImage: an image of the default image's rows installing the chain slice's fixture app txstatus.
func txstatusImage(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	app := filepath.Join(dir, "txstatus")
	for _, sub := range []string{"etc", "bin"} {
		ents, err := os.ReadDir(filepath.Join(fixture.Txstatus(), sub))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(app, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			b, err := os.ReadFile(filepath.Join(fixture.Txstatus(), sub, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(app, sub, e.Name()), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	img := filepath.Join(dir, "image")
	if err := os.MkdirAll(filepath.Join(img, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"config.json", "routes.json"} {
		b, err := os.ReadFile(filepath.Join(fixture.Root(), "images", "default", "etc", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(img, "etc", f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	apps, _ := json.Marshal(map[string]any{"install": []string{app}})
	if err := os.WriteFile(filepath.Join(img, "etc", "apps.json"), apps, 0o644); err != nil {
		t.Fatal(err)
	}
	return img
}

// started: a host (keyName: its shared key name, "" a key per instance) with txstatus instances handles,
// and its p2p service started on it; both closed at the test's end.
func started(t *testing.T, keyName string, handles ...string) (*host.Host, *Service) {
	t.Helper()
	h, err := host.Start(context.Background(), host.Config{Home: filepath.Join(t.TempDir(), "home"), Network: host.Regtest,
		Listen: "127.0.0.1:0", KeyName: keyName, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h.Stop(ctx)
	})
	img := txstatusImage(t)
	for _, hd := range handles {
		if _, err := h.Maker().Create(context.Background(), hd, img); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(Config{Listen: []string{"/ip4/127.0.0.1/tcp/0"}, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close) // before the host's stop
	if err := s.Start(h); err != nil {
		t.Fatal(err)
	}
	return h, s
}

// "one libp2p node per key": a key per instance — no node until one is asked for (NodeFor), then one
// per instance, the same one when asked again; a shared key name — the one node made at Start carries
// every running instance (NodeFor gives it too: the same key), and not a stopped one.
func TestNodePerKey(t *testing.T) {
	_, s := started(t, "", "a", "b")
	if s.NodeOf("a") != nil || len(s.nodes) != 0 {
		t.Fatal("a node before anything asked for one")
	}
	na, err := s.NodeFor("a")
	if err != nil {
		t.Fatal(err)
	}
	nb, err := s.NodeFor("b")
	if err != nil {
		t.Fatal(err)
	}
	if na == nb || na.ID() == nb.ID() {
		t.Fatal("two keys, one node")
	}
	if again, _ := s.NodeFor("a"); again != na || s.NodeOf("a") != na || s.NodeOf("b") != nb {
		t.Fatal("NodeFor / NodeOf of a known handle: another node")
	}

	h, one := started(t, "exchange", "c", "d")
	n := one.NodeOf("c")
	if n == nil || one.NodeOf("d") != n || len(one.nodes) != 1 {
		t.Fatalf("a shared key name: %d nodes", len(one.nodes))
	}
	if x, err := one.NodeFor("d"); err != nil || x != n {
		t.Fatalf("NodeFor under a shared key name: %v", err)
	}
	if err := h.StopInstance(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	if one.NodeOf("c") != nil || one.NodeOf("d") != n {
		t.Fatal("a stopped instance is still carried")
	}
}

// "hosts sending ordinary requests to each other's instances over libp2phttp": A's instance's node asks
// B's front over libp2p (Client): B's instance answers as over HTTP; a handle B's node does not carry,
// and a stopped one, 404 ERR_NO_INSTANCE. The stock host's node answers nothing of the overlay's: it is on
// no GossipSub topic and serves no `/skein/sync/1`.
func TestRequestsBetweenHosts(t *testing.T) {
	_, a := started(t, "", "a")
	hb, b := started(t, "", "b", "b2")
	if _, err := a.NodeFor("a"); err != nil {
		t.Fatal(err)
	}
	nb, err := b.NodeFor("b")
	if err != nil {
		t.Fatal(err)
	}
	server := peer.AddrInfo{ID: nb.ID(), Addrs: nb.Addrs()}
	c, err := a.Client("a", server)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) (int, []byte, map[string]any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var m map[string]any
		json.Unmarshal(body, &m)
		return resp.StatusCode, body, m
	}
	zero := "/txstatus/tx/0000000000000000000000000000000000000000000000000000000000000000"
	// B's instance answers over libp2p exactly as over B's own listener (its read row's answer).
	rw := httptest.NewRecorder()
	hb.Front().ServeHTTP(rw, httptest.NewRequest(http.MethodGet, "/@b"+zero, nil))
	if st, body, m := get("/@b" + zero); st != rw.Code || string(body) != rw.Body.String() || m["code"] == "ERR_NO_INSTANCE" {
		t.Fatalf("B's instance over libp2p: %d %s; over HTTP: %d %s", st, body, rw.Code, rw.Body)
	}
	if st, _, m := get("/@b2" + zero); st != 404 || m["code"] != "ERR_NO_INSTANCE" {
		t.Fatalf("an instance B's node does not carry: %d %v", st, m)
	}
	if err := hb.StopInstance(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	if st, _, m := get("/@b" + zero); st != 404 || m["code"] != "ERR_NO_INSTANCE" {
		t.Fatalf("a stopped instance: %d %v", st, m)
	}

	if len(nb.Topics()) != 0 {
		t.Fatalf("the stock host's node is on %v", nb.Topics())
	}
	na := a.NodeOf("a")
	if _, err := na.NamespacedClient(protocol.ID("/skein/sync/1"), server); err == nil {
		t.Fatal("the stock host's node serves /skein/sync/1")
	}
}

// anyPort: a further node's addresses keep their interfaces with an OS-chosen port.
func TestAnyPort(t *testing.T) {
	if got := anyPort([]string{"/ip4/0.0.0.0/tcp/7534", "/ip6/::/tcp/7534/ws"}); got[0] != "/ip4/0.0.0.0/tcp/0" || got[1] != "/ip6/::/tcp/0/ws" {
		t.Fatalf("%v", got)
	}
}

// "the overlay's communication is the overlay's": no source of the stock host (gohost, tests aside)
// names an overlay fact, channel or protocol — the registrations, the state, the verdicts, the `-live`
// channels, the sync row and protocol (skein-overlay's server/peers has them).
func TestNoOverlayCode(t *testing.T) {
	names := []string{"/topic/registered/", "/lookup/registered/", "/topic/state/", "/lookup/state/", "/topic/tx/",
		`-live"`, "syncFrame", "/skein/sync/", `"admit"`}
	gohost := filepath.Join(fixture.Root(), "gohost")
	err := filepath.WalkDir(gohost, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".go" || strings.HasSuffix(p, "_test.go") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, n := range names {
			if strings.Contains(string(b), n) {
				t.Errorf("%s names %q", p, n)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
