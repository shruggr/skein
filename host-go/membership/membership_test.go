package membership

// The vectors of host-go/fixtures/membership-vectors.ts (the Node host's own membership code over a fixed corpus):
// every answer byte-equal.

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/wallet"
)

type vectors struct {
	Records []struct {
		CBOR                           string `json:"cbor"`
		Subscription, Beacon, Liveness map[string]any
	} `json:"records"`
	Folds []struct {
		Records       []string         `json:"records"`
		Subscriptions []map[string]any `json:"subscriptions"`
		Topics        []string         `json:"topics"`
		Beacons       []map[string]any `json:"beacons"`
		Liveness      []map[string]any `json:"liveness"`
	} `json:"folds"`
	Beats []struct {
		Topic, Body, Sender, Preimage, Frame string
		At                                   int64
	} `json:"beats"`
	Parse []struct {
		Topic, Frame, Problem string
		Beat                  *struct {
			Body, Sender, Signature string
			At                      int64
		}
	} `json:"parse"`
	Admit []struct {
		Txid, Topic, Body             string
		OutputsToAdmit, CoinsToRetain []int64
	} `json:"admit"`
	AdmitOf []struct {
		Topic, Body string
		Txid        *string
	} `json:"admitOf"`
	CIDs []struct{ Topic, CID string } `json:"cids"`
	Log  struct {
		Threads   []string            `json:"threads"`
		Histories map[string][]string `json:"histories"`
		Blocks    map[string]string   `json:"blocks"`
		Order     []string            `json:"order"`
	} `json:"log"`
}

func load(t *testing.T) vectors {
	_, f, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(f), "../testdata/membership/vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v vectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func b64(t *testing.T, s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func unhex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func record(t *testing.T, s string) map[string]any {
	v, err := cbor.Decode(b64(t, s))
	if err != nil {
		t.Fatal(err)
	}
	return v.(map[string]any)
}

// asNode is an event as the vectors write Node's (JSON of the TS object).
func asNode(ev any, refused string) map[string]any {
	if refused != "" {
		return map[string]any{"refused": refused}
	}
	switch x := ev.(type) {
	case Subscribe:
		return map[string]any{"event": "subscribe", "sub": map[string]any{"app": x.Sub.App, "topic": x.Sub.Topic}}
	case Unsubscribe:
		return map[string]any{"event": "unsubscribe", "app": x.App, "topic": x.Topic}
	case BeaconOn:
		return map[string]any{"event": "beacon", "beacon": map[string]any{"app": x.Beacon.App, "topic": x.Beacon.Topic, "every": float64(x.Beacon.Every), "body": base64.StdEncoding.EncodeToString(x.Beacon.Body)}}
	case Unbeacon:
		return map[string]any{"event": "unbeacon", "app": x.App, "topic": x.Topic}
	case LivenessOn:
		return map[string]any{"event": "liveness", "live": map[string]any{"app": x.Live.App, "topic": x.Live.Topic, "window": float64(x.Live.Window)}}
	case Unliveness:
		return map[string]any{"event": "unliveness", "app": x.App, "topic": x.Topic}
	}
	return map[string]any{"?": fmt.Sprint(ev)}
}

// normal makes Node's JSON comparable: `every` as the number it is ("<n>n" a BigInt's), a fraction truncated
// (the kernel admits only integers: subscriptions.zig beaconProblem; Beacon.Every is an int64).
func normal(m map[string]any) map[string]any {
	if b, ok := m["beacon"].(map[string]any); ok {
		switch e := b["every"].(type) {
		case float64:
			b["every"] = math.Trunc(e)
		case string:
			n, _ := strconv.ParseFloat(e[:len(e)-1], 64)
			b["every"] = n
		}
	}
	return m
}

func TestRecords(t *testing.T) {
	v := load(t)
	n := 0
	for _, c := range v.Records {
		rec := record(t, c.CBOR)
		for _, k := range []struct {
			name string
			want map[string]any
			f    func(map[string]any) (any, string)
		}{{"subscription", c.Subscription, SubscriptionEvent}, {"beacon", c.Beacon, BeaconEvent}, {"liveness", c.Liveness, LivenessEvent}} {
			got := asNode(k.f(rec))
			if !reflect.DeepEqual(normal(got), normal(k.want)) {
				t.Errorf("%s of %v: Go %v, Node %v", k.name, rec, got, k.want)
			}
			n++
		}
	}
	t.Logf("%d answers equal", n)
}

func TestFolds(t *testing.T) {
	v := load(t)
	for i, c := range v.Folds {
		var subs, beacons, lives []any
		for _, r := range c.Records {
			rec := record(t, r)
			if e, refused := SubscriptionEvent(rec); refused == "" {
				subs = append(subs, e)
			}
			if e, refused := BeaconEvent(rec); refused == "" {
				beacons = append(beacons, e)
			}
			if e, refused := LivenessEvent(rec); refused == "" {
				lives = append(lives, e)
			}
		}
		gs := FoldSubscriptions(subs, nil)
		var gotS []map[string]any
		for _, s := range gs {
			gotS = append(gotS, map[string]any{"app": s.App, "topic": s.Topic})
		}
		if fmt.Sprint(gotS) != fmt.Sprint(c.Subscriptions) || fmt.Sprint(SubscribedTopics(gs)) != fmt.Sprint(c.Topics) {
			t.Errorf("fold %d subscriptions: Go %v %v, Node %v %v", i, gotS, SubscribedTopics(gs), c.Subscriptions, c.Topics)
		}
		var gotB []map[string]any
		for _, b := range FoldBeacons(beacons, nil) {
			gotB = append(gotB, map[string]any{"app": b.App, "topic": b.Topic, "every": float64(b.Every), "body": base64.StdEncoding.EncodeToString(b.Body)})
		}
		if fmt.Sprint(gotB) != fmt.Sprint(c.Beacons) {
			t.Errorf("fold %d beacons: Go %v, Node %v", i, gotB, c.Beacons)
		}
		var gotL []map[string]any
		for _, l := range FoldLiveness(lives, nil) {
			gotL = append(gotL, map[string]any{"app": l.App, "topic": l.Topic, "window": float64(l.Window)})
		}
		if fmt.Sprint(gotL) != fmt.Sprint(c.Liveness) {
			t.Errorf("fold %d liveness: Go %v, Node %v", i, gotL, c.Liveness)
		}
	}
}

