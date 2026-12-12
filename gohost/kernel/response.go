package kernel

import (
	"encoding/json"
	"errors"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// Response: an answer the kernel made for a client, as it is written (plan-ka-stage5 D-11): status,
// content type, headers, body. A refusal's body is the kernel's JSON
// {"status":"error","code":…,"description":…}; the host writes it unchanged.
type Response struct {
	Status  int64
	Type    string
	Headers map[string]any
	Body    []byte
	// Signature: the answer's brc104 signature part, made by the host's signer through the kernel's
	// call (plan-ka-brc104 3.1) in a thread's ending step: {scheme, version, identityKey, nonce,
	// yourNonce, requestId, signature}; nil: none (a refusal, a read's answer, an unsigned request).
	Signature map[string]any
}

// ParseResponse: a dag-cbor {status, type?, headers?, body, signature?} as a Response.
func ParseResponse(raw dagcbor.Raw) (Response, error) {
	m, err := dagcbor.Map(raw)
	if err != nil {
		return Response{}, err
	}
	return ResponseOf(m)
}

// ResponseOf: a decoded {status, type?, headers?, body, signature?} as a Response.
func ResponseOf(m map[string]any) (Response, error) {
	st, ok := m["status"].(int64)
	if !ok {
		return Response{}, errors.New("kernel: a response with no status")
	}
	r := Response{Status: st}
	r.Type, _ = m["type"].(string)
	r.Headers, _ = m["headers"].(map[string]any)
	r.Body, _ = m["body"].([]byte)
	r.Signature, _ = m["signature"].(map[string]any)
	return r, nil
}

// Map: the response as a decoded map, {status, type?, headers?, body, signature?}.
func (r Response) Map() map[string]any {
	m := map[string]any{"status": r.Status, "body": r.Body}
	if r.Type != "" {
		m["type"] = r.Type
	}
	if r.Headers != nil {
		m["headers"] = r.Headers
	}
	if r.Signature != nil {
		m["signature"] = r.Signature
	}
	return m
}

// Code: a refusal's code, read from its JSON body ({"status":"error","code":…}); "": none (an
// answer that is no refusal, or one with no code).
func (r Response) Code() string {
	var b struct {
		Status string `json:"status"`
		Code   string `json:"code"`
	}
	if r.Type != "application/json" || json.Unmarshal(r.Body, &b) != nil || b.Status != "error" {
		return ""
	}
	return b.Code
}
