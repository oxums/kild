package registry

import "github.com/lu2000luk/kild/core/config"

// Credentials is the basic auth the embedded registry asks for
// (registry.auth.*), for in-process readers such as the image scan; empty
// user: none.
func (r *Registry) Credentials() (user, password string) {
	return setUser.Get(r.cfg, config.Instance), setPassword.Reveal(r.cfg, config.Instance)
}
