// Package events is the event index served by the host (src/host/events.ts): every fact a step emits, its
// name a slash path under its app's own name, the kernel puts in the instance's event index at commit; the
// host reads that index from the store (no step, no fuel) at the instance's origin, its own route (no
// program, no entry, nothing logged, unsigned):
//
//	GET /events/<name path>?after=<place>&limit=<n>&latest=1
//
// answered as JSON [{id, event, record}] (`record` the record as DAG-JSON), or with Accept: text/event-stream
// the same read as Server-Sent Events, then live — each matching event as its step's commit hands it over,
// until the client goes or the instance stops. Last-Event-ID is `after`. One message per event:
//
//	id: <s>.<i>.<thread>   event: <name>   data: <the record as DAG-JSON, one line>
//
// Nothing is kept but the open streams and the ids lately sent (a start hands an awaited event over again):
// one registry per instance, in memory.
package events

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"

	gocid "github.com/ipfs/go-cid"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/internal/js"
)

// Delivered is one event as the read and the stream send it: its place `<s>.<i>.<thread>`, its name, the
// record as DAG-JSON.
type Delivered struct{ ID, Event, Data string }

var placeRe = regexp.MustCompile(`^(\d+)\.(\d+)\.([a-z0-9]+)$`)

// PlaceOf is placeOf (events.ts:56-60): the place of id `<s>.<i>.<thread>` — the thread a CID as
// multiformats' CID.parse reads one with no decoder given (a `b` base32, `z` base58btc or `k` base36
// string; a v0 only as `Qm…`, which this pattern cannot hold).
func PlaceOf(id string) (host.Place, bool) {
	m := placeRe.FindStringSubmatch(id)
	if m == nil {
		return host.Place{}, false
	}
	s, ok1 := jsNumber(m[1])
	i, ok2 := jsNumber(m[2])
	if !ok1 || !ok2 {
		return host.Place{}, false
	}
	switch m[3][0] {
	case 'b', 'z', 'k':
	default:
		return host.Place{}, false
	}
	c, err := gocid.Decode(m[3])
	if err != nil || c.Version() == 0 {
		return host.Place{}, false
	}
	return host.Place{S: s, I: i, Thread: c.Bytes()}, true
}

// jsNumber is Number(digits) as a place's s or i: the nearest double (9007199254740993 → …992). A number
// from 2^63 up is no place here (Node would carry it as a double no event's place can equal).
func jsNumber(digits string) (int64, bool) {
	f, err := strconv.ParseFloat(digits, 64)
	if err != nil || f >= 1<<63 {
		return 0, false
	}
	return int64(f), true
}

// IDOf: the id of the event at p, `<s>.<i>.<thread>`.
func IDOf(p host.Place) string {
	return strconv.FormatInt(p.S, 10) + "." + strconv.FormatInt(p.I, 10) + "." + cbor.CID(p.Thread).String()
}

// Path is eventsPath (events.ts:63-74): the route's name (each segment URI-decoded) or prefix (a trailing
// `/`; `/events/` and `/events` alone: every name) — or the problem; ok false when the route is not one.
func Path(route string) (name string, prefix bool, problem string, ok bool) {
	if route != "/events" && !strings.HasPrefix(route, "/events/") {
		return "", false, "", false
	}
	rest := ""
	if len(route) > len("/events/") {
		rest = route[len("/events/"):]
	}
	prefix = rest == "" || strings.HasSuffix(rest, "/")
	segs := strings.Split(rest, "/")
	for i, s := range segs {
		d, err := js.DecodeURIComponent(s)
		if err != nil {
			return "", false, "/events/" + rest + ": not a name (a bad %-escape)", true
		}
		segs[i] = d
	}
	name = strings.Join(segs, "/")
	if strings.ContainsAny(name, " \x00") {
		return "", false, string(door.Stringify(name)) + ": a name has no space or NUL", true
	}
	check := name
	if prefix {
		check = strings.TrimSuffix(name, "/")
	}
	if name != "" {
		for _, s := range strings.Split(check, "/") {
			if s == "" {
				return "", false, string(door.Stringify(name)) + ": an empty segment", true
			}
		}
	}
	return name, prefix, "", true
}

var limitRe = regexp.MustCompile(`^[1-9]\d*$`)

