package slice

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// over: method path (with X-Topics topics when given) through client, a libp2phttp client to another
// node's front; the answer, or the error.
func over(client *http.Client, method, path, topics string, body []byte) (reply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if topics != "" {
		req.Header.Set("X-Topics", topics)
	}
	resp, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, typ: resp.Header.Get("Content-Type"), body: b}, err
}

// H3: two hosts on loopback; host b's product code sends ordinary HTTP requests to host a's node
// over libp2phttp: a read is answered as a's own listener answers it, a submit is taken by a's
// instance (BRC-22 STEAK, its verdict at a), a handle a's node does not carry is 404, and once host
// a is stopped a request fails at once.
func TestFrontOverLibp2p(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		hs := network(t, b, 2)
		a, bb := hs[0], hs[1]
		ai, ok := a.p.AddrInfo("ov")
		if !ok {
			t.Fatal("no node at a")
		}
		client, err := bb.p.Client("ov", ai)
		if err != nil {
			t.Fatal(err)
		}

		// A read, answered as over a's own listener.
		const read = "/@ov/overlay/listTopicManagers"
		r, err := over(client, http.MethodGet, read, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if own := a.get(read); r.status != 200 || own.status != 200 || !bytes.Equal(r.body, own.body) {
			t.Fatalf("over libp2p %s, at a's listener %s", r, own)
		}

		// A request: a submit taken by a's instance.
		f := fundAll(t, hs, 2)
		tx := a.token(f, 0)
		r, err = over(client, http.MethodPost, "/@ov/overlay/submit", "tm_demo", a.beef(tx))
		if err != nil {
			t.Fatal(err)
		}
		if r.status != 200 || !strings.Contains(string(r.body), "tm_demo") {
			t.Fatalf("submit over libp2p: %s", r)
		}
		if v, _ := a.verdict("ov", tx); v != "admitted" {
			t.Fatalf("a's verdict: %q", v)
		}

		// A handle a's node does not carry; a path that names none.
		for _, p := range []string{"/@nobody/overlay/listTopicManagers", "/overlay/listTopicManagers"} {
			r, err := over(client, http.MethodGet, p, "", nil)
			if err != nil || r.status != http.StatusNotFound || !strings.Contains(string(r.body), `"code":"ERR_NO_INSTANCE"`) {
				t.Fatalf("%s: %s %v", p, r, err)
			}
		}
		// A stopped instance there: the front's own 404.
		if err := a.h.StopInstance(context.Background(), "ov"); err != nil {
			t.Fatal(err)
		}
		if r, err := over(client, http.MethodGet, read, "", nil); err != nil || r.status != http.StatusNotFound {
			t.Fatalf("a stopped instance over libp2p: %s %v", r, err)
		}
		if err := a.h.StartInstance(context.Background(), "ov"); err != nil {
			t.Fatal(err)
		}

		// Host a stopped: a request fails at once.
		a.p.Close()
		a.stop()
		t0 := time.Now()
		if r, err := over(client, http.MethodGet, read, "", nil); err == nil {
			t.Fatalf("host a stopped, answered: %s", r)
		}
		if d := time.Since(t0); d > 5*time.Second {
			t.Fatalf("host a stopped: the errors took %s", d)
		}
	})
}
