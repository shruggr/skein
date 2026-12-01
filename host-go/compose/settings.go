package compose

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/broadcast"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/p2p"
)

// HostEnv is the settings file's name in $SKEIN_HOME (hostenv.ts HOST_ENV).
const HostEnv = "host.env"

var (
	reEnvLine = regexp.MustCompile(`^\s*(?:export\s+)?(SKEIN_[A-Z0-9_]+)=(.*)$`)
	reQuoted  = regexp.MustCompile(`^(["'])(.*)(["'])$`)
	reComment = regexp.MustCompile(`\s+#.*$`)
)

// ReadHostEnv is hostenv.ts readHostEnv: every `SKEIN_*` line of the file (`KEY=value`, `export KEY=value`,
// quotes stripped, a trailing ` # comment` dropped from an unquoted value); empty when there is no file.
func ReadHostEnv(file string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(file)
	if err != nil {
		return out
	}
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	sc.Buffer(make([]byte, 0, 64<<10), len(b)+1)
	for sc.Scan() {
		m := reEnvLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		v := strings.TrimSpace(m[2])
		if q := reQuoted.FindStringSubmatch(v); q != nil && q[1] == q[3] {
			v = q[2]
		} else {
			v = reComment.ReplaceAllString(v, "")
		}
		out[m[1]] = v
	}
	return out
}

// Home is hostenv.ts homeOf: SKEIN_HOME, default ~/.skein.
func Home(vars map[string]string) string {
	if h := vars["SKEIN_HOME"]; h != "" {
		return h
	}
	home := vars["HOME"]
	if home == "" {
		home = "."
	}
	return filepath.Join(home, ".skein")
}

// WithHostEnv is hostenv.ts withHostEnv: host.env's settings under the environment's (the environment wins;
// an empty variable counts as unset). SKEIN_HOME comes from the environment (it says where host.env is).
func WithHostEnv(env map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range env {
		out[k] = v
	}
	for k, v := range ReadHostEnv(filepath.Join(Home(env), HostEnv)) {
		if out[k] == "" {
			out[k] = v
		}
	}
	return out
}

// Environ is the process environment as a map.
func Environ() map[string]string {
	out := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

// Networks a host runs on (cli.ts NETWORKS).
var Networks = []string{"main", "test", "regtest"}

// Network is cli.ts hostNetwork: SKEIN_NETWORK, default main; Node's refusal text.
func Network(vars map[string]string) (string, error) {
	n := vars["SKEIN_NETWORK"]
	if n == "" {
		n = "main"
	}
	for _, x := range Networks {
		if x == n {
			return n, nil
		}
	}
	q, _ := json.Marshal(n)
	return "", fmt.Errorf("SKEIN_NETWORK is main, test or regtest (default main), not %s", q)
}

// StoreSpec is the host's one store (cli.ts sqliteStoreOf, plus the Go host's second engine):
// SKEIN_STORE_PEBBLE (a directory) → "pebble:<abs dir>"; else SKEIN_STORE_SQLITE (a file), default
// $SKEIN_HOME/store.sqlite → "sqlite:<abs file>". SKEIN_STORE is refused as Node refuses it; SKEIN_STORE_ROCKSDB
// (Node's RocksDB host process) is not in this host.
func StoreSpec(vars map[string]string, home string) (string, error) {
	if v := vars["SKEIN_STORE"]; v != "" {
		return "", fmt.Errorf("SKEIN_STORE=%s: LMDB is no longer supported", v)
	}
	if v := vars["SKEIN_STORE_ROCKSDB"]; v != "" {
		return "", fmt.Errorf("SKEIN_STORE_ROCKSDB=%s: the RocksDB store is not in the Go host (SKEIN_STORE_PEBBLE names its second engine)", v)
	}
	pb, sq := vars["SKEIN_STORE_PEBBLE"], vars["SKEIN_STORE_SQLITE"]
	if pb != "" && sq != "" {
		return "", fmt.Errorf("SKEIN_STORE_PEBBLE and SKEIN_STORE_SQLITE: the host has one store, set one")
	}
	if pb != "" {
		abs, err := filepath.Abs(pb)
		if err != nil {
			return "", err
		}
		return "pebble:" + abs, nil
	}
	if sq == "" {
		sq = filepath.Join(home, "store.sqlite")
	}
	abs, err := filepath.Abs(sq)
	if err != nil {
		return "", err
	}
	return "sqlite:" + abs, nil
}

func intVar(vars map[string]string, name string, def int64) (int64, error) {
	v := strings.TrimSpace(vars[name])
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s: a whole number, not %q", name, vars[name])
	}
	return n, nil
}

