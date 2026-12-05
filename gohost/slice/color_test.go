package slice

// The 1Color token app on the Go host (agent-env plans/open-exchange-next/BUILD-1color.md, plan-ox-apps.md
// 6.1): the whole host as host.Start makes it, the real kernel, the real chain node (SKEIN_CHAIN_DIR), the
// skein-1color app with the overlay engine it carries (SKEIN_1COLOR_DIR: unset → skipped, set but unusable
// → failed), every request over real HTTP, broadcast to a stand-in Arcade (internal/arctest) whose
// network rejection the host's status key attests. Every transaction is made here with go-sdk: a BRC-162
// deploy, transfers, a burn. Nothing is a fixture.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/internal/apptest"
	"github.com/shruggr/skein/gohost/internal/arctest"
)

// colorEnv: the variable naming a skein-1color folder (its etc/app.json and its built bin/*.wasm).
const colorEnv = "SKEIN_1COLOR_DIR"

// The 1Color instance's handle and its callback event (skein-1color etc/app.json).
const (
	colorHandle   = "color"
	colorCallback = "1color/chain"
)

// colorApp: a clean copy of the 1Color app named by SKEIN_1COLOR_DIR.
func colorApp(t testing.TB) string {
	t.Helper()
	return apptest.App(t, colorEnv, "bin/overlay.wasm", "bin/color-topic.wasm", "bin/color-lookup.wasm")
}

// colorLock: a BRC-162 output's locking script, `<id | OP_0> <amount> OP_2DROP` then the p2pkh `lock`;
// id nil: a deploy (OP_0); else the deploy's 32-byte txid, internal order (a token deployed at output 0).
func colorLock(t testing.TB, id []byte, amount uint64, lock *script.Script) *script.Script {
	t.Helper()
	s := &script.Script{}
	var err error
	if id == nil {
		err = s.AppendOpcodes(script.Op0)
	} else {
		err = s.AppendPushData(id)
	}
	if err == nil {
		err = s.AppendBigInt(*new(big.Int).SetUint64(amount))
	}
	if err == nil {
		err = s.AppendOpcodes(script.Op2DROP)
	}
	if err != nil {
		t.Fatal(err)
	}
	*s = append(*s, *lock...)
	return s
}

// colorOut: one output of a token transaction (1 sat).
type colorOut struct {
	amount uint64
	lock   *script.Script
}

// colorTx: a transaction spending src:vout (a p2pkh-ended output to the chain's key, a token output or
// a funding) to the token outputs outs (id nil: a deploy).
func (e *env) colorTx(src *transaction.Transaction, vout uint32, id []byte, outs ...colorOut) *transaction.Transaction {
	e.t.Helper()
	unlock, err := p2pkh.Unlock(e.c.Key, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{SourceTXID: src.TxID(), SourceTxOutIndex: vout, SourceTransaction: src, UnlockingScriptTemplate: unlock, SequenceNumber: 0xffffffff})
	for _, o := range outs {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: colorLock(e.t, id, o.amount, o.lock)})
	}
	if err := tx.Sign(); err != nil {
		e.t.Fatal(err)
	}
	return tx
}

// colorSteak: the STEAK of topic t.
func colorSteak(t, admit, retain string) string {
	return `{"` + t + `":{"outputsToAdmit":` + admit + `,"coinsToRetain":` + retain + `,"coinsRemoved":[]}}`
}

// colorSettled: the 1Color instance has logged its address's latest node event.
func (e *env) colorSettled() {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, err := e.h.Deliver().WaitLatest(ctx, chain.WatchAddress(colorHandle, colorCallback)); err != nil {
		e.t.Fatal(err)
	}
}

// color207: POST /@color/1color/lookup {service: ls_color_<asset>, query: BRC-207's kind over ops}: the
// outpoints answered, "<txid>.<vout>" each.
func (e *env) color207(asset, kind string, ops ...string) []string {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"service": "ls_color_" + asset, "query": map[string]any{
		"type": kind, "version": 1, "assetId": asset, "topic": "tm_color_" + asset, "outpoints": ops,
	}})
	r, err := e.do(context.Background(), "POST", "/@"+colorHandle+"/1color/lookup", "application/json", b)
	if err != nil {
		e.t.Fatal(err)
	}
	var got []string
	for _, o := range lookupOf(e.t, r) {
		tx, err := transaction.NewTransactionFromBEEF(bytesOf(o.Beef))
		if err != nil {
			e.t.Fatalf("%s: the answer's BEEF: %v", kind, err)
		}
		got = append(got, fmt.Sprintf("%s.%d", hexID(tx), o.OutputIndex))
	}
	return got
}

