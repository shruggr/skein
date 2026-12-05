// Package keys is the host's key work (step1-plan.md WP-H4, wp/H4-plan.md). The kernel holds no
// keys: when its check verifies a signed request, or an app's step needs something signed with the
// instance's key, it hands the host a request in the BRC-100 wallet wire format and gets the answer
// frame back. Here that wallet is go-sdk's, over the instance's key; go-sdk does all of the key
// work (frame parsing, argument rules, the operation, the answer frame). This package only picks
// the instance's key, keeps the built wallets in a bounded cache, and turns a go-sdk error into
// go-sdk's own error frame.
//
// Key modes: a master key from which each instance's key is derived (skein's own convention:
// BRC-42 child [2, "skein instance"], key ID = the instance's handle, counterparty self — the Node
// host's src/host/signer.ts INSTANCE_PROTOCOL), or ONE key that every instance uses (the shared-key
// host mode, the released host's one-key mode #160, signer.ts Signer.oneKey: every instance's
// identity is that key; its peer key is the key's child `libp2p`, the same for every handle, so the
// whole host is one libp2p node; providers derive from it as from a master).
//
// A host service's own key ([2, "skein provider"], key ID the service's name, counterparty self — the
// released host's providers' and the onboard certifier's derivation) is ProviderKey.
//
// Not here: BRC-103/104
// handshakes and sessions, reading settings, the dag-cbor wrap of the kernel's `wallet` request
// (the engine's import), and any gate on the call code (the kernel's `wallet_calls` is the gate).
package keys

import (
	"context"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/serializer"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
)

// DefaultCacheSize is how many per-instance wallets a master-mode Keys keeps built.
const DefaultCacheSize = 4096

var (
	// instanceProtocol and self: an instance's key is the master's child under these, key ID = its handle.
	instanceProtocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein instance"}
	self             = wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}
)

// providerProtocol: a host service's key is the master's child under it, key ID = the service's name.
var providerProtocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein provider"}

// ProviderKey: the key of the host service named id ("status": the one that attests a rejection at
// the node's /chain/rejected): the master's BRC-42 child [2, "skein provider"], key ID id,
// counterparty self. A host keeping its master key keeps every service key.
func ProviderKey(master *ec.PrivateKey, id string) (*ec.PrivateKey, error) {
	return wallet.NewKeyDeriver(master).DerivePrivateKey(providerProtocol, id, self)
}

// Keys is the host's keys in one of the two modes. Safe for concurrent use.
type Keys struct {
	master *ec.PrivateKey // master mode: each instance's key is derived from it
	one    *entry         // one-key mode: the one wallet
	peer   *ec.PrivateKey // one-key mode: the one peer key (the key's child `libp2p`)
	cache  *cache         // master mode: built wallets by handle
}

// entry is one instance's wallet and go-sdk's wire processor over it.
type entry struct {
	w wallet.Interface
	p *substrates.WalletWireProcessor
}

func build(k *ec.PrivateKey) (*entry, error) {
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		return nil, err
	}
	return &entry{w: w, p: substrates.NewWalletWireProcessor(w)}, nil
}

// oneKeyWallet: the one-key host's wallet (signer.ts OneKeyWallet): go-sdk's wallet over the key,
// whose getPublicKey for an instance's peer key by handle ([2, "skein instance"], `libp2p:<handle>`,
// self) answers the one peer key, whatever the handle, so an app computes its own peer ID as in
// master mode. Everything else is go-sdk's.
type oneKeyWallet struct {
	*wallet.CompletedProtoWallet
	peer *ec.PublicKey
}

func (w *oneKeyWallet) GetPublicKey(ctx context.Context, args wallet.GetPublicKeyArgs, originator string) (*wallet.GetPublicKeyResult, error) {
	if peerLookup(args) {
		return &wallet.GetPublicKeyResult{PublicKey: w.peer}, nil
	}
	return w.CompletedProtoWallet.GetPublicKey(ctx, args, originator)
}

