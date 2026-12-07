package host

// The instance card (BUILD-host-3): `GET /.well-known/skein` at an instance's origin, answered by the
// front (front/card.go) from Host.Card — the released host's card (skein v0.9.1 src/host/router.ts:2033-2035,
// :2142-2151), put back. {handle, identity, origin}: identity the key the instance's wallet answers as;
// origin the released rule (OriginOf). Nothing reaches the kernel and nothing is logged. Whether an
// instance is claimed is the claim route's to answer (a second claim is refused).

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/front"
)

const (
	// DefaultOrigin: the host's own origin when Config.Origin is "" (the released SKEIN_ROUTER_ORIGIN's
	// default, router.ts:653).
	DefaultOrigin = "http://127.0.0.1:{port}"
	// DefaultInstanceOrigin: an instance's origin template when Config.InstanceOrigin is "" (the released
	// SKEIN_INSTANCE_ORIGIN's default, router.ts:688).
	DefaultInstanceOrigin = "http://{handle}.localhost:{port}"
)

// Card: the instance card of handle (front.Options.Card). The caller has checked that handle is a
// running instance here.
func (h *Host) Card(ctx context.Context, handle string) (front.Card, error) {
	w, err := h.ks.Wallet(handle)
	if err != nil {
		return front.Card{}, fmt.Errorf("host: the wallet of %s: %w", handle, err)
	}
	pk, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
	if err != nil {
		return front.Card{}, fmt.Errorf("host: the identity key of %s: %w", handle, err)
	}
	return front.Card{Handle: handle, Identity: hex.EncodeToString(pk.PublicKey.Compressed()), Origin: h.OriginOf(handle)}, nil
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
