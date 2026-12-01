package compose

// The recording transport of the test ops `frames` and `fault` (I.19; on only with SKEIN_TEST_CONTROL=on): every
// request the host's libp2p nodes send to a peer (p2p.Options.Wrap) recorded as the peer's host sees it — its
// handle and peer (the host's Fetch marks them), method, path, query, X-Topics, body — with its status or its
// error; and, when a test asks, one matching request dropped before it is sent or its answer dropped after it
// came (ox-accept M4's lost answer, both ways).

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/shruggr/skein/host-go/door"
)

// frame is one request recorded (i19.ts Frame).
type frame struct {
	handle, peer, method, path, query, topics, hex string
	status                                         int
	err                                            string
}

func (f frame) obj() door.Obj {
	o := door.Obj{{K: "handle", V: f.handle}, {K: "peer", V: f.peer}, {K: "method", V: f.method}, {K: "path", V: f.path},
		{K: "query", V: f.query}, {K: "topics", V: f.topics}, {K: "hex", V: f.hex}}
	if f.err != "" {
		return append(o, door.KV{K: "error", V: f.err})
	}
	return append(o, door.KV{K: "status", V: f.status})
}

// fault: a request whose path ends with match dropped `before` it is sent, or its answer `after` it came; once:
// only the first such request.
type fault struct {
	match, when string
	once        bool
}

type tap struct {
	mu     sync.Mutex
	frames []frame
	faults []fault
}

func newTap() *tap { return &tap{} }

// The errors a dropped request or answer gives its caller (ox-accept's own texts for the two ways).
var (
	errDroppedBefore = errors.New("the write failed: the request dropped by the test (the validator never got it)")
	errDroppedAfter  = errors.New("the connection closed without an answer: the answer dropped by the test")
)

func (t *tap) wrap(outer func(http.RoundTripper) http.RoundTripper) func(http.RoundTripper) http.RoundTripper {
	return func(rt http.RoundTripper) http.RoundTripper {
		if outer != nil {
			rt = outer(rt)
		}
		return tapRT{t: t, rt: rt}
	}
}

func (t *tap) take(clear bool) []any {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]any, len(t.frames))
	for i, f := range t.frames {
		out[i] = f.obj()
	}
	if clear {
		t.frames = nil
	}
	return out
}

func (t *tap) setFault(f fault) {
	t.mu.Lock()
	t.faults = append(t.faults, f)
	t.mu.Unlock()
}

// faultFor: the fault the request at path meets (a `once` one used up).
func (t *tap) faultFor(path string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i, f := range t.faults {
		if strings.HasSuffix(path, f.match) {
			if f.once {
				t.faults = append(t.faults[:i:i], t.faults[i+1:]...)
			}
			return f.when
		}
	}
	return ""
}

func (t *tap) record(f frame) {
	t.mu.Lock()
	t.frames = append(t.frames, f)
	t.mu.Unlock()
}

type tapRT struct {
	t  *tap
	rt http.RoundTripper
}

func (x tapRT) RoundTrip(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil && req.Body != http.NoBody {
		b, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		body = b
		req = req.Clone(req.Context())
		req.Body = io.NopCloser(bytes.NewReader(b))
		req.ContentLength = int64(len(b))
	}
	f := frame{method: req.Method, path: req.URL.EscapedPath(), query: req.URL.RawQuery, topics: req.Header.Get("X-Topics"), hex: hex.EncodeToString(body)}
	if tag, ok := req.Context().Value(fetchKey{}).(fetchTag); ok {
		f.handle, f.peer = tag.handle, tag.peer
	}
	when := x.t.faultFor(f.path)
	if when == "before" {
		f.err = errDroppedBefore.Error()
		x.t.record(f)
		return nil, errDroppedBefore
	}
	res, err := x.rt.RoundTrip(req)
	if err != nil {
		f.err = err.Error()
		x.t.record(f)
		return nil, err
	}
	if when == "after" {
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		f.err = errDroppedAfter.Error()
		x.t.record(f)
		return nil, errDroppedAfter
	}
	f.status = res.StatusCode
	x.t.record(f)
	return res, nil
}
