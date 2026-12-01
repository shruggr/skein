package p2p

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// repoRoot is the skein repository (this file is host-go/p2p/jspeer_test.go).
func repoRoot() string {
	_, f, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(f), "../.."))
}

// jsPeer is one running host-go/fixtures/p2p-peer.ts: the Node host's P2PHost on loopback.
type jsPeer struct {
	Hello struct {
		PeerID     string            `json:"peerId"`
		NodePeerID string            `json:"nodePeerId"`
		Addrs      []string          `json:"addrs"`
		PeerIDs    map[string]string `json:"peerIds"`
		HostPeerID string            `json:"hostPeerId"`
		PeerHost   string            `json:"peerHost"`
	}
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	mu        sync.Mutex
	next      int
	waiting   map[int]chan map[string]any
	unhandled []string
	done      chan struct{}
}

// startJS runs the fixture with `args` (--key, --mode, --handle, --topics, --handles); stopped when t ends.
func startJS(t testing.TB, args ...string) *jsPeer {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node")
	}
	cmd := exec.Command("node", append([]string{"--experimental-strip-types", "--no-warnings", "host-go/fixtures/p2p-peer.ts"}, args...)...)
	cmd.Dir = repoRoot()
	if os.Getenv("SKEIN_INTEROP_VERBOSE") != "" {
		cmd.Stderr = os.Stderr
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReaderSize(out, 1<<20)
	line, err := r.ReadBytes('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("p2p-peer.ts: %v", err)
	}
	p := &jsPeer{cmd: cmd, stdin: stdin, waiting: map[int]chan map[string]any{}, done: make(chan struct{})}
	if err := json.Unmarshal(line, &p.Hello); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("p2p-peer.ts said %q: %v", line, err)
	}
	go func() {
		defer close(p.done)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(line, &m) != nil {
				continue
			}
			p.mu.Lock()
			if u, ok := m["unhandled"]; ok {
				p.unhandled = append(p.unhandled, fmt.Sprint(u))
			} else if id, ok := m["id"].(float64); ok {
				if ch := p.waiting[int(id)]; ch != nil {
					ch <- m
					delete(p.waiting, int(id))
				}
			}
			p.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-p.done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		if u := p.Unhandled(); len(u) > 0 {
			t.Errorf("the Node fixture had something unhandled: %v", u)
		}
	})
	return p
}

// Do runs one op (bounded by 60 s); the answer, or the test fails.
func (p *jsPeer) Do(t testing.TB, op string, args map[string]any) map[string]any {
	t.Helper()
	m, err := p.Try(op, args)
	if err != nil {
		t.Fatalf("%s: %v", op, err)
	}
	return m
}

// Try runs one op; an op's own refusal is an error.
func (p *jsPeer) Try(op string, args map[string]any) (map[string]any, error) {
	p.mu.Lock()
	p.next++
	id := p.next
	ch := make(chan map[string]any, 1)
	p.waiting[id] = ch
	p.mu.Unlock()
	m := map[string]any{"id": id, "op": op}
	for k, v := range args {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	if _, err := p.stdin.Write(append(b, '\n')); err != nil {
		return nil, err
	}
	select {
	case a := <-ch:
		if a["ok"] != true {
			return a, fmt.Errorf("%v", a["error"])
		}
		return a, nil
	case <-p.done:
		return nil, fmt.Errorf("the fixture exited")
	case <-time.After(60 * time.Second):
		return nil, fmt.Errorf("no answer in 60 s")
	}
}

func (p *jsPeer) Unhandled() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.unhandled...)
}

// Addr is the fixture's TCP address (ends /p2p/<id>).
func (p *jsPeer) Addr() string {
	for _, a := range p.Hello.Addrs {
		if !strings.Contains(a, "/ws") {
			return a
		}
	}
	return p.Hello.Addrs[0]
}

// goNode is a bare go-libp2p node as the Go host makes one (plan LP "transports"): TCP on loopback, noise, yamux,
// identify, ping; no relay, no NAT, no QUIC/WebTransport/WebRTC.
func goNode(t testing.TB, k *ec.PrivateKey) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.Identity(libp2pKey(k)),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Security(noise.ID, noise.New),
		libp2p.Muxer(yamux.ID, yamux.DefaultTransport),
		libp2p.DisableRelay(),
		libp2p.Ping(true),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func keyOf(t testing.TB, hexKey string) *ec.PrivateKey {
	k, err := ec.PrivateKeyFromHex(hexKey)
	if err != nil {
		t.Fatal(err)
	}
	return k
}
