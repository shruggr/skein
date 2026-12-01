package host

// Unit tests of what the Node cases (cases_test.go) cannot show: the Go-only configuration (StatusGrant
// off), the hooks GH6/GH7 meet (a broadcaster and followers handed emits; the held answer; the webhook),
// the host stopping under a waiting request, the idle reap, the order Serial keeps, the origins, and the
// interfaces the other wave-2 packages declare as I.12/I.13 write them.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/imagesdefault"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/signed"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/wallet"
)

// ------------------------------------------------------------------ the interfaces the other packages declare

// frontHost is I.12's front.Host, as written (GH6 declares it; *Host must satisfy it).
type frontHost interface {
	Row(string) (hostdb.Row, bool)
	Rows(string) []hostdb.Row
	Origin() string
	OriginOf(string) string
	Domain() string
	OwnLabelInstance(string) bool
	RootInstance() string
	TopicName(string) (string, bool)
	Stopping() <-chan struct{}
	Hydrate(string) (*Loaded, error)
	Carry(context.Context, string, machine.Arrival) (door.Outcome, error)
	HeldAnswer(context.Context, string, []byte) []byte
	SyncRows(string) map[string]bool
	Roots(string) []string
	Callback(headers map[string]string, body []byte) (door.HTTPAnswer, bool)
}

// headersIntake is I.13's headers.Intake (GH7 declares it; *Host satisfies it).
type headersIntake interface {
	TakeHeaders(raws [][]byte, at int64) error
	FindHeader(hash string) (int64, bool, error)
	HostTip() (*machine.ChainTip, error)
}

// broadcastBroadcaster is I.13's broadcast.Broadcaster (it must satisfy host.Broadcaster).
type broadcastBroadcaster interface {
	Enqueue(handle string, tx, beef []byte) (txid string, queued bool)
	Taken(ctx context.Context, txid string) (taken bool, reason string, ok bool)
	Callback(headers map[string]string, body []byte) door.HTTPAnswer
	Start() error
	Stop() error
	Idle(ctx context.Context) error
	Busy() bool
}

var (
	_ frontHost     = (*Host)(nil)
	_ headersIntake = (*Host)(nil)
	_ Followers     = (*fakeFollowers)(nil)
	_ Broadcaster   = (broadcastBroadcaster)(nil)
	// I.13 broadcast.Hooks' Holders is HoldersOf as it is; Admit and Status take OfferProof and
	// StatusRequest with their entry dropped (the composition's one-line adapters).
	_ func(string) []string = (*Host)(nil).HoldersOf
)

// ------------------------------------------------------------------ a test host

type testHost struct {
	*Host
	o     Options
	mu    sync.Mutex
	lines []string
	dir   string
}

