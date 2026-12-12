package auth

import (
	"bytes"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

func key(t *testing.T) []byte {
	k, _ := ec.NewPrivateKey()
	return k.PubKey().Compressed()
}

func TestSessions(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewSessions(4, 2, time.Hour)
	s.now = func() time.Time { return now }
	a, b := key(t), key(t)
	if err := s.Add("ov", Session{Nonce: "n1", Peer: a, PeerNonce: "p1"}); err != nil {
		t.Fatal(err)
	}
	// Live: the session, once per message nonce.
	if se, out := s.Take("ov", "n1", a, "m1"); out != Live || se.Nonce != "n1" || se.PeerNonce != "p1" || !bytes.Equal(se.Peer, a) {
		t.Fatalf("%v %+v", out, se)
	}
	if _, out := s.Take("ov", "n1", a, "m1"); out != Replayed {
		t.Fatal("a used nonce taken")
	}
	if _, out := s.Take("ov", "n1", a, "m2"); out != Live {
		t.Fatal("a new nonce refused")
	}
	// Another instance, another client, another nonce, the identity-key fallback: unknown.
	for _, c := range []struct {
		h, n string
		p    []byte
	}{{"ov2", "n1", a}, {"ov", "n1", b}, {"ov", "nx", a}} {
		if _, out := s.Take(c.h, c.n, c.p, "m9"); out != Unknown {
			t.Fatalf("%+v: %v", c, out)
		}
	}
	pk, _ := ec.PublicKeyFromBytes(a)
	if _, out := s.Take("ov", pk.ToDERHex(), a, "m9"); out != Unknown { // GetSession's identity-key fallback is not a session
		t.Fatal("found by identity key")
	}
	// Per instance at most 2: the least recently used goes.
	s.Add("ov", Session{Nonce: "n2", Peer: a, PeerNonce: "p2"})
	s.Take("ov", "n1", a, "m3") // n1 used last
	s.Add("ov", Session{Nonce: "n3", Peer: a, PeerNonce: "p3"})
	if _, out := s.Take("ov", "n2", a, "m1"); out != Unknown {
		t.Fatal("n2 kept past the instance bound")
	}
	if _, out := s.Take("ov", "n1", a, "m4"); out != Live {
		t.Fatal("n1 dropped")
	}
	// Over the host at most 4.
	for i, h := range []string{"x1", "x2", "x3"} {
		s.Add(h, Session{Nonce: "q" + string(rune('0'+i)), Peer: b, PeerNonce: "p"})
	}
	if s.Len() != 4 {
		t.Fatalf("len %d", s.Len())
	}
	// Idle past an hour: gone; a removed session's used nonces go with it.
	now = now.Add(time.Hour)
	if _, out := s.Take("ov", "n1", a, "m5"); out != Unknown || s.Len() != 0 {
		t.Fatalf("%v %d", out, s.Len())
	}
	s.Add("ov", Session{Nonce: "n1", Peer: a, PeerNonce: "p1"})
	if _, out := s.Take("ov", "n1", a, "m1"); out != Live {
		t.Fatal("a session kept again has old nonces")
	}
	s.Clear()
	if s.Len() != 0 {
		t.Fatal("not cleared")
	}
}

// Find (plan-ka-brc104 A-2): the session Take would find — this instance's, this client's, named
// exactly — with no message nonce claimed and nothing refreshed: a later Take of the same message
// nonce is Live, and the idle clock runs on from the session's last real use.
func TestFind(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewSessions(4, 2, time.Hour)
	s.now = func() time.Time { return now }
	a, b := key(t), key(t)
	if err := s.Add("ov", Session{Nonce: "n1", Peer: a, PeerNonce: "p1"}); err != nil {
		t.Fatal(err)
	}
	if se, ok := s.Find("ov", "n1", a); !ok || se.Nonce != "n1" || se.PeerNonce != "p1" || !bytes.Equal(se.Peer, a) {
		t.Fatalf("%v %+v", ok, se)
	}
	for _, c := range []struct {
		h, n string
		p    []byte
	}{{"ov2", "n1", a}, {"ov", "n1", b}, {"ov", "nx", a}} {
		if _, ok := s.Find(c.h, c.n, c.p); ok {
			t.Fatalf("%+v found", c)
		}
	}
	// No claim: the message nonce is still the client's to use once.
	if _, out := s.Take("ov", "n1", a, "m1"); out != Live {
		t.Fatalf("after Find, Take: %v", out)
	}
	// No refresh: a Find just before the idle bound does not keep the session past it.
	now = now.Add(time.Hour - time.Second)
	if _, ok := s.Find("ov", "n1", a); !ok {
		t.Fatal("not found inside the idle bound")
	}
	now = now.Add(time.Second)
	if _, ok := s.Find("ov", "n1", a); ok {
		t.Fatal("found past the idle bound: Find refreshed it")
	}
}
