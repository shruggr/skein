package front

import (
	"encoding/base64"
	"regexp"
	"strings"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/events"
)

var keyRe = regexp.MustCompile(`^0[23][0-9a-f]{64}$`)

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// skeinsHeldBy is GET /skeins?key=<hex> (:1827-1835): the enabled instances whose head `grants` names key
// among root's holders, [{handle, identity, url}]. Unsigned, anyone.
func (f *Front) skeinsHeldBy(key string) Response {
	if !keyRe.MatchString(key) {
		return problem(400, "ERR_BAD_REQUEST", "key: an identity key (33 bytes, hex)")
	}
	out := []any{}
	for _, row := range f.h.Rows("enabled") {
		if row.Identity == nil || *row.Identity == "" {
			continue
		}
		if contains(f.h.Roots(row.Handle), key) {
			out = append(out, door.Obj{{K: "handle", V: row.Handle}, {K: "identity", V: *row.Identity}, {K: "url", V: f.h.OriginOf(row.Handle)}})
		}
	}
	return jsonOf(200, out)
}

// instanceCard is GET /.well-known/skein at an instance's origin (:1843-1847): {handle, identity, origin,
// claimed}; 404 for an instance with no identity.
func (f *Front) instanceCard(handle string) Response {
	row, ok := f.h.Row(handle)
	if !ok || row.Identity == nil || *row.Identity == "" {
		return problem(404, "ERR_NOT_FOUND", "no instance "+handle+" here")
	}
	return jsonOf(200, door.Obj{{K: "handle", V: handle}, {K: "identity", V: *row.Identity}, {K: "origin", V: f.h.OriginOf(handle)}, {K: "claimed", V: len(f.h.Roots(handle)) > 0}})
}

// arcRequest is Arcade's webhook (:1864-1868). A request that is not a POST: 404 "no <method> <path>" — Node
// answers "this host has no Arcade" there when the host has none, which Host.Callback can only say for a POST
// (see the build log).
func (f *Front) arcRequest(req Request, path string) Response {
	if req.Method == "POST" {
		a, ok := f.h.Callback(req.Headers, req.Body)
		if !ok {
			return problem(404, "ERR_NOT_FOUND", "this host has no Arcade")
		}
		return fromHTTP(a)
	}
	return problem(404, "ERR_NOT_FOUND", "no "+req.Method+" "+path)
}

// liveRead is GET /<app>/.live/<topic> (:1506-1515): the liveness beats the host keeps; 404 when the app keeps
// none for the topic (or the host has no libp2p).
func (f *Front) liveRead(handle, app, topic string) Response {
	none := problem(404, "ERR_NOT_FOUND", "app "+app+" keeps no liveness for "+topic)
	if f.o.Live == nil {
		return none
	}
	if _, err := f.h.Hydrate(handle); err != nil {
		return problem(503, "ERR_UNAVAILABLE", err.Error())
	}
	beats, ok := f.o.Live(handle, app, topic)
	if !ok {
		return none
	}
	out := make([]any, 0, len(beats))
	for _, b := range beats {
		out = append(out, door.Obj{{K: "sender", V: b.Sender}, {K: "at", V: b.At}, {K: "body", V: base64.StdEncoding.EncodeToString(b.Body)}, {K: "from", V: b.From}})
	}
	return jsonOf(200, out)
}

// eventsRead is GET /events/<name path> (:1520-1530): the instance's event index, read from its store — no
// step, no fuel, no entry — as JSON [{id, event, record}].
func (f *Front) eventsRead(handle, route string, u *URL) (Response, error) {
	q, prob, ok := events.Query(route, u.Query, "")
	if !ok {
		return problem(404, "ERR_NOT_FOUND", "no route "+route), nil
	}
	if prob != "" {
		return problem(400, "ERR_BAD_REQUEST", prob), nil
	}
	if f.stopped() {
		return problem(503, "ERR_UNAVAILABLE", "the host is shutting down"), nil
	}
	if _, err := f.h.Hydrate(handle); err != nil {
		return problem(503, "ERR_UNAVAILABLE", err.Error()), nil
	}
	var rows []events.Delivered
	if f.o.Events != nil {
		var err error
		if rows, err = f.o.Events.Read(handle, q); err != nil {
			return Response{}, err
		}
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, d := range rows {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"id":`)
		b.Write(door.Stringify(d.ID))
		b.WriteString(`,"event":`)
		b.Write(door.Stringify(d.Event))
		b.WriteString(`,"record":`)
		b.WriteString(d.Data)
		b.WriteByte('}')
	}
	b.WriteByte(']')
	return Response{Status: 200, Headers: map[string]string{"content-type": "application/json"}, Body: []byte(b.String())}, nil
}