func sameOps(t testing.TB, what string, got []string, want ...string) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s: %v, want %v", what, got, want)
	}
}

// colorAddress: the regtest (testnet-form) P2PKH address of key.
func colorAddress(t testing.TB, key *ec.PrivateKey) string {
	t.Helper()
	a, err := script.NewAddressFromPublicKey(key.PubKey(), false)
	if err != nil {
		t.Fatal(err)
	}
	return a.AddressString
}

// colorNum: a fact's number (the kernel's records read back as int64 or uint64).
func colorNum(v any) uint64 {
	switch n := v.(type) {
	case int64:
		return uint64(n)
	case uint64:
		return n
	case int:
		return uint64(n)
	}
	return ^uint64(0)
}

// The proof (BUILD-1color.md, the gohost slice test): root claims the instance and registers the token's
// topic tm_color_<id> and lookup ls_color_<id> by signed requests; the deploy (mined) and a transfer
// (unmined) submitted, each answered its STEAK; BRC-207 admission and spendability; a spend makes an
// output's spendability false; /1color/<tok>/holders and the token's totals fact; a burn the network
// rejects, attested by the host's status key, reverted (the burn fact, the totals, the balance).
func TestColor(t *testing.T) {
	// Blocker B1 (agent-env plans/open-exchange-next/build-1color.md): the kernel lists an event once per
	// step (kernel-zig scheduler.zig:2540 listEvent), so a fact re-emitted in one step with a record equal
	// to one the step already emitted is dropped, and color-lookup's totals fact keeps a stale value (here
	// step 6: supply 2000, want 1000). Remove this line once B1 is settled.
	t.Skip("blocked: build-1color.md B1 (a fact re-emitted in one step equal to an earlier one of the step is dropped: scheduler.zig:2540)")
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{app: colorApp})
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)

		// The deploy: 1000 to the chain's key A, mined in a block of its own.
		keyB, err := ec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		lockB, err := p2pkh.Lock(must(script.NewAddressFromPublicKey(keyB.PubKey(), false)))
		if err != nil {
			t.Fatal(err)
		}
		f := e.fund(2)
		d := e.colorTx(f, 0, nil, colorOut{1000, e.c.Lock})
		id := d.TxID()[:] // internal order: the BRC-162 32-byte id
		asset := hexID(d) + "_0"
		topic := "tm_color_" + asset

		// 1. Root claims the instance and registers the token's topic and lookup (signed requests).
		if _, err := e.h.Maker().Create(context.Background(), colorHandle, e.ovImage); err != nil {
			t.Fatal(err)
		}
		regs := []apptest.Registration{
			{Path: "/1color/register", Body: map[string]any{"topic": topic, "program": "color-topic"}},
			{Path: "/1color/registerLookup", Body: map[string]any{"service": "ls_color_" + asset, "program": "color-lookup", "topics": []any{topic}}},
		}
		if err := apptest.SetUp(context.Background(), e.root, e.identity(colorHandle), serveTo(e.h, colorHandle), regs); err != nil {
			t.Fatal(err)
		}
		if r := e.get("/@color/1color/listTopicManagers"); r.status != 200 || !has(r.body, `"`+topic+`"`) {
			t.Fatalf("listTopicManagers: %s", r)
		}
		if r := e.get("/@color/1color/listLookupServiceProviders"); r.status != 200 || !has(r.body, `"ls_color_`+asset+`"`) {
			t.Fatalf("listLookupServiceProviders: %s", r)
		}

		// 2. The deploy, submitted and answered: output 0 admitted.
		e.minedAlone(d)
		sameJSON(t, e.post("/@color/1color/submit", e.beef(d)).body, colorSteak(topic, "[0]", "[]"))

		// 3. A transfer (unmined): 600 to B, 400 to A; the deploy's coin retained.
		t1 := e.colorTx(d, 0, id, colorOut{600, lockB}, colorOut{400, e.c.Lock})
		sameJSON(t, e.post("/@color/1color/submit", e.beef(t1)).body, colorSteak(topic, "[0,1]", "[0]"))
		e.colorSettled()

		// 4. BRC-207: admission answers every admitted output, spent or not; spendability only the unspent
		// (the node names the deploy's spender); an outpoint never admitted is not answered.
		dop, t10, t11 := hexID(d)+".0", hexID(t1)+".0", hexID(t1)+".1"
		other := hexID(f) + ".1"
		sameOps(t, "admission", e.color207(asset, "color-admission", dop, t10, t11, other), dop, t10, t11)
		sameOps(t, "spendability", e.color207(asset, "color-spendability", dop, t10, t11, other), t10, t11)

		// 5. A spend: A's 400 moved to A again (T2, unmined); T1:1's spendability is false, still admitted.
		t2 := e.colorTx(t1, 1, id, colorOut{400, e.c.Lock})
		sameJSON(t, e.post("/@color/1color/submit", e.beef(t2)).body, colorSteak(topic, "[0]", "[0]"))
		e.colorSettled()
		t20 := hexID(t2) + ".0"
		sameOps(t, "spendability after the spend", e.color207(asset, "color-spendability", t10, t11, t20), t10, t20)
		sameOps(t, "admission after the spend", e.color207(asset, "color-admission", t10, t11, t20), t10, t11, t20)

		// 6. The holders, largest first, on the instance's network; the totals with them.
		addrA, addrB := colorAddress(t, e.c.Key), colorAddress(t, keyB)
		// `supply`: the token's unspent value (its admitted, unspent value outputs).
		holders := func(rows string, supply, burned, burns int) string {
			return fmt.Sprintf(`{"count":2,"rows":%s,"supply":%d,"authorities":0,"burned":%d,"burns":%d}`, rows, supply, burned, burns)
		}
		hpath := "/@color/1color/" + asset + "/holders"
		sameJSON(t, e.get(hpath).body, holders(`[{"address":"`+addrB+`","balance":600},{"address":"`+addrA+`","balance":400}]`, 1000, 0, 0))
		totals := func() map[string]any {
			r := e.fact(colorHandle, "1color/color/totals/"+asset)
			if r == nil {
				t.Fatal("no totals fact")
			}
			return r.record
		}
		tot := totals()
		for k, want := range map[string]uint64{"supply": 1000, "authorities": 0, "burned": 0, "burns": 0, "holders": 2} {
			if colorNum(tot[k]) != want {
				t.Fatalf("totals %s: %v, want %d (%v)", k, tot[k], want, tot)
			}
		}

		// 7. A burn: T3 spends T2:0 (400) to 250 for A; 150 burned at admission.
		t3 := e.colorTx(t2, 0, id, colorOut{250, e.c.Lock})
		sameJSON(t, e.post("/@color/1color/submit", e.beef(t3)).body, colorSteak(topic, "[0]", "[0]"))
		e.colorSettled()
		burnName := "1color/color/burn/" + hexID(t3) + "/" + asset
		if r := e.fact(colorHandle, burnName); r == nil || colorNum(r.record["amount"]) != 150 || r.record["tokenId"] != asset {
			t.Fatalf("the burn fact: %+v", r)
		}
		sameJSON(t, e.get(hpath).body, holders(`[{"address":"`+addrB+`","balance":600},{"address":"`+addrA+`","balance":250}]`, 850, 150, 1))

		// 8. The network rejects T3 (Arcade's stream); the host's status key attests it at the node; the
		// instance hears it and reverts T3: the burn fact reverted, the totals and A's balance as before.
		eventually(t, time.Minute, "T3 posted", func() bool { return len(postsOf(a, t3)) > 0 })
		a.Reject(hexID(t3))
		e.waitStatus(t3, "rejected", 0)
		if by := e.rejectedBy(t3); len(by) != 1 || !bytes.Equal(by[0], e.h.StatusKey().PubKey().Compressed()) {
			t.Fatalf("the rejection's senders: %x", by)
		}
		eventually(t, time.Minute, "the burn reverted", func() bool {
			r := e.fact(colorHandle, burnName)
			return r != nil && r.record["reverted"] == true
		})
		if bs := e.events(colorHandle, burnName); len(bs) != 2 || colorNum(bs[0].record["amount"]) != 150 {
			t.Fatalf("the burn's facts: %+v", bs)
		}
		sameJSON(t, e.get(hpath).body, holders(`[{"address":"`+addrB+`","balance":600},{"address":"`+addrA+`","balance":400}]`, 1000, 0, 0))
		tot = totals()
		if colorNum(tot["burned"]) != 0 || colorNum(tot["burns"]) != 0 || colorNum(tot["supply"]) != 1000 {
			t.Fatalf("totals after the rejection: %v", tot)
		}
		sameOps(t, "admission after the rejection", e.color207(asset, "color-admission", t20, hexID(t3)+".0"), t20)
	})
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
