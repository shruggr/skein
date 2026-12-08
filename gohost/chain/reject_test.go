package chain_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
)

// The chain instance's handle (as the host makes it: host.ChainInstance) and its rejection row.
const (
	feedback   = "feedback"
	rejectPath = "/reject"
)

// bootFeedback: the chain instance made (once) from gohost/chainimage — its image's own rows and the
// app `feedback` — with feedback.status granted to k (as the host grants it to the broadcaster's key).
func (e *env) bootFeedback(k *ec.PrivateKey) {
	e.t.Helper()
	if e.booted[feedback] {
		return
	}
	src, err := e.st.Writer("boot/" + feedback)
	if err != nil {
		e.t.Fatal(err)
	}
	dir := filepath.Join(root, "gohost", "chainimage")
	var img []any
	for _, f := range walk(e.t, src, filepath.Join(dir, "image")) {
		if f.(map[string]any)["path"] != "etc/config.json" {
			img = append(img, f)
		}
	}
	conf, _ := json.Marshal(map[string]any{"grants": map[string][]string{"feedback.status": {hex.EncodeToString(k.PubKey().Compressed())}}})
	img = append(img, map[string]any{"path": "etc/config.json", "mode": "100644", "blob": gitBlob(e.t, src, conf)})
	var app []any
	for _, p := range []string{"etc/app.json", "bin/feedback.wasm"} {
		b, err := os.ReadFile(filepath.Join(dir, "app", p))
		if err != nil {
			e.t.Fatal(err)
		}
		app = append(app, map[string]any{"path": p, "mode": "100644", "blob": gitBlob(e.t, src, b)})
	}
	ans, err := e.p.Boot(e.ctx, feedback, src, bootArgs(img, map[string]any{"../app": app}, feedback))
	if err != nil {
		e.t.Fatal(err)
	}
	if m, _ := dagcbor.Map(ans); m["entry"] == nil {
		e.t.Fatalf("not made: %v", m)
	}
	e.booted[feedback] = true
}

// reject: the broadcaster's rejection of txid as the host sends it (host.Host.Reject): POST /reject
// {txid, reason}, JSON, signed by k to the chain instance; its CHECK on a view, its COMMIT in a job.
// → the answer's status and body (the CHECK's refusal, or the COMMIT's answer), and the COMMIT.
func (e *env) reject(k *ec.PrivateKey, txid chainhash.Hash, reason string) (int64, map[string]any, pool.Committed) {
	e.t.Helper()
	e.bootFeedback(k)
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		e.t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"txid": txid.String(), "reason": reason})
	payload := map[string]any{"method": "POST", "path": rejectPath, "query": "", "headers": map[string]any{"content-type": "application/json"}, "body": body}
	sig, err := signed.Signature(e.ctx, w, identity, payload)
	if err != nil {
		e.t.Fatal(err)
	}
	n := clock.Add(1)
	arrival := map[string]any{"request": map[string]any{"kind": "request", "payload": payload, "signature": sig},
		"time": []any{int64(1764547200) + n/1000000, (n % 1000000) * 1000}}
	var r kernel.Reply
	if err := e.p.View(e.ctx, feedback, func(c *pool.Call) (err error) { r, err = c.Check(arrival); return err }); err != nil {
		e.t.Fatal(err)
	}
	if r.Error != "" {
		e.t.Fatalf("CHECK: %s", r.Error)
	}
	if _, ref := answerOf(r); ref != nil {
		st, _ := ref["status"].(int64)
		return st, ref, pool.Committed{Reply: r}
	}
	c, err := e.commitChecked(feedback, checked{arrival: arrival, reply: r})
	if err != nil {
		e.t.Fatal(err)
	}
	com, ref := answerOf(c.Reply)
	if ref != nil {
		st, _ := ref["status"].(int64)
		return st, ref, c
	}
	ans, _ := com["answer"].(map[string]any)
	st, _ := ans["status"].(int64)
	var out map[string]any
	if b, ok := ans["body"].([]byte); ok {
		json.Unmarshal(b, &out)
	}
	return st, out, c
}

