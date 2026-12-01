package broadcast

// Out — the durable queue (arc.ts:447-561): each transaction is queued in host.db (broadcast_queue, by
// txid: the bytes for Arcade, who broadcast it) and posted to Arcade's POST /tx in Extended Format (the
// BEEF's subject with its inputs' sources) under the host's one callback token (X-CallbackToken,
// X-FullStatusUpdates: true, X-CallbackUrl when the host has a public webhook URL). Nothing else is ever
// posted. A restart picks the queue up where it was; a transaction queued again while queued is one row
// (its broadcasters added).

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
)

// Enqueue: a broadcast event from handle — the transaction's bytes and its BEEF (nil: the event carried
// none). Queued durably and posted; the txid, or queued false when nothing is queued (the bytes are not a
// transaction, or there is no Extended Format to post: ArcadeBody — a host error on the instance's log,
// the instance told nothing).
func (r *remote) Enqueue(handle string, tx, beef []byte) (string, bool) {
	raw, ok := txidOf(tx)
	if !ok {
		r.say(handle, "broadcast: the event's transaction does not parse: dropped")
		return "", false
	}
	fail := func(why string) (string, bool) {
		r.say(handle, fmt.Sprintf("ERROR broadcast %s: not posted: %s", raw, why))
		return "", false
	}
	if beef == nil {
		return fail("the event carries no BEEF (a host defect: the chain app sends one)")
	}
	b := ArcadeBody(beef)
	if b.Txid != "" && b.Txid != raw {
		return fail(fmt.Sprintf("the event's BEEF is of %s, not of its transaction (a chain-app defect)", b.Txid))
	}
	if b.Why != "" {
		if b.Mined {
			return fail(b.Why + " (a chain-app defect: a linked transaction is never broadcast)")
		}
		return fail(b.Why)
	}
	if err := r.db.QueueBroadcast(raw, b.Bytes, handle, r.now()); err != nil {
		r.say("router", "broadcast queue: "+err.Error())
		return "", false
	}
	r.kick()
	return raw, true
}

// kick: post what is due now, then wait for the next.
func (r *remote) kick() {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	if r.pumping {
		r.again = true
		r.mu.Unlock()
		return
	}
	r.pumping = true
	done := make(chan struct{})
	r.pumpDone = done
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.mu.Unlock()
	// What is due is read here, in the caller (arc.ts pump reads dueBroadcasts before its first await): a
	// transaction queued while these are posted waits for the next round, so several broadcasts of one step
	// are posted in the order they were queued (a parent before its child), as Node posts them.
	rows, err := r.db.DueBroadcasts(r.now())
	go func() {
		if err == nil {
			err = r.pump(rows)
		}
		if err != nil {
			r.say("router", "broadcast queue: "+err.Error())
		}
		r.mu.Lock()
		r.pumping = false
		again := r.again
		r.again = false
		r.mu.Unlock()
		close(done)
		if again {
			r.kick()
		}
	}()
}

func (r *remote) isStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped
}

func (r *remote) pump(rows []hostdb.Queued) error {
	for _, row := range rows {
		if r.isStopped() {
			return nil
		}
		if err := r.post(row); err != nil {
			return err
		}
	}
	next, has, err := r.db.NextBroadcastAt()
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if has && !r.stopped {
		wait := next - r.now()
		if wait < 0 {
			wait = 0
		}
		wait++
		if wait > math.MaxInt32 {
			wait = math.MaxInt32
		}
		r.timer = time.AfterFunc(time.Duration(wait)*time.Millisecond, r.kick)
	}
	return nil
}

type arcAnswer struct {
	status  int
	headers map[string]string
	body    []byte
}

