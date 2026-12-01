package front

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/events"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
)

// The Node host end to end (fixtures/front-flow.ts → testdata/front/flow.json): every request it took from the
// stock AuthFetch and plain clients, replayed on the wire into front.Handler over a fake host whose Carry checks
// each arrival (the request record's dag-cbor and the base) against the one the Node router carried into the
// real kernel and returns that outcome. The answers — status, the host-set headers (x-bsv-auth-* signatures
// included) and the body — must be byte-equal; transport headers (date, connection, keep-alive, content-length,
// transfer-encoding) aside.

type flowAnswerV struct {
	Status  int
	Type    string
	Headers map[string]any
	Body    string
}

type flowOutcomeV struct {
	Kind, Principal, Entry, State, Thread string
	Fuel                                  int64
	Refusal                               *struct {
		Status       int
		Code, Reason string
		Principal    string
		Fuel         int64
	}
	Answer *flowAnswerV
}

type flowExchange struct {
	Method, Target, Body string
	RawHeaders           []string
	Headers              map[string]string
	Status               int
	AnswerHeaders        map[string]string
	Chunks               []string
	Carries              []struct {
		Handle, Record string
		Base           int
		Outcome        flowOutcomeV
	}
}

func unhexT(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (o flowOutcomeV) outcome(t *testing.T) door.Outcome {
	out := door.Outcome{Kind: o.Kind, Fuel: o.Fuel, Principal: unhexT(t, o.Principal), Entry: unhexT(t, o.Entry), State: o.State, Thread: unhexT(t, o.Thread)}
	if o.Refusal != nil {
		out.Refusal = machine.Refusal{Status: o.Refusal.Status, Code: o.Refusal.Code, Reason: o.Refusal.Reason, Principal: unhexT(t, o.Refusal.Principal), Fuel: o.Refusal.Fuel}
	}
	if o.Answer != nil {
		a := &machine.Answer{Status: o.Answer.Status, Type: o.Answer.Type, Body: unhexT(t, o.Answer.Body)}
		if o.Answer.Headers != nil {
			a.HasHeaders = true
			a.Headers = map[string]string{}
			for k, v := range o.Answer.Headers {
				a.Headers[k] = fmt.Sprint(v)
			}
		}
		out.Answer = a
	}
	return out
}

func rawRequest(t *testing.T, e flowExchange) []byte {
	var b bytes.Buffer
	b.WriteString(e.Method + " " + e.Target + " HTTP/1.1\r\n")
	for i := 0; i+1 < len(e.RawHeaders); i += 2 {
		b.WriteString(e.RawHeaders[i] + ": " + e.RawHeaders[i+1] + "\r\n")
	}
	b.WriteString("\r\n")
	b.Write(unhexT(t, e.Body))
	return b.Bytes()
}

var transport = map[string]bool{"date": true, "connection": true, "keep-alive": true, "content-length": true, "transfer-encoding": true}

func headersOf(h http.Header) map[string]string {
	out := map[string]string{}
	for k, vs := range h {
		if !transport[strings.ToLower(k)] {
			out[strings.ToLower(k)] = strings.Join(vs, ", ")
		}
	}
	return out
}

func nodeHeaders(h map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		if !transport[strings.ToLower(k)] {
			out[strings.ToLower(k)] = v
		}
	}
	return out
}

// parseSSE: the messages of an event stream's text.
func parseSSE(text string) []events.Delivered {
	var out []events.Delivered
	for _, m := range strings.Split(text, "\n\n") {
		if m == "" {
			continue
		}
		var d events.Delivered
		for _, l := range strings.Split(m, "\n") {
			k, v, _ := strings.Cut(l, ": ")
			switch k {
			case "id":
				d.ID = v
			case "event":
				d.Event = v
			case "data":
				d.Data = v
			}
		}
		out = append(out, d)
	}
	return out
}

// readJSONEvents: an /events JSON answer as the Delivered it was made of (the records' text kept as written).
func readJSONEvents(t *testing.T, body []byte) []events.Delivered {
	var rows []struct {
		ID, Event string
		Record    json.RawMessage
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		t.Fatal(err)
	}
	out := make([]events.Delivered, len(rows))
	for i, r := range rows {
		out[i] = events.Delivered{ID: r.ID, Event: r.Event, Data: string(r.Record)}
	}
	return out
}

