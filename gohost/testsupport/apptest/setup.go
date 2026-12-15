package apptest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
)

// skein-overlay serves a topic or lookup service only when root's request registered it ("A set-up
// step at creation and a register request are the same thing"). A test's demo overlay instance is set
// up the way a product's set-up does it: claimed, then its demo topics and lookup registered, each a
// BRC-104 request of root's (the rows `/kernel/claim` and `/overlay/register…` name the door
// `kernel.brc104`): one handshake at `/.well-known/auth`, then each request with its x-bsv-auth-*
// headers, signed as a stock client signs it.

// Registration: one of root's set-up requests, its path and its (dag-cbor) body.
type Registration struct {
	Path string
	Body map[string]any
}

// DemoRegistrations: the demo app's topics and lookup service as root registers them
// (skein-overlay's programs topic-demo, topic-chain-demo, lookup-demo, each named <app>.<program>).
var DemoRegistrations = []Registration{
	{"/overlay/register", map[string]any{"topic": "tm_demo", "program": "overlay.topic-demo"}},
	{"/overlay/register", map[string]any{"topic": "tm_chain_demo", "program": "overlay.topic-chain-demo"}},
	{"/overlay/registerLookup", map[string]any{"service": "ls_demo", "program": "overlay.lookup-demo"}},
}

// GuestRegistrations: the test app guest's topic and lookup service (skein-overlay test/guest, an app
// other than the overlay) as root registers them with the overlay.
var GuestRegistrations = []Registration{
	{"/overlay/register", map[string]any{"topic": "tm_guest", "program": "guest.topic"}},
	{"/overlay/registerLookup", map[string]any{"service": "ls_guest", "program": "guest.lookup"}},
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

// Send: one POST to the instance — the record {method POST, path, query "", headers, body} handed in
// (front.ServeRecord, or a view pass and the job's write on the pool): its status and body.
type Send func(path string, headers map[string]string, body []byte) (int, []byte, error)

// SetUpDemo: the demo overlay instance (made from Overlay(t); its identity key `identity`) claimed by
// root and its demo topics and lookup registered (DemoRegistrations), each a BRC-104 request handed in
// by send.
func SetUpDemo(ctx context.Context, root *wallet.CompletedProtoWallet, identity []byte, send Send) error {
	return SetUp(ctx, root, identity, send, DemoRegistrations)
}

// SetUp: an overlay instance (its identity key `identity`) claimed by root (`/kernel/claim`), then
// regs registered, each a BRC-104 request handed in by send after one handshake.
func SetUp(ctx context.Context, root *wallet.CompletedProtoWallet, identity []byte, send Send, regs []Registration) error {
	c, err := Session(ctx, root, identity, send)
	if err != nil {
		return err
	}
	if err := c.Post(ctx, "/kernel/claim", map[string]any{}); err != nil {
		return err
	}
	for _, r := range regs {
		if err := c.Post(ctx, r.Path, r.Body); err != nil {
			return err
		}
	}
	return nil
}

// Client: root's BRC-104 session with one instance.
type Client struct {
	root     *wallet.CompletedProtoWallet
	identity *ec.PublicKey
	send     Send
	your     string // the instance's session nonce (its handshake answer's initialNonce)
}

func random32() ([]byte, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	return b, err
}

// Session: root's handshake with the instance whose identity key is identity (an unsigned POST
// /.well-known/auth): the session its requests are signed in.
func Session(ctx context.Context, root *wallet.CompletedProtoWallet, identity []byte, send Send) (*Client, error) {
	to, err := ec.PublicKeyFromBytes(identity)
	if err != nil {
		return nil, err
	}
	me, err := root.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return nil, err
	}
	n, err := random32()
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{"version": "0.1", "messageType": "initialRequest", "identityKey": me.PublicKey.ToDERHex(),
		"initialNonce": base64.StdEncoding.EncodeToString(n), "requestedCertificates": map[string]any{"certifiers": []any{}, "types": map[string]any{}}})
	if err != nil {
		return nil, err
	}
	st, ans, err := send("/.well-known/auth", map[string]string{"content-type": "application/json"}, body)
	if err != nil || st != http.StatusOK {
		return nil, fmt.Errorf("the handshake: %d %s %v", st, ans, err)
	}
	var r struct{ InitialNonce string }
	if err := json.Unmarshal(ans, &r); err != nil || r.InitialNonce == "" {
		return nil, fmt.Errorf("the handshake's answer: %q %v", ans, err)
	}
	return &Client{root: root, identity: to, send: send, your: r.InitialNonce}, nil
}

// Request: a BRC-104 POST of body (content type ctype) to path in the session, as a stock client
// signs it (go-sdk: BRC-104's request payload, authpayload.FromHTTPRequest; its BRC-42 child toward
// the instance, [2, "auth message signature"], key ID "<nonce> <yourNonce>"): its status and body.
func (c *Client) Request(ctx context.Context, path, ctype string, body []byte) (int, []byte, error) {
	rid, err := random32()
	if err != nil {
		return 0, nil, err
	}
	nb, err := random32()
	if err != nil {
		return 0, nil, err
	}
	nonce := base64.StdEncoding.EncodeToString(nb)
	req, err := http.NewRequest(http.MethodPost, "http://instance.localhost"+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", ctype)
	data, err := authpayload.FromHTTPRequest(rid, req)
	if err != nil {
		return 0, nil, err
	}
	s, err := c.root.CreateSignature(ctx, wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID:   wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "auth message signature"},
		KeyID:        nonce + " " + c.your,
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: c.identity},
	}, Data: data}, "")
	if err != nil {
		return 0, nil, err
	}
	me, err := c.root.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return 0, nil, err
	}
	hs := map[string]string{"content-type": ctype, "x-bsv-auth-version": "0.1", "x-bsv-auth-identity-key": me.PublicKey.ToDERHex(),
		"x-bsv-auth-nonce": nonce, "x-bsv-auth-your-nonce": c.your, "x-bsv-auth-request-id": base64.StdEncoding.EncodeToString(rid),
		"x-bsv-auth-signature": hex.EncodeToString(s.Signature.Serialize())}
	return c.send(path, hs, body)
}

// Post: Request of body's dag-cbor (content type application/cbor); an error unless 200.
func (c *Client) Post(ctx context.Context, path string, body map[string]any) error {
	b, err := dagcbor.Encode(body)
	if err != nil {
		return err
	}
	st, ans, err := c.Request(ctx, path, "application/cbor", b)
	if err != nil || st != http.StatusOK {
		return fmt.Errorf("%s %v: %d %s %v", path, body, st, ans, err)
	}
	return nil
}
