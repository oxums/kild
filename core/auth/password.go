package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/lu2000luk/kild/core/config"
)

// Argon2id parameters. Defaults follow the OWASP Password Storage Cheat Sheet
// (m=19 MiB, t=2, p=1). Each hash records its own parameters (PHC string), so
// raising them only affects new hashes; old ones are upgraded on next sign-in.
var (
	setArgonMemory = config.NewInt("auth.argon2.memory", 19*1024,
		config.Desc("Argon2id memory", "Memory per password hash in KiB. OWASP minimum: 19456 (19 MiB)."),
		config.Range(8*1024, 4*1024*1024), config.UnitOf("KiB"), config.IsAdvanced())
	setArgonTime = config.NewInt("auth.argon2.time", 2,
		config.Desc("Argon2id iterations", "Passes over memory per password hash. OWASP minimum with 19 MiB: 2."),
		config.Range(1, 100), config.IsAdvanced())
	setArgonThreads = config.NewInt("auth.argon2.threads", 1,
		config.Desc("Argon2id parallelism", "Lanes per password hash."),
		config.Range(1, 64), config.IsAdvanced())
	setPasswordMin = config.NewInt("auth.password.min_length", 8,
		config.Desc("Minimum password length", "Shorter passwords are refused at setup, sign-up and password change (NIST SP 800-63B: at least 8)."),
		config.Range(8, 128))
	setPasswordMax = config.NewInt("auth.password.max_length", 1024,
		config.Desc("Maximum password length", "Longer passwords are refused, which bounds hashing work per request."),
		config.Range(64, 65536), config.IsAdvanced())
	setPasswordCommon = config.NewBool("auth.password.refuse_common", true,
		config.Desc("Refuse common passwords", "Refuses the 10,000 most used passwords, and those made of nothing but the person's name, address or \"kild\" (NIST SP 800-63B). They are what somebody tries first."))
)

const (
	argonSaltLen = 16
	argonKeyLen  = 32
)

type argonParams struct {
	memory  uint32
	time    uint32
	threads uint8
}

func (s *Service) params() argonParams {
	return argonParams{
		memory:  uint32(setArgonMemory.Get(s.cfg, config.Instance)),
		time:    uint32(setArgonTime.Get(s.cfg, config.Instance)),
		threads: uint8(setArgonThreads.Get(s.cfg, config.Instance)),
	}
}

// CheckPassword returns a user-facing reason when pw is not acceptable. about is the person's name and address.
func (s *Service) CheckPassword(pw string, about ...string) error {
	if n := len([]rune(pw)); n < setPasswordMin.Get(s.cfg, config.Instance) {
		return fmt.Errorf("%w: use at least %d characters", ErrWeakPassword, setPasswordMin.Get(s.cfg, config.Instance))
	}
	if len(pw) > setPasswordMax.Get(s.cfg, config.Instance) {
		return fmt.Errorf("%w: use at most %d bytes", ErrWeakPassword, setPasswordMax.Get(s.cfg, config.Instance))
	}
	if setPasswordCommon.Get(s.cfg, config.Instance) {
		if why := guessed(pw, about); why != "" {
			return fmt.Errorf("%w: %s. Take a few words that have nothing to do with each other, or let a password manager make one", ErrWeakPassword, why)
		}
	}
	return nil
}

// HashPassword returns an Argon2id PHC string: $argon2id$v=19$m=..,t=..,p=..$salt$key.
func (s *Service) HashPassword(pw string) (string, error) {
	return hashWith(pw, s.params())
}

func hashWith(pw string, p argonParams) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, p.time, p.memory, p.threads, argonKeyLen)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.memory, p.time, p.threads,
		enc.EncodeToString(salt), enc.EncodeToString(key)), nil
}

var errBadHash = errors.New("auth: malformed password hash")

// verifyPassword checks pw against a PHC string. stale reports that the hash
// used weaker parameters than now configured, so the caller can rehash.
func verifyPassword(pw, phc string, want argonParams) (ok, stale bool, err error) {
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, false, errBadHash
	}
	var v int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &v); err != nil || v != argon2.Version {
		return false, false, errBadHash
	}
	var p argonParams
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &p.memory, &p.time, &p.threads); err != nil {
		return false, false, errBadHash
	}
	enc := base64.RawStdEncoding
	salt, err := enc.DecodeString(parts[4])
	if err != nil {
		return false, false, errBadHash
	}
	key, err := enc.DecodeString(parts[5])
	if err != nil || len(key) == 0 {
		return false, false, errBadHash
	}
	got := argon2.IDKey([]byte(pw), salt, p.time, p.memory, p.threads, uint32(len(key)))
	ok = subtle.ConstantTimeCompare(got, key) == 1
	stale = p.memory < want.memory || p.time < want.time || p.threads < want.threads
	return ok, stale, nil
}
