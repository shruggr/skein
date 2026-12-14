package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// The host instance over HTTP, with go-sdk's BRC-104 client (design section 8): each test names the
// sentence it is for.

// keyHex: the client's identity key, lower-case hex.
func (c *client) keyHex() string { return hex.EncodeToString(c.key.PubKey().Compressed()) }

// hostReq: a signed POST of body (JSON) to the host instance's path.
func (v *env) hostReq(c *client, path, body string) reply {
	v.t.Helper()
	return c.fetch(v.t, "POST", v.at(v.h.HostInstance(), path), "application/json", []byte(body))
}

// claimAt: a signed claim of the instance h by c.
func (v *env) claimAt(c *client, h string) reply {
	v.t.Helper()
	return c.fetch(v.t, "POST", v.at(h, "/kernel/claim"), "application/cbor", dagcbor.MustEncode(map[string]any{}))
}

// listed: the host instance's list read by c: handle → {state, image, root}.
func (v *env) listed(c *client, path string) map[string]map[string]any {
	v.t.Helper()
	r := c.fetch(v.t, "GET", v.at(v.h.HostInstance(), path), "", nil)
	if r.status != 200 {
		v.t.Fatalf("GET %s: %s", path, r)
	}
	var b struct{ Instances []map[string]any }
	if err := json.Unmarshal(r.body, &b); err != nil {
		v.t.Fatalf("GET %s: %s: %v", path, r, err)
	}
	out := map[string]map[string]any{}
	for _, x := range b.Instances {
		out[x["handle"].(string)] = x
	}
	return out
}

// until: cond within 10 s.
func (v *env) until(what string, cond func() bool) {
	v.t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			v.t.Fatalf("not within 10 s: %s", what)
		}
	}
}

func (v *env) made(h string) bool {
	ok, err := v.h.Maker().Made(h)
	return err == nil && ok
}

// logOf: h's newest settled step as the store holds it (its `kernel/step` key and the step's CID;
// whether or not the host runs h): it moves with every write; an instance made again has another.
func (v *env) logOf(h string) string {
	v.t.Helper()
	w, err := v.h.Store().Writer(h)
	if err != nil {
		v.t.Fatal(err)
	}
	kvs, err := w.Keys(append([]byte("vkernel/step"), 0), append([]byte("vkernel/step"), 1), 1, true)
	if err != nil {
		v.t.Fatal(err)
	}
	if len(kvs) == 0 {
		return ""
	}
	return string(kvs[0].Key) + string(kvs[0].Value)
}

// records: every host record of the home (each allowed first byte scanned) but the services'
// progress.
func (v *env) records() map[string]string {
	v.t.Helper()
	out := map[string]string{}
	for b := 1; b < 256; b++ {
		if store.CheckRecordKey([]byte{byte(b)}) != nil {
			continue
		}
		if err := v.h.Store().ScanRecords([]byte{byte(b)}, func(k, val []byte) error {
			if k[0] == 'h' && bytes.HasSuffix(k, []byte{0, 'p'}) {
				return nil // a service's progress (gohost/tell): moves with every save
			}
			if z := bytes.IndexByte(k, 0); k[0] == 'h' && z > 0 && z+1 < len(k) && k[z+1] == 's' {
				return nil // the number a durable service kept for an instance it did not run (tell Work.Skip: the due service's, told an instance's saves while it is made or stopped)
			}
			out[string(k)] = string(val)
			return nil
		}); err != nil {
			v.t.Fatal(err)
		}
	}
	return out
}

// rebind: c (its key) on the restarted host's address.
func (v *env) rebind(c *client) *client {
	w, _ := wallet.NewCompletedProtoWallet(c.key)
	cp := &capture{base: dialer(v.h.Addr().String())}
	return &client{key: c.key, af: authhttp.New(w, authhttp.WithHttpClientTransport(cp), authhttp.WithoutLogging()), cap: cp}
}

