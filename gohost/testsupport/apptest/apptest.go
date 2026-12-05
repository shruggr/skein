// Package apptest gives tests the real app folders a step-1 test boots (the chain app first), named
// by an environment variable — never by a path of one machine. Unset: the test is SKIPPED with a
// message naming the variable. Set but unusable: the test FAILS. The folder is copied clean (its
// etc/ and bin/ only) into a temp dir, so nothing else of a working tree (sources, build caches,
// .git) reaches a boot.
package apptest

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// ChainEnv: the variable naming a skein-chain folder (its etc/app.json and its built bin/chain.wasm).
const ChainEnv = "SKEIN_CHAIN_DIR"

// Chain: a clean copy of the chain app named by SKEIN_CHAIN_DIR.
func Chain(t testing.TB) string {
	t.Helper()
	return App(t, ChainEnv, "bin/chain.wasm")
}

// App: a clean copy (etc/ and bin/) of the app folder named by env, in a temp dir; want: files the
// folder must hold, relative to it (etc/app.json always).
func App(t testing.TB, env string, want ...string) string {
	t.Helper()
	dir := os.Getenv(env)
	if dir == "" {
		t.Skipf("%s is not set: set it to an app folder (etc/app.json, bin/) to run this test", env)
	}
	for _, f := range append([]string{"etc/app.json"}, want...) {
		if info, err := os.Stat(filepath.Join(dir, f)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s=%s: %s is not a file there (%v)", env, dir, f, err)
		}
	}
	out := filepath.Join(t.TempDir(), filepath.Base(filepath.Clean(dir)))
	for _, sub := range []string{"etc", "bin"} {
		from := filepath.Join(dir, sub)
		if _, err := os.Stat(from); os.IsNotExist(err) {
			continue
		}
		if err := copyTree(from, filepath.Join(out, sub)); err != nil {
			t.Fatalf("%s=%s: copying %s: %v", env, dir, sub, err)
		}
	}
	return out
}

func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, info.Mode().Perm())
	})
}

// OverlayEnv: the variable naming a skein-overlay folder (its etc/app.json and its built bin/*.wasm).
const OverlayEnv = "SKEIN_OVERLAY_DIR"

// Overlay: a clean copy of the overlay app named by SKEIN_OVERLAY_DIR.
func Overlay(t testing.TB) string {
	t.Helper()
	return App(t, OverlayEnv, "bin/overlay.wasm")
}

// OpnsEnv: the variable naming a skein-opns folder (its etc/app.json and its built bin/*.wasm; its
// src/fixtures/opns holds the mainnet transactions the OpNS tests use).
const OpnsEnv = "SKEIN_OPNS_DIR"

// OpNS: a clean copy of the OpNS app named by SKEIN_OPNS_DIR.
func OpNS(t testing.TB) string {
	t.Helper()
	return App(t, OpnsEnv, "bin/overlay.wasm", "bin/opns-topic.wasm", "bin/opns-lookup.wasm")
}
