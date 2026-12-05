package host

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// isErr: r answers status with the error code.
func isErr(r reply, status int, code string) bool {
	return r.status == status && has(r.body, `"code":"`+code+`"`)
}

// within: f true within a minute (polled), else the test fails with what.
func within(t testing.TB, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); !f(); {
		if time.Now().After(end) {
			t.Fatalf("not within 1m: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// BUILD-host-2 K3: the default instance (Config.DefaultInstance; the released SKEIN_ROOT_INSTANCE). A request
// whose path and host name name no instance — at the bare origin (an IP, `localhost`) or at a host
// name whose first label names no running instance — is the default instance's, its path as sent. A
// `/@<handle>` path, an exact host name of the table and a first label naming a running instance keep
// their own instance. The order against the bare-host topic routing (H2) is the released router's
// (skein v0.9.1 router.ts:2032-2061): a bare POST /submit or /lookup goes by its names first; when no
// name maps, to the default instance; a routing problem (400) stays the answer. A stopped or missing default
// instance answers as any stopped or missing instance (404 ERR_NO_INSTANCE). A signed (BRC-104)
// request at the bare origin shakes hands with the default instance and verifies at its kernel: the path
// the client signed is the path logged. Unset: exactly as before.
func TestDefaultInstance(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{dflt: "app", hostNames: map[string]string{"id.localhost": "gone"}})
		v.app("app", true)
		v.overlay("ov")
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
		if r := v.rawAt("GET", "/overlay/listTopicManagers", "ov.localhost:"+port, nil, nil); r.status != 200 {
			t.Fatalf("ov by its label: %s", r)
		}
		if r := v.rawAt("GET", "/read", "id.localhost:"+port, nil, nil); !isErr(r, 404, "ERR_NO_INSTANCE") || !has(r.body, "no instance gone here") {
			t.Fatalf("a table name of a missing instance: %s", r)
		}

		// The order: the topic routing first. ls_demo is ov's: routed there, byte-equal to its own path.
		q, _ := json.Marshal(map[string]any{"service": "ls_demo", "query": map[string]any{"topic": "tm_demo"}})
		ovOwn := v.rawAt("POST", "/@ov/overlay/lookup", bare, map[string]string{"Content-Type": "application/json"}, q)
		if ovOwn.status == 404 {
			t.Fatalf("ov's own lookup: %s", ovOwn)
		}
		within(t, "ls_demo routed to ov", func() bool {
			r := v.rawAt("POST", "/lookup", bare, map[string]string{"Content-Type": "application/json"}, q)
			return r.status == ovOwn.status && bytes.Equal(r.body, ovOwn.body)
		})
		// No name maps: the default instance (the test app has no /lookup row: the KERNEL's 404, not the host's).
		appLog := len(v.logged("app"))
		if r := v.rawAt("POST", "/lookup", bare, map[string]string{"Content-Type": "application/json"}, []byte(`{"service":"ls_none"}`)); !isErr(r, 404, "ERR_NOT_FOUND") || !has(r.body, "no row for this path") {
			t.Fatalf("a lookup no instance serves, with a default instance: %s", r)
		}
		if r := v.rawAt("POST", "/submit", bare, map[string]string{"X-Topics": "tm_none"}, []byte("x")); isErr(r, 404, "ERR_NO_INSTANCE") || r.status == 200 {
			t.Fatalf("a submit no instance serves, with a default instance: %s", r)
		}
		// A routing problem stays the answer (a name beside one that maps).
		if r := v.rawAt("POST", "/submit", bare, map[string]string{"X-Topics": "tm_demo, tm_none"}, []byte("x")); !isErr(r, 400, "ERR_BAD_REQUEST") {
			t.Fatalf("a stray name: %s", r)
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
		if err := v.h.StopInstance(ctx, "ov"); err != nil {
			t.Fatal(err)
		}
		if r := v.rawAt("GET", "/read", "ov.localhost:"+port, nil, nil); r.status != 200 || !bytes.Equal(r.body, own.body) {
			t.Fatalf("a stopped instance's label: %s", r)
		}
		if err := v.h.StartInstance(ctx, "ov"); err != nil {
			t.Fatal(err)
		}
		if r := v.rawAt("GET", "/overlay/listTopicManagers", "ov.localhost:"+port, nil, nil); r.status != 200 {
			t.Fatalf("ov started, by its label: %s", r)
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
// instance is answered exactly as before (404 ERR_NO_INSTANCE from the host, the bare routes' 404).
func TestDefaultInstanceUnsetMissing(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		for _, dflt := range []string{"", "ghost"} {
			v := newEnv(t, b, opt{noNode: true, dflt: dflt})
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