// rootClient: a client that claimed the host instance (its root).
func (v *env) rootClient() *client {
	v.t.Helper()
	c := v.client()
	if r := v.claimAt(c, v.h.HostInstance()); r.status != 200 {
		v.t.Fatalf("the claim of the host instance: %s", r)
	}
	return c
}

// create: c creates h from the image named; answered 200, then made.
func (v *env) create(c *client, h, image string) {
	v.t.Helper()
	if r := v.hostReq(c, "/host/create", fmt.Sprintf(`{"handle":%q,"image":%q}`, h, image)); r.status != 200 {
		v.t.Fatalf("create %s: %s", h, r)
	}
	// made (its first step: the boot's one write) and running
	v.until(h+" made and running", func() bool { return v.made(h) && !v.h.Stopped(h) })
}

func hostingEnv(t *testing.T, b enginetest.Backend, o opt) *env {
	if o.images == nil {
		o.images = map[string]string{"ts": txstatusImage(t)}
	}
	return newEnv(t, b, o)
}

// Section 8: "THE HOST INSTANCE is booted as the genesis from the host's configuration." A fresh home's
// start boots it (the embedded image; the handle Config.HostInstance); a second start makes nothing
// again (its log as it was: recovered, not booted); it is born unclaimed: the first claimant is root, a
// second claim is refused.
func TestHostInstanceGenesis(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{hostInst: "admin"})
		if !v.made("admin") || v.h.Stopped("admin") {
			t.Fatal("no host instance")
		}
		if v.made("host") {
			t.Fatal("the default handle was made too")
		}
		if _, r := v.cardOf(v.h.Addr().String(), "/@admin/.well-known/skein"); r.status != 200 {
			t.Fatalf("the host instance's card: %s", r)
		}
		first, second := v.client(), v.client()
		if r := v.claimAt(first, "admin"); r.status != 200 {
			t.Fatalf("the first claim: %s", r)
		}
		if r := v.claimAt(second, "admin"); r.status == 200 {
			t.Fatalf("a second claim was taken: %s", r)
		}
		if r := v.hostReq(second, "/host/create", `{"handle":"x","image":"ts"}`); r.status != 403 {
			t.Fatalf("the second claimant creates: %s", r)
		}
		before := v.logOf("admin")
		v.stop()
		v.start()
		first = v.rebind(first)
		if v.logOf("admin") != before || v.h.Stopped("admin") {
			t.Fatal("the host instance was made again, or does not run")
		}
		if r := v.hostReq(first, "/host/create", `{"handle":"x","image":"ts"}`); r.status != 200 {
			t.Fatalf("root after the restart: %s", r)
		}
	})
}

