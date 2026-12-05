package front

import (
	"context"
	"errors"
	"net/http"
)

// CardPath: the instance card's route at an instance's origin (BUILD-host-3; the released host's, skein
// v0.9.1 src/host/router.ts:30-31, :2033-2035, :2142-2151).
const CardPath = "/.well-known/skein"

// Card: the instance card, `GET /.well-known/skein` at an instance's origin — `/@<handle>/`, an exact
// host name of the table, the host name's first label, or the default instance's address: the host's
// own read, no program, unsigned, anyone. JSON in the released key order.
type Card struct {
	Handle string `json:"handle"`
	// Identity: the instance's identity key, 33 bytes compressed, lower-case hex: the key its wallet
	// answers as (in the shared-key mode the one key).
	Identity string `json:"identity"`
	// Origin: the instance's origin as this host writes it (host.Host.OriginOf).
	Origin string `json:"origin"`
	// Claimed: whether the instance's grants, as its kernel holds them, name at least one root holder.
	Claimed bool `json:"claimed"`
}

// ErrNoCard: Options.Card's answer for a handle that is an instance here and has no card (the chain
// node: the released host had no instance for its chain). Answered as no instance (404 ERR_NO_INSTANCE).
var ErrNoCard = errors.New("front: no instance card for this handle")

// isCard: whether a request is the card's — a GET whose route (the path past `/@<handle>`, or the path
// as sent) is CardPath exactly. Any other method goes on to the instance as before.
func isCard(method, path string, base int) bool {
	return method == http.MethodGet && routeOf(path, base) == CardPath
}

// card: the card of h (known() already passed), from Options.Card; nothing reaches the kernel as a
// request and nothing is logged. ctx: the request's.
func (f *Front) card(ctx context.Context, w http.ResponseWriter, h string) {
	ctx2, cancel := context.WithTimeout(ctx, f.o.RequestTimeout)
	defer cancel()
	c, err := f.o.Card(ctx2, h)
	switch {
	case errors.Is(err, ErrNoCard):
		writeNoInstance(w, h)
	case err != nil:
		f.failed(w, ctx, h, "the instance card", err)
	default:
		writeJSON(w, http.StatusOK, c)
	}
}
