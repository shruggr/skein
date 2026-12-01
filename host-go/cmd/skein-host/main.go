// skein-host — the Go host runtime (plan-go-host.md section S; milestone G1 of plan-go-host-g1-g2.md).
//
//	skein-host run                                      the host: the router on SKEIN_ROUTER_PORT (default 8100),
//	                                                    the control socket at $SKEIN_HOME/host.sock, every enabled
//	                                                    instance hydrated at start
//	skein-host add <handle> --image <default | dir> [--domain d]
//	                                                    a new instance from an image (the embedded default image,
//	                                                    or a directory: complete, or merged over the default),
//	                                                    unowned — its claim row is the first claimant's
//	skein-host version                                  the version, the embedded kernel's SHA-256, wasmtime's,
//	                                                    SQLite's and Pebble's
//
// Settings: $SKEIN_HOME/host.env (every SKEIN_* line; the environment wins), the Node host's names
// (src/host/cli.ts): SKEIN_HOME, SKEIN_MASTER_KEY(_FILE), SKEIN_KEY(_FILE), SKEIN_IMAGES_DIR, SKEIN_NETWORK,
// SKEIN_IDLE_MS, SKEIN_FUEL_PER_STEP, SKEIN_ROUTER_PORT, SKEIN_ROUTER_BIND, SKEIN_ROUTER_ORIGIN,
// SKEIN_INSTANCE_ORIGIN, SKEIN_ROOT_INSTANCE, SKEIN_STORE_SQLITE (default $SKEIN_HOME/store.sqlite); the Go
// host's own: SKEIN_STORE_PEBBLE (a directory: the Pebble engine instead), SKEIN_STATUS_GRANT (on | off).
// The chain services: SKEIN_ARC_URL (`off`; unset: the network's Arcade), SKEIN_ARC_TOKEN (made and kept in
// host.env when unset), SKEIN_ARC_EVENTS_URL, SKEIN_ARC_CALLBACK_URL (the broadcaster, REMOTE); SKEIN_HEADERS_URL
// (the header source, REMOTE). Not in this host yet: libp2p (so no embedded header source), the host page.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/bytecodealliance/wasmtime-go/v51"
	"github.com/mattn/go-sqlite3"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/compose"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/imagesdefault"
	"github.com/shruggr/skein/host-go/kernelwasm"
	"github.com/shruggr/skein/host-go/store/pebble"
)

// version is set by scripts/build.sh (-ldflags "-X main.version=…": the skein commit it was built at).
var version = "dev"

const wasmtimeModule = "github.com/bytecodealliance/wasmtime-go/v51"

