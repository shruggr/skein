package hostflags

import (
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
	b, err := os.ReadFile(filepath.Join(home, broadcast.TokenName))
	if err != nil || len(strings.TrimSpace(string(b))) != 64 {
		t.Fatalf("the token file: %q %v", b, err)
	}
	if st, _ := os.Stat(filepath.Join(home, broadcast.TokenName)); st.Mode().Perm() != 0o600 {
		t.Fatalf("the token file's mode: %v", st.Mode())
	}
	again, err := broadcast.Token(home, "")
	if err != nil || again != strings.TrimSpace(string(b)) {
		t.Fatalf("the token read again: %q %v", again, err)
	}
	if got, _ := broadcast.Token(home, "given"); got != "given" {
		t.Fatalf("the flag's token: %q", got)
	}
}

// N2: -p2p-listen (repeatable) makes the peers service; none: no service; -p2p-dht's words;
// -p2p-bootstrap needs -p2p-listen; the announce and window defaults are 120 s and 300 s.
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
	if r.P2PAnnounce != 120*time.Second || r.P2PWindow != 300*time.Second || r.P2PDHT != "off" {
		t.Fatalf("defaults: %v %v %q", r.P2PAnnounce, r.P2PWindow, r.P2PDHT)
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
