// Package keys is the Go host's signer: the Node host's src/host/signer.ts. A host holds either a
// master key, from which every instance's key is derived (BRC-42 child, [2, "skein instance"],
// key ID = the instance's handle, self), or ONE key that every instance signs with (one-key mode,
// #160: Open Exchange's — the identity users authenticate against). Each service wired into the
// host (today the broadcaster's `status`) has its own key, [2, "skein provider"], key ID = its
// name. A libp2p peer key is a child of the instance key (`libp2p:<handle>`), or in one-key mode
// the key's child `libp2p`, the same for every handle. No other key kind (David, Q5).
//
// It also holds the server nonce of a BRC-103 handshake (nonce.go, @bsv/sdk createNonce exactly)
// and a key's libp2p peer ID (peerid.go).
package keys

import (
	"encoding/hex"
	"io"
	"sync"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/wallet"
)

var (
	// instanceProtocol is [2, "skein instance"] (signer.ts:45).
	instanceProtocol = wallet.Protocol{Level: 2, Name: "skein instance"}
	// providerProtocol is [2, "skein provider"] (signer.ts:46).
	providerProtocol = wallet.Protocol{Level: 2, Name: "skein provider"}
)

// Signer is the host's keys: a master key, or (one-key mode) the one shared key.
type Signer struct {
	master *ec.PrivateKey
	shared bool

	mu      sync.Mutex
	wallets map[string]*wallet.Wallet
}

// Master is the signer over a master key: a key derived per instance.
func Master(k *ec.PrivateKey) *Signer {
	return &Signer{master: k, wallets: map[string]*wallet.Wallet{}}
}

// OneKey is the signer of a one-key host: every instance's key is k.
func OneKey(k *ec.PrivateKey) *Signer {
	return &Signer{master: k, shared: true, wallets: map[string]*wallet.Wallet{}}
}

// Shared reports one-key mode.
func (s *Signer) Shared() bool { return s.shared }

// derive is KeyDeriver(root).derivePrivateKey(protocol, keyID, "self"). signer.ts lets the
// deriver's refusal (an empty or over-long key ID, an invalid root) throw out of the call; here it
// panics with the same text.
func derive(root *ec.PrivateKey, p wallet.Protocol, keyID string) *ec.PrivateKey {
	k, err := wallet.DerivePrivateKey(root, p, keyID, "self")
	if err != nil {
		panic(err)
	}
	return k
}

// InstanceKey is an instance's root key: the master's child for key ID id; one-key mode: the key.
func (s *Signer) InstanceKey(id string) *ec.PrivateKey {
	if s.shared {
		return s.master
	}
	return derive(s.master, instanceProtocol, id)
}

// PeerKey is an instance's libp2p peer key: the instance key's child `libp2p:<id>`; one-key mode:
// the key's child `libp2p`, whatever the id.
func (s *Signer) PeerKey(id string) *ec.PrivateKey {
	if s.shared {
		return derive(s.master, instanceProtocol, "libp2p")
	}
	return derive(s.InstanceKey(id), instanceProtocol, "libp2p:"+id)
}

// HostPeerKey is the host node's peer key: the master's (or the one key's) child `libp2p`.
func (s *Signer) HostPeerKey() *ec.PrivateKey { return derive(s.master, instanceProtocol, "libp2p") }

// Identity is an instance's identity key, compressed, hex (what `skein-host add` records).
func (s *Signer) Identity(id string) string { return publicHex(s.InstanceKey(id).PubKey()) }

// publicHex is PublicKey.toString(): the compressed point in hex; "00" for the point at infinity
// (a zero key's public key).
func publicHex(p *ec.PublicKey) string {
	if p.X == nil || p.X.Sign() == 0 && p.Y.Sign() == 0 {
		return "00"
	}
	return hex.EncodeToString(p.Compressed())
}

// ProviderKey is a service's key: the master's child [2, "skein provider"], key ID = name (used
// today: "status").
func (s *Signer) ProviderKey(name string) *ec.PrivateKey {
	return derive(s.master, providerProtocol, name)
}

// Wallet is the instance's wallet, one per id (made once, with rand as its randomness); one-key
// mode: one wallet for every id, answering a program's peer-key lookup by handle with PeerKey.
func (s *Signer) Wallet(id string, rand io.Reader) *wallet.Wallet {
	k := id
	if s.shared {
		k = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.wallets[k]; w != nil {
		return w
	}
	var w *wallet.Wallet
	if s.shared {
		w = wallet.New(s.master, wallet.Options{PeerLookup: s.PeerKey(id).PubKey(), Rand: rand})
	} else {
		w = wallet.New(s.InstanceKey(id), wallet.Options{Rand: rand})
	}
	s.wallets[k] = w
	return w
}
