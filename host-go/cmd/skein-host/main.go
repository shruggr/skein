// skein-host — the Go host runtime (plan-go-host.md section S; plan-go-host-g3-g5.md GH10: the commands of the
// Node host's src/host/cli.ts that the Go host carries, with their names, flags and output).
//
//	skein-host run                                      the host: the router on SKEIN_ROUTER_PORT (default 8100),
//	                                                    the control socket at $SKEIN_HOME/host.sock, every enabled
//	                                                    instance hydrated at start
//	skein-host add <handle> --image <default | dir> [--domain d]
//	                                                    a new instance from an image (the embedded default image,
//	                                                    or a directory: complete, or merged over the default),
//	                                                    unowned — its claim row is the first claimant's
//	skein-host add <handle> [--domain d] [--derive] [--identity hex] [--store spec] [--disabled] [--libp2p on|off|""]
//	                                                    a row's fields (an existing row edited)
//	skein-host list                                     handle, status, identity, key, store, tree, libp2p peer ID
//	skein-host identity <handle> [--peer]               an instance's identity key; --peer: its libp2p peer ID
//	skein-host ledger [handle]                          the fuel ledger
//	skein-host enable|disable|remove <handle>
//	skein-host chain [handle]                           the host chain's tip (height, hash, record)
//	skein-host version                                  the version, the embedded kernel's SHA-256, wasmtime's,
//	                                                    SQLite's and Pebble's
//
// Not carried from the Node host (plan-go-host-g3-g5.md GH10): add --boot/--from/--packet/--scope/--proofs/--tree/
// --knows, knows, roster, pack, grant (the client's `skein grant` sends root's request to a running host).
//
// Settings: $SKEIN_HOME/host.env (every SKEIN_* line; the environment wins), the Node host's names
// (src/host/cli.ts): SKEIN_HOME, SKEIN_MASTER_KEY(_FILE), SKEIN_KEY(_FILE), SKEIN_IMAGES_DIR, SKEIN_NETWORK,
// SKEIN_IDLE_MS, SKEIN_FUEL_PER_STEP, SKEIN_ROUTER_PORT, SKEIN_ROUTER_BIND, SKEIN_ROUTER_ORIGIN,
// SKEIN_INSTANCE_ORIGIN, SKEIN_ROOT_INSTANCE, SKEIN_STORE_SQLITE (default $SKEIN_HOME/store.sqlite); the Go
// host's own: SKEIN_STORE_PEBBLE (a directory: the Pebble engine instead), SKEIN_STATUS_GRANT (on | off),
// SKEIN_TEST_CONTROL (on: the test-only control ops on host.sock — tests only; anything else: off).
// The chain services: SKEIN_ARC_URL (`off`; unset: the network's Arcade), SKEIN_ARC_TOKEN (made and kept in
// host.env when unset), SKEIN_ARC_EVENTS_URL, SKEIN_ARC_CALLBACK_URL (the broadcaster, REMOTE); SKEIN_HEADERS_URL
// (the header source, REMOTE). Not in this host yet: libp2p (so no embedded header source), the host page.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"github.com/bytecodealliance/wasmtime-go/v51"
	"github.com/mattn/go-sqlite3"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/compose"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/imagesdefault"
	"github.com/shruggr/skein/host-go/kernelwasm"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/store/pebble"
)

// version is set by scripts/build.sh (-ldflags "-X main.version=…": the skein commit it was built at).
var version = "dev"

const wasmtimeModule = "github.com/bytecodealliance/wasmtime-go/v51"

