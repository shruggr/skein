package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/store"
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
	_, ok, err := v.h.Maker().Get(h)
	return err == nil && ok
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
	v.until(h+" made", func() bool { return v.made(h) })
}

func hostingEnv(t *testing.T, b enginetest.Backend, o opt) *env {
	if o.images == nil {
		o.images = map[string]string{"ts": txstatusImage(t)}
	}
	return newEnv(t, b, o)
}

// Section 8: "THE HOST INSTANCE is booted as the genesis from the host's configuration." A fresh home's
// start boots it (the embedded image; the handle Config.HostInstance); a second start makes nothing
// again (its genesis is the same); it is born unclaimed: the first claimant is root, a second claim is
// refused.
func TestHostInstanceGenesis(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{hostInst: "admin"})
		in, ok, err := v.h.Maker().Get("admin")
		if err != nil || !ok {
			t.Fatalf("no host instance: %v", err)
		}
		if v.made("host") {
			t.Fatal("the default handle was made too")
		}
		if c, r := v.cardOf(v.h.Addr().String(), "/@admin/.well-known/skein"); r.status != 200 || c.Claimed {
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
		v.stop()
		v.start()
		first = v.rebind(first)
		again, _, _ := v.h.Maker().Get("admin")
		if again.Genesis != in.Genesis || again.Entry != in.Entry {
			t.Fatal("the host instance was made again")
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
		if c, r := v.cardOf(v.h.Addr().String(), "/@ts/.well-known/skein"); r.status != 200 || !c.Claimed {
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

		// a wider create role: root routes the row to host.creator and grants it
		wide := dagcbor.MustEncode(map[string]any{"op": "add", "row": map[string]any{"kind": "request", "path": "/host/create", "role": "host.creator", "checks": []any{"host.creatable"}, "handler": "host.create"}})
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
// and applies the stopped state again before anything runs. The host instance itself is not stopped
// or removed (by request: 409; in process: ErrHostInstance).
func TestHostStopStart(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := hostingEnv(t, b, opt{})
		root := v.rootClient()
		v.create(root, "ts", "ts")
		v.create(root, "tr", "ts")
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
		before := map[string]string{}
		for _, h := range []string{"host", "ts", "tr"} {
			in, _, _ := v.h.Maker().Get(h)
			before[h] = in.Entry.String()
		}
		v.stop()
		v.start()
		root = v.rebind(root)
		for h, g := range before {
			if in, _, _ := v.h.Maker().Get(h); in.Entry.String() != g {
				t.Fatalf("%s made again at the restart", h)
			}
		}
		if !v.h.Stopped("ts") || v.h.Stopped("tr") {
			t.Fatal("the stopped state after the restart")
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
	if c, r := v.cardOf(v.h.Addr().String(), "/@ts/.well-known/skein"); r.status != 200 || !c.Claimed {
		t.Fatalf("its card: %s", r)
	}
}

// Section 8: "Removing deletes an instance's data and frees its handle". Remove, then the list and
// "root of": the instance gone from both; its set holds nothing (no `log` pointer); a request to it is
// 404 ERR_NO_INSTANCE; a reader of it from another instance (the one read with a source) meets
// ERR_NO_SOURCE. The handle created again is a new instance (another genesis) whose facts' versions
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
		peek := func() reply {
			return v.post("/@b/txstatus/peek", dagcbor.MustEncode(map[string]any{"source": "a", "name": "txstatus/x"}))
		}
		versionOf := func(r reply) []byte {
			m, err := dagcbor.Map(r.body)
			if err != nil || r.status != 200 {
				t.Fatalf("peek: %s", r)
			}
			return m["version"].([]byte)
		}
		say(3)
		old := versionOf(peek())
		ina, _, _ := v.h.Maker().Get("a")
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
		if _, ok, _ := w.Pointer("log"); ok {
			t.Fatal("the removed instance's set still has its log")
		}
		if _, ok, _ := v.h.Store().Record(store.InstanceKey("a")); ok {
			t.Fatal("its record")
		}
		wantErr(t, v.get("/@a/txstatus/tx/"+hex.EncodeToString(make([]byte, 32))), 404, "ERR_NO_INSTANCE")
		if r := peek(); r.status != 404 || !has(r.body, "ERR_NO_SOURCE") {
			t.Fatalf("a reader of the removed instance: %s", r)
		}
		wantErr(t, v.hostReq(root, "/host/stop", `{"handle":"a"}`), 404, "ERR_NO_INSTANCE")

		// the handle again: a new instance; its facts' versions start again
		v.create(root, "a", "ts")
		inb, _, _ := v.h.Maker().Get("a")
		if inb.Entry == ina.Entry {
			t.Fatal("the same first entry: not made again")
		}
		t.Logf("the genesis of a, made again: the same block as before the remove: %v", inb.Genesis == ina.Genesis)
		say(1)
		fresh := versionOf(peek())
		t.Logf("txstatus/x of a: version %x before the remove, %x after it was created again", old, fresh)
		if bytes.Compare(fresh, old) >= 0 {
			t.Fatalf("the version after the re-create (%x) does not sort before the removed instance's (%x)", fresh, old)
		}
		if l := v.listed(root, "/host/instances"); l["a"]["state"] != "running" {
			t.Fatalf("the list: %v", l)
		}
		// a restart: the removed-then-made handle made nothing twice
		v.stop()
		v.start()
		if in, _, _ := v.h.Maker().Get("a"); in.Entry != inb.Entry {
			t.Fatal("made again at the restart")
		}
	})
}

// P11: a home that holds instances and no host instance is refused at start (a home is replaced,
// never converted); nothing is made in it.
func TestRefusedHome(t *testing.T) {
	v := hostingEnv(t, wazeroOnly(), opt{})
	v.txstatus("x")
	v.stop()
	c := v.cfg
	c.HostInstance = "other"
	if h, err := Start(context.Background(), c); !errors.Is(err, ErrNoHostInstance) {
		if err == nil {
			stop(t, h)
		}
		t.Fatalf("want ErrNoHostInstance, got %v", err)
	}
	v.start() // the home as it was
	if v.made("other") {
		t.Fatal("the refused start made its host instance")
	}
}
