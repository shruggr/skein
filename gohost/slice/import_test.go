//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

// The importer (agent-env plans/opns-overlay/plan-real-chain.md 3.3; build-real-chain-1.md 1b) end
// to end with the OpNS app (SKEIN_OPNS_DIR): the whole host, the real kernel, chain node and OpNS
// instance; the header follower over go-chaintracks' client reading a stand-in chaintracks; the
// importer over go-overlay-services' own GASP client reading a stand-in go-overlay source (its
// `requestSyncResponse` answered with go-overlay-services' own gasp types, and `/beef/<txid>`
// answering Atomic BEEF as 1sat-stack does). The transactions are the app's real mainnet fixtures;
// each mined one is put in a regtest block made here, whose header only the follower hands the host.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ctclient "github.com/bsv-blockchain/go-chaintracks/client"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/headers"
	"github.com/shruggr/skein/gohost/importer"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// overlaySource: a stand-in go-overlay-services node for one topic: the list (scores in the order
// entries are added) and each listed transaction's Atomic BEEF (go-sdk). Test code only.
type overlaySource struct {
	t     testing.TB
	topic string
	srv   *httptest.Server

	mu     sync.Mutex
	list   []*gasp.Output
	beefs  map[string][]byte
	asks   int // list requests
	score  float64
	unseen map[string]bool // txids whose BEEF is answered 404
}

