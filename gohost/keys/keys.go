// Package keys is the host's key work (step1-plan.md WP-H4, wp/H4-plan.md). The kernel holds no
// keys: when it needs key work it asks the host directly, mid-call (Call: the seven ProtoWallet
// calls) — its door's, for a BRC-104 sender's key as derived for the instance (it verifies the
// signature itself), the BRC-104 handshake's step (`kernel.session`: its signature), and a signing
// thread's one step (design 6, kernel-app stage 8: the wallet as host calls). A signed answer to a
// BRC-104 request is the host's signer (gohost/auth Signer → Answer), asked by the thread's ending
// step. The request is a BRC-100 wallet wire frame and the answer its result frame. That
// wallet is skein's signer (gohost/signer, plan-ka-signer): a wasm module handed the instance's key
// for one call, its encrypt taking its number from the asking kernel's draw. This package only picks
// the instance's key (go-sdk derives it), keeps the derived keys in a bounded cache, and hands the
// signer a shared name's node key for the peer-key lookup.
//
// One master key; every instance's key is derived from it by a NAME (design section 8, KEYS): the
// master's BRC-42 child [2, "skein instance"], key ID the name, counterparty self (the Node host's
// src/host/signer.ts INSTANCE_PROTOCOL). The name is the host's setting, never a request's: none
// (the default) is each instance's own handle; a shared host (Open Exchange: one identity) gives all
// its instances one name, so they all have the key that name derives. There is no other key mode.
//
// A host service's own key ([2, "skein provider"], key ID the service's name, counterparty self — the
// released host's providers' derivation) is ProviderKey. No host service issues an instance's
// certificates: those are the instance's own, signed with its identity key.
//
// The host's libp2p node key (gohost/p2p: one node per host) is NodeKey: a host service's key, the
// ProviderKey derivation ([2, "skein provider"], key ID `libp2p`, counterparty self) applied to the
// derivation key — the name's key when a name is set, else the master key (plan-host-cleanups.md stage
// 4 and follow-up A). Under another protocol than the instances' keys, it is no instance's identity key. A
// host service's secret (the broadcaster's callback token, follow-up D) is ServiceHMAC: go-sdk's wallet
// HMAC under the same derivation key and provider protocol.
//
// A host service that needs a go-sdk wallet object for go-sdk's own code takes the instance's from
// Wallet (a ProtoWallet over the instance's key); the kernel's calls never go there.
//
// Not here: BRC-104 sessions (the instance's facts), reading settings, the dag-cbor wrap of the kernel's `wallet` request
// (the engine's import), and the gate on a program's call codes (the kernel's `sign_calls`).
package keys

import (
	"context"
	"errors"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/signer"
)

// DefaultCacheSize is how many per-instance keys a master-mode Keys keeps derived.
const DefaultCacheSize = 4096

var (
	// instanceProtocol and self: an instance's key is the master's child under these, key ID = its handle.
	instanceProtocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein instance"}
	self             = wallet.Counterparty{Type: wallet.CounterpartyTypeSelf}
)

// providerProtocol: a host service's key is the master's child under it, key ID = the service's name.
var providerProtocol = wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "skein provider"}

// ProviderKey: the key of the host service named id: the master's BRC-42 child [2, "skein provider"],
// key ID id, counterparty self. A host keeping its master key keeps every service key.
func ProviderKey(master *ec.PrivateKey, id string) (*ec.PrivateKey, error) {
	return wallet.NewKeyDeriver(master).DerivePrivateKey(providerProtocol, id, self)
}

// Keys is the host's keys: the master key and the derivation name, and the signer that answers
// the instances' frames. Safe for concurrent use.
type Keys struct {
	master *ec.PrivateKey
	name   string         // the shared name; "": each instance's own handle
	shared *ec.PrivateKey // a shared name's one key (nil: a key per handle, in the cache)
	peer   []byte         // a shared name: the node key's public half, compressed (the peer-key lookup)
	host   *ec.PrivateKey // the derivation key: the name's key when a name is set, else the master key
	node   *ec.PrivateKey
	cache  *cache         // derived keys by handle (no shared name)
	sg     *signer.Signer // nil: this Keys answers no frame
}

// errNoWallet: a Keys with no signer asked for a frame (the kernel's text for a host with no wallet).
var errNoWallet = errors.New("this host answers no wallet")

// Master is the keys derived from master by name: "" derives each instance's key by its own handle;
// any other name derives every instance's key by that name (a shared host: one identity), and its
// instances' peer-key lookup by handle answers the host's node key (signer.ts OneKeyWallet: an app
// computes its own peer ID, skein-amm's amm-p2p selfPeerId, as the host's node runs it). sg answers
// the instances' frames (nil: a Keys that answers none — every frame is the host's fault). An error
// only for a name go-sdk refuses as a key ID (over 800 bytes). cacheSize <= 0 means DefaultCacheSize
// (a shared name keeps one key and no cache).
func Master(master *ec.PrivateKey, name string, cacheSize int, sg *signer.Signer) (*Keys, error) {
	if name != "" {
		k, err := wallet.NewKeyDeriver(master).DerivePrivateKey(instanceProtocol, name, self)
		if err != nil {
			return nil, err
		}
		node, err := nodeKey(k)
		if err != nil {
			return nil, err
		}
		return &Keys{master: master, name: name, shared: k, peer: node.PubKey().Compressed(), host: k, node: node, sg: sg}, nil
	}
	if cacheSize <= 0 {
		cacheSize = DefaultCacheSize
	}
	node, err := nodeKey(master)
	if err != nil {
		return nil, err
	}
	return &Keys{master: master, cache: newCache(cacheSize), host: master, node: node, sg: sg}, nil
}

