// Package apptest gives tests the real app folders a test boots, named by an environment variable — never by a path of one machine. Unset: the test is SKIPPED with a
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

// NotPorted: the ONE reason a test of an app that uses the chain is skipped on the chain slice: the
// chain is the host's service now (gohost/chain; plans/skein-next/design-agreed-2026-12-05.md), and the
// app (OpNS, the AMM, 1Color) is not ported to it yet — step 5 of that design.
const NotPorted = "step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet"

// SkipNotPorted: t skipped for NotPorted.
func SkipNotPorted(t testing.TB) {
	t.Helper()
	t.Skip(NotPorted)
}

// App: a clean copy (etc/ and bin/) of the app folder named by env, in a temp dir; want: files the
// folder must hold, relative to it (etc/app.json always).
func App(t testing.TB, env string, want ...string) string {
	t.Helper()
	return appIn(t, env, "", want...)
}

// appIn: as App, of the folder `in` inside the one env names ("" the folder itself).
func appIn(t testing.TB, env, in string, want ...string) string {
	t.Helper()
	dir := os.Getenv(env)
	if dir == "" {
		t.Skipf("%s is not set: set it to an app folder (etc/app.json, bin/) to run this test", env)
	}
	dir = filepath.Join(dir, in)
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

// Overlay: a clean copy of the overlay app named by SKEIN_OVERLAY_DIR (its programs and its BEEF type
// module). An image installs the chain app before it (its submit row names the check chain.beef).
func Overlay(t testing.TB) string {
	t.Helper()
	return App(t, OverlayEnv, "bin/overlay.wasm", "bin/beef.wasm")
}

// OverlayGuest: a clean copy of the test app guest in the overlay folder (SKEIN_OVERLAY_DIR's
// test/guest: a topic manager and a lookup service of an app other than the overlay, built on its
// modules topic and lookup), installed beside the overlay app.
func OverlayGuest(t testing.TB) string {
	t.Helper()
	return appIn(t, OverlayEnv, "test/guest", "bin/topic.wasm", "bin/lookup.wasm")
}

// OpnsEnv: the variable naming a skein-opns folder (its etc/app.json and its built bin/*.wasm; its
// src/fixtures/opns holds the mainnet transactions the OpNS tests use).
const OpnsEnv = "SKEIN_OPNS_DIR"

// OpNS: a clean copy of the OpNS app named by SKEIN_OPNS_DIR. Not ported yet: the test is skipped
// (NotPorted).
func OpNS(t testing.TB) string {
	t.Helper()
	SkipNotPorted(t)
	return App(t, OpnsEnv, "bin/overlay.wasm", "bin/opns-topic.wasm", "bin/opns-lookup.wasm")
}
