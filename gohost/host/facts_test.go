package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	ipldcbor "github.com/ipld/go-ipld-prime/codec/dagcbor"
	"github.com/ipld/go-ipld-prime/codec/dagjson"
	"github.com/ipld/go-ipld-prime/node/basicnode"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// factsApp: the test app's instance h, running, with a read row that asks the kernel's own `facts`
// (/seen: the query its dag-cbor body), a request row that states facts (/ping), and a read row of its
// own at the host's path.
func (v *env) factsApp(h string) {
	t := v.t
	t.Helper()
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	rows := []any{
		map[string]any{"kind": "read", "path": "/seen", "role": "anyone", "handler": "next.main.srcevents"},
		map[string]any{"kind": "read", "path": front.FactsPath, "role": "anyone", "handler": "next.main.read"},
		map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	}
	im := imagetest.MustBuild(t, imagetest.Spec{Rows: rows, Apps: []imagetest.App{imagetest.Next(wasm)}, Identity: v.identity(h), Handle: h})
	v.h.setRunning(h, true, nil)
	out, err := v.h.Pool().Image(context.Background(), h, im.Kernel, im.Given, im.Input, time.Unix(1, 0))
	if err != nil || !out.Wrote {
		t.Fatalf("%s not made: %+v %v", h, out, err)
	}
	v.h.setRunning(h, false, nil)
	if err := v.h.StartInstance(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	v.started = append(v.started, h)
}

// seen: the kernel's own answer to a `facts` query, its rows in DAG-JSON, or its refusal's text.
func (v *env) seen(h string, q map[string]any) (rows, refused string) {
	v.t.Helper()
	r, err := v.do(context.Background(), "GET", "/@"+h+"/seen", dagcbor.MustEncode(q), nil)
	if err != nil || r.status != 200 {
		v.t.Fatalf("/seen %v: %s %v", q, r, err)
	}
	nb := basicnode.Prototype.Any.NewBuilder()
	if err := ipldcbor.Decode(nb, bytes.NewReader(r.body)); err != nil {
		v.t.Fatal(err)
	}
	n := nb.Build()
	if e, err := n.LookupByString("error"); err == nil {
		s, _ := e.AsString()
		return "", s
	}
	rs, err := n.LookupByString("rows")
	if err != nil {
		v.t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dagjson.Encode(rs, &out); err != nil {
		v.t.Fatal(err)
	}
	return out.String(), ""
}

func (v *env) facts(h, query string) reply {
	v.t.Helper()
	return v.get("/@" + h + front.FactsPath + "?" + query)
}

// The facts read on a host that serves it: what the kernel's own `facts` answers, byte for byte, and its
// refusals; a step's stored request by its ID; a file tree; no step made; a stopped instance.
func TestHostFacts(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{facts: true})
		v.factsApp("a")
		v.factsApp("z")
		for i := 0; i < 3; i++ {
			if r := v.post("/@a/ping", []byte(fmt.Sprintf("ping %d", i))); r.status != 200 {
				t.Fatalf("/ping: %s", r)
			}
		}
		v.settled()
		tip := v.tipOf("a")
		var pings []store.FactAt
		if err := v.h.Pool().View(context.Background(), "a", func(s store.View) error {
			pings = versionsOf(t, s, "next/ping")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if len(pings) != 3 {
			t.Fatalf("next/ping: %v", pings)
		}
		after := map[string]any{"tick": pings[0].Tick, "i": pings[0].I}
		afterText := fmt.Sprintf("&after=%d.%d", pings[0].Tick, pings[0].I)
		for _, c := range []struct {
			query string
			q     map[string]any
		}{
			{"name=next/ping", map[string]any{"name": "next/ping"}},
			{"name=next/ping&latest=true", map[string]any{"name": "next/ping", "latest": true}},
			{"name=next/ping&limit=2", map[string]any{"name": "next/ping", "limit": 2}},
			{"name=next/ping" + afterText, map[string]any{"name": "next/ping", "after": after}},
			{"name=next/ping&limit=1" + afterText, map[string]any{"name": "next/ping", "after": after, "limit": 1}},
			{"name=next/ping&latest=true" + afterText, map[string]any{"name": "next/ping", "after": after, "latest": true}},
			{"prefix=next/", map[string]any{"prefix": "next/"}},
			{"prefix=kernel/head/", map[string]any{"prefix": "kernel/head/"}}, // file trees: null
			{"prefix=kernel/route", map[string]any{"prefix": "kernel/route"}},
			{"prefix=kernel/route&limit=2", map[string]any{"prefix": "kernel/route", "limit": 2}},
			{"name=nothing", map[string]any{"name": "nothing"}},
		} {
			want, no := v.seen("a", c.q)
			if r := v.facts("a", c.query); no != "" || r.status != 200 || string(r.body) != want {
				t.Errorf("%s: %s\nthe kernel: %s%s", c.query, r, want, no)
			}
		}
		if r := v.facts("a", "prefix=kernel/head/"); !has(r.body, `"record":null`) {
			t.Errorf("no file tree among the heads: %s", r)
		}
		for _, c := range []struct {
			query string
			q     map[string]any
		}{
			{"", map[string]any{}},
			{"name=a&prefix=a", map[string]any{"name": "a", "prefix": "a"}},
			{"name=a&source=z", map[string]any{"name": "a", "source": "z"}},
			{"name=a&after=x", map[string]any{"name": "a", "after": "x"}},
			{"name=a&limit=0", map[string]any{"name": "a", "limit": 0}},
			{"name=a&latest=x", map[string]any{"name": "a", "latest": "x"}},
		} {
			_, want := v.seen("a", c.q)
			var e struct{ Description string }
			r := v.facts("a", c.query)
			if json.Unmarshal(r.body, &e); !isErr(r, 400, "ERR_BAD_REQUEST") || want == "" || e.Description != want {
				t.Errorf("%q: %s, the kernel: %s", c.query, r, want)
			}
		}

		// A step as stored holds links: its request is followed by `id`, its body the bytes sent; not at
		// another instance.
		type link struct {
			ID string `json:"/"`
		}
		var steps []struct {
			Record struct {
				Arrival struct{ Request *link }
			}
		}
		r := v.facts("a", "name=kernel/step")
		if err := json.Unmarshal(r.body, &steps); err != nil {
			t.Fatalf("the steps: %s: %v", r, err)
		}
		found := false
		for _, s := range steps {
			if s.Record.Arrival.Request == nil {
				continue
			}
			id := url.QueryEscape(s.Record.Arrival.Request.ID)
			r := v.facts("a", "id="+id)
			if r.status != 200 {
				t.Fatalf("the request %s: %s", id, r)
			}
			if has(r.body, `"path":"/@a/ping"`, `{"/":{"bytes":"cGluZyAw"}}`) { // "ping 0"
				found = true
				if r := v.facts("z", "id="+id); r.status != 200 || string(r.body) != "[]" {
					t.Errorf("a's request at z: %s", r)
				}
			}
		}
		if !found {
			t.Error("no step's request is the first ping's")
		}
		if now := v.tipOf("a"); now != tip {
			t.Errorf("reading made a step: %v, was %v", now, tip)
		}

		// Stopped: as any request to it; started again: its rows.
		own := v.facts("a", "prefix=next/")
		if err := v.h.StopInstance(context.Background(), "a"); err != nil {
			t.Fatal(err)
		}
		if r := v.facts("a", "prefix=next/"); !isErr(r, 404, "ERR_NO_INSTANCE") {
			t.Errorf("stopped: %s", r)
		}
		if err := v.h.StartInstance(context.Background(), "a"); err != nil {
			t.Fatal(err)
		}
		if r := v.facts("a", "prefix=next/"); r.status != 200 || !bytes.Equal(r.body, own.body) {
			t.Errorf("started again: %s, was %s", r, own)
		}
	})
}

// Off (the default): the path is the instance's, its own row there answers; on: the host's, a GET's
// only.
func TestHostFactsOff(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		for _, on := range []bool{false, true} {
			v := newEnv(t, b, opt{facts: on})
			v.factsApp("a")
			r := v.facts("a", "name=next/ping")
			m, err := dagcbor.Map(r.body)
			own := err == nil && m["read"] == front.FactsPath
			if r.status != 200 || own == on || on && string(r.body) != "[]" {
				t.Errorf("on %v: %s", on, r)
			}
			if r := v.rawAt("GET", "/@a"+front.FactsPath+"/x", v.h.Addr().String(), nil, nil); !isErr(r, 404, "ERR_NOT_FOUND") {
				t.Errorf("on %v, a longer path: %s", on, r)
			}
		}
	})
}

