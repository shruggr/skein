package door

import (
	"strconv"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/machine"
)

// HTTPAnswer is an HTTP answer before it is signed or written (brc104.ts HttpAnswer).
type HTTPAnswer struct {
	Status  int
	Headers map[string]string
	Body    []byte
}

// RetryAfterS is the Retry-After (s) a client told the host is shutting down gets (door.ts:147).
const RetryAfterS = 5

// JSON: an answer whose body is Stringify(v), content-type application/json, then the extra
// headers (door.ts:144).
func JSON(status int, v any, extra ...map[string]string) HTTPAnswer {
	h := map[string]string{"content-type": "application/json"}
	for _, x := range extra {
		for k, s := range x {
			h[k] = s
		}
	}
	return HTTPAnswer{Status: status, Headers: h, Body: Stringify(v)}
}

// Unavailable: 503 + Retry-After, the host is shutting down (the thread goes on) (door.ts:150-152).
func Unavailable(description string) HTTPAnswer {
	return JSON(503, Obj{{"status", "error"}, {"code", "ERR_UNAVAILABLE"}, {"description", description}},
		map[string]string{"retry-after": strconv.Itoa(RetryAfterS)})
}

// AnswerHTTP: a handler's answer as an HTTP answer — its headers, its type as content-type
// (door.ts:155-157).
func AnswerHTTP(a machine.Answer) HTTPAnswer {
	h := map[string]string{}
	for k, v := range a.Headers {
		h[k] = v
	}
	if a.Type != "" {
		h["content-type"] = a.Type
	}
	body := a.Body
	if body == nil {
		body = []byte{}
	}
	return HTTPAnswer{Status: a.Status, Headers: h, Body: body}
}

// HTTPOf: an outcome as the HTTP answer, unsigned (door.ts:160-170).
func HTTPOf(o Outcome) HTTPAnswer {
	switch o.Kind {
	case "refused":
		code, reason := o.Refusal.Code, o.Refusal.Reason
		if code == "" {
			code = "ERR_REFUSED"
		}
		if reason == "" {
			reason = "refused"
		}
		return JSON(o.Refusal.Status, Obj{{"status", "error"}, {"code", code}, {"description", reason}})
	case "read":
		if o.Answer == nil {
			return AnswerHTTP(machine.Answer{Status: 500})
		}
		return AnswerHTTP(*o.Answer)
	case "gone":
		return Unavailable("not answered before the wait ended (entry " + cbor.CID(o.Entry).String() + "): its thread goes on")
	}
	// committed
	if o.Answer != nil {
		return AnswerHTTP(*o.Answer)
	}
	if o.State == "errored" {
		return JSON(500, Obj{{"status", "error"}, {"code", "ERR_HANDLER"}, {"description", "the handler failed (entry " + cbor.CID(o.Entry).String() + ")"}})
	}
	return HTTPAnswer{Status: 204, Headers: map[string]string{}, Body: []byte{}}
}
