package nodes

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"math/big"
)

// The login a node pulls Kild's own images with (core/registry/nodes.go, D353).
// It is worked out from the authority's key and the number of the node's
// certificate, so it is stored nowhere on the server, belongs to one node, and
// ends with that certificate: with a renewal, a replacement or the node itself.

func (a *authority) registryPassword(node string, serial *big.Int) string {
	key, _ := a.key.Bytes() // of a P-256 key that signs: never an error
	m := hmac.New(sha256.New, key)
	m.Write([]byte("kild registry login\x00" + node + "\x00" + serial.Text(16)))
	return hex.EncodeToString(m.Sum(nil))
}

// RegistryPassword is the login of a node, "" when it is gone.
func (s *Service) RegistryPassword(node string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[node]
	if m == nil || s.authority == nil || m.rec.Serial == "" {
		return ""
	}
	return s.authority.registryPassword(node, m.rec.serial())
}

// RegistryNode is the node a login belongs to. The one of the certificate
// before still counts while a connection made with it is open: a pull that is
// under way must not fail because the machine renewed.
func (s *Service) RegistryNode(user, password string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.members[user]
	if m == nil || s.authority == nil || m.rec.Serial == "" {
		return "", false
	}
	is := func(serial *big.Int) bool {
		return hmac.Equal([]byte(s.authority.registryPassword(user, serial)), []byte(password))
	}
	if is(m.rec.serial()) {
		return user, true
	}
	for _, list := range [][]*tunnel{m.conns, m.retiring} {
		for _, t := range list {
			if t.live() && t.serial != nil && is(t.serial) {
				return user, true
			}
		}
	}
	return "", false
}
