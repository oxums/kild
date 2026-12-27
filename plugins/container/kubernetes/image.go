package kubernetes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	cimage "github.com/containerd/containerd/v2/pkg/reference"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/lu2000luk/kild/core/image"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// imageFacts is what decides, before a deployment, whether an image can run here.
type imageFacts struct {
	user  string
	archs []string // of an index; empty when the image is for one architecture that is not said
	at    time.Time
	err   error
}

// logins are the registry logins of the settings, by host.
type logins map[string]struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (c Config) logins() (logins, []byte, error) {
	if strings.TrimSpace(c.RegistryAuth) == "" {
		return nil, nil, nil
	}
	regs, err := image.WithDockerConfig(nil, c.RegistryAuth)
	if err != nil {
		return nil, nil, fmt.Errorf("Registry logins: %w", err)
	}
	out := logins{}
	auths := map[string]any{}
	for _, r := range regs {
		out[r.Host] = struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}{r.Username, r.Password}
		host := r.Host
		if host == "docker.io" { // what the kubelet looks for
			host = "https://index.docker.io/v1/"
		}
		auths[host] = map[string]string{"username": r.Username, "password": r.Password}
	}
	doc, err := json.Marshal(map[string]any{"auths": auths})
	return out, doc, err
}

// ref is the image as the cluster's nodes pull it. Kild's own registry listens
// on the loopback of Kild's server, which is another machine for a node.
func (c Config) ref(im string, digest string) (string, error) {
	name, err := image.Normalize(im)
	if err != nil {
		return "", err
	}
	if host, rest, ok := strings.Cut(name, "/"); ok && loopback(host) {
		if c.RegistryAddress == "" {
			return "", errors.New("this image is in Kild's own registry, and the cluster's nodes cannot reach that at " + host + ". Put an HTTPS address in front of it (a proxy to registry.listen, with registry.auth.username and registry.auth.password set) " +
				"and set it as Address of Kild's registry in Settings → Components → Kubernetes; when it asks for a login, add it to Registry logins there")
		}
		name = c.RegistryAddress + "/" + rest
	}
	if digest != "" {
		return image.WithDigest(name, digest)
	}
	return name, nil
}

func loopback(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	a, err := netip.ParseAddr(h)
	return h == "localhost" || err == nil && a.IsLoopback()
}

// withLogin is the settings with the login the core looked up for this image in place of their own.
func (c Config) withLogin(a *containerv1.ImageAuth) Config {
	if a.GetPassword() == "" {
		return c
	}
	doc, _ := json.Marshal(map[string]any{"auths": map[string]any{a.Server: map[string]string{"username": a.Username, "password": a.Password}}})
	c.RegistryAuth = string(doc)
	return c
}

// facts asks the registry about an image, and remembers the answer for that login.
func (b *backend) facts(ctx context.Context, c Config, im, digest string) imageFacts {
	name, err := c.ref(im, digest) // as the nodes pull it, with the same login
	if err != nil {
		return imageFacts{err: err}
	}
	if c.ImageCheckSecs == 0 {
		return imageFacts{err: errors.New("not asked")}
	}
	sum := sha256.Sum256([]byte(c.RegistryAuth))
	key := name + "|" + hex.EncodeToString(sum[:8])
	b.mu.Lock()
	f, ok := b.images[key]
	b.mu.Unlock()
	keep := time.Hour
	if f.err != nil {
		keep = 30 * time.Second
	}
	if ok && time.Since(f.at) < keep {
		return f
	}
	limited, cancel := context.WithTimeout(ctx, time.Duration(c.ImageCheckSecs)*time.Second)
	defer cancel()
	f = b.inspect(limited, c, name)
	f.at = time.Now()
	if done(ctx) {
		return f // whoever asked went away: that says nothing of the registry
	}
	b.mu.Lock()
	if len(b.images) > 1000 {
		clear(b.images)
	}
	b.images[key] = f
	b.mu.Unlock()
	return f
}

const maxManifest = 8 << 20

func inspectImage(ctx context.Context, c Config, name string) (f imageFacts) {
	auth, _, _ := c.logins()
	r := docker.NewResolver(docker.ResolverOptions{Hosts: docker.ConfigureDefaultRegistries(
		docker.WithPlainHTTP(docker.MatchLocalhost),
		docker.WithAuthorizer(docker.NewDockerAuthorizer(docker.WithAuthCreds(func(host string) (string, string, error) {
			if host == "registry-1.docker.io" {
				host = "docker.io"
			}
			return auth[host].Username, auth[host].Password, nil
		}))))})
	name, desc, err := r.Resolve(ctx, name)
	if err != nil {
		return imageFacts{err: err}
	}
	if _, err := cimage.Parse(name); err != nil {
		return imageFacts{err: err}
	}
	fetch, err := r.Fetcher(ctx, name)
	if err != nil {
		return imageFacts{err: err}
	}
	get := func(d ocispec.Descriptor, v any) error {
		rc, err := fetch.Fetch(ctx, d)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(io.LimitReader(rc, maxManifest))
		if err != nil {
			return err
		}
		return json.Unmarshal(b, v)
	}
	if images.IsIndexType(desc.MediaType) {
		var ix ocispec.Index
		if f.err = get(desc, &ix); f.err != nil {
			return f
		}
		found := false
		for _, m := range ix.Manifests {
			if m.Platform == nil || m.Platform.OS != "linux" {
				continue
			}
			if !slices.Contains(f.archs, m.Platform.Architecture) {
				f.archs = append(f.archs, m.Platform.Architecture)
			}
			if !found { // the user is the same on every architecture
				desc, found = m, true
			}
		}
		if !found {
			return imageFacts{err: errors.New("the image has nothing for Linux")}
		}
	}
	var m ocispec.Manifest
	if f.err = get(desc, &m); f.err != nil {
		return f
	}
	var cfg ocispec.Image
	if f.err = get(m.Config, &cfg); f.err != nil {
		return f
	}
	f.user = cfg.Config.User
	if len(f.archs) == 0 && cfg.Architecture != "" {
		f.archs = []string{cfg.Architecture}
	}
	return f
}

// uidOf reads "1000" and "1000:1000"; a name is not ok, because Kubernetes only takes numbers.
func uidOf(user string) (uid int64, gid *int64, ok bool) {
	u, g, both := strings.Cut(user, ":")
	uid, err := strconv.ParseInt(u, 10, 32)
	if err != nil || uid < 0 {
		return 0, nil, false
	}
	if both {
		n, err := strconv.ParseInt(g, 10, 32)
		if err != nil || n < 0 {
			return 0, nil, false
		}
		gid = &n
	}
	return uid, gid, true
}