// peerLookup: whether a getPublicKey asks for an instance's peer key by handle (signer.ts peerLookup):
// not the identity key, protocol [2, "skein instance"] (its name as go-sdk's deriver compares it,
// trimmed and lower case), key ID `libp2p:…`, counterparty self or none.
func peerLookup(a wallet.GetPublicKeyArgs) bool {
	if a.IdentityKey || !strings.HasPrefix(a.KeyID, "libp2p:") {
		return false
	}
	p := a.ProtocolID
	if p.SecurityLevel != instanceProtocol.SecurityLevel || strings.ToLower(strings.TrimSpace(p.Protocol)) != instanceProtocol.Protocol {
		return false
	}
	return a.Counterparty.Type == wallet.CounterpartyUninitialized || a.Counterparty.Type == wallet.CounterpartyTypeSelf
}

// Master is the keys of a host whose instances each have their own key, derived from master.
// cacheSize <= 0 means DefaultCacheSize.
func Master(master *ec.PrivateKey, cacheSize int) *Keys {
	if cacheSize <= 0 {
		cacheSize = DefaultCacheSize
	}
	return &Keys{master: master, cache: newCache(cacheSize)}
}

// OneKey is the keys of a host whose every instance's key is key (the shared-key host mode).
func OneKey(key *ec.PrivateKey) *Keys {
	w, err := wallet.NewCompletedProtoWallet(key)
	if err != nil {
		panic(err) // NewCompletedProtoWallet fails only for an invalid argument kind, never for a key
	}
	peer, err := wallet.NewKeyDeriver(key).DerivePrivateKey(instanceProtocol, oneKeyPeerID, self)
	if err != nil {
		panic(err) // a fixed, valid protocol and key ID
	}
	ow := &oneKeyWallet{CompletedProtoWallet: w, peer: peer.PubKey()}
	return &Keys{one: &entry{w: ow, p: substrates.NewWalletWireProcessor(ow)}, peer: peer}
}

// oneKeyPeerID: the key ID of a one-key host's peer key (signer.ts peerKey: `libp2p`, the handle
// ignored).
const oneKeyPeerID = "libp2p"

// Shared: whether this is the shared-key host mode (one key for every instance).
func (k *Keys) Shared() bool { return k.one != nil }

func (k *Keys) entry(handle string) (*entry, error) {
	if k.one != nil {
		return k.one, nil
	}
	if e := k.cache.get(handle); e != nil {
		return e, nil
	}
	ik, err := wallet.NewKeyDeriver(k.master).DerivePrivateKey(instanceProtocol, handle, self)
	if err != nil {
		return nil, err
	}
	e, err := build(ik)
	if err != nil {
		return nil, err
	}
	return k.cache.put(handle, e), nil
}

// PeerKey: the instance's libp2p peer key, derived the way the instance's other keys are (the released
// host's signer.ts peerKey; skein-amm's amm-p2p computes its own peer ID the same way): the instance
// key's BRC-42 child [2, "skein instance"], key ID `libp2p:<handle>`, counterparty self — the key whose
// public half the instance's own wallet answers for getPublicKey with those arguments. One-key mode:
// the key's child [2, "skein instance"], key ID `libp2p`, self, for every handle (one node for the
// whole host), which the one wallet answers for that same getPublicKey.
func (k *Keys) PeerKey(handle string) (*ec.PrivateKey, error) {
	if k.one != nil {
		return k.peer, nil
	}
	ik, err := wallet.NewKeyDeriver(k.master).DerivePrivateKey(instanceProtocol, handle, self)
	if err != nil {
		return nil, err
	}
	return wallet.NewKeyDeriver(ik).DerivePrivateKey(instanceProtocol, "libp2p:"+handle, self)
}

// Wallet is the instance's wallet (go-sdk's): its identity key is the instance's key.
func (k *Keys) Wallet(handle string) (wallet.Interface, error) {
	e, err := k.entry(handle)
	if err != nil {
		return nil, err
	}
	return e.w, nil
}

// Answer answers one kernel `wallet` request for the instance: a BRC-100 request frame in, the
// BRC-100 result frame out. It never fails: an error (go-sdk's, or the instance's key) is answered
// with go-sdk's error frame, code 1 — the kernel reads only whether the first byte is zero.
func (k *Keys) Answer(ctx context.Context, handle string, frame []byte) []byte {
	e, err := k.entry(handle)
	if err == nil {
		var out []byte
		if out, err = e.p.TransmitToWallet(ctx, frame); err == nil {
			return out
		}
	}
	return serializer.WriteResultFrame(nil, &wallet.Error{Code: 1, Message: err.Error()})
}