// TestBeats: the preimage and the frame byte-equal, signed as the host signs a beat (the instance wallet:
// [2, "metanet handles envelope"] / "send" / anyone); every frame parsed as Node parses it.
func TestBeats(t *testing.T) {
	v := load(t)
	k, _ := ec.PrivateKeyFromHex("5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a")
	w := wallet.New(k, wallet.Options{})
	sign := func(d []byte) ([]byte, error) {
		return w.CreateSignature(wallet.Protocol{Level: 2, Name: "metanet handles envelope"}, "send", "anyone", d)
	}
	for _, c := range v.Beats {
		body, sender := b64(t, c.Body), unhex(t, c.Sender)
		if got := hex.EncodeToString(BeaconPreimage(c.Topic, body, c.At, sender)); got != c.Preimage {
			t.Errorf("preimage %s: Go %s, Node %s", c.Topic, got, c.Preimage)
		}
		f, err := BeaconFrame(c.Topic, body, c.At, sender, sign)
		if err != nil || hex.EncodeToString(f) != c.Frame {
			t.Errorf("frame %s: Go %x %v, Node %s", c.Topic, f, err, c.Frame)
		}
	}
	for i, c := range v.Parse {
		b, problem := ParseBeat(c.Topic, unhex(t, c.Frame))
		if problem != c.Problem {
			t.Errorf("parse %d: Go %q, Node %q", i, problem, c.Problem)
			continue
		}
		if c.Beat != nil && (base64.StdEncoding.EncodeToString(b.Body) != c.Beat.Body || b.At != c.Beat.At || hex.EncodeToString(b.Sender) != c.Beat.Sender || hex.EncodeToString(b.Signature) != c.Beat.Signature) {
			t.Errorf("parse %d: Go %+v, Node %+v", i, b, c.Beat)
		}
	}
	t.Logf("%d frames, %d parses equal", len(v.Beats), len(v.Parse))
}

func TestAdmit(t *testing.T) {
	v := load(t)
	for _, c := range v.Admit {
		got := AdmitBody(c.Txid, map[string][2][]int64{c.Topic: {c.OutputsToAdmit, c.CoinsToRetain}})
		if hex.EncodeToString(got) != c.Body {
			t.Errorf("admit %s: Go %x, Node %s", c.Topic, got, c.Body)
		}
	}
	for i, c := range v.AdmitOf {
		txid, ok := AdmitOf(c.Topic, unhex(t, c.Body))
		if ok != (c.Txid != nil) || (ok && txid != *c.Txid) {
			t.Errorf("admitOf %d (%s): Go %q %v, Node %v", i, c.Topic, txid, ok, c.Txid)
		}
	}
	for _, c := range v.CIDs {
		if got := hex.EncodeToString(TopicCID(c.Topic)); got != c.CID {
			t.Errorf("topic CID %q: Go %s, Node %s", c.Topic, got, c.CID)
		}
	}
}

type fakeLog struct {
	threads   [][]byte
	histories map[string][][]byte
	blocks    map[string][]byte
}

func (l fakeLog) Get(c []byte) ([]byte, bool, error) { b, ok := l.blocks[string(c)]; return b, ok, nil }
func (l fakeLog) Threads() ([][]byte, error)         { return l.threads, nil }
func (l fakeLog) History(o []byte) ([][]byte, error) { return l.histories[string(o)], nil }

func TestEmittedEvents(t *testing.T) {
	v := load(t)
	l := fakeLog{histories: map[string][][]byte{}, blocks: map[string][]byte{}}
	for _, th := range v.Log.Threads {
		l.threads = append(l.threads, unhex(t, th))
	}
	for k, h := range v.Log.Histories {
		for _, c := range h {
			l.histories[string(unhex(t, k))] = append(l.histories[string(unhex(t, k))], unhex(t, c))
		}
	}
	for k, b := range v.Log.Blocks {
		l.blocks[string(unhex(t, k))] = unhex(t, b)
	}
	got, err := EmittedEvents(l, func(rec map[string]any) (any, bool) {
		return fmt.Sprintf("%v %v %v", rec["event"], rec["app"], rec["topic"]), true
	})
	if err != nil {
		t.Fatal(err)
	}
	var gs []string
	for _, g := range got {
		gs = append(gs, g.(string))
	}
	if fmt.Sprint(gs) != fmt.Sprint(v.Log.Order) {
		t.Errorf("order: Go %v, Node %v", gs, v.Log.Order)
	}
	t.Logf("%d events in Node's order", len(gs))
}
