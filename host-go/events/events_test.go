package events

import (
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/index"
)

// The meeting (I.11/I.12): the streams are the instance manager's followers.
var _ host.Followers = (*Streams)(nil)

// events.ts against Go (fixtures/front-vectors.ts → testdata/events/events.json; dagjson-vectors.ts).

func load(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/fixtures/front-vectors.ts)", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

type qV struct {
	Name   string
	Prefix bool
	After  *struct {
		S, I   int64
		Thread string
	}
	Limit  int
	Latest bool
}

func TestQueries(t *testing.T) {
	var v struct {
		Queries []struct {
			Route, Query string
			Last         *string
			Path         map[string]any
			Q            map[string]any
		}
		Places []struct {
			ID    string
			Place *struct {
				S, I       int64
				Thread, ID string
			}
		}
	}
	load(t, "../testdata/events/events.json", &v)
	for _, c := range v.Queries {
		name, prefix, problem, ok := Path(c.Route)
		var gotPath map[string]any
		if ok {
			if problem != "" {
				gotPath = map[string]any{"problem": problem}
			} else {
				gotPath = map[string]any{"name": name, "prefix": prefix}
			}
		}
		if !reflect.DeepEqual(gotPath, c.Path) {
			t.Errorf("eventsPath(%q) = %v, Node %v", c.Route, gotPath, c.Path)
		}
		params, _ := url.ParseQuery("")
		params = url.Values{}
		for _, kv := range strings.Split(c.Query, "&") {
			if kv == "" {
				continue
			}
			k, val, _ := strings.Cut(kv, "=")
			params[k] = append(params[k], val)
		}
		last := ""
		if c.Last != nil {
			last = *c.Last
		}
		q, problem, ok := Query(c.Route, params, last)
		var got map[string]any
		if ok {
			if problem != "" {
				got = map[string]any{"problem": problem}
			} else {
				var after any
				if q.After != nil {
					after = map[string]any{"s": float64(q.After.S), "i": float64(q.After.I), "thread": hex.EncodeToString(q.After.Thread)}
				}
				limit := float64(q.Limit)
				if c.Q != nil && c.Q["limit"] == 1e20 && q.Limit > 1<<53 { // Number("99999999999999999999") vs past any index: both no bound
					limit = 1e20
				}
				got = map[string]any{"name": q.Name, "prefix": q.Prefix, "after": after, "limit": limit, "latest": q.Latest}
			}
		}
		if !reflect.DeepEqual(got, c.Q) {
			t.Errorf("eventsQuery(%q, %q, %v) = %v, Node %v", c.Route, c.Query, c.Last, got, c.Q)
		}
	}
	for _, c := range v.Places {
		p, ok := PlaceOf(c.ID)
		if (c.Place == nil) != !ok {
			t.Errorf("placeOf(%q): %v, Node %v", c.ID, ok, c.Place)
			continue
		}
		if ok && (p.S != c.Place.S || p.I != c.Place.I || hex.EncodeToString(p.Thread) != c.Place.Thread || IDOf(p) != c.Place.ID) {
			t.Errorf("placeOf(%q) = %+v %s, Node %+v", c.ID, p, IDOf(p), *c.Place)
		}
	}
	t.Logf("%d path/query cases and %d places equal", len(v.Queries), len(v.Places))
}

// TestStreams: front-vectors.ts's EventStreams script, the same steps.
func TestStreams(t *testing.T) {
	var v struct {
		Script []string
		Read   struct{ CID, Record string }
	}
	load(t, "../testdata/events/events.json", &v)
	thread, _ := cbor.Parse(v.Read.CID)
	recBytes, _ := hex.DecodeString(v.Read.Record)
	s := NewStreams(func(handle string, q index.EventsQuery) ([]Delivered, error) {
		d, err := Deliver(index.EventRow{Name: "amm/price/a", Place: index.Place{S: 4, I: 0, Thread: thread}, Record: thread}, recBytes)
		return []Delivered{d}, err
	})
	var got []string
	rec := func(event string, value int64, app string) map[string]any {
		return map[string]any{"kind": "event", "event": event, "app": app, "value": value}
	}
	at := func(s int64, i int64) host.Place { return host.Place{S: s, I: i, Thread: thread} }
	// the first subscribe's read runs while two events come (Node: both emitted before the read's promise settles)
	var forget1 func()
	s.read = func(handle string, q index.EventsQuery) ([]Delivered, error) {
		s.Emitted("x", rec("amm/price/a", 1, "amm"), at(5, 0))
		s.Emitted("x", rec("amm/price/a", 0, "amm"), at(4, 0))
		d, err := Deliver(index.EventRow{Name: "amm/price/a", Place: index.Place(at(4, 0))}, recBytes)
		return []Delivered{d}, err
	}
	forget1, err := s.Subscribe("x", index.EventsQuery{Name: "amm/price/", Prefix: true}, func(d Delivered) { got = append(got, "1 "+SSE(d)) }, func() { got = append(got, "1 end") })
	if err != nil {
		t.Fatal(err)
	}
	s.read = func(handle string, q index.EventsQuery) ([]Delivered, error) {
		d, err := Deliver(index.EventRow{Name: "amm/price/a", Place: index.Place(at(4, 0))}, recBytes)
		return []Delivered{d}, err
	}
	forget2, _ := s.Subscribe("x", index.EventsQuery{Name: "amm/volume/a"}, func(d Delivered) { got = append(got, "2 "+SSE(d)) }, func() { got = append(got, "2 end") })
	s.Emitted("x", rec("amm/price/a", 2, "amm"), at(6, 0))
	s.Emitted("x", rec("amm/price/a", 2, "amm"), at(6, 0))
	s.Emitted("x", rec("amm/volume/a", 3, "amm"), at(7, 0))
	s.Emitted("x", rec("subscribe", 4, "amm"), at(7, 1))
	s.Emitted("x", rec("amm/price/b", 5, "other"), at(7, 2))
	s.Emitted("x", map[string]any{"kind": "event", "event": "\uFEFFamm/price/c", "app": "amm", "\uFEFFk": "\uFEFFv"}, at(8, 0))
	s.Emitted("y", rec("amm/price/a", 9, "amm"), host.Place{S: 1, Thread: thread})
	forget2()
	s.Emitted("x", rec("amm/volume/a", 10, "amm"), at(9, 0))
	s.Drop("x")
	s.Emitted("x", rec("amm/price/a", 11, "amm"), at(10, 0))
	_ = forget1
	if !reflect.DeepEqual(got, v.Script) {
		t.Errorf("stream script:\n Go   %q\n Node %q", got, v.Script)
	}
	if s.Count("x") != 0 {
		t.Error("streams left after drop")
	}
}

// TestDataOf: the record served is the record as Node decoded it (dagjson-vectors.ts `decoded`).
func TestDataOf(t *testing.T) {
	var cases []struct{ Name, Cbor, JSON, Decoded string }
	load(t, "../testdata/cbor/dagjson.json", &cases)
	for _, c := range cases {
		raw, _ := hex.DecodeString(c.Cbor)
		want, _ := hex.DecodeString(c.Decoded)
		v, err := cbor.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		got, err := DataOf(v)
		if err != nil || got != string(want) {
			t.Errorf("%s: %v\n Go   %s\n Node %s", c.Name, err, got, want)
		}
	}
}
