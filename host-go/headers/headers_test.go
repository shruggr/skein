package headers

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/internal/fakes"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/sse"
)

// The pure parts against headers-source.ts (fixtures/headers-vectors.ts → testdata/headers/vectors.json).
func TestVectors(t *testing.T) {
	b, err := os.ReadFile("../testdata/headers/vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		HeadersOf []struct {
			Data    string
			Headers []string
			Drops   []string
			M5      bool
			Go      []string
		}
		Fields []struct {
			JSON   string
			Result struct {
				Raw, Error string
				None       bool
			}
		}
		History []struct {
			URL    string
			Result *string
		}
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	m5 := 0
	for _, c := range v.HeadersOf {
		drops := []string{}
		got := []string{}
		for _, h := range HeadersOf(c.Data, func(w string) { drops = append(drops, w) }) {
			got = append(got, hex.EncodeToString(h))
		}
		want := c.Headers
		if c.M5 {
			want = c.Go // misfit M5: Node drops a negative version; the Go host takes it
			m5++
			if len(c.Headers) != 0 {
				t.Errorf("%s: Node took an M5 case", c.Data)
			}
		}
		if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(drops, c.Drops) {
			t.Errorf("%.80s: %v %q, want %v %q", c.Data, got, drops, want, c.Drops)
		}
	}
	if m5 != 2 || len(v.HeadersOf) < 31 {
		t.Fatalf("%d cases, %d M5", len(v.HeadersOf), m5)
	}
	for _, c := range v.Fields {
		o, _ := parseJSON([]byte(c.JSON))
		raw, err, ok := HeaderOfFields(o.(map[string]any))
		switch {
		case c.Result.None:
			if ok {
				t.Errorf("%s: taken", c.JSON)
			}
		case c.Result.Error != "":
			if err == nil || err.Error() != c.Result.Error {
				t.Errorf("%s: %v, want %s", c.JSON, err, c.Result.Error)
			}
		default:
			if hex.EncodeToString(raw) != c.Result.Raw {
				t.Errorf("%s: %x", c.JSON, raw)
			}
		}
	}
	for _, c := range v.History {
		got, ok := HistoryOf(c.URL)
		if (c.Result == nil) == ok || (ok && got != *c.Result) {
			t.Errorf("%s: %q %v, want %v", c.URL, got, ok, c.Result)
		}
	}
}

// intake: the host's one intake, in memory — heights by hash, each TakeHeaders call's run recorded.
type intake struct {
	mu     sync.Mutex
	byHash map[string]int64
	tip    *machine.ChainTip
	frames []int
	runs   [][2]int64
}

func newIntake() *intake { return &intake{byHash: map[string]int64{}} }

func (in *intake) TakeHeaders(raws [][]byte, at int64) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.frames = append(in.frames, len(raws))
	in.runs = append(in.runs, [2]int64{at, int64(len(raws))})
	for i, raw := range raws {
		h := at + int64(i)
		in.byHash[hashOf(raw)] = h
		if in.tip == nil || h >= in.tip.Height {
			in.tip = &machine.ChainTip{Height: h, Hash: hashOf(raw)}
		}
	}
	return nil
}

func (in *intake) FindHeader(hash string) (int64, bool, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	h, ok := in.byHash[hash]
	return h, ok, nil
}

func (in *intake) HostTip() (*machine.ChainTip, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.tip == nil {
		return nil, nil
	}
	t := *in.tip
	return &t, nil
}

func (in *intake) height() int64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.tip == nil {
		return -1
	}
	return in.tip.Height
}

func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func display(b []byte) string { return hex.EncodeToString(reverse(b)) }

