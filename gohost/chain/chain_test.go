package chain

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
)

// A registration through the whole path: the instance's CHECK on a view hands off one pass; the
// node's entry is exactly C1's register arrival; the node commits 200 {txids}; the watcher's event
// is in Registration.Events; the unproven transaction is broadcast, the mined one not; nothing is
// written in the instance.
func TestRegister(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		f := v.funded(1)
		t1 := v.chain.spend(f, 0, 900)
		body := beefOf(t, t1)
		ovTip, nodeLen := v.tipEntry("ov"), v.logLen(node)

		s := v.submit(context.Background(), "ov", "/submit", body)
		c := v.one(s)
		ans := v.answer(c)
		if ans["status"] != int64(200) {
			t.Fatalf("%v", ans)
		}
		got, err := dagcbor.Map(ans["body"].([]byte))
		if err != nil {
			t.Fatal(err)
		}
		want := []any{f.TxID().String(), t1.TxID().String()}
		if txids, _ := got["txids"].([]any); len(txids) != 2 || txids[0] != want[0] || txids[1] != want[1] {
			t.Fatalf("txids %v, want %v", got["txids"], want)
		}
		// The node's new entry: C1's arrival (its body is now the envelope chain.beef put there;
		// the arrival's bytes are TestRegisterArrival's).
		if n := v.logLen(node); n != nodeLen+1 {
			t.Fatalf("node log %d → %d", nodeLen, n)
		}
		req := v.resolve(v.tipEntry(node)["request"]).(map[string]any)
		pay := v.resolve(req["payload"]).(map[string]any)
		if pay["method"] != "POST" || pay["path"] != "/chain/register" || pay["query"] != "?watcher=ov&callback=next%2Fsvc" ||
			len(pay["headers"].(map[string]any)) != 0 || pay["body"] == nil {
			t.Fatalf("the register arrival: %v", pay)
		}
		// The watcher's event, with its place.
		ev := s.regs[0].Events
		if len(ev) != 1 || ev[0].Address != "chain/watch/ov/next/svc" || ev[0].Place == nil || ev[0].Place.S < 1 {
			t.Fatalf("events %+v", ev)
		}
		rec, _ := dagcbor.Map(ev[0].Message)
		if rec["watcher"] != "ov" || rec["callback"] != "next/svc" || len(rec["changes"].([]any)) != 2 {
			t.Fatalf("the event record %v", rec)
		}
		// The same event went on to the sink (for delivery).
		if all := v.sink.emits(t, "chain/watch/ov/next/svc"); len(all) != 1 || !bytes.Equal(all[0].Message, ev[0].Message) {
			t.Fatalf("sink %+v", all)
		}
		// Broadcast: t1 (unproven), not f (mined).
		bs := v.bc.all()
		if len(bs) != 1 || !bytes.Equal(bs[0].Raw, t1.Bytes()) || len(bs[0].Beef) == 0 || !bs[0].Tx.Defined() {
			t.Fatalf("broadcasts %+v", bs)
		}
		// Nothing written in the instance.
		if after := v.tipEntry("ov"); after["n"] != ovTip["n"] {
			t.Fatalf("the instance's log moved: %v → %v", ovTip["n"], after["n"])
		}
	})
}

// The node's refusal at its CHECK reaches the instance's CHECK as given; no ticket, nothing at the
// node.
func TestNodeRefusal(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		v.funded(1)
		// A parent "mined" at a height the node has no header for: the BEEF does not verify.
		ghost := v.chain.fund(1)
		ghost.MerklePath = transaction.NewMerklePath(99, [][]*transaction.PathElement{{{Offset: 0, Hash: ghost.TxID(), Txid: &yes}}})
		bad := beefOf(t, v.chain.spend(ghost, 0, 800))
		n := v.logLen(node)
		for _, body := range [][]byte{bad, []byte("not a beef")} {
			s := v.submit(context.Background(), "ov", "/submit", body)
			if s.regs != nil || s.err != nil {
				t.Fatalf("%+v", s)
			}
			ref := v.expectRefused(s.reply, 400, "ERR_BEEF")
			if ref["reason"] == "" {
				t.Fatal("no reason")
			}
		}
		if v.logLen(node) != n || len(v.bc.all()) != 0 {
			t.Fatal("written at the node")
		}
	})
}