func newKey(t testing.TB) *ec.PrivateKey {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// THE REJECTION THROUGH THE CHAIN INSTANCE (plan-chain-module 5.4; carried TestRejectAndProof). A
// child named with its held parent by txid alone; a COMMIT whose part relied on a parent that is
// rejected before its write lands is refused (the store's lost condition; the rerun's CHECK refuses it
// held); the parent rejected by a signed request to the chain instance: rejected, the statement its
// request record; the child follows, `reason: "input"`; the output rolled back. A proof of the parent
// overrides the rejection: mined, the child revived and handed on again. A proven transaction is never
// rejected (409 ERR_PROVEN); one not held is 404 ERR_UNKNOWN, as is a proof of it.
func TestRejectAndProof(t *testing.T) {
	eachEnv(t, func(t *testing.T, e *env) {
		k := newKey(t)
		f := e.funded(2)
		s := e.c.Spend(f, 0, 900, nil)
		e.mustCommit("a", beefOf(t, s), s)
		c := e.c.Spend(s, 0, 800, nil)
		beefC := txidOnly(t, c, s)
		if x := e.check("a", beefC); func() bool { _, ref := answerOf(x.reply); return ref != nil }() {
			t.Fatalf("a child of a held parent named by txid alone: %v", x.reply)
		}
		e.mustCommit("a", beefC, c)
		e.wantStatus(c, "pending")

		// A part made relying on its parent, then the parent rejected before the write lands: the
		// write is refused (`again`, kind store); the CHECK again refuses it: its parent is held and
		// rejected.
		g := e.c.Spend(f, 1, 900, nil)
		e.mustCommit("a", beefOf(t, g), g)
		gc := e.c.Spend(g, 0, 800, nil)
		e.boot("z")
		e.bootFeedback(k)
		e.st.saveOnce("z", func() {
			if st, body, _ := e.reject(k, *g.TxID(), "REJECTED"); st != 200 {
				t.Errorf("reject g: %d %v", st, body)
			}
		})
		r, err := e.commit("z", txidOnly(t, gc, g))
		e.st.setSave(nil)
		if err != nil {
			t.Fatal(err)
		}
		if r.c.Reruns != 1 || r.code() != "ERR_HELD" {
			t.Fatalf("a save relying on a parent rejected since: %d reruns, %v", r.c.Reruns, r.refused)
		}
		if e.status(gc) != "" {
			t.Fatal("the refused child was written")
		}
		if x := e.check("z", txidOnly(t, gc, g)); func() bool { _, ref := answerOf(x.reply); return ref == nil || ref["code"] != "ERR_HELD" }() {
			t.Fatalf("the child of a rejected parent: %v", x.reply)
		}

		// The rejection and its cascade.
		before := len(e.broadcasts())
		st, body, _ := e.reject(k, *s.TxID(), "REJECTED")
		if st != 200 || body["txid"] != s.TxID().String() || body["reason"] != "REJECTED" || body["rejected"] != true {
			t.Fatalf("reject s: %d %v", st, body)
		}
		rs := e.wantStatus(s, "rejected")
		if rs.Text("reason") != "REJECTED" {
			t.Fatalf("s %v", rs.Fields)
		}
		// The statement: the signed request's record, which the chain instance's entry holds.
		stmt, ok := rs.Link("statement")
		if !ok {
			t.Fatalf("s: no statement: %v", rs.Fields)
		}
		v, err := e.st.View(feedback)
		if err != nil {
			t.Fatal(err)
		}
		b, has, err := v.Get(stmt.Bytes())
		v.Close()
		if err != nil || !has {
			t.Fatalf("the statement %s is not in the chain instance: %v", stmt, err)
		}
		m, _ := dagcbor.Map(b)
		pl, _ := m["payload"].(map[string]any)
		sg, _ := m["signature"].(map[string]any)
		if sender, _ := sg["sender"].([]byte); m["kind"] != "request" || pl["path"] != rejectPath || !bytes.Equal(sender, k.PubKey().Compressed()) {
			t.Fatalf("the statement: %v", m)
		}
		rc := e.wantStatus(c, "rejected")
		if root, ok := rc.Link("root"); rc.Text("reason") != "input" || !ok || !root.Equals(chain.TxCID(*s.TxID())) {
			t.Fatalf("c %v", rc.Fields)
		}
		e.wantOutput(f, 0, "rolledBack", s)

		// The proof overrides it.
		e.headers(e.c.Height()+1, e.c.Mine(s))
		if err := e.s.OfferProof(e.ctx, *s.TxID(), s.MerklePath.Bytes()); err != nil {
			t.Fatal(err)
		}
		e.wantStatus(s, "mined")
		e.wantStatus(c, "pending")
		e.wantOutput(f, 0, "spent", s)
		sameIDs(t, "broadcast after the proof", e.broadcasts()[before:], c)

		// Never rejected again: proven. One not held: unknown.
		if st, body, _ := e.reject(k, *s.TxID(), "REJECTED"); st != 409 || body["code"] != "ERR_PROVEN" {
			t.Fatalf("a proven transaction rejected: %d %v", st, body)
		}
		e.wantStatus(s, "mined")
		if st, body, _ := e.reject(k, chainhash.Hash{1}, "REJECTED"); st != 404 || body["code"] != "ERR_UNKNOWN" {
			t.Fatalf("reject of one not held: %d %v", st, body)
		}
		if err := e.s.OfferProof(e.ctx, chainhash.Hash{1}, s.MerklePath.Bytes()); !errors.Is(err, chain.ErrUnknown) {
			t.Fatalf("proof of one not held: %v", err)
		}
		// A key without the role: the kernel refuses it before the chain is asked.
		if st, _, _ := e.reject(newKey(t), *g.TxID(), "REJECTED"); st != 403 && st != 401 {
			t.Fatalf("a rejection by a key without the role: %d", st)
		}
	})
}
