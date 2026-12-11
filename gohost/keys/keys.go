// Package keys is the host's key work (step1-plan.md WP-H4, wp/H4-plan.md). The kernel holds no
// keys: when it needs key work it asks the host directly, mid-call (Call: the seven ProtoWallet
// calls) — its door's, for a BRC-104 sender's key as derived for the instance (it verifies the
// signature itself), and a signing thread's one step (design 6, kernel-app stage 8: the wallet as
// host calls). The request is a BRC-100 wallet wire frame and the answer its result frame. Here that
// wallet is go-sdk's, over the instance's key; go-sdk does all of the key work (frame parsing,
// argument rules, the operation, the answer frame). This package only picks the instance's key,
// keeps the built wallets in a bounded cache, and turns a go-sdk error into go-sdk's own error frame.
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
// host's key — the name's key when a name is set, else the master key (plan-host-cleanups.md stage 4 and
// follow-up A). Under another protocol than the instances' keys, it is no instance's identity key. A
// host service's secret (the broadcaster's callback token, follow-up D) is ServiceHMAC: go-sdk's wallet
// HMAC under the same host's key and provider protocol.
//
// Not here: BRC-103/104
// handshakes and sessions, reading settings, the dag-cbor wrap of the kernel's `wallet` request
// (the engine's import), and the gate on a program's call codes (the kernel's `sign_calls`).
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

// ProviderKey: the key of the host service named id: the master's BRC-42 child [2, "skein provider"],
// key ID id, counterparty self. A host keeping its master key keeps every service key.
func ProviderKey(master *ec.PrivateKey, id string) (*ec.PrivateKey, error) {
	return wallet.NewKeyDeriver(master).DerivePrivateKey(providerProtocol, id, self)
}

// Keys is the host's keys: the master key and the derivation name. Safe for concurrent use.
type Keys struct {
	master *ec.PrivateKey
	name   string         // the shared name; "": each instance's own handle
	shared *entry         // a shared name's one wallet (nil: a wallet per handle, in the cache)
	host   *ec.PrivateKey // the host's key: the name's key when a name is set, else the master key
	node   *ec.PrivateKey
	cache  *cache // built wallets by handle (no shared name)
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

// sharedWallet: a shared name's wallet (signer.ts OneKeyWallet, the released one-key mode's): go-sdk's
// wallet over the name's key, whose getPublicKey for an instance's peer key by handle ([2, "skein
// instance"], `libp2p:<handle>`, self) answers the host's node key (NodeKey), whatever the handle, so an
// app computes its own peer ID (skein-amm's amm-p2p selfPeerId) as the host's node runs it. Everything
// else is go-sdk's. With no name an instance's wallet is go-sdk's alone: its answer for that lookup is
// not the node's key.
type sharedWallet struct {
	*wallet.CompletedProtoWallet
	peer *ec.PublicKey
}

func (w *sharedWallet) GetPublicKey(ctx context.Context, args wallet.GetPublicKeyArgs, originator string) (*wallet.GetPublicKeyResult, error) {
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

// Master is the keys derived from master by name: "" derives each instance's key by its own handle;
// any other name derives every instance's key by that name (a shared host: one identity). An error
// only for a name go-sdk refuses as a key ID (over 800 bytes). cacheSize <= 0 means DefaultCacheSize
// (a shared name keeps one wallet and no cache).
func Master(master *ec.PrivateKey, name string, cacheSize int) (*Keys, error) {
	if name != "" {
		k, err := wallet.NewKeyDeriver(master).DerivePrivateKey(instanceProtocol, name, self)
		if err != nil {
			return nil, err
		}
		w, err := wallet.NewCompletedProtoWallet(k)
		if err != nil {
			return nil, err
		}
		node, err := nodeKey(k)
		if err != nil {
			return nil, err
		}
		sw := &sharedWallet{CompletedProtoWallet: w, peer: node.PubKey()}
		return &Keys{master: master, name: name, shared: &entry{w: sw, p: substrates.NewWalletWireProcessor(sw)}, host: k, node: node}, nil
	}
	if cacheSize <= 0 {
		cacheSize = DefaultCacheSize
	}
	node, err := nodeKey(master)
	if err != nil {
		return nil, err
	}
	return &Keys{master: master, cache: newCache(cacheSize), host: master, node: node}, nil
}

// nodeKey: the node key under the host's key hk: the host service `libp2p`'s key (ProviderKey).
func nodeKey(hk *ec.PrivateKey) (*ec.PrivateKey, error) { return ProviderKey(hk, "libp2p") }

// Name: the derivation name every instance's key uses; "": each instance's own handle.
func (k *Keys) Name() string { return k.name }

func (k *Keys) entry(handle string) (*entry, error) {
	if k.shared != nil {
		return k.shared, nil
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

// NodeKey: the key of the host's one libp2p node (its peer ID): ProviderKey(the host's key, "libp2p") —
// the host's key being the name's key when a name is set, else the master key.
func (k *Keys) NodeKey() *ec.PrivateKey { return k.node }

// ServiceHMAC: the host service id's secret over data: go-sdk's wallet HMAC under the host's key (the
// name's key when a name is set, else the master key), protocol [2, "skein provider"], key ID id,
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
// ProviderKey(the host's key, id) — the host's key being the name's key when a name is set, else the
// master key, as NodeKey's. The broadcaster signs its rejections with ServiceWallet("broadcast").
func (k *Keys) ServiceWallet(id string) (wallet.Interface, error) {
	sk, err := ProviderKey(k.host, id)
	if err != nil {
		return nil, err
	}
	return wallet.NewCompletedProtoWallet(sk)
}

// Wallet is the instance's wallet (go-sdk's): its identity key is the instance's key.
func (k *Keys) Wallet(handle string) (wallet.Interface, error) {
	e, err := k.entry(handle)
	if err != nil {
		return nil, err
	}
	return e.w, nil
}

// Answer answers one BRC-100 request frame for the instance with its result frame: the kernel's
// key work (Call) and the BRC-103/104 module's own. It never fails: an error (go-sdk's, or the
// instance's key) is answered with go-sdk's error frame, code 1.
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

// Call answers the kernel's key work (its `wallet` request): the seven ProtoWallet calls —
// getPublicKey (8), encrypt (11), decrypt (12), createHMAC (13), verifyHMAC (14), createSignature
// (15), verifySignature (16) — through Answer. Any other call is answered with an error frame. What
// a program may ask is the kernel's to decide (its `sign_calls`); this is only the host's fence.
func (k *Keys) Call(ctx context.Context, handle string, frame []byte) []byte {
	if len(frame) == 0 || !kernelCall(frame[0]) {
		return serializer.WriteResultFrame(nil, &wallet.Error{Code: 1, Message: "keys: the kernel's key work is getPublicKey, encrypt, decrypt, createHMAC, verifyHMAC, createSignature or verifySignature"})
	}
	return k.Answer(ctx, handle, frame)
}

// kernelCall: whether a BRC-100 call code is one of the seven ProtoWallet calls Call answers.
func kernelCall(code byte) bool {
	return code == 8 || (code >= 11 && code <= 16)
}
