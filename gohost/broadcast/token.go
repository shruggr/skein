package broadcast

import (
	"context"
	"encoding/hex"

	"github.com/shruggr/skein/gohost/keys"
)

// TokenKeyID and TokenLabel: the callback token is the host service secret of key ID TokenKeyID over
// TokenLabel (keys.Keys.ServiceHMAC). The token scopes the broadcaster's status stream to the
// transactions this host submitted (X-CallbackToken on a post; Arcade's /events?callbackToken=).
const (
	TokenKeyID = "broadcast callback token"
	TokenLabel = "skein broadcast callback token"
)

// Token: the callback token derived from the derivation key (the name's key when a name is set, else
// the master key; plan-host-cleanups.md follow-up D): hex of keys.ServiceHMAC(TokenKeyID, TokenLabel). The same home and key name give the same token after every
// restart; nothing is stored.
func Token(ctx context.Context, k *keys.Keys) (string, error) {
	h, err := k.ServiceHMAC(ctx, TokenKeyID, []byte(TokenLabel))
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h[:]), nil
}
