package keys

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// MasterKeyName is the master key file's name in a home.
const MasterKeyName = "master.key"

// MasterKeyFile is the master key in <dir>/master.key, made (mode 0600) when absent. The file is 64
// hexadecimal digits and a newline (the Node host's format).
func MasterKeyFile(dir string) (*ec.PrivateKey, error) {
	path := filepath.Join(dir, MasterKeyName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return ReadKeyFile(path)
	}
	if err != nil {
		return nil, err
	}
	k, err := ec.NewPrivateKey()
	if err == nil {
		_, err = f.WriteString(k.Hex() + "\n")
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("making %s: %w", path, err)
	}
	return k, nil
}

// ReadKeyFile is the key in the file at path: exactly 64 hexadecimal digits, a trailing newline
// allowed. Never made here (a one-key host is provisioned with its key).
func ReadKeyFile(path string) (*ec.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := strings.TrimSuffix(string(b), "\n")
	if len(s) != 64 || strings.Trim(s, "0123456789abcdefABCDEF") != "" {
		return nil, fmt.Errorf("%s: a key file is exactly 64 hexadecimal digits", path)
	}
	return ec.PrivateKeyFromHex(s)
}
