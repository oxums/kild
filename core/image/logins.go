package image

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// DockerLogin is one login of a Docker config.json.
type DockerLogin struct {
	Host, Path         string // "registry.gitlab.com", "acme/app" (Podman and GitLab write logins for a path)
	Username, Password string // no user name: the password is an identity token
}

// ParseDockerConfig reads the logins of a Docker config.json (what `docker
// login` writes to ~/.docker/config.json), by host. Credential helpers
// (credsStore, credHelpers) can't be read here and are reported.
func ParseDockerConfig(raw string) ([]DockerLogin, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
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
		return nil, fmt.Errorf("the registry logins are not valid Docker config JSON (%v). %s", err, fix)
	}
	var out []DockerLogin
	for key, a := range cfg.Auths {
		host, path := loginHost(key)
		l := DockerLogin{Host: host, Path: path, Username: a.Username, Password: a.Password}
		if a.Auth != "" {
			dec, err := base64.StdEncoding.DecodeString(a.Auth)
			u, p, ok := strings.Cut(string(dec), ":")
			if err != nil || !ok {
				return nil, fmt.Errorf("the registry login for %s has an \"auth\" value that is not base64 of user:password. %s", host, fix)
			}
			l.Username, l.Password = u, p
		}
		if a.IdentityToken != "" {
			l.Username, l.Password = "", a.IdentityToken // containerd's docker authorizer treats a secret with no user name as a refresh token
		}
		if l.Password == "" && (cfg.CredsStore != "" || cfg.CredHelpers[key] != "") {
			continue // Docker Desktop lists the host and keeps the password elsewhere
		}
		out = append(out, l)
	}
	if len(out) == 0 && (cfg.CredsStore != "" || len(cfg.CredHelpers) > 0) {
		return nil, fmt.Errorf("the registry logins use a credential helper (%q), whose passwords live outside the file. Run `docker login` with the helper turned off (remove \"credsStore\" from ~/.docker/config.json), then paste the file again. %s", cfg.CredsStore, fix)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host+"/"+out[i].Path < out[j].Host+"/"+out[j].Path })
	return out, nil
}

// WithDockerConfig adds the logins in a Docker config.json to regs. A login
// for a host already in regs fills that entry, so its Insecure flag is kept.
func WithDockerConfig(regs []Registry, raw string) ([]Registry, error) {
	logins, err := ParseDockerConfig(raw)
	if err != nil {
		return regs, err
	}
	out := append([]Registry(nil), regs...)
	for _, l := range logins {
		i := slices.IndexFunc(out, func(r Registry) bool { return strings.EqualFold(r.Host, l.Host) })
		if i < 0 {
			out = append(out, Registry{Host: l.Host})
			i = len(out) - 1
		}
		out[i].Username, out[i].Password = l.Username, l.Password
	}
	return out, nil
}

// loginHost splits a config.json key ("https://index.docker.io/v1/",
// "ghcr.io", "registry.gitlab.com/acme") into the host the resolver asks about and a path.
func loginHost(key string) (host, path string) {
	h := strings.TrimPrefix(strings.TrimPrefix(key, "https://"), "http://")
	h, path, _ = strings.Cut(h, "/")
	path = strings.Trim(path, "/")
	if path == "v1" || path == "v2" { // Docker's own keys name the API
		path = ""
	}
	return LoginHost(h), path
}

// LoginHost is the one spelling of a registry's host that logins are compared
// by: lowercase, without a trailing dot or the port every registry has, and
// docker.io for all of Docker Hub's names.
func LoginHost(h string) string {
	h = strings.TrimSuffix(strings.TrimSuffix(strings.ToLower(h), ":443"), ".")
	switch h {
	case "index.docker.io", "registry-1.docker.io", "registry.hub.docker.com", "registry.docker.io", "hub.docker.com", "docker.com", "www.docker.com":
		return "docker.io"
	}
	return h
}
