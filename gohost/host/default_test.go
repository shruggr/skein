package host

import (
	"bytes"
	"context"
	"net"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// isErr: r answers status with the error code.
func isErr(r reply, status int, code string) bool {
	return r.status == status && has(r.body, `"code":"`+code+`"`)
}

// BUILD-host-2 K3: the default instance (Config.DefaultInstance; the released SKEIN_ROOT_INSTANCE). A request
// whose path and host name name no instance — at the bare origin (an IP, `localhost`) or at a host
// name whose first label names no running instance — is the default instance's, its path as sent. A
// `/@<handle>` path, an exact host name of the table and a first label naming a running instance keep
// their own instance. The stock host routes nothing by topic (design-agreed-2026-12-05 section 8: that
// is Open Exchange's and OpNS's): a bare POST /submit or /lookup, X-Topics or not, is the default
// instance's as any path. A stopped or missing default instance answers as any stopped or missing
// instance (404 ERR_NO_INSTANCE). A signed (BRC-104)
// request at the bare origin shakes hands with the default instance and verifies at its kernel: the path
// the client signed is the path logged. Unset: exactly as before.
func TestDefaultInstance(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{dflt: "app", hostNames: map[string]string{"id.localhost": "gone"}})
		v.app("app", true)
		v.txstatus("ts")
		_, port, _ := net.SplitHostPort(v.h.Addr().String())
		bare := "127.0.0.1:" + port

		own := v.get("/@app/read")
		if own.status != 200 {
			t.Fatal(own)
		}
		// The bare origin and a host name naming no instance: the default instance, its path as sent.
		for _, host := range []string{bare, "localhost:" + port, "nobody.localhost:" + port} {
			if r := v.rawAt("GET", "/read", host, nil, nil); r.status != 200 || !bytes.Equal(r.body, own.body) {
				t.Fatalf("GET /read at %s: %s (its own path: %s)", host, r, own)
			}
		}
		if h, base, ok := v.h.Front().InstanceOf(bare, "/read"); !ok || h != "app" || base != 0 {
			t.Fatalf("InstanceOf(bare): %q %d %v", h, base, ok)
		}
		// Named instances keep their own: a /@ path (a missing one too), a running instance's label, the
		// table (its handle missing: 404, not the default instance).
		if r := v.rawAt("GET", "/@nobody/read", bare, nil, nil); !isErr(r, 404, "ERR_NO_INSTANCE") {
			t.Fatalf("/@nobody: %s", r)
		}
		say := dagcbor.MustEncode(map[string]any{"name": "txstatus/said/x", "value": 1})
		if r := v.rawAt("POST", "/txstatus/say", "ts.localhost:"+port, nil, say); r.status != 200 {
			t.Fatalf("ts by its label: %s", r)
		}
		if r := v.rawAt("GET", "/read", "id.localhost:"+port, nil, nil); !isErr(r, 404, "ERR_NO_INSTANCE") || !has(r.body, "no instance gone here") {
			t.Fatalf("a table name of a missing instance: %s", r)
		}

		// No routing by topic: a bare POST /submit or /lookup is the default instance's as any path (the
		// test app has no such row: the KERNEL's 404, not the host's), nothing logged.
		appLog := len(v.logged("app"))
		if r := v.rawAt("POST", "/lookup", bare, map[string]string{"Content-Type": "application/json"}, []byte(`{"service":"ls_demo"}`)); !isErr(r, 404, "ERR_NOT_FOUND") || !has(r.body, "no row for this path") {
			t.Fatalf("a bare lookup, with a default instance: %s", r)
		}
		for _, topics := range []string{"tm_demo", "tm_demo, tm_none"} {
			if r := v.rawAt("POST", "/submit", bare, map[string]string{"X-Topics": topics}, []byte("x")); !isErr(r, 404, "ERR_NOT_FOUND") || !has(r.body, "no row for this path") {
				t.Fatalf("a bare submit (X-Topics %q), with a default instance: %s", topics, r)
			}
		}
		if n := len(v.logged("app")); n != appLog {
			t.Fatalf("the default instance logged %d requests from refused ones", n-appLog)
		}

		// Signed at the bare origin: the handshake and the request are the default instance's; the path
		// the client signed (/ping) is the path its kernel checked (door scheme brc104, the client's key
		// its principal) and logged.
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		c := &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(dialer(v.h.Addr().String())), authhttp.WithoutLogging())}
		if r := c.fetch(t, "POST", "http://"+bare+"/ping", "application/octet-stream", []byte("root")); r.status != 200 {
			t.Fatalf("signed at the bare origin: %s", r)
		}
		e := v.tipEntry("app")
		if d := e["door"].(map[string]any); d["scheme"] != "brc104" || !bytes.Equal(d["principal"].([]byte), k.PubKey().Compressed()) {
			t.Fatalf("door: %v", d)
		}
		if p := v.logged("app")[0]; p["path"] != "/ping" {
			t.Fatalf("logged path: %v", p["path"])
		}

		// A label naming a STOPPED instance names no running instance: the default instance's (the released
		// router's target(): only an enabled instance is named by its label); started, its own again.
		ctx := context.Background()
		if err := v.h.StopInstance(ctx, "ts"); err != nil {
			t.Fatal(err)
		}
		if r := v.rawAt("GET", "/read", "ts.localhost:"+port, nil, nil); r.status != 200 || !bytes.Equal(r.body, own.body) {
			t.Fatalf("a stopped instance's label: %s", r)
		}
		if err := v.h.StartInstance(ctx, "ts"); err != nil {
			t.Fatal(err)
		}
		if r := v.rawAt("POST", "/txstatus/say", "ts.localhost:"+port, nil, say); r.status != 200 {
			t.Fatalf("ts started, by its label: %s", r)
		}

		// Stopped: answered as any stopped instance; started: served again.
		if err := v.h.StopInstance(ctx, "app"); err != nil {
			t.Fatal(err)
		}
		if r := v.rawAt("GET", "/read", bare, nil, nil); !isErr(r, 404, "ERR_NO_INSTANCE") || !has(r.body, "no instance app here") {
			t.Fatalf("a stopped default instance: %s", r)
		}
		if err := v.h.StartInstance(ctx, "app"); err != nil {
			t.Fatal(err)
		}
		if r := v.rawAt("GET", "/read", bare, nil, nil); r.status != 200 {
			t.Fatalf("started again: %s", r)
		}
	})
}

