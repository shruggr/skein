// Package importer brings a topic's history from an existing overlay (a go-overlay-services node)
// into an instance on this host, through the instance's own submit row (agent-env
// plans/opns-overlay/plan-real-chain.md 3.3; ruling Q2: build-real-chain-1.md).
//
// It trusts the source for nothing: every transaction goes in as a BEEF through the submit row any
// public sender uses (Front.ServeRecord, an unsigned record), so the chain node proves every merkle
// path against this host's own headers and the instance's topic judges every transaction. The source
// only supplies the list and the bytes.
//
//   - The list: the topic's outputs in the order that overlay admitted them, from go-overlay-services'
//     own GASP client (engine.NewOverlayGASPRemote → GetInitialResponse, `POST <endpoint>/requestSyncResponse`,
//     header X-BSV-Topic), paged by score. Each txid is taken once, in list order.
//   - The bytes: `GET <beef base><txid>`, an Atomic BEEF (a mined transaction with its merkle path;
//     an unmined one with its unmined ancestors), as 1sat-stack's `/1sat/beef/<txid>` answers.
//
// Answers, and what the importer does with each (the submit row's answers: OpNS plan 2 A.6):
//   - 200: admitted (or known already: the node's ERR_KNOWN, answered from the overlay).
//   - 422 `Unknown: <topic>: MissingParents: <txid>,…`: the topic cannot judge it until those are in.
//     They are fetched and submitted first (depth-first, at most MaxDepth deep), then it again. The
//     txids are read from the refusal's description text (finding F6: no structured field yet).
//   - 202 (the instance had not heard within the answer wait): sent again.
//   - 422 NotAdmitted (the topic declined it), 409 (ERR_SPENT / ERR_HELD / ERR_REORGED / ERR_CONFLICT:
//     a competing transaction holds its input): counted, skipped, the pass goes on.
//   - A missing parent the source answers 404 for: the entry cannot be judged from this source;
//     counted (Unresolved), skipped, the pass goes on.
//   - Anything else (400 ERR_BEEF — e.g. a header the follower has not taken yet —, a 5xx, a source
//     that does not answer): the pass STOPS there and its marker is not moved past it; the next pass
//     starts from the marker again.
//
// The marker: the score of the last list entry a pass finished, kept in a file (ruling Q-N2) so a
// restart does not resend the whole history. A pass asks from just below it (scores are floats and
// the source's `since` is exclusive), so an entry sharing the marker's score is not skipped; what is
// sent twice is answered "known".
//
// Nothing here knows any app: the topic, the endpoint, the BEEF base, the instance and its submit
// path are Config.
package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"

	"github.com/shruggr/skein/gohost/front"
)

// Defaults.
const (
	DefaultPage     = 1000 // list entries per request (go-overlay-services' own DefaultGASPSyncLimit)
	DefaultMaxDepth = 64   // missing parents fetched on behalf of one entry, depth
	DefaultRetries  = 5    // 202 answers before the pass stops at an entry
	maxBEEF         = 64 << 20
)

// Config of an Importer. Front, Handle, Path, Endpoint, Topic and BEEF are required.
type Config struct {
	Front  *front.Front // the host's front (Host.Front())
	Handle string       // the instance
	Path   string       // its submit row, e.g. "/opns/submit"

	Endpoint string // the source's GASP endpoint, e.g. http://127.0.0.1:8080/1sat/opns/overlay
	Topic    string // the source's topic name, e.g. tm_opns
	BEEF     string // the BEEF base; txid appended, e.g. http://127.0.0.1:8080/1sat/beef/

	Marker string // the marker file; "" → none (every pass from the start)

	Page     uint32        // DefaultPage when 0
	MaxDepth int           // DefaultMaxDepth when 0
	Client   *http.Client  // nil → a client with a 60 s timeout
	Log      *slog.Logger  // nil → slog.Default()
	Interval time.Duration // Follow's wait between passes (60 s when 0)
	// Ready: called before each pass (nil: none); a pass waits for it (the header follower's
	// WaitCaughtUp: no merkle path can be checked before the headers are in).
	Ready func(ctx context.Context) error
}

// Stats: what one pass did.
type Stats struct {
	Listed     int     // distinct txids the list named
	Admitted   int     // 200 (admitted, or known already)
	Parents    int     // of those, missing parents fetched on an entry's behalf
	Declined   int     // 422 NotAdmitted
	Conflict   int     // 409
	Unresolved int     // entries skipped: a missing parent the source has no BEEF for (404)
	Marker     float64 // the marker after the pass
	Stopped    string  // why the pass stopped early ("" when it reached the list's end)
	StoppedAt  string  // the txid it stopped at
}