// The node's writer refuses: the same BEEF again for the same watcher → 409 ERR_KNOWN; another
// spend of the same output → 409 ERR_SPENT. Nothing written at the node, no event, no broadcast.
func TestCommitRefusals(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		f := v.funded(1)
		body := beefOf(t, v.chain.spend(f, 0, 900))
		v.one(v.submit(context.Background(), "ov", "/submit", body))
		n, events, bcs := v.logLen(node), len(v.sink.emits(t, "")), len(v.bc.all())
		for _, c := range []struct {
			body []byte
			code string
		}{{body, "ERR_KNOWN"}, {beefOf(t, v.chain.spend(f, 0, 800)), "ERR_SPENT"}} {
			s := v.submit(context.Background(), "ov", "/submit", c.body)
			if s.err != nil || len(s.regs) != 1 || s.regs[0].Err != nil {
				t.Fatalf("%+v", s)
			}
			v.expectRefused(s.regs[0].Committed.Reply, 409, c.code)
			if len(s.regs[0].Events) != 0 {
				t.Fatal(s.regs[0].Events)
			}
		}
		if v.logLen(node) != n || len(v.sink.emits(t, "")) != events || len(v.bc.all()) != bcs {
			t.Fatal("written at the node")
		}
	})
}

// Two chain.beef checks on one row: two passes, committed in order in one node job; the second
// (the same BEEF, the same watcher) refused ERR_KNOWN without stopping anything.
func TestTwoTickets(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		f := v.funded(1)
		n := v.logLen(node)
		body := beefOf(t, v.chain.spend(f, 0, 900))
		s := v.submit(context.Background(), "ov", "/submit2", body)
		if s.err != nil || len(s.regs) != 2 {
			t.Fatalf("%+v", s)
		}
		if committed(s.regs[0].Committed) == nil || s.regs[1].Err != nil {
			t.Fatalf("%+v", s.regs)
		}
		v.expectRefused(s.regs[1].Committed.Reply, 409, "ERR_KNOWN")
		if v.logLen(node) != n+1 {
			t.Fatal("not one entry")
		}
		// Again: the first refused does not stop the second (each refused on its own).
		s = v.submit(context.Background(), "ov", "/submit2", body)
		if s.err != nil || len(s.regs) != 2 {
			t.Fatalf("%+v", s)
		}
		for _, r := range s.regs {
			if r.Err != nil {
				t.Fatalf("stopped: %v", r.Err)
			}
			v.expectRefused(r.Committed.Reply, 409, "ERR_KNOWN")
		}
	})
}

// A ticket never outlives its CHECK: a check refusing after the pass leaves nothing; a hand-off
// naming a ticket the table did not make, or a second hand-off, commits nothing; a register with no
// table in ctx is refused 500 ERR_CHECK naming why.
func TestTicketsEnd(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		f := v.funded(1)
		body := beefOf(t, v.chain.spend(f, 0, 900))
		n := v.logLen(node)

		s := v.submit(context.Background(), "ov", "/submit-later", body)
		v.expectRefused(s.reply, 418, "ERR_NO")

		// A hand-off from one table given to another: refused, nothing committed.
		_, t2 := v.svc.Tickets(context.Background())
		ho := v.handoffOf(context.Background(), "ov", body)
		if _, err := t2.HandOff(context.Background(), ho); err == nil {
			t.Fatal("a foreign ticket taken")
		}
		if _, err := t2.HandOff(context.Background(), ho); err != errClosed {
			t.Fatalf("a second hand-off: %v", err)
		}

		// No table in ctx: the request fails, the kernel refuses 500 naming it.
		var nr kernel.Reply
		if err := v.p.View(context.Background(), "ov", func(c *poolCall) error {
			var err error
			nr, err = c.Check(request("/submit", body))
			return err
		}); err != nil {
			t.Fatal(err)
		}
		ref := v.expectRefused(nr, 500, "ERR_CHECK")
		if !contains(ref["reason"], "no ticket table") {
			t.Fatal(ref)
		}
		if v.logLen(node) != n {
			t.Fatal("written at the node")
		}
	})
}