// headers.test.ts:116-178 re-stated against fakes.ts (its fake chaintracks): the history fill at start (one
// run), then each streamed header (hex, then chaintracks' JSON fields) written once; a gap filled from the
// history (asked again, from a little below the tip).
func TestRemoteAgainstFakeChaintracks(t *testing.T) {
	f := fakes.Start(t)
	chain := f.Mine(t, 8)
	f.Serve(t, 3)
	in := newIntake()
	var mu sync.Mutex
	var lines []string
	src := Remote(RemoteConfig{URL: f.StreamURL, Backoff: sse.Backoff{Min: 20 * time.Millisecond, Max: 100 * time.Millisecond},
		Log: func(l string) { mu.Lock(); lines = append(lines, l); mu.Unlock() }}, in)
	if err := src.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer src.Stop()

	if in.height() != 2 || !reflect.DeepEqual(in.frames, []int{3}) {
		t.Fatalf("after the history: tip %d frames %v", in.height(), in.frames)
	}
	asked := f.Posts(t).Asked
	if !contains(asked, "/chaintracks/v2/headers?height=0&count=100800") {
		t.Fatalf("asked %q", asked)
	}
	until(t, "subscribed", func() bool { return f.Posts(t).Tips > 0 })
	f.Stream(t, hex.EncodeToString(chain[3]))
	until(t, "3 held", func() bool { return in.height() == 3 })
	c4 := chain[4]
	fields := map[string]any{"version": int32(binary.LittleEndian.Uint32(c4)), "previousHash": display(c4[4:36]), "merkleRoot": display(c4[36:68]),
		"time": binary.LittleEndian.Uint32(c4[68:]), "bits": binary.LittleEndian.Uint32(c4[72:]), "nonce": binary.LittleEndian.Uint32(c4[76:]), "height": 4, "hash": hashOf(c4)}
	j, _ := json.Marshal(fields)
	f.Stream(t, string(j))
	until(t, "4 held", func() bool { return in.height() == 4 })
	in.mu.Lock()
	if !reflect.DeepEqual(in.frames, []int{3, 1, 1}) {
		t.Errorf("frames %v: each streamed header written once", in.frames)
	}
	in.mu.Unlock()

	// A gap: 5 never streamed, 6 arrives — the history fills it in, through the same intake.
	f.Serve(t, 7)
	f.Stream(t, hex.EncodeToString(chain[6]))
	until(t, "6 held", func() bool { return in.height() == 6 })
	n := 0
	for _, a := range f.Posts(t).Asked {
		if strings.HasPrefix(a, "/chaintracks/v2/headers?") {
			n++
		}
	}
	if n != 2 {
		t.Errorf("history asked %d times", n)
	}
	in.mu.Lock()
	if last := in.runs[len(in.runs)-1]; last != [2]int64{0, 7} {
		t.Errorf("the gap's run %v (from max(0, 4-6) = 0)", last)
	}
	in.mu.Unlock()
	if s := src.(*remote).stats; s.taken != 2 || s.filled != 10 {
		t.Errorf("stats %+v", s)
	}
	_ = src.Stop()
	mu.Lock()
	defer mu.Unlock()
	if !contains(lines, fmt.Sprintf("headers %s: connected", f.StreamURL)) {
		t.Errorf("lines %q", lines)
	}
}

// A header linking to none known with no history: dropped with a line; an event with no header: a line;
// the first header (its parent the zero hash) taken at 0 into an empty chain; misfit M5: a negative
// version reaches the intake.
func TestRemoteNoHistory(t *testing.T) {
	f := fakes.Start(t)
	chain := f.Mine(t, 4)
	// A stream with no history beside it (its path is not …/tip/stream): a loopback relay of the fake's tip stream.
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req, _ := http.NewRequestWithContext(r.Context(), "GET", f.StreamURL, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(502)
			return
		}
		defer res.Body.Close()
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		buf := make([]byte, 4096)
		for {
			n, err := res.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				w.(http.Flusher).Flush()
			}
			if err != nil {
				return
			}
		}
	}))
	defer relay.Close()
	in := newIntake()
	var mu sync.Mutex
	var lines []string
	noHist := relay.URL + "/stream"
	src := Remote(RemoteConfig{URL: noHist, Backoff: sse.Backoff{Min: 20 * time.Millisecond, Max: 100 * time.Millisecond},
		Log: func(l string) { mu.Lock(); lines = append(lines, l); mu.Unlock() }}, in)
	_ = src.Start(context.Background())
	defer src.Stop()
	until(t, "subscribed", func() bool { return f.Posts(t).Tips > 0 })
	f.Stream(t, hex.EncodeToString(chain[2]))
	f.Stream(t, "nothing")
	f.Stream(t, hex.EncodeToString(chain[0]))
	until(t, "genesis held", func() bool { return in.height() == 0 })
	neg := append([]byte(nil), chain[1]...)
	binary.LittleEndian.PutUint32(neg, uint32(0xfffffffe)) // version -2
	o := map[string]any{"version": -2, "previousHash": display(neg[4:36]), "merkleRoot": display(neg[36:68]),
		"time": binary.LittleEndian.Uint32(neg[68:]), "bits": binary.LittleEndian.Uint32(neg[72:]), "nonce": binary.LittleEndian.Uint32(neg[76:])}
	j, _ := json.Marshal(o)
	f.Stream(t, string(j))
	until(t, "the version -2 header at 1", func() bool { return in.height() == 1 })
	_ = src.Stop()
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{
		fmt.Sprintf("headers %s: %s links to no header known, and the service has no history: dropped", noHist, hashOf(chain[2])),
		fmt.Sprintf("headers %s: an event with no header in it: ignored", noHist),
	} {
		if !contains(lines, want) {
			t.Errorf("no line %q in %q", want, lines)
		}
	}
	if s := src.(*remote).stats; s.dropped != 1 || s.taken != 2 {
		t.Errorf("stats %+v", s)
	}
	if h, _, _ := in.FindHeader(hashOf(neg)); h != 1 {
		t.Errorf("the version -2 header at %d", h)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
