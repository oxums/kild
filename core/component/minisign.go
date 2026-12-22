package component

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/blake2b"
)

// Package signatures use minisign (D99): Ed25519, keys that fit on one line,
// files any author can make with the stock tool (`minisign -S -m SHA256SUMS`)
// and verify offline, which is what air-gapped installs need. Format:
// https://jedisct1.github.io/minisign/ — public key "Ed"‖keyID(8)‖pk(32);
// signature file: untrusted comment, "ED"‖keyID‖sig(blake2b-512(data)),
// trusted comment, global sig(sig‖trusted comment). Only the prehashed "ED"
// form is accepted, as the format's own guidance asks of new verifiers.

// MinisignKey is a minisign public key.
type MinisignKey struct {
	ID  [8]byte
	Pub ed25519.PublicKey
}

// KeyID is the key id as minisign prints it (hex, upper case, byte-reversed).
func (k MinisignKey) KeyID() string {
	b := k.ID
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// String is the one-line public key ("RW…").
func (k MinisignKey) String() string {
	b := append(append([]byte("Ed"), k.ID[:]...), k.Pub...)
	return base64.StdEncoding.EncodeToString(b)
}

// ParseMinisignKey reads a public key: the "RW…" line alone or a whole
// minisign.pub file (its comment line is skipped).
func ParseMinisignKey(s string) (MinisignKey, error) {
	var k MinisignKey
	line := ""
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "untrusted comment:") {
			line = l
		}
	}
	if strings.HasPrefix(line, "U0") { // minisign 0.12.1 and newer make these unless told otherwise
		return k, fmt.Errorf("%q is a post-quantum (SLH-DSA) minisign key, which Kild cannot check yet. Make an Ed25519 key with minisign -G -E", truncateStr(line, 60))
	}
	b, err := base64.StdEncoding.DecodeString(line)
	if err != nil || len(b) != 42 || string(b[:2]) != "Ed" {
		return k, fmt.Errorf("%q is not a minisign Ed25519 public key (one line starting with RW, from minisign.pub)", truncateStr(line, 60))
	}
	copy(k.ID[:], b[2:10])
	k.Pub = ed25519.PublicKey(bytes.Clone(b[10:]))
	return k, nil
}

// ParseMinisignKeys reads keys separated by commas, spaces or new lines.
func ParseMinisignKeys(s string) ([]MinisignKey, error) {
	var out []MinisignKey
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\r' || r == '\t' }) {
		k, err := ParseMinisignKey(f)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

var (
	errUnknownSigner = errors.New("signed with a key this Kild does not trust")
	errBadSignature  = errors.New("the signature does not match")
)

// VerifyMinisign checks a .minisig file over data against keys and returns the
// key that signed it and the trusted comment.
func VerifyMinisign(keys []MinisignKey, data, sigFile []byte) (MinisignKey, string, error) {
	lines := strings.Split(strings.ReplaceAll(string(sigFile), "\r\n", "\n"), "\n")
	if len(lines) < 4 || !strings.HasPrefix(lines[2], "trusted comment: ") {
		return MinisignKey{}, "", errors.New("not a minisign signature file (4 lines: untrusted comment, signature, trusted comment, global signature)")
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil || len(sig) != 74 {
		return MinisignKey{}, "", errors.New("the signature line is not base64 of 74 bytes")
	}
	if string(sig[:2]) != "ED" {
		return MinisignKey{}, "", fmt.Errorf("signature algorithm %q is not supported: sign with a current minisign (prehashed, \"ED\")", sig[:2])
	}
	var id [8]byte
	copy(id[:], sig[2:10])
	var key *MinisignKey
	for i := range keys {
		if keys[i].ID == id {
			key = &keys[i]
			break
		}
	}
	if key == nil {
		return MinisignKey{Pub: nil, ID: id}, "", errUnknownSigner
	}
	sum := blake2b.Sum512(data)
	if !ed25519.Verify(key.Pub, sum[:], sig[10:]) {
		return *key, "", errBadSignature
	}
	trusted := strings.TrimPrefix(lines[2], "trusted comment: ")
	global, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[3]))
	if err != nil || !ed25519.Verify(key.Pub, append(bytes.Clone(sig[10:]), trusted...), global) {
		return *key, "", errors.New("the trusted comment's signature does not match")
	}
	return *key, trusted, nil
}

// MinisignSigner signs like `minisign -S`. Tests use it;
// authors may as well use the minisign tool.
type MinisignSigner struct {
	Key  MinisignKey
	priv ed25519.PrivateKey
}

// NewMinisignSigner makes a fresh key pair.
func NewMinisignSigner() (*MinisignSigner, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	s := &MinisignSigner{Key: MinisignKey{Pub: pub}, priv: priv}
	_, _ = rand.Read(s.Key.ID[:])
	return s, nil
}

// Sign returns a .minisig file for data.
func (s *MinisignSigner) Sign(data []byte, trustedComment string) []byte {
	sum := blake2b.Sum512(data)
	sig := ed25519.Sign(s.priv, sum[:])
	line := append(append([]byte("ED"), s.Key.ID[:]...), sig...)
	global := ed25519.Sign(s.priv, append(bytes.Clone(sig), trustedComment...))
	return []byte("untrusted comment: signature from kild\n" + base64.StdEncoding.EncodeToString(line) + "\n" +
		"trusted comment: " + trustedComment + "\n" + base64.StdEncoding.EncodeToString(global) + "\n")
}

func truncateStr(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