// handoffOf: a CHECK's hand-off from a table that is then dropped (its tickets are foreign to any
// other table).
func (v *env) handoffOf(ctx context.Context, h string, body []byte) dagcbor.Raw {
	v.t.Helper()
	ctx2, tk := v.svc.Tickets(ctx)
	defer tk.Drop()
	var r kernel.Reply
	if err := v.p.View(ctx2, h, func(c *poolCall) error {
		var err error
		r, err = c.Check(request("/submit", body))
		return err
	}); err != nil {
		v.t.Fatal(err)
	}
	fs, err := dagcbor.Fields(r.OK)
	if err != nil || fs["handoff"] == nil {
		v.t.Fatalf("no hand-off: %v %q", refusal(v.t, r), r.Error)
	}
	return fs["handoff"]
}

func contains(x any, sub string) bool {
	s, _ := x.(string)
	return bytes.Contains([]byte(s), []byte(sub))
}

// `state`: before the node has a chain state, root null; after headers, the node's chain/state
// head — from a check and from a read row.
func TestState(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *kernel.Engine) {
		v := newEnv(t, e, envOpt{})
		v.instance("ov")
		seen := func() string {
			s := v.submit(context.Background(), "ov", "/state", nil)
			return v.expectRefused(s.reply, 418, "ERR_SEEN")["reason"].(string)
		}
		if before := v.head(node, "chain/state"); before != nil {
			t.Fatalf("a chain state before any header: %v", before)
		}
		if got := seen(); got != "root null" {
			t.Fatalf("before: %q", got)
		}
		v.headers(v.chain.empty())
		h, ok := v.head(node, "chain/state").(cid.Cid)
		if !ok {
			t.Fatal("no chain/state after a header")
		}
		if got := seen(); got != "root "+hexOf(h) {
			t.Fatalf("after: %q, head %s", got, h)
		}
		var rr kernel.Reply
		ctx2, tk := v.svc.Tickets(context.Background())
		defer tk.Drop()
		if err := v.p.View(ctx2, "ov", func(c *poolCall) error {
			var err error
			rr, err = c.Check(map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "GET", "path": "/state-read", "query": "", "headers": map[string]any{}, "body": []byte{}}}, "time": []any{int64(1764547200), int64(0)}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		m, _ := dagcbor.Map(rr.OK)
		read, _ := m["read"].(map[string]any)
		ans, _ := read["answer"].(map[string]any)
		body, _ := ans["body"].([]byte)
		got, _ := dagcbor.Map(body)
		if r, ok := got["root"].(cid.Cid); !ok || !r.Equals(h) {
			t.Fatalf("the read row: %v", m)
		}
	})
}

func hexOf(c cid.Cid) string {
	const digits = "0123456789abcdef"
	b := c.Bytes()
	out := make([]byte, 0, 2*len(b))
	for _, x := range b {
		out = append(out, digits[x>>4], digits[x&15])
	}
	return string(out)
}

// The register arrival, exactly (C1): built from the handle, the callback and the body only; the
// handle escaped as the callback is.
func TestRegisterArrival(t *testing.T) {
	body := []byte{1, 2, 3}
	now := time.Unix(1764547200, 5)
	got := dagcbor.MustEncode(registerArrival("w&x+y%=#", "next/svc", body, now))
	want := dagcbor.MustEncode(map[string]any{
		"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/chain/register",
			"query": "?watcher=w%26x%2By%25%3D%23&callback=next%2Fsvc", "headers": map[string]any{}, "body": body}},
		"time": []any{int64(1764547200), int64(5)}, "service": "chain"})
	if !bytes.Equal(got, want) {
		t.Fatalf("%x\n%x", got, want)
	}
	if q := registerArrival("ov", "overlay/chain", nil, now)["request"].(map[string]any)["payload"].(map[string]any)["query"]; q != "?watcher=ov&callback=overlay%2Fchain" {
		t.Fatal(q)
	}
}

var yes = true