func TestFlow(t *testing.T) {
	var v struct {
		Port                    int
		Master, Owner, HostSeed string
		Steps                   []struct {
			Step      string
			Exchanges []flowExchange
		}
	}
	load(t, "flow.json", &v)
	m, err := ec.PrivateKeyFromHex(v.Master)
	if err != nil {
		t.Fatal(err)
	}
	signer := keys.Master(m)
	id := signer.Identity("a")
	origin := fmt.Sprintf("http://127.0.0.1:%d", v.Port)
	h := &fakeHost{rows: []hostdb.Row{{Handle: "a", Status: "enabled", Identity: &id}}, origin: origin,
		instanceOrigin: fmt.Sprintf("http://{handle}.localhost:%d", v.Port), roots: map[string][]string{"a": {v.Owner}}, signer: signer, stopping: make(chan struct{})}
	var read []events.Delivered
	streams := events.NewStreams(func(string, index.EventsQuery) ([]events.Delivered, error) { return read, nil })
	f := New(h, Options{Events: streams, Rand: newStream(v.HostSeed)})
	srv := httptest.NewServer(f.Handler(nil))
	defer srv.Close()

	type pending struct {
		Handle, Record string
		Base           int
		Outcome        flowOutcomeV
	}
	var expect []pending
	h.carryFn = func(handle string, a machine.Arrival) (door.Outcome, error) {
		if len(expect) == 0 {
			t.Errorf("a carry Node did not make: %s", handle)
			return door.Outcome{}, fmt.Errorf("unexpected")
		}
		e := expect[0]
		expect = expect[1:]
		rec, _ := cbor.Encode(a.Request)
		if handle != e.Handle || hex.EncodeToString(rec) != e.Record || a.Base != e.Base {
			t.Errorf("the arrival differs:\n Go   %s %x base %d\n Node %s %s base %d", handle, rec, a.Base, e.Handle, e.Record, e.Base)
		}
		return e.Outcome.outcome(t), nil
	}

	exchange := func(e flowExchange) (*http.Response, net.Conn, *bufio.Reader) {
		for _, c := range e.Carries {
			expect = append(expect, pending{c.Handle, c.Record, c.Base, c.Outcome})
		}
		conn, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.Write(rawRequest(t, e))
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, &http.Request{Method: e.Method})
		if err != nil {
			t.Fatalf("%s %s: %v", e.Method, e.Target, err)
		}
		return resp, conn, br
	}
	compare := func(what string, e flowExchange, resp *http.Response, body []byte) {
		want := unhexT(t, strings.Join(e.Chunks, ""))
		if resp.StatusCode != e.Status || !reflect.DeepEqual(headersOf(resp.Header), nodeHeaders(e.AnswerHeaders)) || !bytes.Equal(body, want) {
			t.Errorf("%s %s %s:\n Go   %d %v %q\n Node %d %v %q", what, e.Method, e.Target, resp.StatusCode, headersOf(resp.Header), body, e.Status, nodeHeaders(e.AnswerHeaders), want)
		}
	}
	n := 0
	for _, st := range v.Steps {
		if strings.HasPrefix(st.Step, "AuthFetch after the host forgot") {
			f.Sessions().Forget("a")
		}
		for i := 0; i < len(st.Exchanges); i++ {
			e := st.Exchanges[i]
			stream := strings.Contains(e.Headers["accept"], "text/event-stream")
			if strings.Contains(e.Target, "/events") && !stream {
				read = readJSONEvents(t, unhexT(t, strings.Join(e.Chunks, "")))
			}
			if !stream {
				resp, conn, _ := exchange(e)
				body, _ := io.ReadAll(resp.Body)
				conn.Close()
				compare(st.Step, e, resp, body)
				n++
				continue
			}
			// the event stream: Node's read (its first messages), then the next exchange (the ping) replayed, then
			// the live event handed over as the host's notice would (Streams.Emitted), then the stream compared
			all := parseSSE(string(unhexT(t, strings.Join(e.Chunks, ""))))
			read = all[:len(all)-1]
			resp, conn, _ := exchange(e)
			got := make(chan []byte, 1)
			go func() {
				var buf bytes.Buffer
				p := make([]byte, 4096)
				for strings.Count(buf.String(), "\n\n") < len(all) {
					k, err := resp.Body.Read(p)
					buf.Write(p[:k])
					if err != nil {
						break
					}
				}
				got <- buf.Bytes()
			}()
			for streams.Count("a") == 0 {
				time.Sleep(5 * time.Millisecond)
			}
			ping := st.Exchanges[i+1]
			presp, pconn, _ := exchange(ping)
			pbody, _ := io.ReadAll(presp.Body)
			pconn.Close()
			compare(st.Step, ping, presp, pbody)
			live := all[len(all)-1]
			place, ok := events.PlaceOf(live.ID)
			var rec map[string]any
			if !ok || json.Unmarshal([]byte(live.Data), &rec) != nil {
				t.Fatalf("the live event %+v", live)
			}
			streams.Emitted("a", rec, place)
			select {
			case body := <-got:
				compare(st.Step, e, resp, body)
			case <-time.After(5 * time.Second):
				t.Errorf("%s: the stream's messages did not come", st.Step)
			}
			conn.Close()
			i++
			n += 2
		}
	}
	if len(expect) != 0 {
		t.Errorf("%d carries Node made and Go did not", len(expect))
	}
	t.Logf("%d steps, %d exchanges byte-equal (status, host headers incl. x-bsv-auth-*, body); every arrival's record equal", len(v.Steps), n)
}