// Section 8: "Create, stop, start and remove are signed requests to it (facts the host follows)"; "who
// may create is just a role and a route". A create by the host instance's root makes the instance from
// the configured image it names, born with root = the key that signed the create (no claim row: the
// image's are kernel rows plus the app's, and root is held); another key is refused root's
// operations there; a create by a key that is not root is refused (403) and states nothing; a taken
// handle and an unknown body are refused; root widens the create row's role by a route and a grant,
// and the grantee creates.
func TestHostCreate(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{})
		root := v.rootClient()
		other := v.client()
		if r := v.hostReq(other, "/host/create", `{"handle":"ts","image":"ts"}`); r.status != 403 {
			t.Fatalf("a create by a key that is not root: %s", r)
		}
		if l := v.listed(root, "/host/instances"); len(l) != 0 {
			t.Fatalf("a refused create stated a fact: %v", l)
		}
		v.create(root, "ts", "ts")
		if m := v.statusOf("ts", [32]byte{}); m["txid"] == nil {
			t.Fatalf("the made instance does not answer: %v", m)
		}
		if _, r := v.cardOf(v.h.Addr().String(), "/@ts/.well-known/skein"); r.status != 200 {
			t.Fatalf("the made instance's card: %s", r)
		}
		route := dagcbor.MustEncode(map[string]any{"op": "remove", "row": map[string]any{"kind": "request", "path": "/none", "role": "root", "handler": "kernel.head"}})
		if r := other.fetch(t, "POST", v.at("ts", "/kernel/route"), "application/cbor", route); r.status != 403 {
			t.Fatalf("another key's root operation on the made instance: %s", r)
		}
		if r := root.fetch(t, "POST", v.at("ts", "/kernel/route"), "application/cbor", route); r.status != 200 {
			t.Fatalf("the creator's root operation on the made instance: %s", r)
		}
		if r := v.claimAt(other, "ts"); r.status == 200 {
			t.Fatalf("the made instance was claimed: %s", r)
		}
		wantErr(t, v.hostReq(root, "/host/create", `{"handle":"ts","image":"ts"}`), 409, "ERR_HANDLE_TAKEN")
		wantErr(t, v.hostReq(root, "/host/create", `{"handle":"ts2"}`), 400, "ERR_INVALID_REQUEST")
		wantErr(t, v.hostReq(root, "/host/create", `{"handle":"host","image":"ts"}`), 409, "ERR_HOST_INSTANCE")
		// `chain` is the chain instance's handle: the host makes it, no create takes it.
		wantErr(t, v.hostReq(root, "/host/create", `{"handle":"chain","image":"ts"}`), 409, "ERR_HANDLE_RESERVED")

		// a wider create role: root routes the row to host.creator and grants it
		wide := dagcbor.MustEncode(map[string]any{"op": "add", "row": map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/host/create", "role": "host.creator", "checks": []any{"host.creatable"}, "handler": "host.create"}})
		if r := root.fetch(t, "POST", v.at("host", "/kernel/route"), "application/cbor", wide); r.status != 200 {
			t.Fatalf("the route: %s", r)
		}
		grant := dagcbor.MustEncode(map[string]any{"op": "add", "role": "host.creator", "principal": other.key.PubKey().Compressed()})
		if r := root.fetch(t, "POST", v.at("host", "/kernel/grant"), "application/cbor", grant); r.status != 200 {
			t.Fatalf("the grant: %s", r)
		}
		v.create(other, "wide", "ts")
		l := v.listed(root, "/host/instances")
		if l["wide"]["root"] != other.keyHex() || l["ts"]["root"] != root.keyHex() || l["ts"]["image"] != "ts" || l["ts"]["state"] != "running" {
			t.Fatalf("the list: %v", l)
		}
		if r := root.fetch(t, "POST", v.at("wide", "/kernel/route"), "application/cbor", route); r.status != 403 {
			t.Fatalf("the host's root on an instance another key created: %s", r)
		}
	})
}