func (th *testHost) said(sub string) bool {
	th.mu.Lock()
	defer th.mu.Unlock()
	for _, l := range th.lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func fixedKey(label string) *ec.PrivateKey {
	s := sha256.Sum256([]byte("gh5 unit " + label))
	k, _ := ec.PrivateKeyFromBytes(s[:])
	return k
}

func pubHex(k *ec.PrivateKey) string { return hex.EncodeToString(k.PubKey().Compressed()) }

func newTestHost(t *testing.T, edit func(*Options)) *testHost {
	t.Helper()
	dir := t.TempDir()
	eng, err := store.Open("mem:")
	if err != nil {
		t.Fatal(err)
	}
	db, err := hostdb.Open(filepath.Join(dir, "host.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	th := &testHost{dir: dir}
	th.o = Options{
		DB: db, Store: eng, Spec: "mem:", Kernel: testEngine(t), Keys: keys.Master(fixedKey("master")),
		Images: images.Named(imagesdefault.Source(), filepath.Join(dir, "images")), StatusGrant: true,
		Rand: newSeedStream("unit"), Port: 8100,
		Log: func(s, l string) { th.mu.Lock(); th.lines = append(th.lines, "["+s+"] "+l); th.mu.Unlock() },
	}
	if edit != nil {
		edit(&th.o)
	}
	if th.Host, err = New(th.o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = th.Close() })
	return th
}

// appImage writes <dir>/images/app: the default image's rows, root's /ping, and the test app (next-app).
func (th *testHost) appImage(t *testing.T) {
	t.Helper()
	next, err := filepath.Abs("../../programs/test/next-app")
	if err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(th.dir, "images", "app", "etc")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	rows, err := os.ReadFile("../../images/default/etc/routes.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "routes.json"), rows, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, "config.json"), []byte("{}"), 0o644)
	apps := fmt.Sprintf(`{"install":[%q],"routes":[{"kind":"request","path":"/ping","role":"user","handler":"next.main.handle"}]}`, next)
	if err := os.WriteFile(filepath.Join(d, "apps.json"), []byte(apps), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (th *testHost) signedRecord(t *testing.T, key *ec.PrivateKey, handle, path string, body any, nonce byte) map[string]any {
	t.Helper()
	id, err := hex.DecodeString(th.o.Keys.Identity(handle))
	if err != nil {
		t.Fatal(err)
	}
	r, err := signed.Request(wallet.New(key, wallet.Options{}), id, signed.Payload("POST", path, body, "", nil), []byte{nonce, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// ------------------------------------------------------------------ the tests

// StatusGrant (misfit 2, [D] "a host MAY"): on, the genesis grants chain.status to the status key; off, it
// does not — and the status service's request is then refused by the role (here: no rejected row at all).
func TestStatusGrant(t *testing.T) {
	owner := pubHex(fixedKey("owner"))
	for _, grant := range []bool{true, false} {
		th := newTestHost(t, func(o *Options) { o.StatusGrant = grant })
		if _, _, _, err := th.CreateInstance("a", owner, CreateOptions{Owned: true}); err != nil {
			t.Fatal(err)
		}
		l, err := th.Hydrate("a")
		if err != nil {
			t.Fatal(err)
		}
		g, _ := l.Genesis["grants"].(map[string]any)
		_, has := g[statusRole]
		if has != grant {
			t.Errorf("StatusGrant %v: chain.status in the genesis: %v (%v)", grant, has, g)
		}
		if _, ok := g["root"]; !ok {
			t.Errorf("StatusGrant %v: root not granted to the owner", grant)
		}
		if grant {
			ks := g[statusRole].([]any)
			if hex.EncodeToString(ks[0].([]byte)) != th.StatusKey() {
				t.Errorf("chain.status: %x, the status key %s", ks[0], th.StatusKey())
			}
		}
	}
}

type fakeBroadcaster struct {
	mu       sync.Mutex
	enqueued [][3]string
	taken    bool
	reason   string
	busy     bool
}

func (f *fakeBroadcaster) Enqueue(handle string, tx, beef []byte) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enqueued = append(f.enqueued, [3]string{handle, hex.EncodeToString(tx), hex.EncodeToString(beef)})
	return "", true
}
func (f *fakeBroadcaster) Taken(ctx context.Context, txid string) (bool, string, bool) {
	return f.taken, f.reason, true
}
func (f *fakeBroadcaster) Callback(headers map[string]string, body []byte) door.HTTPAnswer {
	return door.HTTPAnswer{Status: 200, Body: []byte("cb:" + headers["authorization"])}
}
func (f *fakeBroadcaster) Idle(ctx context.Context) error { return nil }
func (f *fakeBroadcaster) Busy() bool                     { return f.busy }

type fakeFollowers struct {
	mu      sync.Mutex
	emitted []string
	dropped []string
	stopped bool
}

func (f *fakeFollowers) Emitted(handle string, rec map[string]any, p Place) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.emitted = append(f.emitted, fmt.Sprintf("%s %v %s", handle, rec["event"], idOf(p)))
}
func (f *fakeFollowers) Drop(handle string) { f.mu.Lock(); f.dropped = append(f.dropped, handle); f.mu.Unlock() }
func (f *fakeFollowers) Stop()              { f.mu.Lock(); f.stopped = true; f.mu.Unlock() }

// The emits (providers.ts Emits.deliver): a fact to the followers and the holder map; a broadcast to the
// broadcaster (none: Node's line); a membership event: no libp2p here (Node's line).
func TestDeliver(t *testing.T) {
	b, f := &fakeBroadcaster{}, &fakeFollowers{}
	th := newTestHost(t, func(o *Options) { o.Broadcast = b; o.Followers = f })
	if _, err := th.o.DB.Add("a", hostdb.Fields{Store: &th.o.Spec, Status: ptr("enabled")}); err != nil {
		t.Fatal(err)
	}
	thread := []byte(cbor.OfDagCbor([]byte{0xa0}))
	txid := strings.Repeat("ab", 32)
	th.deliver("a", map[string]any{"message": map[string]any{"kind": "event", "event": "chain/tx/" + txid, "status": "pending"},
		"address": "chain/tx/" + txid, "transport": "event", "place": map[string]any{"s": int64(3), "i": int64(1), "thread": cbor.CID(thread)}})
	th.deliver("a", map[string]any{"message": map[string]any{"kind": "broadcast", "beef": []byte{2}}, "body": []byte{1}, "address": "broadcast", "transport": "event"})
	th.deliver("a", map[string]any{"message": map[string]any{"kind": "event", "event": "subscribe"}, "address": "subscribe", "transport": "event"})
	if got := th.HoldersOf(strings.ToUpper(txid)); len(got) != 1 || got[0] != "a" {
		t.Errorf("holders: %v", got)
	}
	if len(f.emitted) != 1 || f.emitted[0] != fmt.Sprintf("a chain/tx/%s 3.1.%s", txid, cbor.CID(thread)) {
		t.Errorf("followers: %v", f.emitted)
	}
	if len(b.enqueued) != 1 || b.enqueued[0] != [3]string{"a", "01", "02"} {
		t.Errorf("broadcaster: %v", b.enqueued)
	}
	if !th.said("[a] subscribe: this host has no libp2p node: ignored") {
		t.Errorf("no libp2p line: %v", th.lines)
	}
	th.deliver("a", map[string]any{"message": map[string]any{"kind": "event", "event": "chain/tx/" + txid, "status": "mined"}, "address": "x",
		"place": map[string]any{"s": int64(4), "i": int64(0), "thread": cbor.CID(thread)}})
	if got := th.HoldersOf(txid); len(got) != 0 {
		t.Errorf("mined: still held by %v", got)
	}
	if a, ok := th.Callback(map[string]string{"authorization": "Bearer x"}, nil); !ok || string(a.Body) != "cb:Bearer x" {
		t.Errorf("callback: %v %q", ok, a.Body)
	}
	th2 := newTestHost(t, nil)
	th2.deliver("a", map[string]any{"message": map[string]any{"kind": "broadcast"}, "body": []byte{1}, "address": "broadcast"})
	if !th2.said("[a] broadcast: this host has no Arcade (SKEIN_ARC_URL): dropped") {
		t.Errorf("no broadcaster line: %v", th2.lines)
	}
	if _, ok := th2.Callback(nil, nil); ok {
		t.Error("callback with no broadcaster")
	}
	_ = th.Close()
	if !f.stopped {
		t.Error("the followers not stopped at Close")
	}
}

func ptr(s string) *string { return &s }

// rawTxHex: a transaction of one input and one output.
const rawTxHex = "0100000001" + "11111111111111111111111111111111111111111111111111111111111111110000000001" + "51" + "ffffffff" + "01" + "1027000000000000" + "01" + "51" + "00000000"

// HeldAnswer (rule 10): an answer carrying a transaction waits on the broadcaster's verdict.
func TestHeldAnswer(t *testing.T) {
	tx, _ := hex.DecodeString(rawTxHex)
	body, _ := cbor.Encode(map[string]any{"ok": true, "tx": tx})
	plain, _ := cbor.Encode(map[string]any{"ok": true})
	if _, ok := signedTxOf(plain); ok {
		t.Error("no tx: held")
	}
	if _, ok := signedTxOf(append(append([]byte{}, body...), 0)); ok {
		t.Error("not dag-cbor: held")
	}
	trailing, _ := cbor.Encode(map[string]any{"tx": append(append([]byte{}, tx...), 0)})
	if _, ok := signedTxOf(trailing); ok {
		t.Error("trailing bytes: held")
	}
	b := &fakeBroadcaster{taken: false, reason: "bad"}
	th := newTestHost(t, func(o *Options) { o.Broadcast = b })
	got := th.HeldAnswer(context.Background(), "a", body)
	want, _ := cbor.Encode(map[string]any{"ok": false, "reason": "rejected", "detail": "bad"})
	if string(got) != string(want) {
		t.Errorf("refused: %x", got)
	}
	b.taken = true
	if got := th.HeldAnswer(context.Background(), "a", body); string(got) != string(body) {
		t.Error("taken: not the body")
	}
	if got := th.HeldAnswer(context.Background(), "a", plain); string(got) != string(plain) {
		t.Error("no tx: not the body")
	}
	none := newTestHost(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got := none.HeldAnswer(ctx, "a", body); string(got) != string(body) {
		t.Error("no broadcaster, the requester gone: not the body")
	}
	if !none.said("an answer held on this host's broadcast, and this host has no Arcade: never released") {
		t.Errorf("no line: %v", none.lines)
	}
}

// The host stopping under a waiting request: the wait ends (gone → the front's 503), Close returns, a later
// hydrate is refused.
func TestCloseWhileWaiting(t *testing.T) {
	ownerKey := fixedKey("owner")
	th := newTestHost(t, nil)
	th.appImage(t)
	if _, _, _, err := th.CreateInstance("a", pubHex(ownerKey), CreateOptions{Image: "app", Owned: true}); err != nil {
		t.Fatal(err)
	}
	rec := th.signedRecord(t, ownerKey, "a", "/next/awaitname", map[string]any{}, 1)
	type res struct {
		o   door.Outcome
		err error
	}
	ch := make(chan res, 1)
	go func() { o, err := th.Carry(context.Background(), "a", machine.Arrival{Request: rec}); ch <- res{o, err} }()
	time.Sleep(300 * time.Millisecond)
	select {
	case r := <-ch:
		t.Fatalf("answered before the fact: %+v %v", r.o, r.err)
	default:
	}
	done := make(chan error, 1)
	go func() { done <- th.Close() }()
	r := <-ch
	if r.err != nil || r.o.Kind != "gone" {
		t.Fatalf("the waiting request: %+v %v", r.o, r.err)
	}
	if a := door.HTTPOf(r.o); a.Status != 503 || a.Headers["retry-after"] != "5" {
		t.Errorf("its answer: %d %v", a.Status, a.Headers)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not return")
	}
	if _, err := th.Hydrate("a"); err == nil || err.Error() != "the router is stopping" {
		t.Errorf("hydrate after close: %v", err)
	}
}

// The idle reap (router.ts:1635-1642): a machine idle for IdleMs is stopped; the next arrival loads it again.
func TestIdleReap(t *testing.T) {
	ownerKey := fixedKey("owner")
	th := newTestHost(t, func(o *Options) { o.IdleMs = 200 })
	th.appImage(t)
	if _, _, _, err := th.CreateInstance("a", pubHex(ownerKey), CreateOptions{Image: "app", Owned: true}); err != nil {
		t.Fatal(err)
	}
	l, _ := th.Hydrate("a")
	deadline := time.Now().Add(10 * time.Second)
	for !gone(l.Machine) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if !gone(l.Machine) || !th.said("[router] a: idle, stopped") {
		t.Fatalf("not reaped: %v", th.lines)
	}
	if th.said("kernel exited") {
		t.Error("a stop the host asked for reported as an exit")
	}
	rec, _ := cbor.Encode(th.signedRecord(t, ownerKey, "a", "/ping", map[string]any{}, 2))
	if _, a, err := th.MessageLocal("a", rec); err != nil || a.Status != 200 {
		t.Fatalf("after the reap: %d %v", a.Status, err)
	}
}

// Serial keeps the order the host made its arrivals in, whatever the goroutines.
func TestSerialOrder(t *testing.T) {
	th := newTestHost(t, nil)
	var mu sync.Mutex
	var got []int
	gate := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = th.Serial("a", func() error { <-gate; mu.Lock(); got = append(got, 0); mu.Unlock(); return nil })
	}()
	time.Sleep(20 * time.Millisecond)
	for i := 1; i <= 20; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = th.Serial("a", func() error { mu.Lock(); got = append(got, i); mu.Unlock(); return errors.New("x") })
		}()
		time.Sleep(2 * time.Millisecond)
	}
	close(gate)
	wg.Wait()
	for i, v := range got {
		if v != i {
			t.Fatalf("order: %v", got)
		}
	}
	if err := th.Settled(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The origins (router.ts:441-478, hostDomain).
func TestOrigins(t *testing.T) {
	cases := []struct {
		origin, inst, root string
		port               int
		origin_, label, domain, of, ofToken string
	}{
		{"", "", "", 8100, "http://127.0.0.1:8100", "", "localhost", "http://a.localhost:8100", "http://127.0.0.1:8100/@"},
		{"https://swap.example.test", "https://{handle}.example.test", "swap", 0, "https://swap.example.test", "swap", "swap.example.test", "https://a.example.test", "https://swap.example.test/@"},
		{"http://[::1]:{port}/", "", "", 9, "http://[::1]:9/", "", "localhost", "http://a.localhost:9", "http://[::1]:9/@"},
		{"http://Host.Example:{port}", "", "", 1, "http://Host.Example:1", "host", "host.example", "http://a.localhost:1", "http://Host.Example:1/@"},
		{"http://10.0.0.1:{port}", "", "", 1, "http://10.0.0.1:1", "", "10.0.0.1", "http://a.localhost:1", "http://10.0.0.1:1/@"},
	}
	token := strings.Repeat("ab", 32) + "_0"
	for _, c := range cases {
		h := &Host{o: Options{Origin: c.origin, InstanceOrigin: c.inst, RootInstance: c.root, Port: c.port}}
		if got := h.Origin(); got != c.origin_ {
			t.Errorf("%q: origin %q", c.origin, got)
		}
		if got := h.OwnLabel(); got != c.label {
			t.Errorf("%q: own label %q", c.origin, got)
		}
		if got := h.Domain(); got != c.domain {
			t.Errorf("%q: domain %q", c.origin, got)
		}
		if got := h.OriginOf("a"); got != c.of {
			t.Errorf("%q: origin of a %q", c.origin, got)
		}
		if got := h.OriginOf(token); got != c.ofToken+token {
			t.Errorf("%q: origin of a token %q", c.origin, got)
		}
	}
	h := &Host{o: Options{Origin: "https://swap.example.test"}}
	if !h.Reserved("swap") || !h.Reserved("id") || !h.Reserved("host") || h.Reserved("a") {
		t.Error("reserved")
	}
	h.o.RootInstance = "swap"
	if h.Reserved("swap") || !h.OwnLabelInstance("swap") {
		t.Error("the root instance takes the own label")
	}
	if _, ok := h.TopicName("tm_x"); ok {
		t.Error("no resolver: a topic named")
	}
	h.o.TopicResolver = func(name string, enabled func(string) bool) (string, bool) { return "x" + name, true }
	if n, ok := h.TopicName("tm"); !ok || n != "xtm" {
		t.Error("the resolver not asked")
	}
}

// Events and Roots read the store without the kernel; an instance with no store reads nothing.
func TestReadsWithoutStore(t *testing.T) {
	th := newTestHost(t, nil)
	if _, err := th.o.DB.Add("a", hostdb.Fields{Store: &th.o.Spec}); err != nil {
		t.Fatal(err)
	}
	rows, err := th.Events("a", index.EventsQuery{Name: "", Prefix: true})
	if err != nil || len(rows) != 0 {
		t.Errorf("events: %v %v", rows, err)
	}
	if r := th.Roots("a"); len(r) != 0 {
		t.Errorf("roots: %v", r)
	}
	if r := th.Roots("nobody"); r == nil || len(r) != 0 {
		t.Errorf("roots of nobody: %v", r)
	}
	if _, err := th.Hydrate("a"); err == nil || !strings.HasPrefix(err.Error(), "its store is empty: ") {
		t.Errorf("hydrate of an empty store: %v", err)
	}
	if _, err := th.o.DB.SetStatus("a", "disabled"); err != nil {
		t.Fatal(err)
	}
	if _, err := th.Hydrate("a"); err == nil || err.Error() != "no enabled instance a" {
		t.Errorf("hydrate of a disabled row: %v", err)
	}
	other := "sqlite:/elsewhere.sqlite"
	if _, err := th.o.DB.Add("b", hostdb.Fields{Store: &other, Status: ptr("enabled")}); err != nil {
		t.Fatal(err)
	}
	if _, err := th.Hydrate("b"); err == nil || !strings.Contains(err.Error(), "is no set of this host's store") {
		t.Errorf("another store: %v", err)
	}
}
