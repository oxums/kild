package secrets

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Where the master key comes from, first match wins.
const (
	EnvMasterKey   = "KILD_MASTER_KEY" // base64 of 32 bytes
	CredentialName = "kild-master-key" // systemd LoadCredential= name, under $CREDENTIALS_DIRECTORY
	KeyFile        = "keys/master.key" // under the data dir; generated on first start
)

// LoadMasterKey finds the instance master key: the KILD_MASTER_KEY variable,
// then the systemd credential $CREDENTIALS_DIRECTORY/kild-master-key, then
// <dataDir>/keys/master.key, which is created (directory 0700, file 0600) when
// none exists. source says which one was used, for the log; it never contains
// the key. generated is true when a new key file was just written.
//
// Values are base64 (standard or URL alphabet) of 32 bytes or a recovery code
// (RecoveryCode); a credential or file may also hold the 32 raw bytes.
func LoadMasterKey(dataDir string, getenv func(string) string) (key []byte, source string, generated bool, err error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := getenv(EnvMasterKey); v != "" {
		key, err = parseKey([]byte(v))
		return key, "env " + EnvMasterKey, false, wrapErr(EnvMasterKey, err)
	}
	if dir := getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		p := filepath.Join(dir, CredentialName)
		raw, rerr := os.ReadFile(p)
		if rerr == nil {
			key, err = parseKey(raw)
			return key, "systemd credential " + p, false, wrapErr(p, err)
		}
		if !errors.Is(rerr, fs.ErrNotExist) {
			return nil, "", false, rerr
		}
	}
	p := filepath.Join(dataDir, filepath.FromSlash(KeyFile))
	raw, rerr := os.ReadFile(p)
	if rerr == nil {
		key, err = parseKey(raw)
		return key, "file " + p, false, wrapErr(p, err)
	}
	if !errors.Is(rerr, fs.ErrNotExist) {
		return nil, "", false, rerr
	}
	key = NewKey()
	if err := writeKeyFile(p, key); err != nil {
		return nil, "", false, fmt.Errorf("create master key %s: %w", p, err)
	}
	return key, "file " + p + " (generated)", true, nil
}

func wrapErr(where string, err error) error {
	if err != nil {
		return fmt.Errorf("master key from %s: %w", where, err)
	}
	return nil
}

// ParseKey reads a key someone typed or saved. Unlike LoadMasterKey it never falls back to other
// sources and never makes a new key.
func ParseKey(v string) ([]byte, error) { return parseKey([]byte(v)) }

func parseKey(raw []byte) ([]byte, error) {
	s := strings.TrimSpace(string(raw))
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == KeySize {
			return b, nil
		}
	}
	if b, ok := parseRecoveryCode(s); ok {
		return b, nil
	}
	if len(raw) == KeySize {
		return raw, nil
	}
	return nil, fmt.Errorf("want base64 of %d random bytes (e.g. `openssl rand -base64 32`) or a recovery code", KeySize)
}

// writeKeyFile creates the key file exclusively (never overwrites a key) and
// syncs it. Permissions are best effort on Windows.
func writeKeyFile(p string, key []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(p) // a half-written key must not be read on the next start
	}
	return err
}