// K3: a default instance that is missing answers as any missing instance; unset, a request naming no
// instance is answered exactly as before (404 ERR_NO_INSTANCE from the host, a bare /lookup too).
func TestDefaultInstanceUnsetMissing(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		for _, dflt := range []string{"", "ghost"} {
			v := newEnv(t, b, opt{dflt: dflt})
			v.app("app", true)
			_, port, _ := net.SplitHostPort(v.h.Addr().String())
			bare := "127.0.0.1:" + port
			want := "the request names no instance"
			if dflt != "" {
				want = "no instance ghost here"
			}
			for _, host := range []string{bare, "localhost:" + port, "nobody.localhost:" + port} {
				if r := v.rawAt("GET", "/read", host, nil, nil); !isErr(r, 404, "ERR_NO_INSTANCE") || (host == bare && !has(r.body, want)) {
					t.Fatalf("default %q, at %s: %s", dflt, host, r)
				}
			}
			if r := v.rawAt("POST", "/lookup", bare, map[string]string{"Content-Type": "application/json"}, []byte(`{"service":"ls_none"}`)); !isErr(r, 404, "ERR_NO_INSTANCE") {
				t.Fatalf("default %q, a lookup no instance serves: %s", dflt, r)
			}
			if r := v.rawAt("GET", "/read", "app.localhost:"+port, nil, nil); r.status != 200 {
				t.Fatalf("default %q, app by its label: %s", dflt, r)
			}
			v.stop()
		}
	})
}
