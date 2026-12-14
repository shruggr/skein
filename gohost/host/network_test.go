package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
)

// startStop: host.Start of c and its Stop; the start's error, the network, block 0's fact (its hash)
// and the chain's tip as the started host read them.
func startStop(t *testing.T, c Config) (network, block0 string, tip chain.Tip, err error) {
	t.Helper()
	c.Log = quiet
	h, err := Start(context.Background(), c)
	if err != nil {
		return "", "", tip, err
	}
	network = h.Network()
	r, err := h.Chain().Latest(chain.HeightName(0))
	if err != nil || r == nil {
		t.Fatalf("block 0's fact: %v %v", r, err)
	}
	raw, err := h.Chain().HeaderAt(0)
	if err != nil || len(raw) != 80 {
		t.Fatalf("block 0's header: %x %v", raw, err)
	}
	hash := chainhash.DoubleHashH(raw)
	if r.CID != chain.HeaderCID(hash) {
		t.Fatalf("block 0's fact %s, its header %s", r.CID, hash)
	}
	block0 = hash.String()
	tip = h.Chain().Tip()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	return network, block0, tip, nil
}

// The network is the chain's (David, 2026-12-07): a new home must name it, and its chain's block 0 is
// that network's, stated as `chain/header/0000000000`; every later start runs on what the stored
// block 0 says; another network named is refused; no file records it.
func TestNetworkHome(t *testing.T) {
	genesis := map[string]string{
		Main:    "000000000019d6689c085ae165831e934ff763ae46a2a6c172b3f1b60a8ce26f",
		Test:    "000000000933ea01ad0ee984209779baaec3ced90fa3f408719526f8d77f4943",
		Regtest: "0f9188f13cb7b2c71f2a335e3a4fc328bf5beb436012afca590b1a11466e2206",
	}
	// A new home naming no network, or naming none of the three: refused, nothing made.
	for _, n := range []string{"", "mainnet"} {
		home := filepath.Join(t.TempDir(), "home")
		if _, _, _, err := startStop(t, Config{Home: home, Network: n}); !errors.Is(err, chain.ErrNetwork) {
			t.Fatalf("a new home with network %q: %v", n, err)
		}
		if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the refused start made the home: %v", err)
		}
	}
	for _, n := range []string{Main, Test, Regtest} {
		t.Run(n, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home")
			got, b0, tip, err := startStop(t, Config{Home: home, Network: n})
			if err != nil || got != n || b0 != genesis[n] {
				t.Fatalf("a new home for %s: %q %s %v", n, got, b0, err)
			}
			if tip.Height != 0 || tip.Hash.String() != genesis[n] {
				t.Fatalf("a fresh chain's tip %+v", tip)
			}
			if _, err := os.Stat(filepath.Join(home, "network")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a network file: %v", err)
			}
			// A restart naming none: the stored block 0's network.
			if got, b0, _, err := startStop(t, Config{Home: home}); err != nil || got != n || b0 != genesis[n] {
				t.Fatalf("a restart with no network: %q %s %v", got, b0, err)
			}
			// Another network: refused, nothing written (the chain as it was).
			for _, o := range []string{Main, Test, Regtest} {
				if o == n {
					continue
				}
				if _, _, _, err := startStop(t, Config{Home: home, Network: o}); !errors.Is(err, chain.ErrNetwork) {
					t.Fatalf("a %s home started for %s: %v", n, o, err)
				}
			}
			h, err := Start(context.Background(), Config{Home: home, Network: n, Log: quiet})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Stop(context.Background())
			for _, name := range []string{chain.HeightName(0), chain.TipName} {
				if vs, err := h.Chain().Versions(name); err != nil || len(vs) != 1 {
					t.Fatalf("%s: %d versions %v", name, len(vs), err)
				}
			}
		})
	}
}
