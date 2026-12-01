package keys

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// FromVars is signer.ts signerOf: one-key mode when SKEIN_KEY or SKEIN_KEY_FILE is set (the key
// read, never made), else the master key — SKEIN_MASTER_KEY, else the file SKEIN_MASTER_KEY_FILE
// or $home/master.key, made when absent (64 hex digits and a newline, mode 0600; its 32 random
// bytes from rand, nil: crypto/rand). The refusals are Node's texts.
func FromVars(vars map[string]string, home string, rnd io.Reader) (*Signer, error) {
	if vars["SKEIN_KEY"] != "" || vars["SKEIN_KEY_FILE"] != "" {
		k, err := oneKey(vars)
		if err != nil {
			return nil, err
		}
		return OneKey(k), nil
	}
	k, err := masterKey(vars, home, rnd)
	if err != nil {
		return nil, err
	}
	return Master(k), nil
}

func oneKey(vars map[string]string) (*ec.PrivateKey, error) {
	if vars["SKEIN_MASTER_KEY"] != "" || vars["SKEIN_MASTER_KEY_FILE"] != "" {
		return nil, errors.New("SKEIN_KEY / SKEIN_KEY_FILE (one key for every instance) and SKEIN_MASTER_KEY / SKEIN_MASTER_KEY_FILE (a key derived per instance) are two modes: set one")
	}
	if vars["SKEIN_KEY"] != "" && vars["SKEIN_KEY_FILE"] != "" {
		return nil, errors.New("SKEIN_KEY and SKEIN_KEY_FILE: set one")
	}
	if v := vars["SKEIN_KEY"]; v != "" {
		return privateKeyFromHex(jsTrim(v))
	}
	file := vars["SKEIN_KEY_FILE"]
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("SKEIN_KEY_FILE %s: no such file (a one-key host is provisioned with its key: it is never made here)", file)
	}
	if err != nil {
		return nil, err
	}
	return privateKeyFromHex(jsTrim(string(b)))
}

func masterKey(vars map[string]string, home string, rnd io.Reader) (*ec.PrivateKey, error) {
	if v := vars["SKEIN_MASTER_KEY"]; v != "" {
		return privateKeyFromHex(jsTrim(v))
	}
	file := vars["SKEIN_MASTER_KEY_FILE"]
	if file == "" {
		file = filepath.Join(home, "master.key")
	}
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(file), 0o777); err != nil {
			return nil, err
		}
		if rnd == nil {
			rnd = rand.Reader
		}
		// PrivateKey.fromRandom(): 32 bytes, reduced mod n; toHex().padStart(64, "0")
		b := make([]byte, 32)
		if _, err := io.ReadFull(rnd, b); err != nil {
			return nil, err
		}
		v := new(big.Int).Mod(new(big.Int).SetBytes(b), ec.S256().N)
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, err
		}
		_, werr := fmt.Fprintf(f, "%064x\n", v)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return nil, werr
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return privateKeyFromHex(jsTrim(string(b)))
}

// privateKeyFromHex is @bsv/sdk PrivateKey.fromHex: whitespace anywhere dropped, an optional sign,
// hex digits of any length ("" is 0), the value reduced mod n (a negative value is its negation
// mod n — the same key arithmetic); anything else refused "Invalid character in <digits>".
func privateKeyFromHex(s string) (*ec.PrivateKey, error) {
	s = strings.Map(func(r rune) rune {
		if jsSpace(r) {
			return -1
		}
		return r
	}, s)
	neg := false
	if strings.HasPrefix(s, "-") {
		neg, s = true, s[1:]
	} else if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	v := new(big.Int)
	if s != "" {
		if !hexDigits.MatchString(s) {
			return nil, errors.New("Invalid character in " + s)
		}
		v.SetString(s, 16)
	}
	n := ec.S256().N
	v.Mod(v, n)
	if neg {
		v.Sub(n, v).Mod(v, n)
	}
	k, _ := ec.PrivateKeyFromBytes(v.Bytes())
	return k, nil
}

var hexDigits = regexp.MustCompile(`^[0-9a-fA-F]+$`)

// ParseKey is hostenv.ts parseKey: a key file's one line, 64 hex digits or a WIF (compressed);
// anything else "<where>: not a private key (64 hex digits, or WIF)".
func ParseKey(text, where string) (*ec.PrivateKey, error) {
	s := jsTrim(text)
	if hex64.MatchString(s) {
		return privateKeyFromHex(strings.ToLower(s))
	}
	k, ok := fromWif(s)
	if !ok {
		return nil, fmt.Errorf("%s: not a private key (64 hex digits, or WIF)", where)
	}
	return k, nil
}

var hex64 = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// fromWif is PrivateKey.fromWif: base58check, one prefix byte (any), 33 data bytes ending in 1.
func fromWif(s string) (*ec.PrivateKey, bool) {
	if s == "" {
		return nil, false
	}
	zeros := 0
	for zeros < len(s) && s[zeros] == '1' {
		zeros++
	}
	v := new(big.Int)
	for _, r := range s {
		i := strings.IndexRune(base58Alphabet, r)
		if i < 0 {
			return nil, false
		}
		v.Mul(v, big.NewInt(58)).Add(v, big.NewInt(int64(i)))
	}
	bin := append(make([]byte, zeros), v.Bytes()...)
	if v.Sign() == 0 {
		bin = make([]byte, zeros)
	}
	if len(bin) != 1+33+4 {
		return nil, false
	}
	h := sha256.Sum256(bin[:34])
	h = sha256.Sum256(h[:])
	for i := 0; i < 4; i++ {
		if bin[34+i] != h[i] {
			return nil, false
		}
	}
	if bin[33] != 1 {
		return nil, false
	}
	d := new(big.Int).Mod(new(big.Int).SetBytes(bin[1:33]), ec.S256().N)
	k, _ := ec.PrivateKeyFromBytes(d.Bytes())
	return k, true
}

// jsSpace / jsTrim: String.prototype.trim's whitespace (ECMAScript WhiteSpace and LineTerminator).
func jsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000, 0xFEFF:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

func jsTrim(s string) string { return strings.TrimFunc(s, jsSpace) }
