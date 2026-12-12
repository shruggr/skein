package chain_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/signed"
)

// The chain instance's handle (as the host makes it: host.ChainInstance) and its rejection row
// (kernel.reject).
const (
	chainInstance = "chain"
	rejectPath    = "/kernel/reject"
)

// bootChainInstance: the chain instance made (once) from gohost/chainimage — its image's own rows, no
// apps — with chain.status granted to k (as the host grants it to the broadcaster's key).
func (e *env) bootChainInstance(k *ec.PrivateKey) {
	e.t.Helper()
	if e.booted[chainInstance] {
		return
	}
	given := map[string][]byte{}
	dir := filepath.Join(root, "gohost", "chainimage")
	var img []any
	for _, f := range walk(e.t, given, filepath.Join(dir, "image")) {
		if f.(map[string]any)["path"] != "etc/config.json" {
			img = append(img, f)
		}
	}
	conf, _ := json.Marshal(map[string]any{"grants": map[string][]string{"chain.status": {hex.EncodeToString(k.PubKey().Compressed())}}})
	img = append(img, map[string]any{"path": "etc/config.json", "mode": "100644", "blob": gitBlob(e.t, given, conf)})
	e.image(chainInstance, given, img, map[string]any{})
	e.booted[chainInstance] = true
}

// reject: the broadcaster's rejection of txid as the host sends it (host.Host.Reject): POST
// /kernel/reject, dag-cbor {txid, reason}, signed by k to the chain instance; its view pass, then its
// job. → the answer's status and body (the view pass's refusal, or the thread's answer: the kernel
// operation's `done`), and what the arrival came to.
func (e *env) reject(k *ec.PrivateKey, txid chainhash.Hash, reason string) (int64, map[string]any, result) {
	e.t.Helper()
	e.bootChainInstance(k)
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		e.t.Fatal(err)
	}
	body := dagcbor.MustEncode(map[string]any{"txid": txid.String(), "reason": reason})
	payload := map[string]any{"method": "POST", "path": rejectPath, "query": "", "headers": map[string]any{"content-type": "application/cbor"}, "body": body}
	sig, err := signed.Signature(e.ctx, w, identity, payload)
	if err != nil {
		e.t.Fatal(err)
	}
	rec := map[string]any{"kind": "request", "payload": payload, "signature": sig}
	x := e.checkArrival(chainInstance, arrival{a: map[string]any{"request": map[string]any{"record": rec}}, at: tick()})
	if ref := refusedOf(x); ref != nil {
		st, _ := ref["status"].(int64)
		return st, ref, result{c: pool.Entered{Response: x.e.Response}, refused: ref}
	}
	r, err := e.commitOf(chainInstance, x)
	if err != nil {
		e.t.Fatal(err)
	}
	if r.refused != nil {
		st, _ := r.refused["status"].(int64)
		return st, r.refused, r
	}
	st, _ := r.answer["status"].(int64)
	var out map[string]any
	if b, ok := r.answer["body"].([]byte); ok {
		m, _ := dagcbor.Map(b)
		out, _ = m["done"].(map[string]any)
	}
	return st, out, r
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
// child named with its held parent by txid alone; a job's write whose part relied on a parent that is
// rejected before its write lands is refused (the store's lost condition; the rerun's view pass refuses it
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
		if x := e.check("a", beefC); refusedOf(x) != nil {
			t.Fatalf("a child of a held parent named by txid alone: %v", refusedOf(x))
		}
		e.mustCommit("a", beefC, c)
		e.wantStatus(c, "pending")

		// A part made relying on its parent, then the parent rejected before the write lands: the
		// write is refused (a read changed); the view pass again refuses it: its parent is held and
		// rejected.
		g := e.c.Spend(f, 1, 900, nil)
		e.mustCommit("a", beefOf(t, g), g)
		gc := e.c.Spend(g, 0, 800, nil)
		e.boot("z")
		e.bootChainInstance(k)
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
		if x := e.check("z", txidOnly(t, gc, g)); refusedOf(x) == nil || refusedOf(x)["code"] != "ERR_HELD" {
			t.Fatalf("the child of a rejected parent: %v", refusedOf(x))
		}

		// The rejection and its cascade.
		before := len(e.broadcasts())
		st, body, _ := e.reject(k, *s.TxID(), "REJECTED")
		if st != 200 || body["txid"] != s.TxID().String() || body["reason"] != "REJECTED" {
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
		v, err := e.st.View(chainInstance)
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