// Section 8: stop and start as requests; "stopping keeps everything"; a restart makes nothing twice
// and applies the stopped state again before anything runs: the host instance's facts are the list (no
// host record is written by a create, a stop or a start; a stop the host made in process with no fact
// does not survive the restart). The host instance itself is not stopped or removed (by request: 409;
// in process: ErrHostInstance).
func TestHostStopStart(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{})
		recs := v.records()
		root := v.rootClient()
		v.create(root, "ts", "ts")
		v.create(root, "tr", "ts")
		v.create(root, "tq", "ts")
		read := "/@ts/txstatus/tx/" + hex.EncodeToString(make([]byte, 32))
		if r := v.hostReq(root, "/host/stop", `{"handle":"ts"}`); r.status != 200 {
			t.Fatalf("stop: %s", r)
		}
		v.until("ts stopped", func() bool { return v.h.Stopped("ts") })
		wantErr(t, v.get(read), 404, "ERR_NO_INSTANCE")
		if r := v.hostReq(root, "/host/stop", `{"handle":"ts"}`); r.status != 200 {
			t.Fatalf("a second stop: %s", r)
		}
		wantErr(t, v.hostReq(root, "/host/stop", `{"handle":"nobody"}`), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.hostReq(root, "/host/stop", `{"handle":"host"}`), 409, "ERR_HOST_INSTANCE")
		wantErr(t, v.hostReq(root, "/host/remove", `{"handle":"host"}`), 409, "ERR_HOST_INSTANCE")
		if err := v.h.StopInstance(context.Background(), "host"); !errors.Is(err, ErrHostInstance) {
			t.Fatalf("StopInstance of the host instance: %v", err)
		}
		if err := v.h.StopInstance(context.Background(), "tq"); err != nil { // in process: no fact
			t.Fatal(err)
		}
		if l := v.listed(root, "/host/instances"); l["tq"]["state"] != "running" {
			t.Fatalf("the list: %v", l)
		}
		if got := v.records(); fmt.Sprint(got) != fmt.Sprint(recs) {
			t.Fatalf("host records written: %q, before %q", got, recs)
		}
		before := map[string]string{}
		for _, h := range []string{"host", "ts", "tr", "tq"} {
			before[h] = v.logOf(h)
		}
		v.stop()
		v.start()
		root = v.rebind(root)
		for h, g := range before {
			if v.logOf(h) != g {
				t.Fatalf("%s made again at the restart", h)
			}
		}
		if !v.h.Stopped("ts") || v.h.Stopped("tr") || v.h.Stopped("tq") {
			t.Fatal("the running state after the restart is not the facts'")
		}
		wantErr(t, v.get(read), 404, "ERR_NO_INSTANCE")
		if r := v.hostReq(root, "/host/start", `{"handle":"ts"}`); r.status != 200 {
			t.Fatalf("start: %s", r)
		}
		v.until("ts started", func() bool { return !v.h.Stopped("ts") })
		if r := v.get(read); r.status != 404 || !has(r.body, hex.EncodeToString(make([]byte, 32))) {
			t.Fatalf("the started instance: %s", r)
		}
		if l := v.listed(root, "/host/instances"); l["ts"]["state"] != "running" {
			t.Fatalf("the list: %v", l)
		}
		if got := v.records(); fmt.Sprint(got) != fmt.Sprint(recs) {
			t.Fatalf("host records written: %q, before %q", got, recs)
		}
	})
}

// A create cut off between its fact and the making (here: the first host is not configured with the
// image the fact names, so it makes nothing) is finished at the next start, before Start returns.
func TestHostCreateFinishedAtStart(t *testing.T) {
	v := hostingEnv(t, wazeroOnly(), opt{images: map[string]string{}})
	root := v.rootClient()
	if r := v.hostReq(root, "/host/create", `{"handle":"ts","image":"ts"}`); r.status != 200 {
		t.Fatalf("create: %s", r)
	}
	time.Sleep(200 * time.Millisecond)
	if v.made("ts") {
		t.Fatal("made with no image configured")
	}
	v.stop()
	v.cfg.Images = map[string]string{"ts": txstatusImage(t)}
	v.start()
	if !v.made("ts") {
		t.Fatal("the next start did not make it")
	}
	if r := v.claimAt(v.client(), "ts"); r.status == 200 { // made with root = the creator's key
		t.Fatalf("a claim of it was taken: %s", r)
	}
}