const usage = `usage:
  skein-host run                                          the host: the router on :8100 (instances at <handle>.localhost:8100,
                                                          or /@<handle>), the control socket at $SKEIN_HOME/host.sock
  skein-host add <handle> --image <default | dir> [--domain d]   a new instance from an image: no owner, a claim row (claim it: skein claim)
  skein-host add <handle> [--domain d] [--derive] [--identity hex] [--store spec] [--disabled]   an existing row's fields
  skein-host add <handle> … [--libp2p on|off|""]          the host's libp2p node for it: on (even with no topic), off (none, even with
                                                          topics), "" (the default: a node when its apps subscribe, beacon or take liveness)
  skein-host list                                         handle, status, identity, key, store, tree, libp2p peer ID
  skein-host identity <handle> [--peer]                   an instance's identity key; --peer: its libp2p peer ID (#51)
  skein-host ledger [handle]                              the fuel ledger: calls and fuel per instance, caller, op
  skein-host enable|disable|remove <handle>
  skein-host chain [handle]                               the host chain's tip (height, hash, record)
  skein-host version                                      this binary: its version, kernel, wasmtime, SQLite, Pebble
settings: $SKEIN_HOME/host.env (every SKEIN_* line; the environment wins). Root's requests (installing an app, rows,
grants, a directory into main) are the client's: ` + "`skein install|routes|grant|… --instance <handle>`"

// env is what a command reads and where it writes (cli.ts Env): the variables (host.env under the environment
// once main has read them), stdout's lines and stderr's.
type env struct {
	vars     map[string]string
	out, err func(line string)
}

func main() {
	os.Exit(cli(os.Args[1:], env{
		vars: compose.Environ(),
		out:  func(l string) { fmt.Println(l) },
		err:  func(l string) { fmt.Fprintln(os.Stderr, l) },
	}))
}

// cli is cli.ts main: the command's exit code.
func cli(argv []string, given env) int {
	if len(argv) == 0 || argv[0] == "help" || argv[0] == "-h" || argv[0] == "--help" {
		given.out(usage)
		if len(argv) == 0 {
			return 2
		}
		return 0
	}
	cmd, rest := argv[0], argv[1:]
	if cmd == "version" {
		if err := printVersion(given); err != nil {
			given.err("skein-host: " + err.Error())
			return 1
		}
		return 0
	}
	e := given
	e.vars = compose.WithHostEnv(given.vars) // host.env's SKEIN_* under the environment
	home := compose.Home(e.vars)
	if _, err := compose.Network(e.vars); err != nil {
		e.err("skein-host: " + err.Error())
		return 2
	}
	switch cmd {
	case "run":
		return run(rest, e)
	case "add", "identity", "ledger", "list", "enable", "disable", "remove", "chain":
	default:
		e.err(usage)
		return 2
	}
	if err := os.MkdirAll(home, 0o777); err != nil {
		e.err("skein-host: " + err.Error())
		return 1
	}
	db, err := hostdb.Open(filepath.Join(home, "host.db"), false)
	if err != nil {
		e.err("skein-host: " + err.Error())
		return 1
	}
	defer db.Close()
	switch cmd {
	case "add":
		return add(db, rest, e, home)
	case "identity":
		return identity(rest, e, home)
	case "ledger":
		instance := ""
		if len(rest) > 0 {
			instance = rest[0]
		}
		rows, err := db.Ledger(instance)
		if err != nil {
			e.err("skein-host ledger: " + err.Error())
			return 1
		}
		for _, l := range rows {
			caller := l.Caller
			if caller == "" {
				caller = "-"
			}
			e.out(strings.Join([]string{l.Instance, caller, l.Op, strconv.FormatInt(l.Calls, 10), strconv.FormatInt(l.Fuel, 10), l.UpdatedAt}, "\t"))
		}
		return 0
	case "list":
		return list(db, e, home)
	case "enable", "disable", "remove":
		if len(rest) == 0 || rest[0] == "" {
			e.err(usage)
			return 2
		}
		handle := rest[0]
		var ok bool
		if cmd == "remove" {
			ok, err = db.Remove(handle)
		} else {
			ok, err = db.SetStatus(handle, cmd+"d")
		}
		if err != nil {
			e.err("skein-host " + cmd + ": " + err.Error())
			return 1
		}
		if !ok {
			e.err("skein-host " + cmd + ": no instance " + handle)
			return 1
		}
		if cmd == "remove" {
			e.out(handle + ": removed (its store and wallet are untouched)")
		} else {
			e.out(handle + ": " + cmd + "d")
		}
		return 0
	case "chain":
		return chain(db, rest, e, home)
	}
	return 2
}

