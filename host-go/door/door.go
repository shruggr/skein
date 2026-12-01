// Package door is one arrival through an instance (src/host/door.ts, door-answer.ts): the request
// record, CHECK then COMMIT on the instance's machine, the wait for a handler's later answer, and the
// outcome as an HTTP answer. Whatever brought the arrival in — an HTTP request, a libp2p frame, the
// host's own request, an event from its wiring — goes through Carry: two machine calls, never one.
package door

import (
	"context"
	"sort"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/machine"
)

// Payload is a request as the host takes it from a carrier: the path as sent, lower-cased headers,
// the body (door.ts:30).
type Payload struct {
	Method, Path, Query string
	Headers             map[string]string
	Body                []byte
}

// PayloadHeaders: the headers a request record carries — those BRC-104 signs: content-type,
// authorization, x-bsv-* but x-bsv-auth* (door.ts:33-40). Names lower-cased; when two names differ
// only in case, the last in byte order of the given names wins (a Go map has no insertion order).
func PayloadHeaders(h map[string]string) map[string]string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]string{}
	for _, k0 := range keys {
		k := strings.ToLower(k0)
		if (strings.HasPrefix(k, "x-bsv-") && !strings.HasPrefix(k, "x-bsv-auth")) || k == "content-type" || k == "authorization" {
			out[k] = h[k0]
		}
	}
	return out
}

// Record: the one request record (door.ts:43-49): {kind: "request", payload: {method, path, query,
// headers, body}, signature?} — signature as the caller made it from the request's BRC-104
// headers (nil: none, a content-proven request).
func Record(p Payload, signature map[string]any) map[string]any {
	body := p.Body
	if body == nil {
		body = []byte{}
	}
	r := map[string]any{
		"kind": "request",
		"payload": map[string]any{
			"method": p.Method, "path": p.Path, "query": p.Query,
			"headers": PayloadHeaders(p.Headers), "body": body,
		},
	}
	if signature != nil {
		r["signature"] = signature
	}
	return r
}

// Outcome is what one arrival came to (door.ts:61-69):
//   - "refused": at CHECK or COMMIT, nothing written (Refusal);
//   - "read": a read row's answer, CHECK only (Answer, Fuel, Principal);
//   - "committed": the entry, its state and thread, the handler's answer once its thread came to
//     rest (Answer nil: none);
//   - "gone": committed, and the wait for its answer ended first (the client went, the host is
//     stopping).
type Outcome struct {
	Kind      string
	Refusal   machine.Refusal
	Answer    *machine.Answer
	Fuel      int64
	Principal []byte
	Entry     []byte
	State     string
	Thread    []byte
}

// Carry is one arrival through the instance (door.ts:130-142): CHECK; refused → refused; a read →
// read; COMMIT on the instance's one writer; refused → refused; a handler that awaits ("waiting")
// → the wait for its `answered` notice in ans (ctx: the client's connection; stop: the host
// stopping) → committed, or gone. ans nil: a waiting commit is gone at once.
func Carry(ctx context.Context, m *machine.Machine, a machine.Arrival, now machine.Stamp, ans *Answers, stop <-chan struct{}) (Outcome, error) {
	c, err := m.Check(a, now)
	if err != nil {
		return Outcome{}, err
	}
	if c.Refused != nil {
		return Outcome{Kind: "refused", Refusal: *c.Refused}, nil
	}
	if c.Read != nil {
		ra := c.Read.Answer
		return Outcome{Kind: "read", Answer: &ra, Fuel: c.Read.Fuel, Principal: c.Read.Principal}, nil
	}
	x, err := m.Commit(c.Ready)
	if err != nil {
		return Outcome{}, err
	}
	if x.Refused != nil {
		return Outcome{Kind: "refused", Refusal: *x.Refused}, nil
	}
	if x.State != "waiting" {
		return Outcome{Kind: "committed", Entry: x.Entry, State: x.State, Thread: x.Thread, Answer: x.Answer}, nil
	}
	if ans == nil {
		return Outcome{Kind: "gone", Entry: x.Entry}, nil
	}
	w, ok := ans.Wait(ctx, x.Entry, stop)
	if !ok {
		return Outcome{Kind: "gone", Entry: x.Entry}, nil
	}
	return Outcome{Kind: "committed", Entry: x.Entry, State: w.State, Thread: w.Thread, Answer: w.Answer}, nil
}

// Refused is DoorAnswered (door-answer.ts:18-24): a refusal as the error it is for the host's own
// callers (admitEvent, messageLocal).
type Refused struct{ Answer machine.Refusal }

func (r *Refused) Error() string {
	s := "refused: " + strconv.Itoa(r.Answer.Status)
	if r.Answer.Reason != "" {
		s += " " + r.Answer.Reason
	}
	return s
}
