package p2p

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// DefaultPort is p2p.ts DEFAULT_PORT: the one fixed TCP port on every install ("SKEI" on a phone keypad).
const DefaultPort = 7534

// DefaultListen is p2p.ts DEFAULT_LISTEN: TCP on every interface, IPv4 and IPv6, on DefaultPort; WebSocket on
// loopback, its port the OS's.
var DefaultListen = []string{fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", DefaultPort), fmt.Sprintf("/ip6/::/tcp/%d", DefaultPort), "/ip4/127.0.0.1/tcp/0/ws"}

// LoopbackListen is p2p.ts LOOPBACK_LISTEN: loopback only, ports the OS's (a router given no host settings).
var LoopbackListen = []string{"/ip4/127.0.0.1/tcp/0", "/ip4/127.0.0.1/tcp/0/ws"}

// OverlayBootstrap is p2p.ts OVERLAY_BOOTSTRAP: each network's overlay bootstrap peers (SKEIN_NETWORK's names).
var OverlayBootstrap = map[string][]string{
	"test": {"/dns4/p2p.testnet.openex.dev/tcp/7534/p2p/16Uiu2HAmVN7Cc7TrFGVrbdoV1mMGBF8LQBvPZ5trzgPArfagBRSB"},
}

// networkNames is p2p.ts NETWORK_NAMES.
var networkNames = map[string]string{"main": "mainnet", "test": "testnet", "regtest": "regtest"}

// SkeinDHTProtocol is p2p.ts skeinDhtProtocol: the skein DHT's protocol for a network.
func SkeinDHTProtocol(network string) string {
	if network == "" {
		network = "main"
	}
	if n, ok := networkNames[network]; ok {
		network = n
	}
	return "/skein/kad/" + network + "/1.0.0"
}

// Config is the host-wide libp2p settings (p2p.ts P2PHostConfig, hostP2PConfig): every node gets these. TLSCert
// and TLSKey are the PEM texts (read from SKEIN_LIBP2P_TLS_CERT / _KEY's files). DiscoveryMs: how often topics are
// re-advertised and bootstrap peers redialled (0: 30 s).
type Config struct {
	Listen, Bootstrap, Relays []string
	DHT                       string
	MDNS, UPnP                bool
	TLSCert, TLSKey           string
	Network                   string
	DiscoveryMs               int64
}

var listSplit = regexp.MustCompile(`[,\s]+`)

// list is p2p.ts list: split on commas and whitespace, empties dropped.
func list(s string) []string {
	out := []string{}
	for _, x := range listSplit.Split(s, -1) {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// overlayBootstrap is p2p.ts overlayBootstrap: unset, the network's; a list, unioned with them; `off`, none.
func overlayBootstrap(network, named string) []string {
	if strings.ToLower(strings.TrimSpace(named)) == "off" {
		return []string{}
	}
	out := []string{}
	seen := map[string]bool{}
	for _, a := range append(append([]string{}, OverlayBootstrap[network]...), list(named)...) {
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

var (
	envLine = regexp.MustCompile(`^\s*(?:export\s+)?(SKEIN_LIBP2P_[A-Z_]+|SKEIN_NETWORK)=(.*)$`)
	quoted  = regexp.MustCompile(`^(["'])(.*)(["'])$`)
	upnpRe  = regexp.MustCompile(`^(on|off|1|0|true|false|yes|no)$`)
	onRe    = regexp.MustCompile(`^(on|1|true|yes)$`)
	onReI   = regexp.MustCompile(`(?i)^(on|1|true|yes)$`)
)

// FromVars is p2p.ts hostP2PConfig: the environment's SKEIN_LIBP2P_* (and SKEIN_NETWORK), else
// $SKEIN_HOME/host.env's; Node's refusal texts. Network: SKEIN_NETWORK's name (default main).
func FromVars(vars map[string]string, home string) (Config, error) {
	file := map[string]string{}
	if home != "" {
		if f, err := os.Open(filepath.Join(home, "host.env")); err == nil {
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 1<<20), 1<<30)
			for sc.Scan() {
				if m := envLine.FindStringSubmatch(sc.Text()); m != nil {
					v := strings.TrimSpace(m[2])
					if q := quoted.FindStringSubmatch(v); q != nil && q[1] == q[3] {
						v = q[2]
					}
					file[m[1]] = v
				}
			}
			f.Close()
		}
	}
	get := func(k string) (string, bool) {
		if v, ok := vars[k]; ok {
			return v, true
		}
		v, ok := file[k]
		return v, ok
	}
	or := func(k, d string) string {
		if v, _ := get(k); v != "" {
			return v
		}
		return d
	}
	var c Config
	c.DHT = strings.ToLower(or("SKEIN_LIBP2P_DHT", "auto"))
	if c.DHT != "off" && c.DHT != "auto" && c.DHT != "client" && c.DHT != "server" {
		return Config{}, fmt.Errorf("SKEIN_LIBP2P_DHT: off | auto | client | server, not %s", c.DHT)
	}
	upnp := strings.ToLower(or("SKEIN_LIBP2P_UPNP", "on"))
	if !upnpRe.MatchString(upnp) {
		return Config{}, fmt.Errorf("SKEIN_LIBP2P_UPNP: on | off, not %s", upnp)
	}
	cert, _ := get("SKEIN_LIBP2P_TLS_CERT")
	key, _ := get("SKEIN_LIBP2P_TLS_KEY")
	listen, _ := get("SKEIN_LIBP2P_LISTEN")
	c.Listen = list(listen)
	if len(c.Listen) == 0 {
		c.Listen = append([]string{}, DefaultListen...)
	}
	boot, _ := get("SKEIN_LIBP2P_BOOTSTRAP")
	c.Network = or("SKEIN_NETWORK", "main")
	c.Bootstrap = overlayBootstrap(c.Network, boot)
	relays, _ := get("SKEIN_LIBP2P_RELAYS")
	c.Relays = list(relays)
	mdns, _ := get("SKEIN_LIBP2P_MDNS")
	c.MDNS = onReI.MatchString(mdns)
	c.UPnP = onRe.MatchString(upnp)
	if cert != "" && key != "" {
		cb, err := os.ReadFile(cert)
		if err != nil {
			return Config{}, fmt.Errorf("ENOENT: no such file or directory, open '%s'", cert)
		}
		kb, err := os.ReadFile(key)
		if err != nil {
			return Config{}, fmt.Errorf("ENOENT: no such file or directory, open '%s'", key)
		}
		c.TLSCert, c.TLSKey = string(cb), string(kb)
	}
	return c, nil
}

// Loopback is the router's settings when it is given none (router.ts:366): LoopbackListen, no bootstrap, DHT
// off, no mDNS, no UPnP, no relays.
func Loopback(network string) Config {
	if network == "" {
		network = "main"
	}
	return Config{Listen: append([]string{}, LoopbackListen...), Bootstrap: []string{}, Relays: []string{}, DHT: "off", Network: network}
}

// anyPort is p2p.ts anyPort: DefaultPort made an OS-chosen port.
func anyPort(listen []string) []string {
	re := regexp.MustCompile(fmt.Sprintf(`/tcp/%d(/|$)`, DefaultPort))
	out := make([]string, len(listen))
	for i, a := range listen {
		out[i] = re.ReplaceAllString(a, "/tcp/0$1")
	}
	return out
}

// InstanceConfig is one instance's libp2p config (p2p.ts P2PInstanceConfig): the topics its node subscribes for
// it, and its own listen addresses (honoured when its node carries it alone). nil: no node.
type InstanceConfig struct{ Topics, Listen []string }