func newOverlaySource(t testing.TB, topic string) *overlaySource {
	s := &overlaySource{t: t, topic: topic, beefs: map[string][]byte{}, unseen: map[string]bool{}, score: 1764800000}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /overlay/requestSyncResponse", s.sync)
	mux.HandleFunc("GET /beef/{txid}", s.beef)
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

// add: tx listed (output vout) with the next score, its BEEF answered from now on.
func (s *overlaySource) add(tx *transaction.Transaction, vout uint32) {
	s.t.Helper()
	b, err := tx.AtomicBEEF(false)
	if err != nil {
		s.t.Fatalf("the Atomic BEEF of %s: %v", tx.TxID(), err)
	}
	s.serve(tx, b)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.score += 0.001
	s.list = append(s.list, &gasp.Output{Txid: *tx.TxID(), OutputIndex: vout, Score: s.score})
}

// serve: tx's BEEF answered (not listed).
func (s *overlaySource) serve(tx *transaction.Transaction, b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beefs[tx.TxID().String()] = b
}

func (s *overlaySource) sync(w http.ResponseWriter, r *http.Request) {
	var req gasp.InitialRequest
	if r.Header.Get("X-BSV-Topic") != s.topic || json.NewDecoder(r.Body).Decode(&req) != nil || req.Version < 1 {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.asks++
	out := []*gasp.Output{}
	for _, o := range s.list {
		if o.Score > req.Since && (req.Limit == 0 || uint32(len(out)) < req.Limit) {
			out = append(out, o)
		}
	}
	s.mu.Unlock()
	json.NewEncoder(w).Encode(&gasp.InitialResponse{UTXOList: out, Since: req.Since})
}

func (s *overlaySource) beef(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	b, ok := s.beefs[r.PathValue("txid")]
	s.mu.Unlock()
	if !ok {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(b)
}

// TestImportOpns: the importer takes the OpNS tree from a go-overlay source into the OpNS instance:
//  1. a list whose second entry is a mint listed before its node parent (the parent is fetched and
//     submitted first, on the overlay's "cannot judge" answer), two mined mints, an unmined mint
//     carried with its mined ancestors, and a mint whose node parent the source has no BEEF for
//     (skipped, counted); the headers reach the host only through the follower, and the pass waits
//     for it;
//  2. the reads answer exactly as TestOpns's step 8 (the same seven transactions admitted);
//  3. a second pass, one entry appended: only that one (and the marker's own entry again) is sent;
//  4. a stop and a start: the marker file holds; a pass sends nothing new.
func TestImportOpns(t *testing.T) {
	awaitsOverlay(t)
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e, fx := opnsEnv(t, b, opts{})
		tracks := chaintest.NewTracks(t)
		src := newOverlaySource(t, "tm_opns")

		// The chain the source's overlay saw: every mined fixture in a block of its own.
		g, s, j := fx.tx("58b7558e"), fx.tx("935e2a47"), fx.tx("2b00ff12")
		sh, fund, shr := fx.tx("29ad92e0"), fx.tx("0d5b5b63"), fx.tx("2b17a6c5")
		sc, a, bsa := fx.tx("613a8a5d"), fx.tx("2320c9d7"), fx.tx("4953bef7")
		for _, tx := range []*transaction.Transaction{g, s, j, sh, fund, shr, bsa} {
			e.put(tracks, e.mine(tx))
		}
		for _, tx := range []*transaction.Transaction{sc, a} { // unmined; their fundings mined
			e.put(tracks, e.mine(fx.byID[*tx.Inputs[1].SourceTXID]))
			fx.link(tx)
		}

		// 1. The list: g, j (before its parent s), s, sh, shr (mined alone), sc (unmined), bsa (its
		// node parent unknown to the source).
		for _, tx := range []*transaction.Transaction{g, j, s, sh, shr, sc, bsa} {
			src.add(tx, 0)
		}
		f, err := headers.New(headers.Config{Chain: e.h.Chain(), Source: ctclient.New(tracks.URL()), Page: 8, Interval: time.Hour, Log: quiet})
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(e.cfg.Home, "import.opns")
		im, err := importer.New(importer.Config{Front: e.h.Front(), Handle: opnsHandle, Path: "/opns/submit",
			Endpoint: src.srv.URL + "/overlay", Topic: "tm_opns", BEEF: src.srv.URL + "/beef/", Marker: marker, Page: 3,
			Ready: f.WaitCaughtUp, Log: quiet})
		if err != nil {
			t.Fatal(err)
		}
		passed := make(chan struct{})
		var st importer.Stats
		go func() {
			defer close(passed)
			st, err = im.Pass(context.Background())
		}()
		select {
		case <-passed:
			t.Fatal("the pass ran before the headers were in")
		case <-time.After(300 * time.Millisecond):
		}
		f.Start(context.Background())
		t.Cleanup(f.Close)
		<-passed
		if err != nil || st.Stopped != "" {
			t.Fatalf("the first pass: %+v %v", st, err)
		}
		// Listed 7; admitted g, s (as j's parent), j, s again (known), sh, shr, sc = 7, of which one
		// parent; bsa unresolved.
		if st.Listed != 7 || st.Admitted != 7 || st.Parents != 1 || st.Unresolved != 1 || st.Declined != 0 || st.Conflict != 0 {
			t.Fatalf("the first pass: %+v", st)
		}
		e.opnsSettled()
		for _, tx := range []*transaction.Transaction{g, s, j, sh, shr, sc} {
			if v := e.opnsVerdict(tx); v != "admitted" && !(tx == g && v == "") {
				t.Fatalf("%s: verdict %q", tx.TxID(), v)
			}
		}

		// 2. The second pass: `a` appended; only it is new.
		src.add(a, 0)
		st, err = im.Pass(context.Background())
		if err != nil || st.Stopped != "" || st.Admitted < 1 || st.Listed > 2 {
			t.Fatalf("the follow pass: %+v %v", st, err)
		}
		e.opnsSettled()
		e.opnsReads(fx) // the exact bodies of TestOpns step 8

		// 3. A stop and a start: the marker stands; a pass sends only the marker's own entry again.
		e.stop()
		e.start()
		im2, err := importer.New(importer.Config{Front: e.h.Front(), Handle: opnsHandle, Path: "/opns/submit",
			Endpoint: src.srv.URL + "/overlay", Topic: "tm_opns", BEEF: src.srv.URL + "/beef/", Marker: marker, Log: quiet})
		if err != nil {
			t.Fatal(err)
		}
		nN := e.tipN(node)
		st, err = im2.Pass(context.Background())
		if err != nil || st.Listed != 1 || st.Admitted != 1 || e.tipN(node) != nN {
			t.Fatalf("after a restart: %+v %v (node %d → %d)", st, err, nN, e.tipN(node))
		}
		e.opnsReads(fx)
	})
}

// TestImportStops: a pass stops at an entry the node cannot check yet (its block's header not taken:
// 400 ERR_BEEF), keeps its marker before it, and the next pass, after the header, takes it.
func TestImportStops(t *testing.T) {
	awaitsOverlay(t)
	b := enginetest.Backends()[0]
	e, fx := opnsEnv(t, b, opts{})
	src := newOverlaySource(t, "tm_opns")
	g, s := fx.tx("58b7558e"), fx.tx("935e2a47")
	e.minedAlone(g)
	sRaw := e.mine(s) // s's header made, not taken
	src.add(g, 0)
	src.add(s, 0)
	marker := filepath.Join(e.cfg.Home, "import.opns")
	im, err := importer.New(importer.Config{Front: e.h.Front(), Handle: opnsHandle, Path: "/opns/submit",
		Endpoint: src.srv.URL + "/overlay", Topic: "tm_opns", BEEF: src.srv.URL + "/beef/", Marker: marker, Log: quiet})
	if err != nil {
		t.Fatal(err)
	}
	st, err := im.Pass(context.Background())
	if err != nil || st.Admitted != 1 || st.StoppedAt != s.TxID().String() || !strings.Contains(st.Stopped, "ERR_BEEF") {
		t.Fatalf("the pass: %+v %v", st, err)
	}
	t.Logf("stopped: %s", st.Stopped)
	e.headers(sRaw)
	st, err = im.Pass(context.Background())
	if err != nil || st.Stopped != "" || st.Admitted != 2 { // g again (the marker's own score), then s
		t.Fatalf("the next pass: %+v %v", st, err)
	}
	if e.opnsVerdict(s) != "admitted" {
		e.opnsSettled()
		if e.opnsVerdict(s) != "admitted" {
			t.Fatal("s not admitted")
		}
	}
}