func first(params url.Values, k string) (string, bool) {
	v, ok := params[k]
	if !ok || len(v) == 0 {
		return "", false
	}
	return v[0], true
}

// Query is eventsQuery (events.ts:77-97): the path's name and `after` / `limit` / `latest` (Last-Event-ID,
// trimmed, wins over `after`) — or the problem; ok false when the route is not one.
func Query(route string, params url.Values, lastEventID string) (index.EventsQuery, string, bool) {
	name, prefix, problem, ok := Path(route)
	if !ok || problem != "" {
		return index.EventsQuery{}, problem, ok
	}
	q := index.EventsQuery{Name: name, Prefix: prefix}
	after := js.Trim(lastEventID)
	if after == "" {
		after, _ = first(params, "after")
	}
	if after != "" {
		at, ok := PlaceOf(after)
		if !ok {
			return index.EventsQuery{}, "after: " + string(door.Stringify(after)) + " is not an event's place (<s>.<i>.<thread>)", true
		}
		p := index.Place(at)
		q.After = &p
	}
	if limit, ok := first(params, "limit"); ok {
		if !limitRe.MatchString(limit) {
			return index.EventsQuery{}, "limit: a whole number of events, 1 or more", true
		}
		n, err := strconv.ParseInt(limit, 10, 64)
		if err != nil || n > int64(^uint(0)>>1) {
			n = int64(^uint(0) >> 1) // past any index: every event
		}
		q.Limit = int(n)
	}
	if latest, ok := first(params, "latest"); ok {
		if latest != "1" && latest != "0" {
			return index.EventsQuery{}, "latest: 1 (the last per name) or 0", true
		}
		q.Latest = latest == "1"
	}
	return q, "", true
}

// SSE is one event as a Server-Sent Events message (events.ts:109-111).
func SSE(d Delivered) string {
	return "id: " + d.ID + "\nevent: " + d.Event + "\ndata: " + d.Data + "\n\n"
}

// intentions are the event names that are not facts (index-store.ts INTENTIONS).
var intentions = map[string]bool{"fetch": true, "deadline": true, "deliver": true, "payment": true, "subscribe": true, "unsubscribe": true,
	"beacon": true, "unbeacon": true, "liveness": true, "unliveness": true, "want": true, "unwant": true}

// indexedName is index-store.ts indexedName: a fact's name under its app, or false.
func indexedName(rec any) (string, bool) {
	m, ok := rec.(map[string]any)
	if !ok {
		return "", false
	}
	kind, _ := m["kind"].(string)
	name, ok1 := m["event"].(string)
	app, ok2 := m["app"].(string)
	if kind != "event" || !ok1 || !ok2 {
		return "", false
	}
	if intentions[name] || name == "" || strings.ContainsAny(name, " \x00") {
		return "", false
	}
	for _, s := range strings.Split(name, "/") {
		if s == "" {
			return "", false
		}
	}
	if strings.Split(name, "/")[0] != app {
		return "", false
	}
	return name, true
}

// asDecoded is a record as the Node host holds it after @ipld/dag-cbor decoded it: cborg reads every text
// string with TextDecoder, which drops ONE leading U+FEFF (keys and values alike).
func asDecoded(v any) any {
	switch x := v.(type) {
	case string:
		return strings.TrimPrefix(x, "\uFEFF")
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = asDecoded(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[strings.TrimPrefix(k, "\uFEFF")] = asDecoded(e)
		}
		return out
	}
	return v
}

// DataOf is events.ts dataOf over a record the Node host decoded from DAG-CBOR: the record as DAG-JSON.
func DataOf(rec any) (string, error) {
	b, err := cbor.EncodeDagJSON(asDecoded(rec))
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Deliver: one indexed event (index.Reader.Events' row) as the read sends it, its record's DAG-CBOR bytes
// given (readEvents, events.ts:100-106).
func Deliver(row index.EventRow, record []byte) (Delivered, error) {
	v, err := cbor.Decode(record)
	if err != nil {
		return Delivered{}, err
	}
	data, err := DataOf(v)
	if err != nil {
		return Delivered{}, err
	}
	return Delivered{ID: IDOf(host.Place(row.Place)), Event: row.Name, Data: data}, nil
}
