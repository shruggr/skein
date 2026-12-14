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

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/shruggr/skein/gohost/host"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// txstatusImage: an image of the default image's rows installing the chain app and the chain slice's
// fixture app txstatus.
func txstatusImage(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	chainApp := filepath.Join(dir, "chain")
	app := filepath.Join(dir, "txstatus")
	for _, c := range [][2]string{{fixture.Chain(), chainApp}, {fixture.Txstatus(), app}} {
		for _, sub := range []string{"etc", "bin"} {
			ents, err := os.ReadDir(filepath.Join(c[0], sub))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(c[1], sub), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, e := range ents {
				b, err := os.ReadFile(filepath.Join(c[0], sub, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(c[1], sub, e.Name()), b, 0o644); err != nil {
					t.Fatal(err)
				}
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
	apps, _ := json.Marshal(map[string]any{"install": []string{chainApp, app}})
	if err := os.WriteFile(filepath.Join(img, "etc", "apps.json"), apps, 0o644); err != nil {
		t.Fatal(err)
	}
	return img
}

// started: a host on a new home (keyName: its key name, "" none) with txstatus instances handles, and its
// p2p service started on it; both closed at the test's end.
func started(t *testing.T, keyName string, handles ...string) (*host.Host, *Service) {
	t.Helper()
	return startedOn(t, filepath.Join(t.TempDir(), "home"), keyName, handles...)
}

// startedOn: started, on the home given; stop closes the service, then stops the host (also at the
// test's end).
func startedOn(t *testing.T, home, keyName string, handles ...string) (*host.Host, *Service) {
	t.Helper()
	h, err := host.Start(context.Background(), host.Config{Home: home, Network: host.Regtest,
		Listen: "127.0.0.1:0", KeyName: keyName, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stop(h) })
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

func stop(h *host.Host) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	h.Stop(ctx)
}

// peerOf: the peer ID of the host's node key.
func peerOf(t *testing.T, h *host.Host) peer.ID {
	t.Helper()
	k, err := crypto.UnmarshalSecp256k1PrivateKey(h.Keys().NodeKey().Serialize())
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// get: a GET of path through c: the status, the body, the body as JSON.
func get(t *testing.T, c *http.Client, path string) (int, []byte, map[string]any) {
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

const zero = "/txstatus/tx/0000000000000000000000000000000000000000000000000000000000000000"

// Stage 4, "one libp2p node per host": with and without a key name, the one node is made at Start under
// the host's node key, before any instance asks; however many instances run (more made after the
// start), it is the one node, and another host's request reaches each of them through it. Its peer ID is
// the same after a restart on the same home.
func TestOneNodePerHost(t *testing.T) {
	for _, name := range []string{"", "exchange"} {
		t.Run("name="+name, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			h, s := startedOn(t, home, name)
			n := s.Node()
			if n == nil || n.ID() != peerOf(t, h) {
				t.Fatalf("the node at Start: %v, want the node key's %s", n, peerOf(t, h))
			}
			img := txstatusImage(t)
			hs := []string{"a", "b", "c", "d"}
			for _, hd := range hs {
				if _, err := h.Maker().Create(context.Background(), hd, img); err != nil {
					t.Fatal(err)
				}
			}
			if s.Node() != n {
				t.Fatal("another node after instances were made")
			}
			_, x := started(t, "")
			c, err := x.Client(peer.AddrInfo{ID: n.ID(), Addrs: n.Addrs()})
			if err != nil {
				t.Fatal(err)
			}
			for _, hd := range hs {
				if st, _, m := get(t, c, "/@"+hd+zero); m["code"] == "ERR_NO_INSTANCE" {
					t.Fatalf("%s through the host's node: %d %v", hd, st, m)
				}
			}
			was := n.ID()
			s.Close()
			stop(h)
			h2, s2 := startedOn(t, home, name)
			if s2.Node().ID() != was || peerOf(t, h2) != was {
				t.Fatalf("after a restart the peer ID is %s, was %s", s2.Node().ID(), was)
			}
		})
	}
}

// "hosts sending ordinary requests to each other's instances over libp2phttp": A's node asks B's front
// over libp2p (Client): each running instance of B answers as over B's own listener; a stopped one, and a
// handle B has not, 404 ERR_NO_INSTANCE there as over HTTP. The stock host's node answers nothing of the
// overlay's: it is on no GossipSub topic and serves no `/skein/sync/1`.
func TestRequestsBetweenHosts(t *testing.T) {
	_, a := started(t, "")
	hb, b := started(t, "", "b", "b2")
	nb := b.Node()
	server := peer.AddrInfo{ID: nb.ID(), Addrs: nb.Addrs()}
	c, err := a.Client(server)
	if err != nil {
		t.Fatal(err)
	}
	overHTTP := func(path string) *httptest.ResponseRecorder {
		rw := httptest.NewRecorder()
		hb.Front().ServeHTTP(rw, httptest.NewRequest(http.MethodGet, path, nil))
		return rw
	}
	for _, hd := range []string{"b", "b2"} {
		rw := overHTTP("/@" + hd + zero)
		if st, body, m := get(t, c, "/@"+hd+zero); st != rw.Code || string(body) != rw.Body.String() || m["code"] == "ERR_NO_INSTANCE" {
			t.Fatalf("%s over libp2p: %d %s; over HTTP: %d %s", hd, st, body, rw.Code, rw.Body)
		}
	}
	if err := hb.StopInstance(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	for _, hd := range []string{"b", "nobody"} {
		rw := overHTTP("/@" + hd + zero)
		var hm map[string]any
		json.Unmarshal(rw.Body.Bytes(), &hm)
		if st, _, m := get(t, c, "/@"+hd+zero); st != 404 || m["code"] != "ERR_NO_INSTANCE" || rw.Code != 404 || hm["code"] != "ERR_NO_INSTANCE" {
			t.Fatalf("%s over libp2p: %d %v; over HTTP: %d %s", hd, st, m, rw.Code, rw.Body)
		}
	}
	if st, _, m := get(t, c, "/@b2"+zero); m["code"] == "ERR_NO_INSTANCE" {
		t.Fatalf("b2 after b's stop: %d %v", st, m)
	}

	if len(nb.Topics()) != 0 {
		t.Fatalf("the stock host's node is on %v", nb.Topics())
	}
	if _, err := a.Node().NamespacedClient(protocol.ID("/skein/sync/1"), server); err == nil {
		t.Fatal("the stock host's node serves /skein/sync/1")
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
