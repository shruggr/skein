package host

// The instance card (BUILD-host-3): `GET /.well-known/skein` at an instance's origin, answered by the
// front (front/card.go) from Host.Card — the released host's card (skein v0.9.1 src/host/router.ts:2033-2035,
// :2142-2151), put back. {handle, identity, origin, claimed}: identity the key the instance's wallet
// answers as; origin the released rule (OriginOf); claimed whether the instance's grants, read as its
// kernel holds them on a view (the kernel's head `grants`, kernel-zig/src/grants.zig:12-20), name a root
// holder. No request reaches the kernel and nothing is logged. The chain node has no card (the released
// host's chain was no instance): front.ErrNoCard, answered as no instance.

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
)

const (
	// DefaultOrigin: the host's own origin when Config.Origin is "" (the released SKEIN_ROUTER_ORIGIN's
	// default, router.ts:653).
	DefaultOrigin = "http://127.0.0.1:{port}"
	// DefaultInstanceOrigin: an instance's origin template when Config.InstanceOrigin is "" (the released
	// SKEIN_INSTANCE_ORIGIN's default, router.ts:688).
	DefaultInstanceOrigin = "http://{handle}.localhost:{port}"
	// grantsHead: the kernel's head of an instance's grants (grants.zig HEAD).
	grantsHead = "grants"
)

// Card: the instance card of handle (front.Options.Card). The caller has checked that handle is a
// running instance here. The chain node: front.ErrNoCard.
func (h *Host) Card(ctx context.Context, handle string) (front.Card, error) {
	if handle == h.c.Node {
		return front.Card{}, front.ErrNoCard
	}
	w, err := h.ks.Wallet(handle)
	if err != nil {
		return front.Card{}, fmt.Errorf("host: the wallet of %s: %w", handle, err)
	}
	pk, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return front.Card{}, fmt.Errorf("host: the identity key of %s: %w", handle, err)
	}
	claimed, err := h.claimed(ctx, handle)
	if err != nil {
		return front.Card{}, err
	}
	return front.Card{Handle: handle, Identity: hex.EncodeToString(pk.PublicKey.Compressed()), Origin: h.OriginOf(handle), Claimed: claimed}, nil
}

// claimed: whether handle's grants name at least one root holder — its kernel's head `grants`, the
// record {kind: "grants", roles: {<role>: [bytes(33) …]}} (grants.zig:53-59 load, :75-78 hasRoot), read
// on a view. No head (no grant ever made): false.
func (h *Host) claimed(ctx context.Context, handle string) (bool, error) {
	held := false
	err := h.p.View(ctx, handle, func(c *pool.Call) error {
		r, err := c.Op("head", grantsHead)
		if err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("host: the head %s of %s: %s", grantsHead, handle, r.Error)
		}
		v, err := dagcbor.Decode(r.OK)
		if err != nil {
			return err
		}
		if v == nil {
			return nil
		}
		at, ok := v.(cid.Cid)
		if !ok {
			return fmt.Errorf("host: the head %s of %s is not a link", grantsHead, handle)
		}
		if r, err = c.Op("get", at); err != nil {
			return err
		}
		if r.Error != "" {
			return fmt.Errorf("host: the grants of %s: %s", handle, r.Error)
		}
		rec, err := dagcbor.Map(r.OK)
		if err != nil {
			return fmt.Errorf("host: the grants of %s: %w", handle, err)
		}
		if rec["kind"] != "grants" {
			return nil // grants.load: not a grants record, none
		}
		roles, _ := rec["roles"].(map[string]any)
		list, _ := roles["root"].([]any)
		held = len(list) > 0
		return nil
	})
	return held, err
}

// OriginOf: an instance's origin, the released rule (skein v0.9.1 router.ts:685-689): a handle that
// no host name can name (front.ByHostName false; on the released handles exactly its path-only token
// handles) → the host's own origin, a trailing `/` dropped, + `/@<handle>` (path-escaped); any other →
// Config.InstanceOrigin (DefaultInstanceOrigin when ""), its first `{handle}` then its first `{port}`
// replaced. The host's own origin: Config.Origin (DefaultOrigin when ""), its first `{port}` replaced.
// `{port}`: the port of the host's own HTTP listener; none (Config.Listen ""): 0. The -host-name table
// is not consulted (the released rule had none).
func (h *Host) OriginOf(handle string) string {
	port := h.listenPort()
	if !front.ByHostName(handle) {
		o := h.c.Origin
		if o == "" {
			o = DefaultOrigin
		}
		return strings.TrimRight(strings.Replace(o, "{port}", port, 1), "/") + "/@" + url.PathEscape(handle)
	}
	t := h.c.InstanceOrigin
	if t == "" {
		t = DefaultInstanceOrigin
	}
	return strings.Replace(strings.Replace(t, "{handle}", handle, 1), "{port}", port, 1)
}

// listenPort: the port of the host's own HTTP listener, "0" when it has none.
func (h *Host) listenPort() string {
	if h.addr == nil {
		return "0"
	}
	if _, p, err := net.SplitHostPort(h.addr.String()); err == nil {
		return p
	}
	return "0"
}
