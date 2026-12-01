package overlaysync

// The request on the wire against the Node host's (testdata/overlaysync/wire.json, recorded by
// host-go/fixtures/sync-wire.ts from sync-instances.test.ts: two real hosts, the 1Color overlay
// answering): PeerRequest over a fake Fetcher sends the same method, path, headers and frame, and
// gives back the answer; each request frame is the one this package's encoders make; each answer
// decodes, is of the asked kind, and its BUMPs parse. Then a status other than 200, and the bound.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/cbor"
)

type fetchFunc func(ctx context.Context, handle, peer string, req *http.Request) (*http.Response, error)

func (f fetchFunc) Fetch(ctx context.Context, handle, peer string, req *http.Request) (*http.Response, error) {
	return f(ctx, handle, peer, req)
}

func TestWireEqualsNode(t *testing.T) {
	var recs []struct {
		URL, Method   string
		Headers       map[string]string
		Frame, Answer string
		Status        int
	}
	if err := json.Unmarshal(testdata(t, "wire.json"), &recs); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for i, r := range recs {
		frame, _ := hex.DecodeString(r.Frame)
		answer, _ := hex.DecodeString(r.Answer)
		app := strings.TrimSuffix(strings.TrimPrefix(r.URL, "/"), "/syncFrame")
		var sent *http.Request
		var body []byte
		req := PeerRequest(fetchFunc(func(ctx context.Context, handle, peer string, q *http.Request) (*http.Response, error) {
			sent = q
			body, _ = io.ReadAll(q.Body)
			return &http.Response{StatusCode: r.Status, Body: io.NopCloser(bytes.NewReader(answer))}, nil
		}))
		got, err := req(context.Background(), "h", "peer", app, r.Headers["x-topics"], frame)
		if err != nil || !bytes.Equal(got, answer) {
			t.Fatalf("%d: %v", i, err)
		}
		if sent.Method != r.Method || sent.URL.String() != r.URL || !bytes.Equal(body, frame) || sent.ContentLength != int64(len(frame)) {
			t.Fatalf("%d: %s %s (%d bytes), Node %s %s", i, sent.Method, sent.URL, len(body), r.Method, r.URL)
		}
		if len(sent.Header) != len(r.Headers) {
			t.Fatalf("%d: headers %v, Node %v", i, sent.Header, r.Headers)
		}
		for k, v := range r.Headers {
			if sent.Header.Get(k) != v {
				t.Fatalf("%d: header %s %q, Node %q", i, k, sent.Header.Get(k), v)
			}
		}
		if !bytes.Equal(rebuild(t, frame), frame) {
			t.Fatalf("%d: the frame made again differs", i)
		}
		q, _ := cbor.Decode(frame)
		a, err := cbor.Decode(answer)
		if err != nil {
			t.Fatalf("%d: the answer: %v", i, err)
		}
		if prop(a, "kind") != prop(q, "kind") {
			t.Fatalf("%d: answered %v to %v", i, prop(a, "kind"), prop(q, "kind"))
		}
		kinds[prop(q, "kind").(string)]++
		if bl, ok := prop(a, "blocks").([]any); ok {
			for _, b := range bl {
				mp, err := bumpFromHex(prop(b, "bump").(string))
				if err != nil {
					t.Fatalf("%d: a BUMP: %v", i, err)
				}
				for _, x := range txidsOf(prop(b, "txids")) {
					if _, err := mp.computeRoot(x.(string), true); err != nil {
						t.Fatalf("%d: %v", i, err)
					}
				}
			}
		}
	}
	for _, k := range []string{"locator", "admitted", "tx", "tail"} {
		if kinds[k] == 0 {
			t.Fatalf("no %s request recorded: %v", k, kinds)
		}
	}
	t.Logf("%d requests (%v): equal", len(recs), kinds)
}

func TestPeerRequestRefusalAndBound(t *testing.T) {
	long := strings.Repeat("é", 250)
	req := PeerRequest(fetchFunc(func(ctx context.Context, handle, peer string, q *http.Request) (*http.Response, error) {
		d, ok := ctx.Deadline()
		if !ok || time.Until(d) > RequestTimeout || time.Until(d) < RequestTimeout-time.Second {
			t.Errorf("the bound: %v %v", d, ok)
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(long))}, nil
	}))
	_, err := req(context.Background(), "h", "12D3KooWx", "1color", "tm_t", []byte{0xa0})
	if want := "12D3KooWx: /1color/syncFrame: 404 " + strings.Repeat("é", 200); err == nil || err.Error() != want {
		t.Fatalf("%v", err)
	}
	failed := errors.New("the node stopped")
	req = PeerRequest(fetchFunc(func(ctx context.Context, handle, peer string, q *http.Request) (*http.Response, error) {
		return nil, failed
	}))
	if _, err := req(context.Background(), "h", "p", "a", "t", nil); !errors.Is(err, failed) {
		t.Fatalf("%v", err)
	}
}
