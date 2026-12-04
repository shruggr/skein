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
// host's src/host/signer.ts INSTANCE_PROTOCOL), or one key that every instance uses.
//
// A host service's own key ([2, "skein provider"], key ID the service's name, counterparty self — the
// released host's providers' and the onboard certifier's derivation) is ProviderKey.
//
// Not here: libp2p peer keys, BRC-103/104
// handshakes and sessions, reading settings, the dag-cbor wrap of the kernel's `wallet` request
// (the engine's import), and any gate on the call code (the kernel's `wallet_calls` is the gate).
package keys

import (
	"context"
	"errors"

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
	cache  *cache         // master mode: built wallets by handle
}

// entry is one instance's wallet and go-sdk's wire processor over it.
type entry struct {
	w *wallet.CompletedProtoWallet
	p *substrates.WalletWireProcessor
}

func build(k *ec.PrivateKey) (*entry, error) {
	w, err := wallet.NewCompletedProtoWallet(k)
	if err != nil {
		return nil, err
	}
	return &entry{w: w, p: substrates.NewWalletWireProcessor(w)}, nil
}

// Master is the keys of a host whose instances each have their own key, derived from master.
// cacheSize <= 0 means DefaultCacheSize.
func Master(master *ec.PrivateKey, cacheSize int) *Keys {
	if cacheSize <= 0 {
		cacheSize = DefaultCacheSize
	}
	return &Keys{master: master, cache: newCache(cacheSize)}
}

// OneKey is the keys of a host whose every instance's key is key.
func OneKey(key *ec.PrivateKey) *Keys {
	e, err := build(key)
	if err != nil {
		panic(err) // NewCompletedProtoWallet fails only for an invalid argument kind, never for a key
	}
	return &Keys{one: e}
}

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

// ErrPeerKeyOneKey: a one-key host's peer key (one node shared by every instance) is not built (Open
// Exchange's step).
var ErrPeerKeyOneKey = errors.New("keys: a one-key host's shared peer key is not built")

// PeerKey: the instance's libp2p peer key, derived the way the instance's other keys are (the released
// host's signer.ts peerKey; skein-amm's amm-p2p computes its own peer ID the same way): the instance
// key's BRC-42 child [2, "skein instance"], key ID `libp2p:<handle>`, counterparty self — the key whose
// public half the instance's own wallet answers for getPublicKey with those arguments. Master mode
// only.
func (k *Keys) PeerKey(handle string) (*ec.PrivateKey, error) {
	if k.one != nil {
		return nil, ErrPeerKeyOneKey
	}
	ik, err := wallet.NewKeyDeriver(k.master).DerivePrivateKey(instanceProtocol, handle, self)
	if err != nil {
		return nil, err
	}
	return wallet.NewKeyDeriver(ik).DerivePrivateKey(instanceProtocol, "libp2p:"+handle, self)
}

// Wallet is the instance's wallet: its identity key is the instance's key.
func (k *Keys) Wallet(handle string) (*wallet.CompletedProtoWallet, error) {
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