// nodeKey: the node key under the derivation key hk: the host service `libp2p`'s key (ProviderKey).
func nodeKey(hk *ec.PrivateKey) (*ec.PrivateKey, error) { return ProviderKey(hk, "libp2p") }

// Name: the derivation name every instance's key uses; "": each instance's own handle.
func (k *Keys) Name() string { return k.name }

// key: the instance's key: a shared name's, or the master's child by handle (derived once, cached).
func (k *Keys) key(handle string) (*ec.PrivateKey, error) {
	if k.shared != nil {
		return k.shared, nil
	}
	if ik := k.cache.get(handle); ik != nil {
		return ik, nil
	}
	ik, err := wallet.NewKeyDeriver(k.master).DerivePrivateKey(instanceProtocol, handle, self)
	if err != nil {
		return nil, err
	}
	return k.cache.put(handle, ik), nil
}

// NodeKey: the key of the host's one libp2p node (its peer ID): ProviderKey(the derivation key,
// "libp2p") — the derivation key being the name's key when a name is set, else the master key.
func (k *Keys) NodeKey() *ec.PrivateKey { return k.node }

// ServiceHMAC: the host service id's secret over data: go-sdk's wallet HMAC under the derivation key
// (the name's key when a name is set, else the master key), protocol [2, "skein provider"], key ID id,
// counterparty self.
func (k *Keys) ServiceHMAC(ctx context.Context, id string, data []byte) ([32]byte, error) {
	w, err := wallet.NewCompletedProtoWallet(k.host)
	if err != nil {
		return [32]byte{}, err
	}
	r, err := w.CreateHMAC(ctx, wallet.CreateHMACArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: providerProtocol, KeyID: id, Counterparty: self}, Data: data}, "")
	if err != nil {
		return [32]byte{}, err
	}
	return r.HMAC, nil
}

// ServiceWallet: the wallet (go-sdk's) of the host service named id: its identity key is
// ProviderKey(the derivation key, id) — the derivation key being the name's key when a name is set,
// else the master key, as NodeKey's. The broadcaster signs its rejections with ServiceWallet("broadcast").
func (k *Keys) ServiceWallet(id string) (wallet.Interface, error) {
	sk, err := ProviderKey(k.host, id)
	if err != nil {
		return nil, err
	}
	return wallet.NewCompletedProtoWallet(sk)
}

// Identity: the instance's identity key, 33 bytes compressed (the public half of its key).
func (k *Keys) Identity(handle string) ([]byte, error) {
	ik, err := k.key(handle)
	if err != nil {
		return nil, err
	}
	return ik.PubKey().Compressed(), nil
}

// Wallet: a go-sdk ProtoWallet over the instance's key, for a HOST SERVICE that needs a go-sdk wallet
// object for go-sdk's own code (BRC-103: skein-messagebox's live socket, skein-overlay's signed beats),
// as gohost/auth keeps go-sdk. The kernel's wallet calls never come here: they are answered only by
// skein's signer (Call).
func (k *Keys) Wallet(handle string) (wallet.Interface, error) {
	ik, err := k.key(handle)
	if err != nil {
		return nil, err
	}
	return wallet.NewCompletedProtoWallet(ik)
}

// Call answers the kernel's key work (its `wallet` request; pool.Config.Wallet): one BRC-100 request
// frame for the instance answered by skein's signer over the instance's key — its result frame, or
// the signer's error frame (the seven ProtoWallet calls: getPublicKey 8, encrypt 11, decrypt 12,
// createHMAC 13, verifyHMAC 14, createSignature 15, verifySignature 16; any other call the signer
// answers with an error frame). draw: the asking kernel's (encrypt's number). An error is the host's
// fault (no signer, the instance's key, the signer's module, the draw): no answer.
func (k *Keys) Call(_ context.Context, handle string, frame []byte, draw func(n int) ([]byte, error)) ([]byte, error) {
	if k.sg == nil {
		return nil, errNoWallet
	}
	ik, err := k.key(handle)
	if err != nil {
		return nil, err
	}
	key := ik.Serialize()
	defer clear(key)
	return k.sg.Answer(key, frame, draw, k.peer)
}

// Answer: the BRC-104 module's frames for the instance (auth.Wallet; its `reply`, asked by the
// kernel's `brc104.sign` in a thread's ending step): Call with no kernel to draw from (the module asks
// getPublicKey and createSignature only; an encrypt would answer the signer's error frame).
func (k *Keys) Answer(ctx context.Context, handle string, frame []byte) ([]byte, error) {
	return k.Call(ctx, handle, frame, nil)
}
