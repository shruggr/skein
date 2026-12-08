package apptest

// The images the app tests assemble (the gated tests of gohost/cmd/skein and gohost/slice): one way to
// write one, as 1sat-accounts' deploy/image and its server tests write theirs. An image whose onboard
// app issues certificates installs the signer app beside it and carries onboard's own image rows, the
// /kernel/sign row among them (skein design 2e, plan-signing-thread: the image carries the row; onboard
// 0.8.0's key work is signing threads through the signer app).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

// OnboardEnv: the variable naming a skein-onboard folder (etc/app.json, bin/onboard.wasm, its built
// zig-out/dist/onboard, and image/etc/apps.json: the app's own image rows).
const OnboardEnv = "SKEIN_ONBOARD_DIR"

// SignerEnv: the variable naming a skein-signer folder: the app itself (etc/app.json, bin/signer.wasm;
// it has no dist step).
const SignerEnv = "SKEIN_SIGNER_DIR"

// Signer: a clean copy of the signer app named by SKEIN_SIGNER_DIR.
func Signer(t testing.TB) string {
	t.Helper()
	return App(t, SignerEnv, "bin/signer.wasm")
}

// Onboard: skein-onboard as an image installs it — a copy of SKEIN_ONBOARD_DIR's zig-out/dist/onboard
// with config.onboard set to config (next has no install-time config) — and the rows of the app's own
// image (image/etc/apps.json `routes`), which must carry the /kernel/sign row its key work needs.
// Unset: SKIPPED naming the variable; set but unusable: FAILED.
func Onboard(t testing.TB, config map[string]any) (app string, routes []any) {
	t.Helper()
	dir := os.Getenv(OnboardEnv)
	if dir == "" {
		t.Skipf("%s is not set: set it to a skein-onboard folder (etc/app.json, bin/onboard.wasm, zig-out/dist/onboard, image/etc/apps.json) to run this test", OnboardEnv)
	}
	for _, f := range []string{"etc/app.json", "bin/onboard.wasm", "zig-out/dist/onboard/etc/app.json", "image/etc/apps.json"} {
		if info, err := os.Stat(filepath.Join(dir, f)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("%s=%s: %s is not a file there (run zig build dist there): %v", OnboardEnv, dir, f, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "image", "etc", "apps.json"))
	if err != nil {
		t.Fatal(err)
	}
	var img struct{ Routes []map[string]any }
	if err := json.Unmarshal(b, &img); err != nil || len(img.Routes) == 0 {
		t.Fatalf("%s=%s: image/etc/apps.json has no routes (%v)", OnboardEnv, dir, err)
	}
	sign := false
	for _, r := range img.Routes {
		sign = sign || (r["path"] == "/kernel/sign" && r["handler"] == "kernel.sign")
		routes = append(routes, r)
	}
	if !sign {
		t.Fatalf("%s=%s: image/etc/apps.json carries no /kernel/sign row", OnboardEnv, dir)
	}
	app = filepath.Join(t.TempDir(), "onboard")
	if err := os.CopyFS(app, os.DirFS(filepath.Join(dir, "zig-out", "dist", "onboard"))); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(app, "etc", "app.json")
	if b, err = os.ReadFile(p); err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	m["config"] = map[string]any{"onboard": config}
	if b, err = json.MarshalIndent(m, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return app, routes
}

// Image: an image folder at dir — skein's default image (images/default/etc: routes.json, config.json;
// no grant) and etc/apps.json installing the app folders (as absolute paths) with routes as the image's
// own rows (nil: none). Its absolute path.
func Image(t testing.TB, dir string, routes []any, apps ...string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"routes.json", "config.json"} {
		b, err := os.ReadFile(filepath.Join(fixture.Root(), "images", "default", "etc", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "etc", f), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	install := make([]string, len(apps))
	for i, a := range apps {
		abs, err := filepath.Abs(a)
		if err != nil {
			t.Fatal(err)
		}
		install[i] = abs
	}
	v := map[string]any{"install": install}
	if routes != nil {
		v["routes"] = routes
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "etc", "apps.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// Services: the image the onboard and messagebox tests make their instance from, at dir — onboard
// (configured with config), the other apps given, and the signer app installed, over skein's default
// rows and onboard's own image rows (the /kernel/sign row among them); no grant. As 1sat-accounts'
// server tests assemble their services image.
func Services(t testing.TB, dir string, config map[string]any, apps ...string) string {
	t.Helper()
	onboard, routes := Onboard(t, config)
	signer := Signer(t)
	return Image(t, dir, routes, append(append([]string{onboard}, apps...), signer)...)
}
