package front

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	"github.com/ipld/go-ipld-prime/codec/dagjson"
	"github.com/ipld/go-ipld-prime/node/basicnode"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// factsStore: a front over a store written by hand (no kernel runs: the facts read asks none).
type factsStore struct {
	t *testing.T
	f *Front
	e store.Engine
}

func newFactsStore(t *testing.T, o Options) *factsStore {
	t.Helper()
	ke, err := kernel.NewEngine(enginetest.Backends()[0].New(), fuelwasm.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	e := mem.New()
	p, err := pool.New(pool.Config{Engine: ke, Store: e, Size: 1, Stopped: o.Stopped, Log: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	o.Pool, o.Log = p, quietLog()
	return &factsStore{t, New(o), e}
}

// put: a block of a codec into set.
func (s *factsStore) put(set string, codec uint64, b []byte) cid.Cid {
	s.t.Helper()
	w, err := s.e.Writer(set)
	if err != nil {
		s.t.Fatal(err)
	}
	c, err := cid.Prefix{Version: 1, Codec: codec, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		s.t.Fatal(err)
	}
	if err := w.Put(c.Bytes(), b); err != nil {
		s.t.Fatal(err)
	}
	return c
}

func (s *factsStore) cbor(set string, v any) cid.Cid {
	return s.put(set, cid.DagCBOR, dagcbor.MustEncode(v))
}

// step: one step of set stating facts.
func (s *factsStore) step(set string, facts ...store.StepFactOf) {
	s.t.Helper()
	w, err := s.e.Writer(set)
	if err != nil {
		s.t.Fatal(err)
	}
	th := s.cbor(set, "thread")
	if err := w.Begin(); err != nil {
		s.t.Fatal(err)
	}
	if err := w.Step(store.Step{Thread: th, At: 1, Arrival: map[string]any{"due": nil}, Kernel: th, Facts: facts}); err != nil {
		s.t.Fatal(err)
	}
	if err := w.Commit(); err != nil {
		s.t.Fatal(err)
	}
}

func (s *factsStore) get(target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", target, nil)
	r.Host = "127.0.0.1:1"
	s.f.ServeHTTP(w, r)
	return w
}

// want: a 200 whose body is exactly want.
func (s *factsStore) want(what, target, want string) {
	s.t.Helper()
	w := s.get(target)
	if w.Code != 200 || w.Body.String() != want || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		s.t.Errorf("%s: %s: %d %s %v\nwant %s", what, target, w.Code, w.Body, w.Header(), want)
	}
}

func factRow(name string, tick, i int, record string, id cid.Cid) string {
	return fmt.Sprintf(`{"id":{"/":"%s"},"name":"%s","record":%s,"version":{"i":%d,"tick":%d}}`, id, name, record, i, tick)
}

func list(rows ...string) string { return "[" + strings.Join(rows, ",") + "]" }

// The facts read: by name and by prefix, the records by their formats, one block by its ID; the
// instance named as for any request.
func TestFacts(t *testing.T) {
	stopped := func(h string) bool { return h != "a" && h != "b" }
	s := newFactsStore(t, Options{Facts: true, Stopped: stopped, HostNames: map[string]string{"id.example": "b"}, Default: "a"})
	one, two := s.cbor("a", map[string]any{"v": int64(1)}), s.cbor("a", map[string]any{"v": int64(2)})
	mixed := s.cbor("a", map[string]any{"b": []byte{0, 255, 16}, "l": one, "s": "<é>", "n": nil, "f": 1.5, "x": []any{true, int64(-7)}})
	tx, tree := s.put("a", codecBitcoinTx, []byte("a tx")), s.put("a", cid.GitRaw, []byte("a tree"))
	digest, _ := mh.Encode(make([]byte, 32), mh.SHA2_256)
	zero := cid.NewCidV1(codecBitcoinBlock, digest)
	other, _ := mh.Sum([]byte("elsewhere"), mh.SHA2_256, -1)
	notHeld := cid.NewCidV1(codecBitcoinTx, other)
	s.step("a", store.StepFactOf{Name: "p/y", ID: one}, store.StepFactOf{Name: "p/x", ID: two})
	s.step("a", store.StepFactOf{Name: "p/y", ID: two}, store.StepFactOf{Name: "q/mixed", ID: mixed})
	s.step("a", store.StepFactOf{Name: "c/tx", ID: tx}, store.StepFactOf{Name: "c/tree", ID: tree}, store.StepFactOf{Name: "c/zero", ID: zero}, store.StepFactOf{Name: "c/away", ID: notHeld})
	bOnly := s.cbor("b", "b's own")
	s.step("b", store.StepFactOf{Name: "p/y", ID: bOnly})

	y1, x1, y2 := factRow("p/y", 1, 1, `{"v":1}`, one), factRow("p/x", 1, 2, `{"v":2}`, two), factRow("p/y", 2, 1, `{"v":2}`, two)
	at := "/@a" + FactsPath + "?"
	s.want("one name", at+"name=p/y", list(y1, y2))
	s.want("its latest", at+"name=p/y&latest=true", list(y2))
	s.want("latest=false", at+"name=p/y&latest=false", list(y1, y2))
	s.want("no such name", at+"name=p/", "[]")
	s.want("a prefix", at+"prefix=p/", list(y1, x1, y2))
	s.want("a page", at+"prefix=p/&limit=2", list(y1, x1))
	s.want("the next page", at+"prefix=p/&limit=2&after=1.2", list(y2))
	s.want("past the last", at+"prefix=p/&after=2.1", "[]")
	s.want("the latest of a prefix", at+"prefix=p/&latest=true", list(x1, y2))
	s.want("numbers past int64", at+"prefix=p/&limit=99999999999999999999&after=-99999999999999999999.0", list(y1, x1, y2))
	s.want("a parameter not known", at+"name=p/y&latest=true&x=1", list(y2))

	// Bytes and a link, there and back.
	s.want("a record of every kind", at+"name=q/mixed", list(factRow("q/mixed", 2, 2, `{"b":{"/":{"bytes":"AP8Q"}},"f":1.5,"l":{"/":"`+one.String()+`"},"n":null,"s":"<é>","x":[true,-7]}`, mixed)))
	nb := basicnode.Prototype.Any.NewBuilder()
	if err := dagjson.Decode(nb, s.get(at+"id="+mixed.String()).Body); err != nil {
		t.Fatal(err)
	}
	r0, err := nb.Build().LookupByIndex(0)
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := r0.LookupByString("record")
	b, _ := rec.LookupByString("b")
	l, _ := rec.LookupByString("l")
	if x, err := b.AsBytes(); err != nil || string(x) != "\x00\xff\x10" {
		t.Errorf("the bytes back: %x %v", x, err)
	}
	if x, err := l.AsLink(); err != nil || x.String() != one.String() {
		t.Errorf("the link back: %v %v", x, err)
	}

	// The other formats, as contentOf.
	s.want("formats", at+"prefix=c/", list(factRow("c/tx", 3, 1, `{"/":{"bytes":"YSB0eA"}}`, tx), factRow("c/tree", 3, 2, "null", tree), factRow("c/zero", 3, 3, "null", zero), factRow("c/away", 3, 4, "null", notHeld)))

	// A block by its ID: one this instance holds only.
	s.want("a dag-cbor block", at+"id="+one.String(), `[{"id":{"/":"`+one.String()+`"},"record":{"v":1}}]`)
	s.want("another block: its bytes", at+"id="+tree.String(), `[{"id":{"/":"`+tree.String()+`"},"record":{"/":{"bytes":"YSB0cmVl"}}}]`)
	s.want("another instance's", at+"id="+bOnly.String(), "[]")
	s.want("not held", at+"id="+notHeld.String(), "[]")

	// The instance, as any request names it.
	s.want("the default instance", FactsPath+"?name=p/x", list(x1))
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", FactsPath+"?name=p/y", nil)
	r.Host = "id.example"
	s.f.ServeHTTP(w, r)
	if want := list(factRow("p/y", 1, 1, `"b's own"`, bOnly)); w.Body.String() != want {
		t.Errorf("by host name: %d %s", w.Code, w.Body)
	}
	if w := s.get("/@nobody" + FactsPath + "?name=p/y"); w.Code != 404 || !strings.Contains(w.Body.String(), "ERR_NO_INSTANCE") {
		t.Errorf("no such instance, or stopped: %d %s", w.Code, w.Body)
	}
}

// A bad query: 400 with the kernel's words, whatever is wrong with it.
func TestFactsBadQuery(t *testing.T) {
	s := newFactsStore(t, Options{Facts: true, Stopped: func(string) bool { return false }})
	c := s.cbor("a", "x")
	s.step("a", store.StepFactOf{Name: "p", ID: c})
	for _, q := range []string{
		"", "limit=1", "name=p&prefix=p", "name=p&id=" + c.String(), "name=p&name=q", "name=%ff", "name=%zz",
		"name=p&source=b", "name=p&source=",
		"name=p&after=1", "name=p&after=", "name=p&after=1.", "name=p&after=.1", "name=p&after=a.b", "name=p&after=1.2.3",
		"name=p&limit=0", "name=p&limit=-1", "name=p&limit=x", "name=p&limit=", "name=p&limit=1.5",
		"name=p&latest=1", "name=p&latest=", "name=p&latest=yes",
		"id=", "id=x",
	} {
		w := s.get("/@a" + FactsPath + "?" + q)
		var e errorBody
		if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil || w.Code != 400 || e.Code != "ERR_BAD_REQUEST" || e.Description != factsWant {
			t.Errorf("%q: %d %s", q, w.Code, w.Body)
		}
	}
}

// Off (Options.Facts false), or not its request (another method, another path): never the host's
// answer. These go on toward the kernel; the store holds none here, so the host's failure or the
// kernel's refusal follows: what matters is that no facts were answered.
func TestFactsNotServed(t *testing.T) {
	for _, on := range []bool{false, true} {
		s := newFactsStore(t, Options{Facts: on, Stopped: func(string) bool { return false }})
		s.step("a", store.StepFactOf{Name: "p", ID: s.cbor("a", "the record")})
		for _, c := range []struct{ method, path string }{
			{"GET", FactsPath}, {"POST", FactsPath}, {"HEAD", FactsPath}, {"GET", FactsPath + "/"}, {"GET", FactsPath + "x"}, {"GET", "/x" + FactsPath},
		} {
			w := httptest.NewRecorder()
			s.f.ServeHTTP(w, httptest.NewRequest(c.method, "/@a"+c.path+"?name=p", nil))
			served := strings.Contains(w.Body.String(), "the record")
			if want := on && c.method == "GET" && c.path == FactsPath; served != want {
				t.Errorf("on %v, %s %s: %d %s", on, c.method, c.path, w.Code, w.Body)
			}
		}
	}
}

// The records DAG-JSON does not carry as they are: an integer past int64 fails the read (the codec
// writes none; the log names the fact); a whole float reads as an integer; a map with the one key "/"
// is written as it is, which a DAG-JSON reader may take for a link or bytes, or refuse.
func TestFactsOddRecords(t *testing.T) {
	s := newFactsStore(t, Options{Facts: true, Stopped: func(string) bool { return false }})
	var logged strings.Builder
	s.f.log = slog.New(slog.NewTextHandler(&logged, nil))
	some := s.cbor("a", "x").String()
	for i, c := range []struct {
		what   string
		cbor   []byte
		record string // "": the read fails
		back   string // a DAG-JSON reader's: the kind it reads the record as; "": refused
	}{
		{"the largest int64", dagcbor.MustEncode(int64(1<<63 - 1)), "9223372036854775807", "int"},
		{"the least int64", dagcbor.MustEncode(int64(-1 << 63)), "-9223372036854775808", "int"},
		{"past int64", dagcbor.MustEncode(uint64(1 << 63)), "", ""},
		{"the largest uint64", dagcbor.MustEncode(^uint64(0)), "", ""},
		{"below int64", []byte{0x3b, 0x80, 0, 0, 0, 0, 0, 0, 0}, "", ""},
		{"a whole float", dagcbor.MustEncode(2.0), "2", "int"},
		{"a / key, a number", dagcbor.MustEncode(map[string]any{"/": int64(1)}), `{"/":1}`, "map"},
		{"a / key, text", dagcbor.MustEncode(map[string]any{"/": "x"}), `{"/":"x"}`, ""},
		{"a / key, an ID as text", dagcbor.MustEncode(map[string]any{"/": some}), `{"/":"` + some + `"}`, "link"},
		{"a / key, a bytes map", dagcbor.MustEncode(map[string]any{"/": map[string]any{"bytes": "AA"}}), `{"/":{"bytes":"AA"}}`, "bytes"},
		{"a / key beside another", dagcbor.MustEncode(map[string]any{"/": "x", "a": int64(1)}), `{"/":"x","a":1}`, "map"},
	} {
		name := fmt.Sprintf("odd/%d", i)
		id := s.put("a", cid.DagCBOR, c.cbor)
		s.step("a", store.StepFactOf{Name: name, ID: id})
		target := "/@a" + FactsPath + "?name=" + name
		if c.record == "" {
			logged.Reset()
			if w := s.get(target); w.Code != 500 || !strings.Contains(w.Body.String(), "the facts read failed") || !strings.Contains(logged.String(), "the fact "+name+" at ") {
				t.Errorf("%s: %d %s; logged %s", c.what, w.Code, w.Body, logged.String())
			}
			continue
		}
		s.want(c.what, target, list(factRow(name, i+1, 1, c.record, id)))
		nb, kind := basicnode.Prototype.Any.NewBuilder(), ""
		if err := dagjson.Decode(nb, s.get(target).Body); err == nil {
			r, _ := nb.Build().LookupByIndex(0)
			rec, _ := r.LookupByString("record")
			kind = rec.Kind().String()
		}
		if kind != c.back {
			t.Errorf("%s: read back as %q, want %q", c.what, kind, c.back)
		}
	}
}