const usage = `usage:
  skein-host run                                     the host: the router on :8100 (instances at <handle>.localhost:8100,
                                                     or /@<handle>), the control socket at $SKEIN_HOME/host.sock
  skein-host add <handle> --image <default | dir> [--domain d]
                                                     a new instance from an image: no owner, a claim row
  skein-host version
settings: $SKEIN_HOME/host.env (every SKEIN_* line; the environment wins)`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	code := 0
	switch os.Args[1] {
	case "version":
		err = printVersion()
	case "run":
		code, err = run(os.Args[2:])
	case "add":
		code, err = add(os.Args[2:])
	case "help", "-h", "--help":
		fmt.Println(usage)
		return
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "skein-host:", err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

func out(line string) { fmt.Println(line) }

// settings: the environment over host.env, as a Config; the notes printed.
func settings() (compose.Config, error) {
	vars := compose.WithHostEnv(compose.Environ())
	c, notes, err := compose.FromVars(vars)
	if err != nil {
		return c, err
	}
	if err := os.MkdirAll(c.Home, 0o755); err != nil {
		return c, err
	}
	for _, n := range notes {
		out("skein-host: " + n)
	}
	c.Log = func(source, line string) { out("[" + source + "] " + line) }
	return c, nil
}

// run is cli.ts run/runHost: the host until SIGINT or SIGTERM, then every kernel stopped.
func run(args []string) (int, error) {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2, nil
	}
	c, err := settings()
	if err != nil {
		return 2, err
	}
	h, err := compose.Open(c)
	if err != nil {
		return 1, err
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	if err := h.Serve(context.Background()); err != nil {
		h.Close()
		return 1, err
	}
	out(fmt.Sprintf("skein-host: router at http://127.0.0.1:%d · an instance at %s (or /@<handle>)", h.Port(), h.OriginOf("<handle>")))
	out(fmt.Sprintf("skein-host: network %s (SKEIN_NETWORK): every new genesis's defaults.walletNetwork, the chain app's network", c.Network))
	out("skein-host: store " + c.Store)
	if c.Arc != nil {
		ev := c.Arc.Events
		if ev == "" {
			ev = c.Arc.URL + "/events"
		}
		hook := ""
		if c.Arc.CallbackURL != "" {
			hook = " and webhooks at /arc/callback (" + c.Arc.CallbackURL + ")"
		}
		out("skein-host: broadcaster: broadcast events → Arcade " + c.Arc.URL + "; proofs (events) and rejections (the status service's requests) from " + ev + hook)
	} else {
		why := "unset, and network " + c.Network + " has none"
		if strings.ToLower(compose.WithHostEnv(compose.Environ())["SKEIN_ARC_URL"]) == "off" {
			why = "off"
		}
		out("skein-host: no Arcade (SKEIN_ARC_URL " + why + "): a broadcast event is dropped")
	}
	if c.HeadersURL != "" {
		out("skein-host: headers: " + c.HeadersURL + " (SKEIN_HEADERS_URL) into the host's one header intake")
	}
	enabled := h.Rows("enabled")
	names := make([]string, 0, len(enabled))
	for _, r := range enabled {
		names = append(names, r.Handle)
	}
	list := strings.Join(names, ", ")
	if list == "" {
		list = "none"
	}
	out(fmt.Sprintf("skein-host: routing for %d enabled instances (%s)", len(enabled), list))
	sig := <-stop
	name := "SIGTERM"
	if sig == syscall.SIGINT {
		name = "SIGINT"
	}
	out(name + ": stopping")
	if err := h.Close(); err != nil {
		return 1, err
	}
	return 0, nil
}

// add is cli.ts `add <handle> --image …` for a new row: the row (the host's store, its domain, the signer's
// identity), then the loader on its empty store — unowned, the image's claim row the first claimant's.
func add(args []string) (int, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(os.Stderr, usage)
		return 2, nil
	}
	handle := args[0]
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	image := fs.String("image", "", "default | a directory")
	domain := fs.String("domain", "", "the row's domain")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2, nil
	}
	if *image == "" {
		return 2, fmt.Errorf("add %s: a new instance starts from a tree: give --image", handle)
	}
	c, err := settings()
	if err != nil {
		return 2, err
	}
	var img images.Image
	if *image == "default" {
		img, err = images.Load(imagesdefault.Source())
	} else {
		abs, aerr := filepath.Abs(*image)
		if aerr != nil {
			return 1, aerr
		}
		img, err = images.Named(imagesdefault.Source(), filepath.Dir(abs))(filepath.Base(abs))
	}
	if err != nil {
		return 1, fmt.Errorf("add %s: %w", handle, err)
	}
	h, err := compose.Open(c)
	if err != nil {
		return 1, err
	}
	defer h.Close()
	if _, ok := h.Row(handle); ok {
		return 1, fmt.Errorf("add %s: the row exists (this host's add makes new instances only)", handle)
	}
	if !hostdb.ValidHandle(handle) {
		return 2, fmt.Errorf("add %s: not a handle", handle)
	}
	d := *domain
	if d == "" {
		d = h.Domain()
	}
	identity := c.Keys.Identity(handle)
	r, err := h.DB.Add(handle, hostdb.Fields{Domain: &d, Store: &c.Store, Identity: &identity})
	if err != nil {
		return 1, err
	}
	out(fmt.Sprintf("%s@%s %s · store %s · %s", r.Handle, r.Domain, r.Status, r.Store, short(identity)))
	b, err := h.BootRow(handle, img, "", nil)
	if err != nil {
		return 1, fmt.Errorf("add %s: %w", handle, err)
	}
	var apps []string
	for _, a := range b.Apps {
		apps = append(apps, a.Name+" "+a.Version)
	}
	appText := ""
	if len(apps) > 0 {
		appText = " · apps " + strings.Join(apps, ", ")
	}
	out(fmt.Sprintf("%s: booted from the image %s · %d objects pre-filled%s · genesis %s · no owner: claim it (skein claim --instance %s)",
		handle, cbor.CID(b.Tree), b.Objects, appText, cbor.CID(b.Entry), handle))
	return 0, nil
}

// short is runtime/log.ts short: the last 8 characters.
func short(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[len(s)-8:]
}

func printVersion() error {
	k := kernelwasm.Bytes()
	sum := sha256.Sum256(k)
	from := "embedded"
	if p := os.Getenv(kernelwasm.Env); p != "" {
		from = kernelwasm.Env + "=" + p
	}
	// wasmtime linked and working: the kernel validated by it.
	if err := wasmtime.ModuleValidate(wasmtime.NewEngine(), k); err != nil {
		return fmt.Errorf("the kernel does not validate under wasmtime: %w", err)
	}
	wt := "unknown"
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == wasmtimeModule {
				wt = d.Version
			}
		}
	}
	peb, err := pebbleWorks()
	if err != nil {
		return fmt.Errorf("pebble: %w", err)
	}
	lib, _, src := sqlite3.Version()
	fmt.Printf("skein-host %s (%s/%s, %s)\n", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	fmt.Printf("kernel sha256:%s %d bytes (%s; valid under wasmtime)\n", hex.EncodeToString(sum[:]), len(k), from)
	fmt.Printf("wasmtime %s (wasmtime-go)\n", wt)
	fmt.Printf("sqlite %s (%s)\n", lib, src)
	fmt.Printf("pebble %s (%s)\n", peb, "a pointer written and read back")
	return nil
}

// pebbleWorks: Pebble opened in a temporary directory, a pointer set and read back.
func pebbleWorks() (string, error) {
	dir, err := os.MkdirTemp("", "skein-host-pebble-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	e, err := pebble.Open(dir)
	if err != nil {
		return "", err
	}
	defer e.Close()
	s, err := e.Set("version", false)
	if err != nil {
		return "", err
	}
	if err := s.SetPointer("p", []byte{1, 2, 3}); err != nil {
		return "", err
	}
	if c, ok, err := s.Pointer("p"); err != nil || !ok || string(c) != "\x01\x02\x03" {
		return "", fmt.Errorf("the pointer read back as %x %v %v", c, ok, err)
	}
	return pebble.Version, nil
}