// Section 8: "Removing deletes an instance's data and frees its handle". Remove, then the list and
// "root of": the instance gone from both; its set holds nothing (no step); a request to it is
// 404 ERR_NO_INSTANCE. The handle created again is a new instance (another genesis) whose facts' versions
// start again: a fact it states again has a version that sorts BEFORE the version the removed instance
// had given the same name (what a subscriber's taken version then meets: see the build report).
func TestHostRemove(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{})
		root := v.rootClient()
		v.create(root, "a", "ts")
		v.create(root, "b", "ts")
		say := func(n int) {
			for i := 0; i < n; i++ {
				if r := v.post("/@a/txstatus/say", dagcbor.MustEncode(map[string]any{"name": "txstatus/x", "value": i})); r.status != 200 {
					t.Fatalf("say: %s", r)
				}
			}
		}
		// latest: the version of a's latest txstatus/x, read from the store (its key tail).
		latest := func() []byte {
			sv, err := v.h.Store().View("a")
			if err != nil {
				t.Fatal(err)
			}
			defer sv.Close()
			p := store.FactPrefix("txstatus/x", true)
			rows, err := sv.Keys(p, append(store.FactPrefix("txstatus/x", false), 1), 1, true)
			if err != nil || len(rows) != 1 {
				t.Fatalf("txstatus/x of a: %d %v", len(rows), err)
			}
			return bytes.Clone(rows[0].Key[len(p):])
		}
		say(3)
		old := latest()
		ina := v.logOf("a")
		if l := v.listed(root, "/host/roots/"+root.keyHex()); len(l) != 2 {
			t.Fatalf("root of, before: %v", l)
		}
		if r := v.hostReq(root, "/host/remove", `{"handle":"a"}`); r.status != 200 {
			t.Fatalf("remove: %s", r)
		}
		v.until("a removed", func() bool { return !v.made("a") })
		if l := v.listed(root, "/host/instances"); len(l) != 1 || l["b"] == nil {
			t.Fatalf("the list after the remove: %v", l)
		}
		if l := v.listed(root, "/host/roots/"+root.keyHex()); len(l) != 1 || l["b"] == nil {
			t.Fatalf("root of, after: %v", l)
		}
		w, err := v.h.Store().Writer("a")
		if err != nil {
			t.Fatal(err)
		}
		if ok, _ := store.Made(w); ok {
			t.Fatal("the removed instance's set still has its steps")
		}
		if err := v.h.Pool().View(context.Background(), "a", func(store.View) error { return nil }); !errors.Is(err, pool.ErrNoState) && !errors.Is(err, pool.ErrStopped) {
			t.Fatalf("a view of the removed instance: %v", err)
		}
		wantErr(t, v.get("/@a/txstatus/tx/"+hex.EncodeToString(make([]byte, 32))), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.hostReq(root, "/host/stop", `{"handle":"a"}`), 404, "ERR_NO_INSTANCE")

		// the handle again: a new instance; its facts' versions start again
		v.create(root, "a", "ts")
		inb := v.logOf("a")
		if inb == ina {
			t.Fatal("the same log: not made again")
		}
		say(1)
		fresh := latest()
		t.Logf("txstatus/x of a: version %x before the remove, %x after it was created again", old, fresh)
		if bytes.Compare(fresh, old) >= 0 {
			t.Fatalf("the version after the re-create (%x) does not sort before the removed instance's (%x)", fresh, old)
		}
		if l := v.listed(root, "/host/instances"); l["a"]["state"] != "running" {
			t.Fatalf("the list: %v", l)
		}
		// a restart: the removed-then-made handle made nothing twice
		inb = v.logOf("a")
		v.stop()
		v.start()
		if v.logOf("a") != inb || v.h.Stopped("a") {
			t.Fatal("made again at the restart, or not run")
		}

		// a remove cut off before the set was deleted (its fact says removed, the set is there): the
		// next start deletes it
		root = v.rebind(root)
		if r := v.hostReq(root, "/host/remove", `{"handle":"a"}`); r.status != 200 {
			t.Fatalf("remove: %s", r)
		}
		v.until("a removed", func() bool { return !v.made("a") })
		v.app("a", false) // the set made again by hand, as the cut remove left it
		if !v.made("a") || !v.h.Stopped("a") {
			t.Fatal("the leftover set")
		}
		v.stop()
		v.start()
		if v.made("a") || !v.h.Stopped("a") {
			t.Fatal("the removed instance's set after the start")
		}
		if _, err := v.h.Maker().Create(context.Background(), "a", txstatusImage(t)); err != nil { // nothing a later make trips on
			t.Fatal(err)
		}
	})
}