// options is node:util parseArgs over one command's arguments (allowPositionals, strict): `--name value`,
// `--name=value` for a string option, `--name` for a boolean, `--` ends the options; any other `-…` is unknown.
func options(args []string, strs, bools []string) (v map[string]string, flags map[string]bool, pos []string, err error) {
	v, flags = map[string]string{}, map[string]bool{}
	isStr := func(n string) bool {
		for _, s := range strs {
			if s == n {
				return true
			}
		}
		return false
	}
	isBool := func(n string) bool {
		for _, s := range bools {
			if s == n {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch {
		case strings.HasPrefix(a, "--") && isStr(name):
			if !hasVal {
				if i+1 >= len(args) {
					return nil, nil, nil, fmt.Errorf("option --%s <value> argument missing", name)
				}
				i++
				val = args[i]
			}
			v[name] = val
		case strings.HasPrefix(a, "--") && isBool(name) && !hasVal:
			flags[name] = true
		default:
			return nil, nil, nil, fmt.Errorf("unknown option %s", a)
		}
	}
	return v, flags, pos, nil
}

var reOutpoint = regexp.MustCompile(`^[0-9a-f]{64}[_.:][0-9]+$`)

// add is cli.ts `add`: a row added (a new one: the host's store and domain) or its given fields edited; its
// identity the signer's when none is given (--derive: again); with --image, the loader on the new row's store.
func add(db *hostdb.DB, rest []string, e env, home string) int {
	v, flags, pos, err := options(rest, []string{"domain", "identity", "store", "libp2p", "image"}, []string{"derive", "disabled"})
	if err != nil {
		e.err("skein-host add: " + err.Error())
		return 2
	}
	if len(pos) == 0 {
		e.err(usage)
		return 2
	}
	handle := pos[0]
	var f hostdb.Fields
	str := func(k string) *string {
		if s, ok := v[k]; ok {
			return &s
		}
		return nil
	}
	f.Domain, f.Identity, f.Store = str("domain"), str("identity"), str("store")
	if flags["disabled"] {
		s := "disabled"
		f.Status = &s
	}
	clearLibp2p := false
	if l, ok := v["libp2p"]; ok {
		if l != "on" && l != "off" && l != "" {
			e.err(`skein-host add --libp2p: on | off | "" (the default), not ` + jsonText(l))
			return 2
		}
		if l == "" {
			clearLibp2p = true // back to the default rule (NULL)
		} else {
			f.Libp2p = &l
		}
	}
	existing, had, err := db.Get(handle)
	if err != nil {
		e.err("skein-host add: " + err.Error())
		return 1
	}
	if !had {
		if f.Store == nil {
			spec, err := compose.StoreSpec(e.vars, home)
			if err != nil {
				e.err("skein-host add: " + err.Error())
				return 2
			}
			f.Store = &spec
		}
		if f.Domain == nil {
			origin, ok := e.vars["SKEIN_ROUTER_ORIGIN"]
			if !ok {
				origin = "http://127.0.0.1"
			}
			d := hostDomain(origin)
			f.Domain = &d
		}
	}
	// The identity is the signer's (#18): derived from the master secret, key ID = the handle.
	if f.Identity == nil && (flags["derive"] || existing.Identity == nil || *existing.Identity == "") {
		s, err := keys.FromVars(e.vars, home, nil)
		if err != nil {
			e.err("skein-host add: " + err.Error())
			return 1
		}
		id := s.Identity(handle)
		f.Identity = &id
	}
	image, hasImage := v["image"]
	if hasImage && reOutpoint.MatchString(image) {
		e.err("skein-host add --image " + image + ": an image by outpoint is read through the ORDFS app, which is not built yet; give a directory or a tree CID")
		return 2
	}
	if !had && !hasImage {
		e.err("skein-host add " + handle + ": a new instance starts from a tree: give --image, --boot or --packet")
		return 2
	}
	r, err := db.Add(handle, f)
	if err != nil {
		e.err("skein-host add: " + err.Error())
		return 1
	}
	if clearLibp2p {
		if _, err := db.ClearLibp2p(handle); err != nil {
			e.err("skein-host add: " + err.Error())
			return 1
		}
	}
	line := fmt.Sprintf("%s@%s %s · store %s", r.Handle, r.Domain, r.Status, r.Store)
	if r.Identity != nil && *r.Identity != "" {
		line += " · " + short(*r.Identity)
	}
	e.out(line)
	if !hasImage {
		return 0
	}
	if err := boot(handle, image, e); err != nil {
		e.err("skein-host add " + handle + ": " + err.Error())
		return 1
	}
	return 0
}

// boot is `add --image`: the loader (images.Boot through the host) on the row's store. A one-shot: the host it
// boots through is closed before add returns.
func boot(handle, image string, e env) error {
	c, err := settings(e)
	if err != nil {
		return err
	}
	var img images.Image
	if image == "default" {
		img, err = images.Load(imagesdefault.Source())
	} else {
		st, serr := os.Stat(image)
		if serr != nil || !st.IsDir() {
			return fmt.Errorf("--image %s: not a directory (`default`, or an image's directory; an image by tree CID is not in the Go host)", image)
		}
		abs, aerr := filepath.Abs(image)
		if aerr != nil {
			return aerr
		}
		img, err = images.Named(imagesdefault.Source(), filepath.Dir(abs))(filepath.Base(abs))
	}
	if err != nil {
		return err
	}
	c.IdleMs = 0
	h, err := compose.Open(c)
	if err != nil {
		return err
	}
	defer h.Close()
	b, err := h.BootRow(handle, img, "", nil)
	if err != nil {
		return err
	}
	var apps []string
	for _, a := range b.Apps {
		apps = append(apps, a.Name+" "+a.Version)
	}
	appText := ""
	if len(apps) > 0 {
		appText = " · apps " + strings.Join(apps, ", ")
	}
	e.out(fmt.Sprintf("%s: booted from the image %s · %d objects pre-filled%s · genesis %s · no owner: claim it (skein claim --instance %s)",
		handle, cbor.CID(b.Tree), b.Objects, appText, cbor.CID(b.Entry), handle))
	return nil
}

// identity is cli.ts `identity <handle> [--peer]`: the signer's identity key for the instance, or its libp2p
// peer ID (the identity multihash of its peer key, key ID libp2p:<handle>).
func identity(rest []string, e env, home string) int {
	if len(rest) == 0 || rest[0] == "" || len(rest) > 2 || (len(rest) == 2 && rest[1] != "--peer") {
		e.err(usage)
		return 2
	}
	s, err := keys.FromVars(e.vars, home, nil)
	if err != nil {
		e.err("skein-host identity: " + err.Error())
		return 1
	}
	if len(rest) == 2 {
		e.out(keys.PeerID(s.PeerKey(rest[0]).PubKey()))
	} else {
		e.out(s.Identity(rest[0]))
	}
	return 0
}

// list is cli.ts `list`: each row — handle@domain, status, identity, the key its front door signs with, store,
// tree, libp2p peer ID ("-" for the last two keys when no key is set: the master secret is read here, never made).
func list(db *hostdb.DB, e env, home string) int {
	rows, err := db.List("")
	if err != nil {
		e.err("skein-host list: " + err.Error())
		return 1
	}
	file := e.vars["SKEIN_MASTER_KEY_FILE"]
	if file == "" {
		file = filepath.Join(home, "master.key")
	}
	var signer *keys.Signer
	_, statErr := os.Stat(file)
	if e.vars["SKEIN_KEY"] != "" || e.vars["SKEIN_KEY_FILE"] != "" || e.vars["SKEIN_MASTER_KEY"] != "" || statErr == nil {
		if signer, err = keys.FromVars(e.vars, home, nil); err != nil {
			e.err("skein-host list: " + err.Error())
			return 1
		}
	}
	for _, r := range rows {
		door, peer := "-", "-"
		if signer != nil {
			door, peer = signer.Identity(r.Handle), keys.PeerID(signer.PeerKey(r.Handle).PubKey())
		}
		e.out(strings.Join([]string{r.Handle + "@" + r.Domain, r.Status, orDash(r.Identity), door, r.Store, orDash(r.Tree), peer}, "\t"))
	}
	return 0
}

// chain is cli.ts `chain [handle]`: the host chain's tip from the store (its `host/chain` set's pointer
// `host/chain`, the record it names): height, hash, record CID — or "no host chain".
func chain(db *hostdb.DB, rest []string, e env, home string) int {
	var spec string
	if len(rest) > 0 && rest[0] != "" {
		r, ok, err := db.Get(rest[0])
		if err != nil {
			e.err("skein-host chain: " + err.Error())
			return 1
		}
		if !ok {
			e.err("skein-host chain: no instance " + rest[0])
			return 1
		}
		spec = r.Store
	} else {
		s, err := compose.StoreSpec(e.vars, home)
		if err != nil {
			e.err("skein-host chain: " + err.Error())
			return 2
		}
		spec = s
	}
	height, hash, root, ok, err := readHostChain(spec)
	if err != nil {
		e.err("skein-host chain: " + err.Error())
		return 1
	}
	if !ok {
		e.out("no host chain")
		return 0
	}
	e.out(fmt.Sprintf("%d\t%s\t%s", height, hash, root))
	return 0
}

// readHostChain is stores.ts readHostChain over the host's store (SQLite or Pebble): nothing there, no pointer,
// or a record with no tip → ok false. A Pebble store a running host holds is locked: the error says so.
func readHostChain(spec string) (height int64, hash, root string, ok bool, err error) {
	path := spec
	for _, p := range []string{"sqlite:", "pebble:"} {
		path = strings.TrimPrefix(path, p)
	}
	if _, serr := os.Stat(path); serr != nil {
		return 0, "", "", false, nil
	}
	eng, err := store.Open(spec)
	if err != nil {
		return 0, "", "", false, err
	}
	defer eng.Close()
	set, err := eng.Set(store.ChainSet, true)
	if err != nil {
		return 0, "", "", false, err
	}
	p, has, err := set.Pointer("host/chain")
	if err != nil || !has {
		return 0, "", "", false, err
	}
	b, has, err := set.Get(p)
	if err != nil || !has {
		return 0, "", "", false, err
	}
	v, err := cbor.Decode(b)
	if err != nil {
		return 0, "", "", false, nil
	}
	rec, _ := v.(map[string]any)
	tip, _ := rec["tip"].(map[string]any)
	if tip == nil {
		return 0, "", "", false, nil
	}
	hash, _ = tip["hash"].(string)
	switch n := tip["height"].(type) {
	case int64:
		height = n
	case uint64:
		height = int64(n)
	case float64:
		height = int64(n)
	}
	return height, hash, cbor.CID(p).String(), true, nil
}

// settings: the environment over host.env, as a Config; the notes printed (run, and add --image which boots
// through the host).
func settings(e env) (compose.Config, error) {
	c, notes, err := compose.FromVars(e.vars)
	if err != nil {
		return c, err
	}
	if err := os.MkdirAll(c.Home, 0o755); err != nil {
		return c, err
	}
	for _, n := range notes {
		e.out("skein-host: " + n)
	}
	c.Log = func(source, line string) { e.out("[" + source + "] " + line) }
	return c, nil
}

// run is cli.ts run/runHost: the host until SIGINT or SIGTERM, then every kernel stopped.
func run(args []string, e env) int {
	if len(args) != 0 {
		e.err(usage)
		return 2
	}
	c, err := settings(e)
	if err != nil {
		e.err("skein-host: " + err.Error())
		return 2
	}
	h, err := compose.Open(c)
	if err != nil {
		e.err("skein-host: " + err.Error())
		return 1
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	if err := h.Serve(context.Background()); err != nil {
		h.Close()
		e.err("skein-host: " + err.Error())
		return 1
	}
	e.out(fmt.Sprintf("skein-host: router at http://127.0.0.1:%d · an instance at %s (or /@<handle>)", h.Port(), h.OriginOf("<handle>")))
	e.out(fmt.Sprintf("skein-host: network %s (SKEIN_NETWORK): every new genesis's defaults.walletNetwork, the chain app's network", c.Network))
	e.out("skein-host: store " + c.Store)
	if c.Arc != nil {
		ev := c.Arc.Events
		if ev == "" {
			ev = c.Arc.URL + "/events"
		}
		hook := ""
		if c.Arc.CallbackURL != "" {
			hook = " and webhooks at /arc/callback (" + c.Arc.CallbackURL + ")"
		}
		e.out("skein-host: broadcaster: broadcast events → Arcade " + c.Arc.URL + "; proofs (events) and rejections (the status service's requests) from " + ev + hook)
	} else {
		why := "unset, and network " + c.Network + " has none"
		if strings.ToLower(e.vars["SKEIN_ARC_URL"]) == "off" {
			why = "off"
		}
		e.out("skein-host: no Arcade (SKEIN_ARC_URL " + why + "): a broadcast event is dropped")
	}
	if c.HeadersURL != "" {
		e.out("skein-host: headers: " + c.HeadersURL + " (SKEIN_HEADERS_URL) into the host's one header intake")
	}
	enabled := h.Rows("enabled")
	names := make([]string, 0, len(enabled))
	for _, r := range enabled {
		names = append(names, r.Handle)
	}
	all := strings.Join(names, ", ")
	if all == "" {
		all = "none"
	}
	e.out(fmt.Sprintf("skein-host: routing for %d enabled instances (%s)", len(enabled), all))
	sig := <-stop
	name := "SIGTERM"
	if sig == syscall.SIGINT {
		name = "SIGINT"
	}
	e.out(name + ": stopping")
	if err := h.Close(); err != nil {
		e.err("skein-host: " + err.Error())
		return 1
	}
	return 0
}

// hostDomain is router.ts hostDomain: an origin's host name as this host's BRC-169 domain ({port} read as 0;
// the loopback, or an origin that is no URL: localhost).
func hostDomain(origin string) string {
	u, err := url.Parse(strings.Replace(origin, "{port}", "0", 1))
	if err != nil || u.Host == "" {
		return "localhost"
	}
	name := strings.ToLower(u.Hostname())
	if strings.Contains(name, ":") {
		name = "[" + name + "]"
	}
	switch name {
	case "127.0.0.1", "[::1]", "":
		return "localhost"
	}
	return name
}

func orDash(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

// jsonText is JSON.stringify of a string.
func jsonText(s string) string { return string(door.Stringify(s)) }

// short is runtime/log.ts short: the last 8 characters.
func short(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[len(s)-8:]
}

func printVersion(e env) error {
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
	e.out(fmt.Sprintf("skein-host %s (%s/%s, %s)", version, runtime.GOOS, runtime.GOARCH, runtime.Version()))
	e.out(fmt.Sprintf("kernel sha256:%s %d bytes (%s; valid under wasmtime)", hex.EncodeToString(sum[:]), len(k), from))
	e.out(fmt.Sprintf("wasmtime %s (wasmtime-go)", wt))
	e.out(fmt.Sprintf("sqlite %s (%s)", lib, src))
	e.out(fmt.Sprintf("pebble %s (%s)", peb, "a pointer written and read back"))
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
