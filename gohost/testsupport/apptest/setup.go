package apptest

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/signed"
)

// skein-overlay 0.29.0 (skein next N2, David 2026-12-03): a topic or lookup service is served only
// when root's signed request registered it ("A set-up step at creation and a register request are the
// same thing"). A test's demo overlay instance is set up the way a product's set-up does it: claimed,
// then its demo topics and lookup registered, each a `signed` request.

// Registration: one of root's signed set-up requests, its path and its (dag-cbor) body.
type Registration struct {
	Path string
	Body map[string]any
}

// DemoRegistrations: the demo app's topics and lookup service as root registers them
// (skein-overlay's programs topic-demo, topic-chain-demo, lookup-demo).
var DemoRegistrations = []Registration{
	{"/overlay/register", map[string]any{"topic": "tm_demo", "program": "topic-demo"}},
	{"/overlay/register", map[string]any{"topic": "tm_chain_demo", "program": "topic-chain-demo"}},
	{"/overlay/registerLookup", map[string]any{"service": "ls_demo", "program": "lookup-demo", "topics": []any{"tm_demo"}}},
}

// OpnsRegistrations: skein-opns' topic and lookup service as root registers them (its programs
// opns-topic and opns-lookup, under its app name `opns`; skein-opns 0.2.0 configures nothing).
var OpnsRegistrations = []Registration{
	{"/opns/register", map[string]any{"topic": "tm_opns", "program": "opns-topic"}},
	{"/opns/registerLookup", map[string]any{"service": "ls_opns", "program": "opns-lookup", "topics": []any{"tm_opns"}}},
}

// Root: a fresh key a test claims its instances with, as a go-sdk wallet.
func Root(t testing.TB) *wallet.CompletedProtoWallet {
	t.Helper()
	k, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// Send: one signed POST to the instance — the record {method POST, path, query "", headers, body,
// signature} handed in (front.ServeRecord, or a view pass and the job's write on the pool): its status and body.
type Send func(path string, headers map[string]string, body []byte, signature dagcbor.Raw) (int, []byte, error)

// SetUpDemo: the demo overlay instance (made from Overlay(t); its identity key `identity`) claimed by
// root and its demo topics and lookup registered (DemoRegistrations), each a signed request handed in
// by send.
func SetUpDemo(ctx context.Context, root *wallet.CompletedProtoWallet, identity []byte, send Send) error {
	return SetUp(ctx, root, identity, send, DemoRegistrations)
}

// SetUp: an overlay instance (its identity key `identity`) claimed by root (`/kernel/claim`), then
// regs registered, each a signed request handed in by send.
func SetUp(ctx context.Context, root *wallet.CompletedProtoWallet, identity []byte, send Send, regs []Registration) error {
	post := func(path string, body map[string]any) error {
		b, err := dagcbor.Encode(body)
		if err != nil {
			return err
		}
		hs := map[string]string{"content-type": "application/cbor"}
		sig, err := signed.Signature(ctx, root, identity, map[string]any{"method": http.MethodPost, "path": path, "query": "", "headers": hs, "body": b})
		if err != nil {
			return err
		}
		st, ans, err := send(path, hs, b, sig)
		if err != nil || st != http.StatusOK {
			return fmt.Errorf("%s %v: %d %s %v", path, body, st, ans, err)
		}
		return nil
	}
	if err := post("/kernel/claim", map[string]any{}); err != nil {
		return err
	}
	for _, r := range regs {
		if err := post(r.Path, r.Body); err != nil {
			return err
		}
	}
	return nil
}