func (r *remote) post(row hostdb.Queued) error {
	from := "router"
	if len(row.Instances) > 0 {
		from = row.Instances[0]
	}
	h := map[string]string{"content-type": "application/octet-stream", "x-callbacktoken": r.c.Token, "x-fullstatusupdates": "true"}
	if r.c.CallbackURL != "" {
		h["x-callbackurl"] = r.c.CallbackURL
	}
	t0 := r.now()
	a := r.arcade("POST", "/tx", h, row.Body)
	r.mu.Lock()
	r.stats.posted++
	r.mu.Unlock()
	what := summary(a.body)
	queued := t0 - row.Since
	line := fmt.Sprintf("broadcast %s → Arcade: ", short(row.Txid))
	if a.status != 0 {
		line += fmt.Sprintf("HTTP %d", a.status)
	} else {
		line += "no answer"
	}
	if what != "" {
		line += " " + what
	}
	line += fmt.Sprintf(" · %d ms", r.now()-t0)
	if queued > 0 {
		line += fmt.Sprintf(" · queued %d ms", queued)
	}
	r.say(from, line)
	v := map[string]any{}
	if x, err := parseJSON(a.body); err == nil {
		if m, ok := x.(map[string]any); ok {
			v = m
		}
	}
	ans := AnswerOf(a.status, v)
	switch ans.Class {
	case ClassStatus, ClassInvalid:
		// Taken (or a duplicate's current status), or the transaction is invalid: the row goes, and the
		// answer is a status — into the broadcasters only if it is a REJECTED or a proof (rule 8).
		if err := r.db.UnqueueBroadcast(row.Txid); err != nil {
			return err
		}
		st := make(map[string]any, len(ans.Status)+1)
		for k, x := range ans.Status {
			st[k] = x
		}
		st["txid"] = row.Txid
		_, err := r.deliver(st, "post", row.Instances)
		return err
	case ClassOurs:
		// Our payload or request at fault: the same bytes cannot succeed, so the row goes; no verdict.
		if err := r.db.UnqueueBroadcast(row.Txid); err != nil {
			return err
		}
		hs := row.Instances
		if len(hs) == 0 {
			hs = []string{"router"}
		}
		for _, h := range hs {
			r.say(h, fmt.Sprintf("ERROR broadcast %s: Arcade refused our request (%s): a host defect, not a verdict on the transaction — dropped from the queue, its status unchanged", row.Txid, ans.Why))
		}
		return nil
	}
	// Not taken (backpressure, unreachable, or not final yet: 476): tried again later, until given up.
	at := r.now()
	giveUp := r.c.GiveUp
	if giveUp == 0 {
		giveUp = 24 * time.Hour
	}
	if at-row.Since >= giveUp.Milliseconds() {
		if err := r.db.UnqueueBroadcast(row.Txid); err != nil {
			return err
		}
		r.say(from, fmt.Sprintf("broadcast %s: Arcade did not take it in %d s: dropped (the instance abandons it)", short(row.Txid), int64(math.Floor(float64(at-row.Since)/1000+0.5))))
		return nil
	}
	min, max := r.c.Retry.Min.Milliseconds(), r.c.Retry.Max.Milliseconds()
	if r.c.Retry.Min == 0 && r.c.Retry.Max == 0 {
		min, max = 1000, 300_000
	}
	n := row.Attempts
	if n > 30 {
		n = 30
	}
	wait := float64(min) * math.Pow(2, float64(n))
	if wait > float64(max) {
		wait = float64(max)
	}
	if ra, ok := retryAfter(a.headers["retry-after"]); ok && ra*1000 > wait {
		wait = ra * 1000
	}
	status := "no answer"
	if a.status != 0 {
		status = strconv.Itoa(a.status)
	}
	return r.db.RetryBroadcast(row.Txid, at+int64(wait), strings.TrimSpace(status+" "+what))
}

// retryAfter: Number(header) when finite (a missing header: none).
func retryAfter(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	t := jsTrim(s)
	if t == "" {
		return 0, true
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || strings.ContainsAny(t, "iInN_xXpP") {
		return 0, false
	}
	return f, true
}

// arcade: one call to Arcade; no answer: status 0, the body {title: "Arcade unreachable", extraInfo}.
func (r *remote) arcade(method, path string, headers map[string]string, body []byte) arcAnswer {
	timeout := r.c.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	unreachable := func(err error) arcAnswer {
		return arcAnswer{headers: map[string]string{"content-type": "application/json"},
			body: door.Stringify(door.Obj{{K: "title", V: "Arcade unreachable"}, {K: "extraInfo", V: err.Error()}})}
	}
	req, err := http.NewRequestWithContext(ctx, method, r.c.URL+path, bytes.NewReader(body))
	if err != nil {
		return unreachable(err)
	}
	req.Header.Set("accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := r.client.Do(req)
	if err != nil {
		return unreachable(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return unreachable(err)
	}
	h := map[string]string{"content-type": "application/json"}
	if ct := res.Header.Get("content-type"); ct != "" {
		h["content-type"] = ct
	}
	if ra := res.Header.Get("retry-after"); ra != "" {
		h["retry-after"] = ra
	}
	return arcAnswer{status: res.StatusCode, headers: h, body: b}
}

// summary: an Arcade answer in a few words for the log — its txStatus, else its reason / title /
// extraInfo (the first 4000 bytes read as JSON).
func summary(body []byte) string {
	if len(body) > 4000 {
		body = body[:4000]
	}
	v, err := parseJSON(body)
	if err != nil {
		return ""
	}
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	for _, k := range []string{"txStatus", "reason", "title", "extraInfo"} {
		if x, has := m[k]; has && x != nil {
			return jsString(x)
		}
	}
	return ""
}
