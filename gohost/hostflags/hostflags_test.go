package hostflags

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/broadcast"
	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/keys"
)

// H2: -host-name name=handle, repeatable.
func TestHostNameFlag(t *testing.T) {
	parse := func(args ...string) (HostNames, error) {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		m := HostNames{}
		fl.Var(m, "host-name", "")
		return m, fl.Parse(args)
	}
	m, err := parse("-host-name", "id.1sat.app=accounts", "-host-name", "c.d=e=f")
	if err != nil || len(m) != 2 || m["id.1sat.app"] != "accounts" || m["c.d"] != "e=f" {
		t.Fatalf("%v %v", m, err)
	}
	for _, bad := range []string{"x", "=b", "a=", "a=b,-host-name=a=c"} {
		args := []string{"-host-name", bad}
		if bad == "a=b,-host-name=a=c" {
			args = []string{"-host-name", "a=b", "-host-name", "a=c"}
		}
		if _, err := parse(args...); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

// -network: a new home must name it (host.CheckNetwork, before anything is made in the home); its word
// is main, test or regtest; a home with a store may name none.
func TestNetworkFlag(t *testing.T) {
	check := func(home string, args ...string) error {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, home)
		if err := fl.Parse(args); err != nil {
			return err
		}
		return r.Check()
	}
	home := filepath.Join(t.TempDir(), "home")
	for _, args := range [][]string{nil, {"-network", "mainnet"}} {
		if err := check(home, args...); !errors.Is(err, chain.ErrNetwork) {
			t.Errorf("%v on a new home: %v", args, err)
		}
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the check made the home: %v", err)
	}
	for _, n := range []string{"main", "test", "regtest"} {
		if err := check(home, "-network", n); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
	if err := os.MkdirAll(filepath.Join(home, "store"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := check(home); err != nil {
		t.Errorf("a home with a store, no -network: %v", err)
	}
}

// N1: -arc and -arc-events go together; none: no broadcast service (the host as before); given: the
// service, its callback token made once into the home and read from then on, or the flag's.
func TestArcFlags(t *testing.T) {
	parse := func(home string, args ...string) (*Run, error) {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, home)
		if err := fl.Parse(append([]string{"-network", "regtest"}, args...)); err != nil {
			return nil, err
		}
		return r, r.Check()
	}
	home := filepath.Join(t.TempDir(), "home")
	for _, bad := range [][]string{{"-arc", "http://a"}, {"-arc-events", "http://e"}, {"-arc-token", "x"}} {
		if _, err := parse(home, bad...); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
	r, err := parse(home)
	if err != nil {
		t.Fatal(err)
	}
	if svc, err := r.Broadcast(slog.New(slog.NewTextHandler(io.Discard, nil))); svc != nil || err != nil {
		t.Fatalf("no -arc: %v %v", svc, err)
	}
	if _, err := os.Stat(home); err == nil {
		t.Fatal("no -arc made the home")
	}
	r, err = parse(home, "-arc", "http://a/", "-arc-events", "http://e")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := r.Broadcast(slog.New(slog.NewTextHandler(io.Discard, nil)))
	if svc == nil || err != nil {
		t.Fatalf("-arc: %v %v", svc, err)
	}
	// Follow-up D: no token file; the home holds what the host writes (its master key), nothing else.
	ents, err := os.ReadDir(home)
	if err != nil || len(ents) != 1 || ents[0].Name() != keys.MasterKeyName {
		t.Fatalf("the home after -arc: %v %v", ents, err)
	}
	tok, err := r.arcToken()
	if err != nil || len(tok) != 64 {
		t.Fatalf("the derived token: %d hex digits, %v", len(tok), err)
	}
	// The flag overrides: the token given, no key read.
	other := filepath.Join(t.TempDir(), "other")
	g, err := parse(other, "-arc", "http://a/", "-arc-events", "http://e", "-arc-token", "given")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := g.arcToken(); err != nil || got != "given" {
		t.Fatalf("the flag's token not used (%v)", err)
	}
	if _, err := os.Stat(other); err == nil {
		t.Fatal("-arc-token made the home")
	}
}

// Follow-up D: the callback token is derived from the derivation key (broadcast.Token): the same after a
// restart (the same master key file, the same key name), different for another master key and for
// another key name, and equal to no other derived key's bytes. The token is never printed.
func TestArcTokenDerived(t *testing.T) {
	home := filepath.Join(t.TempDir(), "home")
	tokenOf := func(home, name string) string {
		t.Helper()
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, home)
		args := []string{"-network", "regtest", "-arc", "http://a/", "-arc-events", "http://e"}
		if name != "" {
			args = append(args, "-key-name", name)
		}
		if err := fl.Parse(args); err != nil {
			t.Fatal(err)
		}
		tok, err := r.arcToken()
		if err != nil || len(tok) != 64 {
			t.Fatalf("a derived token: %d hex digits, %v", len(tok), err)
		}
		return tok
	}
	one := tokenOf(home, "")
	if tokenOf(home, "") != one {
		t.Fatal("the token changed over a restart")
	}
	if tokenOf(filepath.Join(t.TempDir(), "two"), "") == one {
		t.Fatal("two master keys, one token")
	}
	named := tokenOf(home, "exchange")
	if named == one || tokenOf(home, "exchange") != named {
		t.Fatal("a key name: the same token as none, or not stable")
	}
	mk, err := keys.MasterKeyFile(home)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", "exchange"} {
		ks, err := keys.Master(mk, name, 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		tok, err := broadcast.Token(context.Background(), ks)
		if err != nil || (tok != one && tok != named) {
			t.Fatalf("broadcast.Token is not the flags' (%v)", err)
		}
		var others [][]byte
		others = append(others, mk.Serialize(), ks.NodeKey().Serialize(), ks.NodeKey().PubKey().Compressed())
		for _, id := range []string{broadcast.TokenKeyID, "libp2p", "certifier"} {
			pk, err := keys.ProviderKey(mk, id)
			if err != nil {
				t.Fatal(err)
			}
			others = append(others, pk.Serialize(), pk.PubKey().Compressed())
		}
		for _, h := range []string{"exchange", "ov", "libp2p"} {
			pk, err := ks.Identity(h)
			if err != nil {
				t.Fatal(err)
			}
			others = append(others, pk, pk[1:])
		}
		raw, _ := hex.DecodeString(tok)
		for i, o := range others {
			if bytes.Equal(raw, o) || strings.Contains(hex.EncodeToString(o), tok) {
				t.Fatalf("name %q: the token equals derived key %d's bytes", name, i)
			}
		}
	}
}

// N2: -p2p-listen (repeatable) makes the peers service; none: no service; -p2p-dht's words;
// -p2p-bootstrap needs -p2p-listen; -p2p-dht is off by default.
func TestP2PFlags(t *testing.T) {
	parse := func(args ...string) (*Run, error) {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, t.TempDir())
		if err := fl.Parse(append([]string{"-network", "regtest"}, args...)); err != nil {
			return nil, err
		}
		return r, r.Check()
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := parse()
	if err != nil {
		t.Fatal(err)
	}
	if r.P2PDHT != "off" {
		t.Fatalf("defaults: %q", r.P2PDHT)
	}
	if svc, err := r.P2P(log); svc != nil || err != nil {
		t.Fatalf("no -p2p-listen: %v %v", svc, err)
	}
	for _, bad := range [][]string{{"-p2p-dht", "on"}, {"-p2p-bootstrap", "/ip4/1.2.3.4/tcp/1"}} {
		if _, err := parse(bad...); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
	r, err = parse("-p2p-listen", "/ip4/127.0.0.1/tcp/0", "-p2p-listen", "/ip4/127.0.0.1/tcp/1", "-p2p-dht", "client")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.P2PListen) != 2 {
		t.Fatalf("listen: %v", r.P2PListen)
	}
	svc, err := r.P2P(log)
	if svc == nil || err != nil {
		t.Fatalf("-p2p-listen: %v %v", svc, err)
	}
	svc.Close()
}

// BUILD-host-2 K3: -default-instance (default SKEIN_DEFAULT_INSTANCE) → host.Config.DefaultInstance; none: "".
func TestDefaultInstanceFlag(t *testing.T) {
	parse := func(args ...string) string {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, t.TempDir())
		if err := fl.Parse(append([]string{"-network", "regtest"}, args...)); err != nil {
			t.Fatal(err)
		}
		return r.Config(slog.New(slog.NewTextHandler(io.Discard, nil))).DefaultInstance
	}
	t.Setenv("SKEIN_DEFAULT_INSTANCE", "")
	if got := parse(); got != "" {
		t.Fatalf("none: %q", got)
	}
	if got := parse("-default-instance", "swap"); got != "swap" {
		t.Fatalf("-default-instance swap: %q", got)
	}
	t.Setenv("SKEIN_DEFAULT_INSTANCE", "app")
	if got := parse(); got != "app" {
		t.Fatalf("SKEIN_DEFAULT_INSTANCE=app: %q", got)
	}
	if got := parse("-default-instance", "swap"); got != "swap" {
		t.Fatalf("the flag over the variable: %q", got)
	}
}

// BUILD-host-3: -origin and -instance-origin, defaulting to the released SKEIN_ROUTER_ORIGIN and
// SKEIN_INSTANCE_ORIGIN; the flag over the variable; none: "" (the host's defaults).
func TestOriginFlags(t *testing.T) {
	parse := func(args ...string) (string, string) {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, t.TempDir())
		if err := fl.Parse(append([]string{"-network", "regtest"}, args...)); err != nil {
			t.Fatal(err)
		}
		c := r.Config(slog.New(slog.NewTextHandler(io.Discard, nil)))
		return c.Origin, c.InstanceOrigin
	}
	t.Setenv("SKEIN_ROUTER_ORIGIN", "")
	t.Setenv("SKEIN_INSTANCE_ORIGIN", "")
	if o, i := parse(); o != "" || i != "" {
		t.Fatalf("none: %q %q", o, i)
	}
	if o, i := parse("-origin", "https://x.example", "-instance-origin", "https://{handle}.example"); o != "https://x.example" || i != "https://{handle}.example" {
		t.Fatalf("flags: %q %q", o, i)
	}
	t.Setenv("SKEIN_ROUTER_ORIGIN", "https://swap.skein.nexus")
	t.Setenv("SKEIN_INSTANCE_ORIGIN", "https://{handle}.skein.nexus")
	if o, i := parse(); o != "https://swap.skein.nexus" || i != "https://{handle}.skein.nexus" {
		t.Fatalf("the variables: %q %q", o, i)
	}
	if o, i := parse("-origin", "https://a", "-instance-origin", "https://b"); o != "https://a" || i != "https://b" {
		t.Fatalf("the flags over the variables: %q %q", o, i)
	}
}

// The wait (C-3): -answer-wait defaults to 0, no limit; a set value is the host's; -request-timeout
// is the request up to the commit.
func TestAnswerWaitFlag(t *testing.T) {
	parse := func(args ...string) (time.Duration, time.Duration) {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, t.TempDir())
		if err := fl.Parse(append([]string{"-network", "regtest"}, args...)); err != nil {
			t.Fatal(err)
		}
		c := r.Config(slog.New(slog.NewTextHandler(io.Discard, nil)))
		return c.AnswerWait, c.RequestTimeout
	}
	if w, rt := parse(); w != 0 || rt != front.DefaultRequestTimeout {
		t.Fatalf("defaults: -answer-wait %v, -request-timeout %v", w, rt)
	}
	if w, _ := parse("-answer-wait", "5s"); w != 5*time.Second {
		t.Fatalf("-answer-wait 5s: %v", w)
	}
}

// -facts: off unless given; given, the host's Config.Facts.
func TestFactsFlag(t *testing.T) {
	parse := func(args ...string) bool {
		fl := flag.NewFlagSet("run", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		r := Register(fl, t.TempDir())
		if err := fl.Parse(append([]string{"-network", "regtest"}, args...)); err != nil {
			t.Fatal(err)
		}
		return r.Config(slog.New(slog.NewTextHandler(io.Discard, nil))).Facts
	}
	if parse() || !parse("-facts") || parse("-facts=false") {
		t.Fatalf("none %v, -facts %v, -facts=false %v", parse(), parse("-facts"), parse("-facts=false"))
	}
}
