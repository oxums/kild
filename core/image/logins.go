package image

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// WithDockerConfig adds the logins in a Docker config.json (what `docker
// login` writes to ~/.docker/config.json) to regs. A login for a host already
// in regs fills that entry, so its Insecure flag is kept. Credential helpers
// (credsStore, credHelpers) can't be read here and are reported.
func WithDockerConfig(regs []Registry, raw string) ([]Registry, error) {
	if strings.TrimSpace(raw) == "" {
		return regs, nil
	}
	var cfg struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			Username      string `json:"username"`
			Password      string `json:"password"`
			IdentityToken string `json:"identitytoken"`
		} `json:"auths"`
		CredsStore  string            `json:"credsStore"`
		CredHelpers map[string]string `json:"credHelpers"`
	}
	const fix = "Paste the contents of ~/.docker/config.json after `docker login <host>`, or write {\"auths\":{\"ghcr.io\":{\"username\":\"me\",\"password\":\"<token>\"}}}."
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return regs, fmt.Errorf("the registry logins are not valid Docker config JSON (%v). %s", err, fix)
	}
	if len(cfg.Auths) == 0 && (cfg.CredsStore != "" || len(cfg.CredHelpers) > 0) {
		return regs, fmt.Errorf("the registry logins use a credential helper (%q), whose passwords live outside the file. Run `docker login` with the helper turned off (remove \"credsStore\" from ~/.docker/config.json), then paste the file again. %s", cfg.CredsStore, fix)
	}
	out := append([]Registry(nil), regs...)
	for key, a := range cfg.Auths {
		host := loginHost(key)
		user, pass := a.Username, a.Password
		if a.Auth != "" {
			dec, err := base64.StdEncoding.DecodeString(a.Auth)
			u, p, ok := strings.Cut(string(dec), ":")
			if err != nil || !ok {
				return regs, fmt.Errorf("the registry login for %s has an \"auth\" value that is not base64 of user:password. %s", host, fix)
			}
			user, pass = u, p
		}
		if a.IdentityToken != "" {
			user, pass = "", a.IdentityToken // containerd's docker authorizer treats a secret with no user name as a refresh token
		}
		i := -1
		for j := range out {
			if strings.EqualFold(out[j].Host, host) {
				i = j
			}
		}
		if i < 0 {
			out = append(out, Registry{Host: host})
			i = len(out) - 1
		}
		out[i].Username, out[i].Password = user, pass
	}
	return out, nil
}

// loginHost turns a config.json key ("https://index.docker.io/v1/",
// "ghcr.io") into the host the resolver asks about.
func loginHost(key string) string {
	h := strings.TrimPrefix(strings.TrimPrefix(key, "https://"), "http://")
	h, _, _ = strings.Cut(h, "/")
	if h == "index.docker.io" || h == "registry-1.docker.io" {
		return "docker.io"
	}
	return h
}