// FromVars is the host's Config from its variables (cli.ts routerOptions, plan-go-host-g1-g2.md section S:
// the Node host's names where the meaning is the same). The keys are keys.FromVars' (a master key made at
// $SKEIN_HOME/master.key when none is given). notes: one line per setting this host does not act on yet.
// Now, Rand and Log are the caller's.
func FromVars(vars map[string]string) (c Config, notes []string, err error) {
	home := Home(vars)
	if home, err = filepath.Abs(home); err != nil {
		return c, nil, err
	}
	c.Home = home
	c.HostDB = filepath.Join(home, "host.db")
	if c.Network, err = Network(vars); err != nil {
		return c, nil, err
	}
	if c.Store, err = StoreSpec(vars, home); err != nil {
		return c, nil, err
	}
	port, err := intVar(vars, "SKEIN_ROUTER_PORT", 8100)
	if err != nil {
		return c, nil, err
	}
	if port > 65535 {
		return c, nil, fmt.Errorf("SKEIN_ROUTER_PORT: a port, not %s", vars["SKEIN_ROUTER_PORT"])
	}
	c.Port = int(port)
	if c.IdleMs, err = intVar(vars, "SKEIN_IDLE_MS", 0); err != nil {
		return c, nil, err
	}
	for _, b := range strings.Split(vars["SKEIN_ROUTER_BIND"], ",") {
		if b = strings.TrimSpace(b); b != "" {
			c.Bind = append(c.Bind, b)
		}
	}
	c.Origin = vars["SKEIN_ROUTER_ORIGIN"]
	c.InstanceOrigin = vars["SKEIN_INSTANCE_ORIGIN"]
	c.RootInstance = vars["SKEIN_ROOT_INSTANCE"]
	c.FuelPerStep = vars["SKEIN_FUEL_PER_STEP"]
	images := vars["SKEIN_IMAGES_DIR"]
	if images == "" {
		images = filepath.Join(home, "images")
	}
	if c.ImagesDir, err = filepath.Abs(images); err != nil {
		return c, nil, err
	}
	switch strings.ToLower(vars["SKEIN_STATUS_GRANT"]) {
	case "", "on":
		c.StatusGrant = true
	case "off":
		c.StatusGrant = false
	default:
		return c, nil, fmt.Errorf("SKEIN_STATUS_GRANT is on (default) or off, not %q", vars["SKEIN_STATUS_GRANT"])
	}
	if c.Keys, err = keys.FromVars(vars, home, nil); err != nil {
		return c, nil, err
	}
	// The chain services (cli.ts routerOptions): the broadcaster (hostArcConfig: SKEIN_ARC_URL, else the network's
	// Arcade; SKEIN_ARC_TOKEN made and kept in host.env when unset) and the REMOTE header source.
	if c.Arc, err = broadcast.FromVars(vars, home, nil, func(f string) {
		notes = append(notes, "the host's Arcade callback token made and kept in "+f+" (SKEIN_ARC_TOKEN)")
	}); err != nil {
		return c, nil, err
	}
	c.HeadersURL = vars["SKEIN_HEADERS_URL"]
	// The test-only control ops (I.19): on only when the setting is exactly `on`; anything else is off (a value
	// that is neither on nor off is said, and stays off).
	switch tc := vars["SKEIN_TEST_CONTROL"]; tc {
	case "on":
		c.TestControl = true
	case "", "off":
	default:
		notes = append(notes, "SKEIN_TEST_CONTROL="+strconv.Quote(tc)+" is not `on`: the test-only control ops are off")
	}
	// SKEIN_LIBP2P (Go host only; the Node host has no such setting — its `run` always makes a libp2p host):
	// `off` gives this host no libp2p at all (Config.P2P nil: no node, no sync); on (default) or unset: the
	// SKEIN_LIBP2P_* settings (p2p.FromVars, Node's names and refusal texts). Anything else is refused. Whether an
	// INSTANCE gets a node is host.db's `libp2p` (on / off / unset), as on Node.
	switch strings.ToLower(vars["SKEIN_LIBP2P"]) {
	case "", "on":
		pc, err := p2p.FromVars(vars, home)
		if err != nil {
			return c, nil, err
		}
		c.P2P = &pc
	case "off":
	default:
		return c, nil, fmt.Errorf("SKEIN_LIBP2P is on (default) or off, not %q", vars["SKEIN_LIBP2P"])
	}
	for _, v := range []string{"SKEIN_TERANODE", "SKEIN_TERANODE_BOOTSTRAP", "SKEIN_HEADERS_HUB", "SKEIN_HOST_PORT", "SKEIN_KERNEL_BIN", "SKEIN_WORKERS"} {
		if vars[v] != "" {
			notes = append(notes, v+" is set: not in this Go host yet (no embedded header source; no host page)")
		}
	}
	return c, notes, nil
}
