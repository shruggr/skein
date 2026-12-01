package compose

// GHW alone (plan-go-host-g3-g5.md D "GHW"): a Go host against a Go host on loopback, the wiring end to end over
// real go-libp2p nodes — sync-instances.test.ts's shape (a token instance with the 1Color app beside a `discovery`
// instance on each host, in one-key AND master-key mode), and what that file does not cover: an instance whose
// host setting is `off` unreachable, a reconcile asked by a RESTART (the peers host.db remembers from their beats),
// and the catch-up after a restart publishing what was owed. Loopback only: p2p.Loopback (no bootstrap, DHT, UPnP,
// mDNS). Fixtures: host-go/fixtures/sync-pair.ts (skein-amm v0.55.1's transactions, mined on regtest); the apps from
// the sibling worktrees (SKEIN_CHAIN_DIR, SKEIN_COLOR_DIR), as sync-instances.test.ts reads them.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/p2p"
	"github.com/shruggr/skein/host-go/signed"
	"github.com/shruggr/skein/host-go/wallet"
)

type pairFixture struct {
	ID      string   `json:"id"`
	Headers []string `json:"headers"`
	Txs     map[string]struct {
		Txid, Mined, Unmined string
	} `json:"txs"`
}

func agentEnv() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

func pairInputs(t *testing.T) (pairFixture, string, string) {
	t.Helper()
	chain := os.Getenv("SKEIN_CHAIN_DIR")
	if chain == "" {
		chain = filepath.Join(agentEnv(), "wt-skein-chain-next")
	}
	color := os.Getenv("SKEIN_COLOR_DIR")
	if color == "" {
		color = filepath.Join(agentEnv(), "wt-skein-mandala-next")
	}
	b, err := os.ReadFile(filepath.Join("..", "testdata", "gen", "syncpair", "fixture.json"))
	if err != nil {
		t.Skip("no fixture: run host-go/fixtures/sync-pair.ts")
	}
	if _, err := os.Stat(filepath.Join(chain, "bin", "chain.wasm")); err != nil {
		t.Skip("no chain app at " + chain)
	}
	if _, err := os.Stat(filepath.Join(color, "bin", "overlay.wasm")); err != nil {
		t.Skip("no 1Color app at " + color)
	}
	var f pairFixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f, chain, color
}

// pairHost: one composed Go host on loopback libp2p.
type pairHost struct {
	*Host
	t     *testing.T
	home  string
	keys  *keys.Signer
	mu    sync.Mutex
	lines []string
}

func (p *pairHost) say(s, l string) {
	p.mu.Lock()
	p.lines = append(p.lines, "["+s+"] "+l)
	p.mu.Unlock()
	if os.Getenv("VERBOSE") != "" {
		fmt.Printf("  %s [%s] %s\n", filepath.Base(p.home), s, l)
	}
}

func (p *pairHost) has(re string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.lines {
		if strings.Contains(l, re) {
			return true
		}
	}
	return false
}

func openPair(t *testing.T, home string, k *keys.Signer) *pairHost {
	t.Helper()
	p := &pairHost{t: t, home: home, keys: k}
	lp := p2p.Loopback("regtest")
	h, err := Open(Config{
		Home: home, Store: "sqlite:" + filepath.Join(home, "store.sqlite"), Keys: k, ImagesDir: filepath.Join(home, "images"),
		Network: "regtest", StatusGrant: true, Port: 0, Bind: []string{"127.0.0.1"}, IdleMs: 0,
		P2P: &lp, TestControl: true, Log: p.say,
	})
	if err != nil {
		t.Fatal(err)
	}
	p.Host = h
	if err := h.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	return p
}

// op: a test op on the host, as host.sock would run it.
func (p *pairHost) op(name string, line map[string]any) any {
	p.t.Helper()
	b, _ := json.Marshal(line)
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var m map[string]any
	_ = d.Decode(&m)
	v, err := p.testOps()(name, m)
	if err != nil {
		p.t.Fatalf("op %s: %v", name, err)
	}
	return v
}

