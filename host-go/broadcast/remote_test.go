package broadcast

// arc.test.ts:56-155 and :166-494 re-stated against fakes.ts (the Node host's FakeArcade, unchanged, in its
// own process on loopback), with an in-memory Hooks recorder and a real host.db. The two router cases
// (:253-274 no broadcast route / no Arcade; :496-517 Router.heldAnswer) are the host's and the front's
// (GH5, GH6); their broadcaster half (the webhook's 401, Taken) is here.

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/internal/fakes"
	"github.com/shruggr/skein/host-go/sse"
)

const token = "host-token"

type spend struct {
	Txid, Raw, Beef, EF, Bump103 string
}

func (s spend) raw() []byte  { b, _ := hex.DecodeString(s.Raw); return b }
func (s spend) beef() []byte { b, _ := hex.DecodeString(s.Beef); return b }

func spends(t *testing.T) map[string]spend {
	var m map[string]spend
	load(t, "spends.json", &m)
	return m
}

func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func openDB(t *testing.T) *hostdb.DB {
	db, err := hostdb.Open(filepath.Join(t.TempDir(), "host.db"), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type rec struct {
	mu       sync.Mutex
	admitted [][4]string // handle, "proof" | "status", txid, txStatus
	asked    []string
	lines    []string
	holding  map[string]map[string]bool
}

func (r *rec) admittedNow() [][4]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][4]string(nil), r.admitted...)
}

func (r *rec) has(line string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.lines {
		if l == line {
			return true
		}
	}
	return false
}

func (r *rec) any(f func(string) bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, l := range r.lines {
		if f(l) {
			return true
		}
	}
	return false
}