// Reads while steps commit: each answer is of one moment — the steps without a gap, and every step's
// facts there with it.
func TestHostFactsWhileCommitting(t *testing.T) {
	v := newEnv(t, enginetest.Backends()[0], opt{facts: true})
	v.factsApp("a")
	done := make(chan error, 1)
	go func() {
		done <- func() error {
			for i := 0; i < 40; i++ {
				resp, err := http.Post(v.base+"/@a/ping", "text/plain", strings.NewReader(fmt.Sprint("n", i)))
				if err != nil {
					return err
				}
				resp.Body.Close()
				if resp.StatusCode != 200 {
					return errors.New(resp.Status)
				}
			}
			return nil
		}()
	}()
	for reads, writing := 0, true; writing || reads < 2; reads++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			writing = false
		default:
		}
		r := v.facts("a", "prefix=")
		var rows []struct {
			Name    string
			Version struct{ Tick, I int64 }
			Record  json.RawMessage
			ID      struct {
				ID string `json:"/"`
			}
		}
		if err := json.Unmarshal(r.body, &rows); err != nil || r.status != 200 {
			t.Fatalf("%d %v", r.status, err)
		}
		held := map[string]bool{}
		for _, x := range rows {
			held[fmt.Sprintf("%s@%d.%d", x.Name, x.Version.Tick, x.Version.I)] = true
		}
		tick := int64(0)
		for _, x := range rows {
			if x.Name != store.StepFact {
				continue
			}
			if tick++; x.Version.Tick != tick {
				t.Fatalf("the step %d follows %d", x.Version.Tick, tick-1)
			}
			var st struct {
				Facts []struct{ Name string }
			}
			if err := json.Unmarshal(x.Record, &st); err != nil {
				t.Fatal(err)
			}
			for i, f := range st.Facts {
				if !held[fmt.Sprintf("%s@%d.%d", f.Name, tick, i+1)] {
					t.Fatalf("step %d is there, its fact %s is not", tick, f.Name)
				}
			}
			if _, err := cid.Decode(x.ID.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	v.settled()
}
