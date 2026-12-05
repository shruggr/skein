package slice

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// A bare-host BRC-22 /submit and BRC-24 /lookup routed by topic (BUILD-host H2): the instance whose
// app's registration fact serves the topic (or lookup service) answers, exactly as at its own path.

// bare: POST path (at the bare host: an IP host name names no instance), with X-Topics when given.
func (e *env) bare(path, topics, typ string, body []byte) reply {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.base+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", typ)
	if topics != "" {
		req.Header.Set("X-Topics", topics)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, typ: resp.Header.Get("Content-Type"), body: b}
}

// setUpWith: instance h made from the overlay image, claimed by the env's root, regs registered.
func (e *env) setUpWith(h string, regs ...apptest.Registration) {
	e.t.Helper()
	if _, err := e.h.Maker().Create(context.Background(), h, e.ovImage); err != nil {
		e.t.Fatal(err)
	}
	if err := apptest.SetUp(context.Background(), e.root, e.identity(h), serveTo(e.h, h), regs); err != nil {
		e.t.Fatal(err)
	}
}

func isCode(r reply, status int, code string) bool {
	return r.status == status && strings.Contains(string(r.body), `"code":"`+code+`"`)
}

// H2: two overlay instances, each serving its own topic (ov1 tm_demo and the lookup ls_demo, ov2
// tm_chain_demo): a bare-host submit goes to each by its X-Topics (a comma list or a JSON array), and
// its BRC-22 STEAK answer is the instance's own; a bare lookup by its service. A topic no instance
// serves: 404; names of two instances, or one with a stray name: 400; a topic two instances serve:
// 400. A deregistered topic, and a stopped instance's, are not routed (404); started again, it is.
func TestBareHostRoutes(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{})
		e.setUpWith("ov1", apptest.DemoRegistrations[0], apptest.DemoRegistrations[2])
		e.setUpWith("ov2", apptest.DemoRegistrations[1])
		const octet = "application/octet-stream"
		f := e.fund(6)

		t1 := e.token(f, 0)
		var r reply
		eventually(t, time.Minute, "tm_demo routed", func() bool {
			r = e.bare("/submit", "tm_demo", octet, e.beef(t1))
			return r.status == 200
		})
		if v, _ := e.verdict("ov1", t1); v != "admitted" {
			t.Fatalf("ov1's verdict on t1: %q (%s)", v, r)
		}
		if v, _ := e.verdict("ov2", t1); v != "" {
			t.Fatalf("t1 reached ov2: %q", v)
		}
		// The answer is the instance's own: the same request at its path answers the same.
		if own := e.bare("/@ov1/overlay/submit", "tm_demo", octet, e.beef(t1)); own.status != 200 || !bytes.Equal(own.body, r.body) {
			t.Fatalf("bare %s, at its path %s", r, own)
		}
		var steak map[string]any
		if err := json.Unmarshal(r.body, &steak); err != nil || steak["tm_demo"] == nil {
			t.Fatalf("not a STEAK naming tm_demo: %s", r)
		}

		t2 := e.token(f, 1)
		eventually(t, time.Minute, "tm_chain_demo routed", func() bool {
			return e.bare("/submit", `["tm_chain_demo"]`, octet, e.beef(t2)).status == 200
		})
		if v, _ := e.verdict("ov2", t2); v != "admitted" {
			t.Fatalf("ov2's verdict on t2: %q", v)
		}

		// A lookup by its service.
		q, _ := json.Marshal(map[string]any{"service": "ls_demo", "query": map[string]any{"txid": hexID(t1), "outputIndex": 0, "topic": "tm_demo"}})
		lk := e.bare("/lookup", "", "application/json", q)
		own := e.bare("/@ov1/overlay/lookup", "", "application/json", q)
		if lk.status != 200 || len(lookupOf(t, lk)) != 1 || lk.status != own.status || !bytes.Equal(lk.body, own.body) {
			t.Fatalf("bare lookup %s, at its path %s", lk, own)
		}
		t.Logf("the lookup's answer, bare and at its path: %s", lk)

		t3 := e.token(f, 2)
		for _, c := range []struct {
			topics string
			status int
			code   string
		}{
			{"tm_none", 404, "ERR_NO_INSTANCE"},
			{"", 404, "ERR_NO_INSTANCE"},
			{"tm_demo,tm_chain_demo", 400, "ERR_BAD_REQUEST"},
			{"tm_demo, tm_none", 400, "ERR_BAD_REQUEST"},
		} {
			if r := e.bare("/submit", c.topics, octet, e.beef(t3)); !isCode(r, c.status, c.code) {
				t.Fatalf("X-Topics %q: %s", c.topics, r)
			}
		}
		if r := e.bare("/lookup", "", "application/json", []byte(`{"service":"ls_none"}`)); !isCode(r, 404, "ERR_NO_INSTANCE") {
			t.Fatalf("an unknown lookup service: %s", r)
		}

		// A topic two instances serve.
		e.setUpWith("ov3", apptest.DemoRegistrations[1])
		eventually(t, time.Minute, "two instances take tm_chain_demo", func() bool {
			return isCode(e.bare("/submit", "tm_chain_demo", octet, e.beef(t3)), 400, "ERR_BAD_REQUEST")
		})
		// Deregistered at ov3 and ov2: not routed.
		for _, h := range []string{"ov3", "ov2"} {
			if r := e.signedTo(h, "/overlay/deregister", map[string]any{"topic": "tm_chain_demo"}); r.status != 200 {
				t.Fatalf("deregister: %s", r)
			}
		}
		eventually(t, time.Minute, "tm_chain_demo not routed", func() bool {
			return isCode(e.bare("/submit", "tm_chain_demo", octet, e.beef(t3)), 404, "ERR_NO_INSTANCE")
		})

		// A stopped instance's topic: not routed; started, routed again.
		if err := e.h.StopInstance(context.Background(), "ov1"); err != nil {
			t.Fatal(err)
		}
		t4 := e.token(f, 3)
		eventually(t, time.Minute, "a stopped instance's topic not routed", func() bool {
			return isCode(e.bare("/submit", "tm_demo", octet, e.beef(t4)), 404, "ERR_NO_INSTANCE")
		})
		if err := e.h.StartInstance(context.Background(), "ov1"); err != nil {
			t.Fatal(err)
		}
		eventually(t, time.Minute, "routed again after the start", func() bool {
			return e.bare("/submit", "tm_demo", octet, e.beef(t4)).status == 200
		})
		// The routes are read again at a restart.
		e.stop()
		e.start()
		if r := e.bare("/lookup", "", "application/json", q); r.status != lk.status || !bytes.Equal(r.body, lk.body) {
			t.Fatalf("after a restart: %s", r)
		}
	})
}
