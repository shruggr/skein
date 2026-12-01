package p2p

// The vectors of host-go/fixtures/p2p-vectors.ts: Node's hostP2PConfig, bootstrapDials, anyPort, isPrivateAddr,
// skeinDhtProtocol and peerHost over a fixed corpus — every answer equal.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	ma "github.com/multiformats/go-multiaddr"
)

type p2pVectors struct {
	Config []struct {
		Vars   map[string]string `json:"vars"`
		File   *string           `json:"file"`
		Error  string            `json:"error"`
		Config *struct {
			Listen, Bootstrap, Relays []string
			DHT                       string `json:"dht"`
			MDNS                      bool   `json:"mdns"`
			UPnP                      bool   `json:"upnp"`
			TLSCert                   string `json:"tlsCert"`
			TLSKey                    string `json:"tlsKey"`
		} `json:"config"`
	} `json:"config"`
	Dials []struct {
		Connected, Dials, Bad []string
	} `json:"dials"`
	Private []struct {
		Addr    string `json:"addr"`
		Private bool   `json:"private"`
	} `json:"private"`
	Ports []struct {
		Listen []string `json:"listen"`
		Any    []string `json:"any"`
	} `json:"ports"`
	Networks []struct{ Network, Protocol string } `json:"networks"`
	Hosts    []struct{ Peer, Host string }        `json:"hosts"`
}

func loadP2PVectors(t *testing.T) p2pVectors {
	b, err := os.ReadFile(filepath.Join(repoRoot(), "host-go/testdata/p2p/vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var v p2pVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestFromVarsAgainstNode(t *testing.T) {
	v := loadP2PVectors(t)
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "cert.pem"), []byte("CERT PEM\n"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "key.pem"), []byte("KEY PEM\n"), 0o600)
	for i, c := range v.Config {
		vars := map[string]string{}
		for k, x := range c.Vars {
			vars[k] = strings.ReplaceAll(x, "@DIR@", dir)
		}
		home := ""
		if c.File != nil {
			home = filepath.Join(dir, "home"+string(rune('a'+i)))
			_ = os.MkdirAll(home, 0o700)
			_ = os.WriteFile(filepath.Join(home, "host.env"), []byte(*c.File), 0o600)
		}
		got, err := FromVars(vars, home)
		if c.Error != "" {
			if err == nil || strings.ReplaceAll(err.Error(), dir, "@DIR@") != c.Error {
				t.Errorf("case %d %v: Go %v, Node %q", i, c.Vars, err, c.Error)
			}
			continue
		}
		if err != nil {
			t.Errorf("case %d %v: Go %v, Node %+v", i, c.Vars, err, c.Config)
			continue
		}
		w := c.Config
		if !reflect.DeepEqual(got.Listen, w.Listen) || !reflect.DeepEqual(got.Bootstrap, w.Bootstrap) || !reflect.DeepEqual(got.Relays, w.Relays) ||
			got.DHT != w.DHT || got.MDNS != w.MDNS || got.UPnP != w.UPnP || got.TLSCert != w.TLSCert || got.TLSKey != w.TLSKey {
			t.Errorf("case %d %v: Go %+v, Node %+v", i, c.Vars, got, *w)
		}
	}
	t.Logf("%d settings equal", len(v.Config))
}

func TestHelpersAgainstNode(t *testing.T) {
	v := loadP2PVectors(t)
	self := "16Uiu2HAmVN7Cc7TrFGVrbdoV1mMGBF8LQBvPZ5trzgPArfagBRSB"
	other := "" // the second dial set's connected peer
	if len(v.Dials) > 1 && len(v.Dials[1].Connected) > 0 {
		other = v.Dials[1].Connected[0]
	}
	boot := []string{"/ip4/1.2.3.4/tcp/1/p2p/" + self, "/ip4/1.2.3.4/tcp/2/p2p/" + other, "/ip4/9.9.9.9/tcp/3", "not an address", "/dns4/x.example/tcp/4/p2p/" + other, "/ip4/1.2.3.4/tcp/5"}
	for _, d := range v.Dials {
		connected := map[string]bool{}
		for _, c := range d.Connected {
			connected[c] = true
		}
		bad := []string{}
		got := bootstrapDials(boot, self, connected, func(a string) { bad = append(bad, a) })
		if !reflect.DeepEqual(got, d.Dials) || !reflect.DeepEqual(bad, d.Bad) {
			t.Errorf("bootstrapDials %v: Go %v %v, Node %v %v", d.Connected, got, bad, d.Dials, d.Bad)
		}
	}
	for _, p := range v.Private {
		m, err := ma.NewMultiaddr(p.Addr)
		if err != nil {
			t.Fatal(err)
		}
		if got := isPrivateAddr(m); got != p.Private {
			t.Errorf("isPrivateAddr %s: Go %v, Node %v", p.Addr, got, p.Private)
		}
	}
	for _, p := range v.Ports {
		if got := anyPort(p.Listen); !reflect.DeepEqual(got, p.Any) {
			t.Errorf("anyPort %v: Go %v, Node %v", p.Listen, got, p.Any)
		}
	}
	for _, n := range v.Networks {
		if got := SkeinDHTProtocol(n.Network); got != n.Protocol {
			t.Errorf("SkeinDHTProtocol %q: Go %s, Node %s", n.Network, got, n.Protocol)
		}
	}
	for _, h := range v.Hosts {
		if got := PeerHost(h.Peer); got != h.Host {
			t.Errorf("PeerHost %s: Go %s, Node %s", h.Peer, got, h.Host)
		}
	}
}
