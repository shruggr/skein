package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// startStop: host.Start of c (node-less: no node image) and its Stop; the start's error.
func startStop(t *testing.T, c Config) (string, error) {
	t.Helper()
	c.Log = quiet
	h, err := Start(context.Background(), c)
	if err != nil {
		return "", err
	}
	n := h.Network()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	return n, nil
}

func fileIs(t *testing.T, home, want string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(home, NetworkName))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != want+"\n" {
		t.Fatalf("%s holds %q, want %q", NetworkName, b, want+"\n")
	}
	if st, err := os.Stat(filepath.Join(home, NetworkName)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode %v %v, want 0600", NetworkName, st.Mode().Perm(), err)
	}
}

// The network is a setting of the home (plan-real-chain.md 2a; ruling Q-N1: the file <home>/network):
// written by a new home's first start, read by every later one; a different one refused before
// anything is opened; a home made before the file is regtest.
func TestNetworkHome(t *testing.T) {
	// A new home for main: the file says main; a start with none is main; a start for regtest or
	// test is refused, and the file stays.
	home := filepath.Join(t.TempDir(), "home")
	if n, err := startStop(t, Config{Home: home, Network: Main}); err != nil || n != Main {
		t.Fatalf("new home for main: %q %v", n, err)
	}
	fileIs(t, home, Main)
	if n, err := startStop(t, Config{Home: home}); err != nil || n != Main {
		t.Fatalf("a start with no network: %q %v", n, err)
	}
	for _, other := range []string{Regtest, Test} {
		if _, err := startStop(t, Config{Home: home, Network: other}); !errors.Is(err, ErrNetwork) {
			t.Fatalf("a main home started for %s: %v", other, err)
		}
	}
	fileIs(t, home, Main)
	if n, err := startStop(t, Config{Home: home, Network: Main}); err != nil || n != Main {
		t.Fatalf("the same network again: %q %v", n, err)
	}

	// A new home given no network: regtest, written.
	home2 := filepath.Join(t.TempDir(), "home")
	if n, err := startStop(t, Config{Home: home2}); err != nil || n != Regtest {
		t.Fatalf("a new home with none: %q %v", n, err)
	}
	fileIs(t, home2, Regtest)

	// A home made before the file (a store, no file): regtest, the file written; main refused
	// (nothing written).
	if err := os.Remove(filepath.Join(home2, NetworkName)); err != nil {
		t.Fatal(err)
	}
	if _, err := startStop(t, Config{Home: home2, Network: Main}); !errors.Is(err, ErrNetwork) {
		t.Fatalf("an old home started for main: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home2, NetworkName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused start wrote the file: %v", err)
	}
	if n, err := startStop(t, Config{Home: home2}); err != nil || n != Regtest {
		t.Fatalf("an old home: %q %v", n, err)
	}
	fileIs(t, home2, Regtest)

	// Not a network: refused; a file that names none: refused.
	if _, err := startStop(t, Config{Home: filepath.Join(t.TempDir(), "h"), Network: "mainnet"}); !errors.Is(err, ErrNetwork) {
		t.Fatalf("mainnet: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home2, NetworkName), []byte("mainnet\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := startStop(t, Config{Home: home2}); !errors.Is(err, ErrNetwork) {
		t.Fatalf("a file naming mainnet: %v", err)
	}
	if n, ok, err := HomeNetwork(home); err != nil || !ok || n != Main {
		t.Fatalf("HomeNetwork: %q %v %v", n, ok, err)
	}
	if _, ok, err := HomeNetwork(t.TempDir()); err != nil || ok {
		t.Fatalf("HomeNetwork of an empty folder: %v %v", ok, err)
	}
}