// Importer: see the package comment. One pass at a time.
type Importer struct {
	c      Config
	log    *slog.Logger
	remote *engine.OverlayGASPRemote

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// New: an Importer over c.
func New(c Config) (*Importer, error) {
	if c.Front == nil || c.Handle == "" || c.Path == "" || c.Endpoint == "" || c.Topic == "" || c.BEEF == "" {
		return nil, errors.New("importer: Config.Front, Handle, Path, Endpoint, Topic and BEEF are required")
	}
	if c.Page == 0 {
		c.Page = DefaultPage
	}
	if c.MaxDepth <= 0 {
		c.MaxDepth = DefaultMaxDepth
	}
	if c.Client == nil {
		c.Client = &http.Client{Timeout: 60 * time.Second}
	}
	if c.Interval <= 0 {
		c.Interval = 60 * time.Second
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	return &Importer{c: c, log: log, remote: engine.NewOverlayGASPRemote(strings.TrimSuffix(c.Endpoint, "/"), c.Topic, c.Client, 1)}, nil
}

// errStop: the pass stops at an entry (its marker not moved past it).
type errStop struct {
	why  string
	txid string
}

func (e *errStop) Error() string { return e.why }

// Pass: one pass from the marker to the end of the list. A stop at an entry is not an error (Stats
// says where and why); an error is a list or marker that could not be read or written.
func (im *Importer) Pass(ctx context.Context) (Stats, error) {
	var st Stats
	if im.c.Ready != nil {
		if err := im.c.Ready(ctx); err != nil {
			return st, err
		}
	}
	marker, has, err := im.readMarker()
	if err != nil {
		return st, err
	}
	st.Marker = marker
	since := 0.0
	if has {
		since = math.Nextafter(marker, math.Inf(-1)) // `since` is exclusive: the marker's own score again
	}
	seen := map[string]bool{}
	for {
		resp, err := im.remote.GetInitialResponse(ctx, &gasp.InitialRequest{Version: 1, Since: since, Limit: im.c.Page})
		if err != nil {
			return st, fmt.Errorf("importer: the list from %s (since %v): %w", im.c.Endpoint, since, err)
		}
		last := since
		for _, o := range resp.UTXOList {
			if o == nil {
				continue
			}
			if o.Score > last {
				last = o.Score
			}
			txid := o.Txid.String()
			if !seen[txid] {
				seen[txid] = true
				st.Listed++
				if err := im.entry(ctx, txid, &st); err != nil {
					var stop *errStop
					if errors.As(err, &stop) {
						st.Stopped, st.StoppedAt = stop.why, stop.txid
						return st, nil
					}
					return st, err
				}
			}
			if o.Score > st.Marker || !has {
				st.Marker, has = o.Score, true
				if err := im.writeMarker(st.Marker); err != nil {
					return st, err
				}
			}
		}
		if len(resp.UTXOList) < int(im.c.Page) || last <= since {
			return st, nil
		}
		since = math.Nextafter(last, math.Inf(-1))
	}
}

// entry: one list entry (with any parents it needs first).
func (im *Importer) entry(ctx context.Context, txid string, st *Stats) error {
	return im.submit(ctx, txid, st, 0)
}

func (im *Importer) submit(ctx context.Context, txid string, st *Stats, depth int) error {
	beef, status, err := im.fetch(ctx, txid)
	if status == http.StatusNotFound && depth > 0 {
		return errUnresolved
	}
	if err != nil {
		return &errStop{why: err.Error(), txid: txid}
	}
	for try := 0; ; try++ {
		status, code, desc, body := im.post(ctx, beef)
		switch {
		case status == 0:
			return &errStop{why: "no answer from the instance (the host stopping?)", txid: txid}
		case status == http.StatusOK:
			st.Admitted++
			if depth > 0 {
				st.Parents++
			}
			return nil
		case status == http.StatusAccepted && try < DefaultRetries:
			continue // recorded at the node; the instance had not heard yet: send it again
		case status == http.StatusUnprocessableEntity && strings.HasPrefix(desc, "Unknown: "):
			missing := missingParents(desc)
			if len(missing) == 0 || depth >= im.c.MaxDepth || try > 0 {
				return &errStop{why: fmt.Sprintf("%d %s: %s", status, code, desc), txid: txid}
			}
			for _, p := range missing {
				if err := im.submit(ctx, p, st, depth+1); err != nil {
					if errors.Is(err, errUnresolved) && depth == 0 {
						st.Unresolved++
						im.log.Info("importer: a parent the source has no BEEF for; skipped", "txid", txid, "parent", p)
						return nil
					}
					return err
				}
			}
			continue // the parents are in: this one again
		case status == http.StatusUnprocessableEntity:
			st.Declined++
			im.log.Info("importer: the topic declined it", "txid", txid, "code", code, "description", desc)
			return nil
		case status == http.StatusConflict:
			st.Conflict++
			im.log.Info("importer: refused at the node (a competing transaction)", "txid", txid, "code", code, "description", desc)
			return nil
		default:
			return &errStop{why: fmt.Sprintf("%d %s: %s %s", status, code, desc, short(body)), txid: txid}
		}
	}
}

// post: the BEEF to the instance's submit row as an unsigned request record (the row any public
// sender uses): status, refusal code and description, body.
func (im *Importer) post(ctx context.Context, beef []byte) (int, string, string, []byte) {
	rw := httptest.NewRecorder()
	im.c.Front.ServeRecord(ctx, rw, im.c.Handle, 0, front.Record{Method: http.MethodPost, Path: im.c.Path,
		Headers: map[string]string{"content-type": "application/octet-stream"}, Body: beef})
	if rw.Body.Len() == 0 && len(rw.Header()) == 0 {
		return 0, "", "", nil
	}
	var e struct{ Status, Code, Description string }
	if json.Unmarshal(rw.Body.Bytes(), &e) == nil && e.Status == "error" {
		return rw.Code, e.Code, e.Description, rw.Body.Bytes()
	}
	return rw.Code, "", "", rw.Body.Bytes()
}

// errUnresolved: a missing parent the source has no BEEF for.
var errUnresolved = errors.New("importer: the source has no BEEF for a missing parent")

// fetch: GET <BEEF base><txid>: the bytes, the HTTP status (0: no answer).
func (im *Importer) fetch(ctx context.Context, txid string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, im.c.BEEF+txid, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := im.c.Client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("the BEEF of %s: %w", txid, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBEEF))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("the BEEF of %s: %w", txid, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("the BEEF of %s: %d %s", txid, resp.StatusCode, short(b))
	}
	return b, resp.StatusCode, nil
}

// missingParents: the txids of "Unknown: <topic>: MissingParents: <hex>,…[; <topic>: …]" (the
// overlay engine's text, skein-overlay src/submit.zig unknown_prefix), each once.
func missingParents(desc string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(strings.TrimPrefix(desc, "Unknown: "), "; ") {
		_, list, ok := strings.Cut(part, "MissingParents: ")
		if !ok {
			continue
		}
		for _, id := range strings.Split(list, ",") {
			id = strings.TrimSpace(id)
			if len(id) == 64 && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

func short(b []byte) string {
	if len(b) > 200 {
		return string(b[:200]) + "…"
	}
	return string(bytes.TrimSpace(b))
}

// readMarker: the marker file's score (has false: no file, or no marker configured).
func (im *Importer) readMarker() (float64, bool, error) {
	if im.c.Marker == "" {
		return 0, false, nil
	}
	b, err := os.ReadFile(im.c.Marker)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	} else if err != nil {
		return 0, false, fmt.Errorf("importer: the marker: %w", err)
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
		return 0, false, fmt.Errorf("importer: the marker %s: %w", im.c.Marker, err)
	}
	return f, true, nil
}

// writeMarker: the score, written whole (a temporary file renamed over the marker).
func (im *Importer) writeMarker(score float64) error {
	if im.c.Marker == "" {
		return nil
	}
	tmp := im.c.Marker + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.FormatFloat(score, 'g', -1, 64)+"\n"), 0o600); err != nil {
		return fmt.Errorf("importer: the marker: %w", err)
	}
	if err := os.Rename(tmp, im.c.Marker); err != nil {
		return fmt.Errorf("importer: the marker: %w", err)
	}
	return nil
}

// Follow: passes until Close — one now, then one every Interval (ruling Q3: keeping up through the
// source until new transactions are submitted to this host directly). Each pass is logged.
func (im *Importer) Follow(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	im.mu.Lock()
	im.cancel, im.done = cancel, make(chan struct{})
	done := im.done
	im.mu.Unlock()
	go func() {
		defer close(done)
		for {
			start := time.Now()
			st, err := im.Pass(ctx)
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil:
				im.log.Warn("importer: a pass failed", "error", err)
			case st.Stopped != "":
				im.log.Warn("importer: a pass stopped; the next starts there again", "listed", st.Listed, "admitted", st.Admitted,
					"parents", st.Parents, "declined", st.Declined, "conflict", st.Conflict, "at", st.StoppedAt, "why", st.Stopped)
			case st.Listed > 0:
				im.log.Info("importer: a pass", "listed", st.Listed, "admitted", st.Admitted, "parents", st.Parents,
					"declined", st.Declined, "conflict", st.Conflict, "unresolved", st.Unresolved, "marker", st.Marker, "took", time.Since(start).Round(time.Millisecond))
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(im.c.Interval):
			}
		}
	}()
}

// Close: stops Follow and waits for its pass to end.
func (im *Importer) Close() {
	im.mu.Lock()
	cancel, done := im.cancel, im.done
	im.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}
