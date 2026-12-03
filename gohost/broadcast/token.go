package broadcast

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// TokenName: the home's callback token file, `<home>/arc.token` (one line). The token scopes the
// broadcaster's status stream to the transactions this host submitted (X-CallbackToken; Arcade's
// /events?callbackToken=).
const TokenName = "arc.token"

// Token: given when not "" (a flag); else the home's token file, made once (32 random bytes, hex,
// mode 0600; the home made 0700 when absent, as the host makes it) and read from then on.
func Token(home, given string) (string, error) {
	if given != "" {
		return given, nil
	}
	p := filepath.Join(home, TokenName)
	b, err := os.ReadFile(p)
	if err == nil {
		t := strings.TrimSpace(string(b))
		if t == "" {
			return "", fmt.Errorf("broadcast: %s is empty", p)
		}
		return t, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("broadcast: %w", err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", fmt.Errorf("broadcast: %w", err)
	}
	r := make([]byte, 32)
	if _, err := rand.Read(r); err != nil {
		return "", err
	}
	t := hex.EncodeToString(r)
	if err := os.WriteFile(p, []byte(t+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("broadcast: %w", err)
	}
	return t, nil
}