// "A product's host program decides what runs by its own logic": an instance a product made in process
// (no host instance fact) runs now; after a restart it is made and does not run (404, nothing on the
// pool) until the program starts it; a stop the program made stays across a restart; StartInstance and
// StopInstance of a handle that is no instance: boot.ErrNoInstance.
func TestProductInstances(t *testing.T) {
	v := hostingEnv(t, wazeroOnly(), opt{})
	read := "/@x/txstatus/tx/" + hex.EncodeToString(make([]byte, 32))
	if _, err := v.h.Maker().Create(context.Background(), "x", txstatusImage(t)); err != nil { // the env does not start it again
		t.Fatal(err)
	}
	if r := v.get(read); v.h.Stopped("x") || has(r.body, "ERR_NO_INSTANCE") {
		t.Fatalf("a made instance does not run: %s", r)
	}
	// The host's own instances (the host instance, and the chain instance the stock host makes at its
	// first start: plan-chain-module Q-I) and the one made.
	if l := v.h.Instances(); len(l) != 3 || l[2].Handle != "x" || strings.Join(l[2].Apps, ",") != "chain,kernel,txstatus" || l[1].Handle != "host" || l[0].Handle != ChainInstance || strings.Join(l[0].Apps, ",") != "chain,kernel,signer" {
		t.Fatalf("Instances: %+v", l)
	}
	v.stop()
	v.start()
	if !v.made("x") || !v.h.Stopped("x") {
		t.Fatal("after a restart: made, not run")
	}
	wantErr(t, v.get(read), 404, "ERR_NO_INSTANCE")
	if err := v.h.Pool().View(context.Background(), "x", func(store.View) error { return nil }); !errors.Is(err, pool.ErrStopped) {
		t.Fatalf("a view of an instance not started: %v", err)
	}
	if err := v.h.StartInstance(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if r := v.get(read); r.status != 404 || !has(r.body, hex.EncodeToString(make([]byte, 32))) {
		t.Fatalf("started: %s", r)
	}
	if err := v.h.StopInstance(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	v.stop()
	v.start()
	if !v.h.Stopped("x") {
		t.Fatal("the stopped instance runs after a restart")
	}
	for _, f := range []func(context.Context, string) error{v.h.StartInstance, v.h.StopInstance} {
		if err := f(context.Background(), "nobody"); !errors.Is(err, boot.ErrNoInstance) {
			t.Fatalf("no instance: %v", err)
		}
	}
}

// THE CHAIN INSTANCE (plan-chain-instance.md section 11; plan-ka-chain-rework 1.5, X12): a fresh home's
// start makes it as it makes the host instance — from its embedded image (gohost/chainimage), under
// the handle `chain` (ChainInstance), running, the chain app and the signer app installed — born
// UNCLAIMED (the image's claim row: the first claimant is root, a second claim refused), with
// chain.status granted to the broadcaster's own service key: the host's Reject (POST /chain/reject,
// the image's intake row, dag-cbor, signed with that key) reaches the chain app's intake, which states
// the signed rejection chain/rejected/<txid>; the same request signed by a key without the role is
// refused before it; the host app's stop does not reach it. A second start makes nothing again (its
// log as it was) and runs it. Every instance the host makes is born granting chain.status to the
// chain instance's identity key.
func TestChainInstanceGenesis(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{})
		if ChainInstance != "chain" || store.ChainSource != "chain" {
			t.Fatalf("the chain instance's handle: %q", ChainInstance)
		}
		if !v.made(ChainInstance) || v.h.Stopped(ChainInstance) {
			t.Fatal("no chain instance")
		}
		for _, in := range v.h.Instances() {
			if in.Handle == ChainInstance && strings.Join(in.Apps, ",") != "chain,kernel,signer" {
				t.Fatalf("the chain instance's apps: %v", in.Apps)
			}
		}
		rejected := func() int {
			t.Helper()
			n := 0
			if err := v.h.Pool().View(context.Background(), ChainInstance, func(s store.View) error {
				n = len(versionsOf(t, s, "chain/rejected/"+chainhash.Hash{1}.String()))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return n
		}
		st, body, err := v.h.Reject(context.Background(), chainhash.Hash{1}, "REJECTED")
		if err != nil || st != 200 {
			t.Fatalf("the broadcaster's rejection: %d %s %v", st, body, err)
		}
		if n := rejected(); n != 1 {
			t.Fatalf("the chain instance stated %d rejections", n)
		}
		// /chain/reject names no door (the default door): a rejection signed by a key without the role.
		ok, _ := ec.NewPrivateKey()
		rb := dagcbor.MustEncode(map[string]any{"txid": chainhash.Hash{1}.String(), "reason": "REJECTED"})
		r := v.signedPostBy(ok, ChainInstance, nil, RejectPath, rb)
		if r.status != 403 {
			t.Fatalf("a rejection by a key without the role: %s", r)
		}
		if n := rejected(); n != 1 {
			t.Fatalf("the refused rejection was stated: %d", n)
		}
		root := v.rootClient()
		wantErr(t, v.hostReq(root, "/host/stop", `{"handle":"chain"}`), 404, "ERR_NO_INSTANCE")
		first, second := v.client(), v.client()
		if r := v.claimAt(first, ChainInstance); r.status != 200 {
			t.Fatalf("the first claim: %s", r)
		}
		if r := v.claimAt(second, ChainInstance); r.status == 200 {
			t.Fatalf("a second claim was taken: %s", r)
		}
		before := v.logOf(ChainInstance)
		v.stop()
		v.start()
		if v.logOf(ChainInstance) != before || v.h.Stopped(ChainInstance) {
			t.Fatal("the chain instance was made again, or does not run")
		}
		if st, body, err := v.h.Reject(context.Background(), chainhash.Hash{1}, "REJECTED"); err != nil || st != 200 {
			t.Fatalf("after the restart: %d %s %v", st, body, err)
		}

		// A made instance: chain.status granted to the chain instance's key.
		v.create(v.rebind(root), "ts", "ts")
		ck := hex.EncodeToString(v.identity(ChainInstance))
		if err := v.h.Pool().View(context.Background(), "ts", func(s store.View) error {
			g := versionsOf(t, s, "kernel/grant/"+RejectRole+"/"+ck)
			if len(g) != 1 {
				t.Fatalf("ts's grant of %s to the chain instance's key: %d versions", RejectRole, len(g))
			}
			if m := getMap(t, s, g[0].Record); m["held"] != true {
				t.Fatalf("ts's grant of %s: %v", RejectRole, m)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// A rejection end to end (plan-ka-chain-rework 1.5): ts, made by the host (chain.status granted to the
// chain instance's key), follows a transaction; the broadcaster's rejection (Host.Reject) reaches the
// chain instance's intake, which states the signed rejection chain/rejected/<txid>; the chain-status
// service hands that statement as is to ts's chain app row /chain/rejected/, whose handler restates
// ts's follow fact with the zero hash. An instance following the transaction only after the
// rejection gets it too (the catch-up on its follow fact's first version).
func TestRejectionReachesFollowers(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{})
		root := v.rootClient()
		v.create(root, "ts", "ts")
		v.create(root, "tu", "ts")
		f := v.chain.Fund(1)
		v.headers(v.chain.Mine(f))
		tx := v.chain.Spend(f, 0, 900, nil)
		bf := chaintest.BEEF(t, tx)
		if r := v.post("/@ts/txstatus/submit", bf); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		v.wantStatus("ts", *tx.TxID(), followed)
		if st, body, err := v.h.Reject(context.Background(), *tx.TxID(), "REJECTED"); err != nil || st != 200 {
			t.Fatalf("the rejection: %d %s %v", st, body, err)
		}
		v.wantStatus("ts", *tx.TxID(), zeroed)
		if r := v.post("/@tu/txstatus/submit", bf); r.status != 200 {
			t.Fatalf("submit at tu: %s", r)
		}
		v.wantStatus("tu", *tx.TxID(), zeroed)
	})
}

// Kernel-app stage 4 (§4.3 6): a host restart finds every instance and its owed work. Instance x's
// request is admitted while the host is down (its job's write made on the store alone: its admitting step
// written, its handler step due, its due call never made); a new host on the same home runs the host
// instance, the chain instance and x, with nothing but steps in the store to find them by, and x's
// handler step lands once (the due service's call) and the thread's answer is readable.
func TestRestartFindsOwedWork(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("x", true)
		v.stop()

		st, err := pebble.Open(filepath.Join(v.cfg.Home, StoreDir), pebble.Options{})
		if err != nil {
			t.Fatal(err)
		}
		e, err := kernel.NewEngine(b.New(), fuelwasm.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		// a pool on the store alone: its job writes the admitting step; no due service is told
		p, err := pool.New(pool.Config{Engine: e, Store: st})
		if err != nil {
			t.Fatal(err)
		}
		rec := map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/ping", "query": "", "headers": map[string]any{}, "body": []byte("owed")}}
		out, err := p.Enter(context.Background(), "x", map[string]any{"request": map[string]any{"record": rec}}, time.Now())
		if err != nil || !out.Wrote || out.Response != nil {
			t.Fatalf("the admission: %+v %v", out, err)
		}
		th := out.Thread
		p.Close()
		e.Close()
		st.Close()

		v.start()
		if l := v.h.Instances(); len(l) != 3 || l[0].Handle != ChainInstance || l[1].Handle != "host" || l[2].Handle != "x" {
			t.Fatalf("Instances after the restart: %+v", l)
		}
		v.until("x's owed handler step", func() bool { return v.answerOf("x", th)["answer"] != nil })
		if ans := asMapAny(v.answerOf("x", th)["answer"]); ans["status"] != int64(200) {
			t.Fatalf("the thread's answer: %v", ans)
		}
		if err := v.h.Pool().View(context.Background(), "x", func(s store.View) error {
			n := 0
			for _, x := range versionsOf(t, s, "kernel/thread/"+th.String()) {
				if x.I == 0 {
					n++
				}
			}
			if n != 2 {
				t.Fatalf("thread %s: %d steps, want its admitting step and its handler step once", th, n)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// Kernel-app stage 4 (§4.3 4): the same request sent twice at once is one thread; both callers get
// its answer (the handler's 200), and it is admitted once.
func TestSameRequestRacedOneAnswer(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{answerWait: 20 * time.Second})
		v.app("app", true)
		body := []byte("raced " + fmt.Sprint(time.Now().UnixNano()))
		type res struct {
			r   reply
			err error
		}
		out := make(chan res, 2)
		for i := 0; i < 2; i++ {
			go func() {
				r, err := v.do(context.Background(), "POST", "/@app/ping", body, nil)
				out <- res{r, err}
			}()
		}
		a, c := <-out, <-out
		if a.err != nil || c.err != nil || a.r.status != 200 || c.r.status != 200 || !bytes.Equal(a.r.body, c.r.body) {
			t.Fatalf("%v %v / %v %v", a.r, a.err, c.r, c.err)
		}
		n := 0
		for _, p := range v.logged("app") {
			if p["path"] == "/@app/ping" && bytes.Equal(p["body"].([]byte), body) {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("the request admitted %d times", n)
		}
	})
}

func asMapAny(x any) map[string]any { m, _ := x.(map[string]any); return m }