func (p *pairHost) image(name, chain, color string) string {
	p.t.Helper()
	dir := filepath.Join(p.home, "img-"+name)
	routes, err := os.ReadFile(filepath.Join(defaultImageDir(p.t), "etc", "routes.json"))
	if err != nil {
		p.t.Fatal(err)
	}
	apps := map[string]any{"install": []string{chain, color}, "routes": []map[string]any{
		{"kind": "request", "path": "/submit", "role": "anyone", "checks": []string{"chain.beef", "1color.overlay.admits"}, "handler": "1color.overlay.submit"},
		{"kind": "read", "path": "/lookup", "role": "anyone", "handler": "1color.overlay.lookup"},
	}}
	ab, _ := json.Marshal(apps)
	_ = os.MkdirAll(filepath.Join(dir, "etc"), 0o755)
	for f, b := range map[string][]byte{"routes.json": routes, "config.json": []byte("{}"), "apps.json": ab} {
		if err := os.WriteFile(filepath.Join(dir, "etc", f), b, 0o644); err != nil {
			p.t.Fatal(err)
		}
	}
	return dir
}

func (p *pairHost) request(handle, path string, body map[string]any, owner *ec.PrivateKey) int {
	p.t.Helper()
	id, _ := hex.DecodeString(p.keys.Identity(handle))
	rec, err := signed.Request(wallet.New(owner, wallet.Options{}), id, signed.Payload("POST", path, body, "", nil), nil, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	b, _ := cbor.Encode(rec)
	_, ans, err := p.Host.Host.MessageLocal(handle, b)
	if err != nil {
		p.t.Fatalf("%s %s: %v", handle, path, err)
	}
	return ans.Status
}

func (p *pairHost) settled() {
	p.t.Helper()
	if _, err := p.testOps()("settled", map[string]any{}); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pairHost) submit(topic string, beef string) {
	p.t.Helper()
	b, _ := hex.DecodeString(beef)
	req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/submit", p.Port()), bytes.NewReader(b))
	req.Header.Set("content-type", "application/octet-stream")
	req.Header.Set("x-topics", topic)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 {
		p.t.Fatalf("submit: %d %s", res.StatusCode, body)
	}
}

// holds: the token instance's admitted fact for txid.
func (p *pairHost) holds(id, txid string) bool {
	ds, err := p.ReadEvents(id, index.EventsQuery{Name: "1color/topic/tx/" + txid})
	if err != nil {
		return false
	}
	for _, d := range ds {
		if strings.Contains(d.Data, `"verdict":"admitted"`) {
			return true
		}
	}
	return false
}

func until(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func TestGoToGo(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	f, chain, color := pairInputs(t)
	for _, mode := range []string{"one-key", "master-key"} {
		t.Run(mode, func(t *testing.T) { goToGo(t, f, chain, color, mode) })
	}
}

func goToGo(t *testing.T, f pairFixture, chain, color, mode string) {
	ID := f.ID
	TOPIC, LOOKUP := "tm_color_"+ID, "ls_color_"+ID
	owner := keyOf("gotogo owner " + mode)
	ownerID := hex.EncodeToString(owner.PubKey().Compressed())
	signer := func(label string) *keys.Signer {
		if mode == "one-key" {
			return keys.OneKey(keyOf(label))
		}
		return keys.Master(keyOf(label))
	}
	raws := make([]string, len(f.Headers))
	for i, h := range f.Headers {
		b, _ := hex.DecodeString(h)
		raws[i] = b64(b)
	}
	b64hex := func(s string) string { b, _ := hex.DecodeString(s); return b64(b) }
	build := func(home string, k *keys.Signer, seed func(p *pairHost)) *pairHost {
		p := openPair(t, home, k)
		p.op("create", map[string]any{"handle": ID, "dir": p.image("token", chain, color), "owner": ownerID})
		p.op("create", map[string]any{"handle": "discovery", "dir": p.image("discovery", chain, color), "owner": ownerID})
		if _, err := p.DB.SetTopics(ID, []string{TOPIC, LOOKUP}); err != nil {
			t.Fatal(err)
		}
		if _, err := p.DB.SetTopics("discovery", []string{"tm_color", "ls_color"}); err != nil {
			t.Fatal(err)
		}
		p.op("headers", map[string]any{"raws": raws, "at": 0})
		p.settled()
		for _, x := range [][3]string{{ID, TOPIC, LOOKUP}, {"discovery", "tm_color", "ls_color"}} {
			if s := p.request(x[0], "/1color/register", map[string]any{"topic": x[1], "program": "color-topic"}, owner); s != 200 {
				t.Fatalf("register %s: %d", x[0], s)
			}
			if s := p.request(x[0], "/1color/registerLookup", map[string]any{"service": x[2], "program": "color-lookup", "topics": []string{x[1]}}, owner); s != 200 {
				t.Fatalf("registerLookup %s: %d", x[0], s)
			}
		}
		p.settled()
		if seed != nil {
			seed(p)
			p.settled()
		}
		return p
	}
	deploy, transfer, later, extra := f.Txs["token_deploy"], f.Txs["pool_deploy"], f.Txs["swap_bsv_in"], f.Txs["swap_tokens_in"]

	home1, home2 := t.TempDir(), t.TempDir()
	h1 := build(home1, signer("h1 "+mode), func(p *pairHost) {
		v := p.op("submit", map[string]any{"handle": ID, "path": "/1color/sync", "beef": b64hex(deploy.Mined)})
		if fmt.Sprint(v) == "" || !strings.Contains(fmt.Sprint(v), "accept") {
			t.Fatalf("seed deploy: %v", v)
		}
		p.submit(TOPIC, transfer.Unmined)
		// an instance the host's setting keeps off libp2p, its apps' membership notwithstanding
		p.op("create", map[string]any{"handle": "offi", "dir": p.image("offi", chain, color), "owner": ownerID, "libp2p": "off"})
		if _, err := p.Hydrate("offi"); err != nil {
			t.Fatal(err)
		}
	})
	defer func() { h1.Close() }()
	h2 := build(home2, signer("h2 "+mode), nil)
	closed2 := false
	defer func() {
		if !closed2 {
			h2.Close()
		}
	}()

	// several instances per node (one-key) or a node each (master-key)
	on := h1.P2P.HandlesOn(ID)
	if mode == "one-key" {
		if len(on) != 2 || h1.P2P.PeerID(ID) != h1.P2P.PeerID("discovery") {
			t.Fatalf("one node carries both instances: %v", on)
		}
	} else if len(on) != 1 || on[0] != ID || h1.P2P.PeerID(ID) == h1.P2P.PeerID("discovery") {
		t.Fatalf("a node per instance: %v", on)
	}
	if !h1.holds(ID, deploy.Txid) || !h1.holds(ID, transfer.Txid) || h2.holds(ID, deploy.Txid) {
		t.Fatal("host 1 holds the deploy and the transfer; host 2 nothing")
	}

	// `off`: no node, not on the shared node, not reachable
	if h1.P2P.Libp2p("offi") != nil || len(h1.P2P.HandlesOn("offi")) != 0 {
		t.Fatal("offi has a node")
	}
	peer1 := h1.P2P.PeerID(ID)
	if err := h2.P2P.Connect(context.Background(), ID, peer1, h1.P2P.Addrs(ID)); err != nil {
		t.Fatal(err)
	}
	get := func(to, path string) (int, error) {
		req, _ := http.NewRequest("GET", path, nil)
		res, err := h2.Fetch(context.Background(), ID, to, req)
		if err != nil {
			return 0, err
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return res.StatusCode, nil
	}
	if s, err := get(peer1, "/@"+ID+"/events/x"); err != nil || s != 200 {
		t.Fatalf("a carried instance over the direct connection: %d %v", s, err)
	}
	if mode == "one-key" {
		if s, err := get(peer1, "/@offi/events/x"); err == nil && s == 200 {
			t.Fatal("offi answered over the shared node")
		} else {
			t.Logf("offi over the shared node: %d %v", s, err)
		}
	} else {
		if s, err := get(h1.P2P.PeerID("offi"), "/events/x"); err == nil {
			t.Fatalf("offi's peer answered: %d", s)
		} else {
			t.Logf("offi's peer: %v", err)
		}
	}

	// the reconcile, asked as a start asks it: locator, admitted ranges, each transaction, the tail
	h2.tap.take(true)
	h2.Sync.Reconnect(ID, "1color", TOPIC, peer1)
	until(t, "host 2 holds the deploy and the transfer", 60*time.Second, func() bool { return h2.holds(ID, deploy.Txid) && h2.holds(ID, transfer.Txid) })
	h2.settled()
	// the announcement: host 1 admits another; host 2 fetches it from the announcement
	time.Sleep(6 * time.Second)
	h1.submit(TOPIC, later.Mined)
	until(t, "host 2 holds the announced transaction", 60*time.Second, func() bool { return h2.holds(ID, later.Txid) })
	h2.settled()
	kinds := map[string]bool{}
	frames := h2.tap.take(true)
	for _, x := range frames {
		var m map[string]any
		b := door.Stringify(x)
		_ = json.Unmarshal(b, &m)
		if m["method"] != "POST" || m["path"] != "/1color/syncFrame" || m["topics"] != TOPIC || m["status"] != float64(200) {
			t.Fatalf("a sync request: %s", b)
		}
		body, _ := hex.DecodeString(m["hex"].(string))
		v, _ := cbor.Decode(body)
		k, _ := v.(map[string]any)["kind"].(string)
		kinds[k] = true
	}
	for _, k := range []string{"locator", "admitted", "tx", "tail"} {
		if !kinds[k] {
			t.Fatalf("asked no %s (%d frames)", k, len(frames))
		}
	}
	t.Logf("%s: %d sync requests, kinds %v", mode, len(frames), kinds)

	// a beat kept from host 1 → host 2 remembers it (the peer a restart asks). The 1Color overlay beacons every
	// 120 s (its first beat went out before the hosts were connected): master-key waits for the next real beat;
	// one-key writes the row a kept beat writes (host.db SeenPeer with the peer's addresses) and goes on.
	if mode == "one-key" {
		if err := h2.DB.SeenPeer(ID, TOPIC, peer1, h1.P2P.Addrs(ID), time.Now().UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	until(t, "host 2 remembers host 1 from its beats", 150*time.Second, func() bool {
		ps, _ := h2.DB.TopicPeers(ID, TOPIC)
		for _, p := range ps {
			if p.Peer == peer1 {
				return true
			}
		}
		return false
	})

	// a reconcile after a RESTART: host 2 stopped, host 1 admits another, host 2 started over its home → it asks the
	// peers it remembers at the load and pulls it, with no call
	if err := h2.Close(); err != nil {
		t.Fatal(err)
	}
	closed2 = true
	h1.submit(TOPIC, extra.Mined)
	h1.settled()
	h2 = openPair(t, home2, signer("h2 "+mode))
	closed2 = false
	until(t, "host 2, restarted, holds what host 1 admitted while it was down", 60*time.Second, func() bool { return h2.holds(ID, extra.Txid) })

	// the catch-up: host 1 stopped with its number moved back (an admission owed), started again → published at the load
	evs, err := h1.ReadEvents(ID, index.EventsQuery{Name: "1color/topic/tx/", Prefix: true})
	if err != nil || len(evs) < 2 {
		t.Fatalf("host 1's facts: %v %d", err, len(evs))
	}
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}
	h1 = reopenOwing(t, home1, signer("h1 "+mode), ID, evs[0].ID)
	until(t, "host 1's catch-up publishes what was owed", 30*time.Second, func() bool {
		return h1.has("["+ID+"] gossip: the catch-up announced") && h1.has("admit published on "+TOPIC)
	})
}

// reopenOwing: the host's number for handle set to place (what a crash before the publishes leaves), then the host
// opened again over home.
func reopenOwing(t *testing.T, home string, k *keys.Signer, handle, place string) *pairHost {
	t.Helper()
	p := &pairHost{t: t, home: home, keys: k}
	lp := p2p.Loopback("regtest")
	h, err := Open(Config{
		Home: home, Store: "sqlite:" + filepath.Join(home, "store.sqlite"), Keys: k, ImagesDir: filepath.Join(home, "images"),
		Network: "regtest", StatusGrant: true, Port: 0, Bind: []string{"127.0.0.1"},
		P2P: &lp, TestControl: true, Log: p.say,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.DB.SetAnnounced(handle, place); err != nil {
		t.Fatal(err)
	}
	p.Host = h
	if err := h.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	return p
}
