package broadcast

// The host's Arcade from SKEIN_ARC_* (arc.ts:85-143, hostArcConfig).

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/shruggr/skein/host-go/sse"
)

// Config is the broadcaster's configuration (host configuration). Mode "" or "remote": an Arcade;
// "embedded": refused by Open. URL: Arcade's API (its POST /tx); Token: the host's one callback token
// (X-CallbackToken on every post, the status stream's scope, the webhook's bearer); Events: Arcade's SSE
// service ("" = URL + "/events"); CallbackURL: where Arcade posts webhooks ("" = SSE only). Retry: a
// queued broadcast Arcade did not take is tried again after Min, doubling to Max (zero: 1 s → 5 min);
// Backoff: the status stream's reconnect wait (zero: 500 ms → 30 s); GiveUp: a queued broadcast is dropped
// this long after it was queued (zero: a day); Timeout: how long a call to Arcade may take (zero: 30 s);
// Now: the queue's clock, ms (nil: the wall clock); Client: nil = net/http's default transport.
type Config struct {
	Mode                            string
	URL, Token, Events, CallbackURL string
	Retry, Backoff                  sse.Backoff
	GiveUp, Timeout                 time.Duration
	Now                             func() int64
	Client                          *http.Client
}

// DefaultArc: the network's Arcade (SKEIN_NETWORK's names) when SKEIN_ARC_URL is unset; regtest has none
// (arc.ts:101-104). Plan Q3 (David to review): whether a generic host keeps this default.
var DefaultArc = map[string]string{
	"main": "https://arcade.1sat.app",
	"test": "https://testnet.arcade.1sat.app",
}

var envLine = regexp.MustCompile(`^[\s\x0B\x{FEFF}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}]*(?:export[\s\x0B\x{FEFF}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}]+)?(SKEIN_ARC_[A-Z_]+|SKEIN_NETWORK)=([^\n\r\x{2028}\x{2029}]*)$`)
var quoted = regexp.MustCompile(`^(?:"(.*)"|'(.*)')$`)

// FromVars is hostArcConfig: SKEIN_ARC_URL, SKEIN_ARC_TOKEN, SKEIN_ARC_EVENTS_URL, SKEIN_ARC_CALLBACK_URL
// from vars, else $home/host.env. SKEIN_ARC_URL unset: the network's (DefaultArc, by SKEIN_NETWORK,
// default main); `off`: none (nil, nil), as on regtest. With an Arcade and no SKEIN_ARC_TOKEN the host's
// token is made (32 bytes from rand, hex) and appended to $home/host.env (made 0600 if absent), then read
// from it after; made reports the file. Without a home there is nowhere to keep one: an error.
func FromVars(vars map[string]string, home string, rnd io.Reader, made func(file string)) (*Config, error) {
	envFile := ""
	if home != "" {
		envFile = filepath.Join(home, "host.env")
	}
	file := map[string]string{}
	if envFile != "" {
		if b, err := os.ReadFile(envFile); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				if m := envLine.FindStringSubmatch(line); m != nil {
					v := jsTrim(m[2])
					if q := quoted.FindStringSubmatch(v); q != nil {
						v = q[1] + q[2]
					}
					file[m[1]] = v
				}
			}
		}
	}
	get := func(k string) string {
		if v := vars[k]; v != "" {
			return v
		}
		return file[k]
	}
	set := get("SKEIN_ARC_URL")
	if strings.ToLower(set) == "off" {
		return nil, nil
	}
	url := set
	if url == "" {
		net := get("SKEIN_NETWORK")
		if net == "" {
			net = "main"
		}
		url = DefaultArc[net]
	}
	if url == "" {
		return nil, nil
	}
	token := get("SKEIN_ARC_TOKEN")
	if token == "" && set != "" {
		return nil, errors.New("SKEIN_ARC_URL is set but SKEIN_ARC_TOKEN is not: the host's callback token scopes its status stream")
	}
	if token == "" {
		if envFile == "" {
			return nil, fmt.Errorf("the network's Arcade (%s) needs the host's callback token (SKEIN_ARC_TOKEN), and there is no SKEIN_HOME to keep a new one in", url)
		}
		if rnd == nil {
			rnd = rand.Reader
		}
		b := make([]byte, 32)
		if _, err := io.ReadFull(rnd, b); err != nil {
			return nil, err
		}
		token = hex.EncodeToString(b)
		if err := os.MkdirAll(home, 0o777); err != nil {
			return nil, err
		}
		before, _ := os.ReadFile(envFile)
		sep := ""
		if len(before) > 0 && !strings.HasSuffix(string(before), "\n") {
			sep = "\n"
		}
		f, err := os.OpenFile(envFile, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
		if err != nil {
			return nil, err
		}
		_, err = f.WriteString(sep + "# The host's Arcade callback token (made on first run; it ties this host's transactions together at the Arcade).\nSKEIN_ARC_TOKEN=" + token + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
		if made != nil {
			made(envFile)
		}
	}
	return &Config{URL: strings.TrimRight(url, "/"), Token: token, Events: get("SKEIN_ARC_EVENTS_URL"), CallbackURL: get("SKEIN_ARC_CALLBACK_URL")}, nil
}
