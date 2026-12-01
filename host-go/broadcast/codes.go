package broadcast

// Arcade's answers, one table (arc.ts:196-249): a 2xx is the status it gives (RECEIVED, a duplicate's
// current one: Arcade TOOK it); a 400 whose ARC code says the transaction is invalid is a REJECTED
// status; a 400 with our payload or request at fault (no ARC code, 460, 467 at intake, 468, 469, 475;
// 401, 403, 404, any other 4xx) is a host error, no verdict; 476 (not final yet) and 408, 425, 429, a 5xx
// or no answer are tried again.

import (
	"fmt"
	"math"
)

// The classes of an Arcade answer.
const (
	ClassInvalid  = "invalid"
	ClassOurs     = "ours"
	ClassNotFinal = "not-final"
	ClassRetry    = "retry"
	ClassStatus   = "status"
)

// Code is one ARC code: what it is at intake (Arcade's 400 to a post) and on the stream (a status's
// `status`), and what it says.
type Code struct{ Intake, Stream, What string }

// ARCCodes: Arcade's ARC codes (bsv-blockchain/arcade errors/errors.go) by what they say (arc.ts:204-224).
var ARCCodes = map[int]Code{
	460: {ClassOurs, ClassOurs, "not extended format"},
	461: {ClassInvalid, ClassInvalid, "unlocking scripts"},
	462: {ClassInvalid, ClassInvalid, "inputs"},
	463: {ClassInvalid, ClassInvalid, "malformed"},
	464: {ClassInvalid, ClassInvalid, "outputs"},
	465: {ClassInvalid, ClassInvalid, "fees"},
	466: {ClassInvalid, ClassInvalid, "conflict (double spend)"},
	// 467 differs by source: on the stream it is the network's TX_INVALID (a verdict); at intake either an
	// unmatched validation message or ERR_PROCESSING (Arcade's own engine failing): not a verdict there.
	467: {ClassOurs, ClassInvalid, "generic validation"},
	468: {ClassOurs, ClassOurs, "BEEF invalid"},
	469: {ClassOurs, ClassOurs, "merkle roots"},
	471: {ClassInvalid, ClassInvalid, "frozen input (policy)"},
	472: {ClassInvalid, ClassInvalid, "frozen input (consensus)"},
	473: {ClassInvalid, ClassInvalid, "cumulative fees"},
	474: {ClassInvalid, ClassInvalid, "size"},
	475: {ClassOurs, ClassOurs, "mined ancestors not in BUMP"},
	476: {ClassNotFinal, ClassNotFinal, "not final"},
}

// codeOf: an ARC code in v["status"] (a number 460-499) — its value as given, and its table entry when it
// has one.
func codeOf(v any) (any, *Code) {
	f, ok := num(v)
	if !ok || f < 460 || f >= 500 {
		return nil, nil
	}
	if f == math.Trunc(f) {
		if c, ok := ARCCodes[int(f)]; ok {
			return v, &c
		}
	}
	return v, nil
}

// Answer is an Arcade answer classified: Class (ClassStatus for a 2xx, or one of ARCCodes' classes),
// Status the status to route (a 2xx's, an invalid transaction's REJECTED), Why for the log.
type Answer struct {
	Class  string
	Status map[string]any
	Why    string
}

// AnswerOf: Arcade's answer to a post (HTTP status, its JSON body), classified by the one table.
func AnswerOf(http int, v map[string]any) Answer {
	code, known := codeOf(v["status"])
	reason := ""
	for _, k := range []string{"reason", "extraInfo", "detail", "title", "error"} {
		if s, ok := v[k].(string); ok && s != "" {
			reason = s
			break
		}
	}
	tail := ""
	if reason != "" {
		tail = ": " + reason
	}
	if http == 0 || http == 408 || http == 425 || http == 429 || http >= 500 {
		why := "no answer"
		if http != 0 {
			why = fmt.Sprintf("HTTP %d", http)
		}
		return Answer{Class: ClassRetry, Why: why}
	}
	if http >= 200 && http < 300 {
		st, ok := v["txStatus"].(string)
		if !ok || st == "" {
			st = "RECEIVED"
		}
		if st == "REJECTED" && known != nil && known.Intake != ClassInvalid {
			return Answer{Class: known.Intake, Why: fmt.Sprintf("REJECTED with %s (%s)%s", jsString(code), known.What, tail)}
		}
		s := make(map[string]any, len(v)+1)
		for k, x := range v {
			s[k] = x
		}
		s["txStatus"] = st
		return Answer{Class: ClassStatus, Status: s, Why: st}
	}
	if http == 400 && known != nil {
		why := fmt.Sprintf("ARC %s (%s)%s", jsString(code), known.What, tail)
		if known.Intake == ClassInvalid {
			s := map[string]any{"txStatus": "REJECTED"}
			if reason != "" {
				s["extraInfo"] = reason
			}
			return Answer{Class: ClassInvalid, Status: s, Why: why}
		}
		return Answer{Class: known.Intake, Why: why}
	}
	why := fmt.Sprintf("HTTP %d", http)
	if code != nil {
		why += " ARC " + jsString(code)
	}
	return Answer{Class: ClassOurs, Why: why + tail}
}
