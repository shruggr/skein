package front

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/ipfs/go-cid"
)

// dropped: answer headers the host does not pass from a kernel answer: the framing and connection
// fields net/http owns (RFC 9110 §7.6.1; an app's Content-Length would be written as given and break
// the response), content-type (the answer's `type` sets it), and the BRC-104 reply headers (rendered
// from the answer's signature part only: front/signed.go rendered).
var dropped = map[string]bool{
	"content-length": true, "transfer-encoding": true, "connection": true, "keep-alive": true,
	"proxy-connection": true, "te": true, "trailer": true, "upgrade": true, "content-type": true,
}

// validStatus: what net/http writes as a final status (it panics below 100 and treats 1xx as
// informational).
func validStatus(s int64) bool { return s >= 200 && s <= 599 }

// writeAnswer: a kernel answer {status, type?, headers?, body, signature?} as given (kernel-zig/src/
// scheduler.zig Answer). The body is never parsed or rewritten. brc104: the answer is a handled
// thread's ending step's to a brc104 request: its signature part (made by the kernel's call
// `brc104.sign` while that step was built) is rendered as the six x-bsv-auth-* headers; none (the
// signer signed none) is 500 ERR_HOST, plain. Every other answer (a read's, a refusal) is written as
// it is, plain.
func (f *Front) writeAnswer(w http.ResponseWriter, ans map[string]any, brc104 bool) {
	status, _ := ans["status"].(int64)
	if !validStatus(status) {
		f.log.Warn("front: an answer with a status net/http does not write", "status", ans["status"])
		writeError(w, http.StatusInternalServerError, "ERR_HOST", fmt.Sprintf("the handler answered status %v", ans["status"]))
		return
	}
	var auth map[string]string
	if brc104 {
		part, _ := ans["signature"].(map[string]any)
		hs, ok := rendered(part)
		if !ok {
			f.log.Error("front: a kernel answer to a brc104 request carries no signature")
			writeError(w, http.StatusInternalServerError, "ERR_HOST", "the host could not sign its answer")
			return
		}
		auth = hs
	}
	hd := w.Header()
	if hs, ok := ans["headers"].(map[string]any); ok {
		for k, v := range hs {
			name := strings.ToLower(k)
			s, ok := v.(string)
			if !ok || dropped[name] || strings.HasPrefix(name, signedPrefix) {
				f.log.Debug("front: an answer header not passed", "name", k)
				continue
			}
			hd.Set(name, s)
		}
	}
	if t, ok := ans["type"].(string); ok && t != "" {
		hd.Set("Content-Type", t)
	} else {
		hd["Content-Type"] = nil // no Content-Type, and no sniffing by net/http
	}
	for k, v := range auth {
		hd.Set(k, v)
	}
	body, _ := ans["body"].([]byte)
	w.WriteHeader(int(status))
	w.Write(body)
}

// errorBody: the host's own errors (a kernel refusal's body is the kernel's own, D-11), the shape the existing host answers its
// clients with (src/host/brc104.ts:157-176, src/host/http-direct.test.ts:162).
type errorBody struct {
	Status      string `json:"status"`
	Code        string `json:"code,omitempty"`
	Description string `json:"description"`
}

// acceptedBody: 202 — committed, the answer not known here yet.
type acceptedBody struct {
	Status      string `json:"status"`
	Description string `json:"description"`
	Thread      string `json:"thread,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
}

func writeError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, errorBody{Status: "error", Code: code, Description: desc})
}

func writeHostError(w http.ResponseWriter, e *hostError) { writeError(w, e.status, e.code, e.desc) }

func writeAccepted(w http.ResponseWriter, desc string, thread cid.Cid) {
	b := acceptedBody{Status: "accepted", Description: desc}
	if thread.Defined() {
		b.Thread = thread.String()
	}
	writeJSON(w, http.StatusAccepted, b)
}