// broadcaster: arc.test.ts:157-184 — over the fake Arcade, `holding` the host's holder map.
func broadcaster(t *testing.T, c Config, db Store, holding map[string]map[string]bool) (*remote, *rec) {
	r := &rec{holding: holding}
	if c.Token == "" {
		c.Token = token
	}
	c.Backoff = sse.Backoff{Min: 20 * time.Millisecond, Max: 100 * time.Millisecond}
	c.Retry = sse.Backoff{Min: 20 * time.Millisecond, Max: 100 * time.Millisecond}
	b, err := Open(c, db, Hooks{
		Log: func(s, l string) { r.mu.Lock(); r.lines = append(r.lines, "["+s+"] "+l); r.mu.Unlock() },
		Admit: func(h string, ev map[string]any) error {
			txid, _ := ev["txid"].(string)
			_, isPath := ev["path"].([]byte)
			if ev["kind"] != "proof" || !isPath || !bytes.Equal(ev["subject"].(cbor.CID), TxCID(txid)) {
				t.Errorf("not a proof event: %v", ev)
			}
			r.mu.Lock()
			r.admitted = append(r.admitted, [4]string{h, "proof", txid, "MINED"})
			r.mu.Unlock()
			return nil
		},
		Status: func(h string, body map[string]any) error {
			if body["kind"] != "status" || body["merklePath"] != nil {
				t.Errorf("not a status body: %v", body)
			}
			r.mu.Lock()
			r.admitted = append(r.admitted, [4]string{h, "status", body["txid"].(string), body["txStatus"].(string)})
			r.mu.Unlock()
			return nil
		},
		Holders: func(txid string) []string {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.asked = append(r.asked, txid)
			hs := []string{}
			for h, s := range r.holding {
				if s[txid] {
					hs = append(hs, h)
				}
			}
			sort.Strings(hs)
			return hs
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rb := b.(*remote)
	t.Cleanup(func() { _ = rb.Stop() })
	return rb, r
}

func queued(t *testing.T, db *hostdb.DB) []hostdb.Broadcast {
	q, err := db.Broadcasts()
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func has(db *hostdb.DB, txid, st string) bool { ok, _ := db.HasStatus(txid, st); return ok }

// arc.test.ts:56-73, :117-155: the host config; a BEEF to Extended Format.
func TestFromVars(t *testing.T) {
	h := t.TempDir()
	if c, err := FromVars(map[string]string{"SKEIN_ARC_URL": "off"}, h, nil, nil); c != nil || err != nil {
		t.Errorf("off: %v %v", c, err)
	}
	if c, err := FromVars(map[string]string{"SKEIN_NETWORK": "regtest"}, h, nil, nil); c != nil || err != nil {
		t.Errorf("regtest: %v %v", c, err)
	}
	if _, err := os.Stat(filepath.Join(h, "host.env")); err == nil {
		t.Error("nothing written without an Arcade")
	}
	if _, err := FromVars(map[string]string{"SKEIN_ARC_URL": "http://a"}, h, nil, nil); err == nil || !strings.Contains(err.Error(), "SKEIN_ARC_TOKEN") {
		t.Errorf("a named Arcade needs its named token: %v", err)
	}
	_ = os.WriteFile(filepath.Join(h, "host.env"), []byte("SKEIN_ARC_URL=https://arcade.test/\nexport SKEIN_ARC_TOKEN='tok'\nSKEIN_ARC_EVENTS_URL=https://arcade.test:8082/events\nOTHER=1\n"), 0o644)
	if c, _ := FromVars(nil, h, nil, nil); !reflect.DeepEqual(c, &Config{URL: "https://arcade.test", Token: "tok", Events: "https://arcade.test:8082/events"}) {
		t.Errorf("host.env: %+v", c)
	}
	if c, _ := FromVars(map[string]string{"SKEIN_ARC_TOKEN": "env", "SKEIN_ARC_CALLBACK_URL": "https://me/arc/callback"}, h, nil, nil); !reflect.DeepEqual(c, &Config{URL: "https://arcade.test", Token: "env", Events: "https://arcade.test:8082/events", CallbackURL: "https://me/arc/callback"}) {
		t.Errorf("env: %+v", c)
	}
	// A CRLF line is not read (the regex's `.` stops at \r, as Node's).
	_ = os.WriteFile(filepath.Join(h, "host.env"), []byte("SKEIN_ARC_URL=https://x\r\n"), 0o644)
	if c, _ := FromVars(map[string]string{"SKEIN_NETWORK": "regtest"}, h, nil, nil); c != nil {
		t.Errorf("CRLF: %+v", c)
	}

	// Unset: the network's Arcade; its token made once into host.env (made if absent) and read after.
	h = t.TempDir()
	var made []string
	a, err := FromVars(map[string]string{"SKEIN_NETWORK": "test"}, h, nil, func(f string) { made = append(made, f) })
	if err != nil || a.URL != "https://testnet.arcade.1sat.app" || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a.Token) || a.Events != "" || a.CallbackURL != "" {
		t.Fatalf("%+v %v", a, err)
	}
	if !reflect.DeepEqual(made, []string{filepath.Join(h, "host.env")}) {
		t.Errorf("made %v", made)
	}
	env, _ := os.ReadFile(filepath.Join(h, "host.env"))
	if m := regexp.MustCompile(`(?m)^SKEIN_ARC_TOKEN=(.*)$`).FindStringSubmatch(string(env)); m == nil || m[1] != a.Token {
		t.Errorf("host.env %q", env)
	}
	if st, _ := os.Stat(filepath.Join(h, "host.env")); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", st.Mode())
	}
	b, _ := FromVars(map[string]string{"SKEIN_NETWORK": "test"}, h, nil, func(f string) { made = append(made, f) })
	if b.Token != a.Token || len(made) != 1 {
		t.Error("read back, not made again")
	}
	if c, _ := FromVars(nil, h, nil, nil); c.URL != "https://arcade.1sat.app" {
		t.Errorf("mainnet: %s", c.URL)
	}
	g := t.TempDir()
	_ = os.WriteFile(filepath.Join(g, "host.env"), []byte("SKEIN_NETWORK=test\nSKEIN_KEY_FILE=/k"), 0o644)
	c, _ := FromVars(nil, g, nil, nil)
	if c.URL != "https://testnet.arcade.1sat.app" {
		t.Errorf("host.env's network: %s", c.URL)
	}
	env, _ = os.ReadFile(filepath.Join(g, "host.env"))
	if !regexp.MustCompile(`^SKEIN_NETWORK=test\nSKEIN_KEY_FILE=/k\n# .*\nSKEIN_ARC_TOKEN=` + c.Token + `\n$`).Match(env) {
		t.Errorf("appended: %q", env)
	}
	if c, _ := FromVars(map[string]string{"SKEIN_ARC_TOKEN": "env"}, g, nil, nil); c.Token != "env" {
		t.Error("the environment's token wins")
	}
	if _, err := FromVars(map[string]string{"SKEIN_NETWORK": "test"}, "", nil, nil); err == nil || !strings.Contains(err.Error(), "no SKEIN_HOME") {
		t.Errorf("no home: %v", err)
	}
	// The token from the given random stream.
	k := t.TempDir()
	d, _ := FromVars(map[string]string{"SKEIN_NETWORK": "main"}, k, bytes.NewReader(bytes.Repeat([]byte{0xab}, 32)), nil)
	if d.Token != strings.Repeat("ab", 32) {
		t.Errorf("token %s", d.Token)
	}
	if _, err := Open(Config{Mode: "embedded", URL: "x"}, nil, Hooks{}); err == nil || !strings.Contains(err.Error(), "not built") {
		t.Errorf("embedded: %v", err)
	}
}

// arc.test.ts:166-251: the queue.
func TestQueue(t *testing.T) {
	f := fakes.Start(t)
	sp := spends(t)
	db := openDB(t)
	arc := Config{URL: f.ArcadeURL, Events: f.EventsURL}
	two, X := sp["2"], sp["2"].Txid
	one, r1 := broadcaster(t, arc, db, nil)

	if id, ok := one.Enqueue("a", two.raw(), two.beef()); id != X || !ok {
		t.Fatalf("enqueue %s %v", id, ok)
	}
	until(t, "posted and answered", func() bool { return has(db, X, "RECEIVED ") })
	st := f.Posts(t)
	if st.Posts[len(st.Posts)-1] != two.EF {
		t.Error("Arcade received the transaction in Extended Format")
	}
	ph := st.PostHeaders[len(st.PostHeaders)-1]
	if ph["x-callbacktoken"] != token || ph["x-fullstatusupdates"] != "true" || ph["x-callbackurl"] != nil || ph["content-type"] != "application/octet-stream" {
		t.Errorf("post headers %v", ph)
	}
	if len(r1.admittedNow()) != 0 || len(queued(t, db)) != 0 {
		t.Error("RECEIVED: the host's; off the queue")
	}

	// The same again: a duplicate, its current status.
	f.Emit(t, X, map[string]any{"txStatus": "SEEN_ON_NETWORK"})
	one.Enqueue("a", two.raw(), two.beef())
	until(t, "the duplicate's status", func() bool { return has(db, X, "SEEN_ON_NETWORK ") })
	if len(r1.admittedNow()) != 0 {
		t.Error("a duplicate's current status: the host's")
	}
	// No BEEF: nothing posted, nothing queued; a host error on the instance's log.
	three := sp["3"]
	before := len(f.Posts(t).Posts)
	if id, ok := one.Enqueue("a", three.raw(), nil); id != "" || ok {
		t.Error("no BEEF: queued")
	}
	if len(f.Posts(t).Posts) != before || len(queued(t, db)) != 0 {
		t.Error("no raw post")
	}
	if !r1.has("[a] ERROR broadcast " + three.Txid + ": not posted: the event carries no BEEF (a host defect: the chain app sends one)") {
		t.Errorf("lines %q", r1.lines)
	}
	// An invalid transaction (ARC 465 in Arcade's 400): a REJECTED status, off the queue.
	f.Mode(t, "reject")
	one.Enqueue("a", three.raw(), three.beef())
	until(t, "the refusal", func() bool { return len(r1.admittedNow()) > 0 })
	if got := r1.admittedNow(); !reflect.DeepEqual(got, [][4]string{{"a", "status", three.Txid, "REJECTED"}}) {
		t.Errorf("admitted %v", got)
	}
	if st := f.Posts(t); st.Posts[len(st.Posts)-1] != three.EF || len(queued(t, db)) != 0 {
		t.Error("posted EF, off the queue")
	}
	f.Mode(t, "ok")

	// Backpressure: kept, tried again (backoff), taken.
	four := sp["4"]
	f.Mode(t, "busy")
	posts := len(f.Posts(t).Posts)
	one.Enqueue("a", four.raw(), four.beef())
	until(t, "tried again", func() bool { return len(f.Posts(t).Posts) >= posts+2 })
	if q := queued(t, db); len(q) == 0 || q[0].Txid != four.Txid || q[0].Attempts < 1 || !strings.HasPrefix(q[0].Error, "503 ") {
		t.Errorf("still queued: %+v", q)
	}
	f.Mode(t, "ok")
	until(t, "taken", func() bool { return has(db, four.Txid, "RECEIVED ") })
	if len(queued(t, db)) != 0 {
		t.Error("off the queue")
	}
	_ = one.Stop()

	// Arcade unreachable: kept in host.db; a new process takes the queue up and posts it.
	five := sp["5"]
	down, _ := broadcaster(t, Config{URL: "http://127.0.0.1:9", Events: f.EventsURL}, db, nil)
	down.Enqueue("a", five.raw(), five.beef())
	until(t, "not answered", func() bool { q := queued(t, db); return len(q) > 0 && q[0].Attempts >= 1 })
	if q := queued(t, db); q[0].Error != "no answer Arcade unreachable" {
		t.Errorf("last error %q", q[0].Error)
	}
	_ = down.Stop()
	if q := queued(t, db); q[0].Txid != five.Txid {
		t.Error("kept")
	}
	back, _ := broadcaster(t, arc, db, nil)
	if err := back.Start(); err != nil {
		t.Fatal(err)
	}
	until(t, "the queue taken up", func() bool { return has(db, five.Txid, "RECEIVED ") })
	if len(queued(t, db)) != 0 {
		t.Error("taken: off the queue")
	}

	// Given up a day after it was queued.
	var clock atomic.Int64
	clock.Store(1000)
	six := sp["6"]
	gone, gl := broadcaster(t, Config{URL: "http://127.0.0.1:9", Events: f.EventsURL, Now: clock.Load, GiveUp: 5 * time.Second}, db, nil)
	gone.Enqueue("a", six.raw(), six.beef())
	until(t, "tried", func() bool { q := queued(t, db); return len(q) > 0 && q[0].Attempts >= 1 })
	clock.Add(5000)
	_ = db.RetryBroadcast(six.Txid, 0, "now")
	gone.Enqueue("a", six.raw(), six.beef())
	until(t, "given up", func() bool { return len(queued(t, db)) == 0 })
	if !gl.has("[a] broadcast " + six.Txid[:8] + ": Arcade did not take it in 5 s: dropped (the instance abandons it)") {
		t.Errorf("lines %q", gl.lines)
	}
}

// arc.test.ts:276-336: into the holders go only proofs (events) and REJECTED (status requests); every other
// status is the host's; the holders from the host's map; a redelivery writes nothing.
func TestRouting(t *testing.T) {
	f := fakes.Start(t)
	sp := spends(t)
	db := openDB(t)
	s5 := sp["5"]
	X := s5.Txid
	holding := map[string]map[string]bool{"a": {X: true}, "b": {X: true}, "c": {X: true}}
	b, r := broadcaster(t, Config{URL: f.ArcadeURL, Events: f.EventsURL}, db, holding)

	b.Enqueue("a", s5.raw(), s5.beef())
	until(t, "posted", func() bool { return has(db, X, "RECEIVED ") })
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	until(t, "subscribed", func() bool { return f.Posts(t).Streams > 0 })
	for _, st := range []string{"SENT_TO_NETWORK", "ACCEPTED_BY_NETWORK", "SEEN_ON_NETWORK", "SEEN_MULTIPLE_NODES", "DOUBLE_SPEND_ATTEMPTED"} {
		f.Emit(t, X, map[string]any{"txStatus": st})
	}
	until(t, "seen", func() bool { return has(db, X, "DOUBLE_SPEND_ATTEMPTED ") })
	r.mu.Lock()
	if len(r.admitted) != 0 || len(r.asked) != 0 || b.stats.routed != 0 {
		t.Errorf("into no instance, none read: %v %v", r.admitted, r.asked)
	}
	r.mu.Unlock()

	// The proof: every holder the map names, one lookup.
	f.Emit(t, X, map[string]any{"txStatus": "MINED", "blockHash": strings.Repeat("11", 32), "blockHeight": 103, "merklePath": s5.Bump103})
	until(t, "the MINED status", func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.stats.routed == 1 })
	r.mu.Lock()
	if !reflect.DeepEqual(r.asked, []string{X}) {
		t.Errorf("asked %v", r.asked)
	}
	got := [][2]string{}
	for _, a := range r.admitted {
		got = append(got, [2]string{a[0], a[1]})
	}
	r.mu.Unlock()
	sort.Slice(got, func(i, j int) bool { return got[i][0] < got[j][0] })
	if !reflect.DeepEqual(got, [][2]string{{"a", "proof"}, {"b", "proof"}, {"c", "proof"}}) {
		t.Errorf("proofs %v", got)
	}

	// The webhook: the host token only; the same MINED again writes nothing; IMMUTABLE with no path is the host's.
	hook := func(auth, body string) (int, string) {
		a := b.Callback(map[string]string{"authorization": auth}, []byte(body))
		if a.Headers["content-type"] != "application/json" {
			t.Errorf("content-type %v", a.Headers)
		}
		return a.Status, string(a.Body)
	}
	mined := fmt.Sprintf(`{"timestamp":"t","txid":"%s","txStatus":"MINED","blockHash":"%s","blockHeight":103,"merklePath":"%s"}`, X, strings.Repeat("11", 32), s5.Bump103)
	if s, body := hook("Bearer wrong", mined); s != 401 || body != `{"status":"error","code":"ERR_UNAUTHORIZED"}` {
		t.Errorf("401: %d %s", s, body)
	}
	if s, body := hook("Bearer "+token, `{"txid":"`+X+`"}`); s != 400 || body != `{"status":"error","code":"ERR_BAD_CALLBACK","description":"no txStatus"}` {
		t.Errorf("400: %d %s", s, body)
	}
	if s, body := hook("Bearer "+token, `nope`); s != 400 || body != `{"status":"error","code":"ERR_BAD_BODY","description":"not JSON"}` {
		t.Errorf("400: %d %s", s, body)
	}
	n := len(r.admittedNow())
	if s, body := hook("Bearer "+token, mined); s != 200 || body != `{"status":"success"}` {
		t.Errorf("200: %d %s", s, body)
	}
	if len(r.admittedNow()) != n {
		t.Error("a redelivered MINED: nothing admitted")
	}
	if s, _ := hook("Bearer "+token, fmt.Sprintf(`{"timestamp":"t","txid":"%s","txStatus":"IMMUTABLE","blockHash":"%s","blockHeight":103}`, X, strings.Repeat("11", 32))); s != 200 || len(r.admittedNow()) != n {
		t.Error("IMMUTABLE with no path: the host's")
	}
	if !has(db, X, "IMMUTABLE "+strings.Repeat("11", 32)) {
		t.Error("IMMUTABLE recorded")
	}

	// A reorg: MINED in another block is a new proof; a later holder (d) found by the next lookup.
	r.mu.Lock()
	r.holding["d"] = map[string]bool{X: true}
	r.asked = nil
	r.mu.Unlock()
	f.Emit(t, X, map[string]any{"txStatus": "SEEN_ON_NETWORK"})
	time.Sleep(100 * time.Millisecond)
	f.Emit(t, X, map[string]any{"txStatus": "MINED", "blockHash": strings.Repeat("22", 32), "blockHeight": 104, "merklePath": s5.Bump103})
	until(t, "the re-proof", func() bool {
		k := 0
		for _, a := range r.admittedNow() {
			if a[1] == "proof" {
				k++
			}
		}
		return k == 7
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	if !reflect.DeepEqual(r.asked, []string{X}) {
		t.Errorf("asked %v", r.asked)
	}
	for _, a := range r.admitted {
		if a[1] == "status" {
			t.Error("no status message for any of it")
		}
	}
	if b.stats.proofs != 7 {
		t.Errorf("proofs %d", b.stats.proofs)
	}
}

// arc.test.ts:338-397: the answers held on this host's broadcast (rule 10).
func TestHeld(t *testing.T) {
	f := fakes.Start(t)
	sp := spends(t)
	db := openDB(t)
	one, r := broadcaster(t, Config{URL: f.ArcadeURL, Events: f.EventsURL}, db, nil)
	type res struct {
		taken  bool
		reason string
		ok     bool
	}
	hold := func(ctx context.Context, txid string) chan res {
		ch := make(chan res, 1)
		go func() { a, b, c := one.Taken(ctx, txid); ch <- res{a, b, c} }()
		return ch
	}
	wait := func(ch chan res) res {
		select {
		case v := <-ch:
			return v
		case <-time.After(10 * time.Second):
			t.Fatal("never released")
		}
		return res{}
	}

	s60 := sp["60"]
	X := s60.Txid
	h1 := hold(context.Background(), X)
	until(t, "held", func() bool { return one.held(X) == 1 })
	time.Sleep(50 * time.Millisecond)
	select {
	case <-h1:
		t.Fatal("nothing posted: still held")
	default:
	}
	one.Enqueue("a", s60.raw(), s60.beef())
	if v := wait(h1); v != (res{true, "", true}) {
		t.Errorf("released %+v", v)
	}
	if one.held(X) != 0 || len(r.admittedNow()) != 0 {
		t.Error("released; the instance heard nothing")
	}
	if a, b, c := one.Taken(context.Background(), X); !a || b != "" || !c {
		t.Error("a status already seen: at once")
	}

	// Not taken yet (busy): held across the retries; released when taken.
	s61 := sp["61"]
	f.Mode(t, "busy")
	posts := len(f.Posts(t).Posts)
	h2 := hold(context.Background(), s61.Txid)
	until(t, "held", func() bool { return one.held(s61.Txid) == 1 })
	one.Enqueue("a", s61.raw(), s61.beef())
	until(t, "tried again", func() bool { return len(f.Posts(t).Posts) >= posts+2 })
	if one.held(s61.Txid) != 1 {
		t.Error("still held while Arcade does not take it")
	}
	f.Mode(t, "ok")
	if v := wait(h2); !v.taken {
		t.Errorf("%+v", v)
	}

	// Refused as invalid (ARC 465): released as a refusal with Arcade's reason; the instance hears REJECTED.
	s62 := sp["62"]
	f.Mode(t, "reject")
	h3 := hold(context.Background(), s62.Txid)
	until(t, "held", func() bool { return one.held(s62.Txid) == 1 })
	one.Enqueue("a", s62.raw(), s62.beef())
	if v := wait(h3); v != (res{false, "fee is too low", true}) {
		t.Errorf("refusal %+v", v)
	}
	var got [][4]string
	for _, a := range r.admittedNow() {
		if a[2] == s62.Txid {
			got = append(got, a)
		}
	}
	if !reflect.DeepEqual(got, [][4]string{{"a", "status", s62.Txid, "REJECTED"}}) {
		t.Errorf("%v", got)
	}
	if a, b, c := one.Taken(context.Background(), s62.Txid); a || b != "REJECTED" || !c {
		t.Error("a REJECTED already seen: at once")
	}
	f.Mode(t, "ok")

	// Our payload at fault (no verdict): not released; the requester's going drops the hold.
	s63 := sp["63"]
	f.Answer(t, 400, map[string]any{"status": 460})
	ctx, cancel := context.WithCancel(context.Background())
	h4 := hold(ctx, s63.Txid)
	until(t, "held", func() bool { return one.held(s63.Txid) == 1 })
	one.Enqueue("a", s63.raw(), s63.beef())
	until(t, "dropped from the queue", func() bool { return len(queued(t, db)) == 0 && !one.Busy() })
	if one.held(s63.Txid) != 1 {
		t.Error("an \"ours\" refusal is no verdict: still held")
	}
	cancel()
	if v := wait(h4); v.ok {
		t.Errorf("the signal: dropped %+v", v)
	}
	if one.held(s63.Txid) != 0 {
		t.Error("hold dropped")
	}
	f.Answer(t, 0, nil)
}

// arc.test.ts:399-437: a restart resumes the stream after the last event id taken (host.db).
func TestResume(t *testing.T) {
	f := fakes.Start(t)
	sp := spends(t)
	db := openDB(t)
	s6 := sp["6"]
	X := s6.Txid
	holding := map[string]map[string]bool{"a": {X: true}}
	arc := Config{URL: f.ArcadeURL, Events: f.EventsURL}

	one, r1 := broadcaster(t, arc, db, holding)
	one.Enqueue("a", s6.raw(), s6.beef())
	if err := one.Start(); err != nil {
		t.Fatal(err)
	}
	until(t, "subscribed", func() bool { return f.Posts(t).Streams > 0 })
	if c := f.Posts(t).Connects; len(c) != 1 || c[0] != nil {
		t.Errorf("the first connection: no id %v", c)
	}
	f.Emit(t, X, map[string]any{"txStatus": "SEEN_ON_NETWORK"})
	id2 := f.Emit(t, X, map[string]any{"txStatus": "SEEN_ON_MULTIPLE_NODES"})
	until(t, "three seen", func() bool {
		c, _, _ := db.Cursor(f.EventsURL)
		return has(db, X, "RECEIVED ") && has(db, X, "SEEN_ON_MULTIPLE_NODES ") && c == id2
	})
	if len(r1.admittedNow()) != 0 {
		t.Error("none into the instance")
	}

	// A blip: the same process reconnects with the id it holds.
	f.Drop(t, "arcade")
	until(t, "reconnected", func() bool { return len(f.Posts(t).Connects) == 2 })
	if c := f.Posts(t).Connects[1]; c == nil || *c != id2 {
		t.Errorf("reconnect id %v", c)
	}
	_ = one.Stop()

	// Down: Arcade moves on. Up again (a new process): resumed after id2.
	id3 := f.Emit(t, X, map[string]any{"txStatus": "MINED", "blockHash": strings.Repeat("33", 32), "blockHeight": 103, "merklePath": s6.Bump103})
	two, r2 := broadcaster(t, arc, db, holding)
	if err := two.Start(); err != nil {
		t.Fatal(err)
	}
	until(t, "the missed status", func() bool { return len(r2.admittedNow()) == 1 })
	if c := f.Posts(t).Connects[2]; c == nil || *c != id2 {
		t.Error("Last-Event-ID from host.db")
	}
	if got := r2.admittedNow(); !reflect.DeepEqual(got, [][4]string{{"a", "proof", X, "MINED"}}) {
		t.Errorf("%v", got)
	}
	until(t, "cursor", func() bool { c, _, _ := db.Cursor(f.EventsURL); return c == id3 })
	r2.mu.Lock()
	if !reflect.DeepEqual(r2.asked, []string{X}) {
		t.Errorf("asked %v", r2.asked)
	}
	r2.mu.Unlock()
}

// arc.test.ts:439-469: our payload or request at fault; 476 kept and tried again.
func TestOurs(t *testing.T) {
	f := fakes.Start(t)
	sp := spends(t)
	db := openDB(t)
	one, r := broadcaster(t, Config{URL: f.ArcadeURL, Events: f.EventsURL}, db, nil)
	n := 20
	for _, c := range []struct {
		status int
		body   map[string]any
	}{
		{400, map[string]any{"error": "failed to parse transaction"}}, {400, map[string]any{"status": 460, "reason": "missing input source data: input 0"}},
		{400, map[string]any{"status": 467, "reason": "SCRIPT_ERR_CGO_EXCEPTION"}}, {400, map[string]any{"status": 468}}, {404, map[string]any{"title": "Not Found"}}, {403, map[string]any{}},
	} {
		s := sp[fmt.Sprint(n)]
		n++
		f.Answer(t, c.status, c.body)
		posts := len(f.Posts(t).Posts)
		one.Enqueue("a", s.raw(), s.beef())
		until(t, fmt.Sprintf("answered %d %v", c.status, c.body), func() bool { return len(f.Posts(t).Posts) > posts && !one.Busy() && len(queued(t, db)) == 0 })
		st := f.Posts(t)
		if len(st.Posts) != posts+1 || st.Posts[len(st.Posts)-1] != s.EF {
			t.Errorf("%d: posted once, EF", c.status)
		}
		for _, a := range r.admittedNow() {
			if a[2] == s.Txid {
				t.Errorf("%d: the instance is told nothing", c.status)
			}
		}
		if !r.any(func(l string) bool {
			return strings.HasPrefix(l, "[a] ERROR broadcast "+s.Txid+": Arcade refused our request (") && strings.HasSuffix(l, "a host defect, not a verdict on the transaction — dropped from the queue, its status unchanged")
		}) {
			t.Errorf("%d: the error on the instance's log", c.status)
		}
	}
	s := sp["40"]
	f.Answer(t, 400, map[string]any{"status": 476, "reason": "non-final"})
	posts := len(f.Posts(t).Posts)
	one.Enqueue("a", s.raw(), s.beef())
	until(t, "tried again", func() bool { return len(f.Posts(t).Posts) >= posts+2 })
	if q := queued(t, db); len(q) == 0 || q[0].Txid != s.Txid {
		t.Error("still queued")
	}
	f.Answer(t, 0, nil)
	until(t, "taken", func() bool { return has(db, s.Txid, "RECEIVED ") })
	if len(r.admittedNow()) != 0 {
		t.Error("taken: RECEIVED, the host's")
	}
}

// arc.test.ts:471-494: the stream's REJECTED — with our code (460) or 476 not routed; 467 and no code routed.
func TestStreamRejected(t *testing.T) {
	f := fakes.Start(t)
	sp := spends(t)
	db := openDB(t)
	var ids []string
	set := map[string]bool{}
	for _, n := range []string{"50", "51", "52", "53"} {
		ids = append(ids, sp[n].Txid)
		set[sp[n].Txid] = true
	}
	one, r := broadcaster(t, Config{URL: f.ArcadeURL, Events: f.EventsURL}, db, map[string]map[string]bool{"a": set})
	for _, n := range []string{"50", "51", "52", "53"} {
		one.Enqueue("a", sp[n].raw(), sp[n].beef())
	}
	until(t, "posted", func() bool {
		for _, x := range ids {
			if !has(db, x, "RECEIVED ") {
				return false
			}
		}
		return true
	})
	if err := one.Start(); err != nil {
		t.Fatal(err)
	}
	until(t, "subscribed", func() bool { return f.Posts(t).Streams > 0 })
	f.Emit(t, ids[0], map[string]any{"txStatus": "REJECTED", "status": 460, "extraInfo": "missing input source data: input 0"})
	f.Emit(t, ids[1], map[string]any{"txStatus": "REJECTED", "status": 476, "extraInfo": "non-final"})
	f.Emit(t, ids[2], map[string]any{"txStatus": "REJECTED", "status": 467, "extraInfo": "TX_INVALID"})
	f.Emit(t, ids[3], map[string]any{"txStatus": "REJECTED", "extraInfo": "PROCESSING"})
	until(t, "two routed", func() bool { return len(r.admittedNow()) == 2 })
	time.Sleep(100 * time.Millisecond)
	got := []string{}
	for _, a := range r.admittedNow() {
		for i, x := range ids {
			if a[2] == x {
				got = append(got, fmt.Sprintf("%s %s %d %s", a[0], a[1], i, a[3]))
			}
		}
	}
	sort.Strings(got)
	if !reflect.DeepEqual(got, []string{"a status 2 REJECTED", "a status 3 REJECTED"}) {
		t.Errorf("%v", got)
	}
	if !r.any(func(l string) bool {
		return strings.HasPrefix(l, "[a] ERROR arcade stream: "+ids[0][:8]+" REJECTED with ARC 460 (not extended format)") && strings.HasSuffix(l, "not routed")
	}) {
		t.Error("460: an error, not routed")
	}
	if !r.has("[a] arcade stream: " + ids[1][:8] + " REJECTED with ARC 476 (not final): non-final: not final yet, no verdict — not routed") {
		t.Error("476: logged, not routed")
	}
}

// The status stream's URL: the token set as WHATWG's searchParams.set writes it.
func TestWithParam(t *testing.T) {
	for _, c := range [][3]string{
		{"http://127.0.0.1:5/events", "tok", "http://127.0.0.1:5/events?callbackToken=tok"},
		{"https://Arcade.Example:443/events?a=1&callbackToken=old&b=x+y&callbackToken=z", "t k&", "https://arcade.example/events?a=1&callbackToken=t+k%26&b=x+y"},
		{"https://a.example", "x", "https://a.example/?callbackToken=x"},
	} {
		got, err := withParam(c[0], "callbackToken", c[1])
		if err != nil || got != c[2] {
			t.Errorf("%s: %s %v, want %s", c[0], got, err, c[2])
		}
	}
	if _, err := withParam("not a url", "callbackToken", "x"); err == nil {
		t.Error("not a URL")
	}
}
