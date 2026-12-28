package bk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Image is what the pushed image says about itself.
type Image struct {
	Size         uint64
	Ports        []uint32
	User         string
	StartCommand string
	Platforms    []string
}

// SplitRef splits "host:port/repo/name:tag" into registry, repository and tag
// (or "@digest").
func SplitRef(ref string) (registry, repo, tag string, err error) {
	host, rest, ok := strings.Cut(ref, "/")
	if !ok || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		return "", "", "", fmt.Errorf("image reference %q must start with a registry host (host:port/name:tag)", ref)
	}
	if i := strings.Index(rest, "@"); i >= 0 {
		return host, rest[:i], rest[i:], nil
	}
	repo, tag = rest, "latest"
	if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
		repo, tag = rest[:i], rest[i+1:]
	}
	return host, repo, tag, nil
}

const manifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"

type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
	} `json:"platform"`
	Annotations map[string]string `json:"annotations"`
}

type manifest struct {
	MediaType string       `json:"mediaType"`
	Config    descriptor   `json:"config"`
	Layers    []descriptor `json:"layers"`
	Manifests []descriptor `json:"manifests"`
}

// Inspect reads a pushed image's manifest and config from the registry.
func Inspect(ctx context.Context, registry, repo, digest string, insecure bool) (*Image, error) {
	scheme := "https"
	if insecure {
		scheme = "http"
	}
	base := scheme + "://" + registry + "/v2/" + repo
	client := &http.Client{Timeout: 30 * time.Second}
	get := func(path, accept string, v any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Accept", accept)
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = res.Body.Close() }()
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("GET %s: %s", path, res.Status)
		}
		return json.NewDecoder(io.LimitReader(res.Body, 16<<20)).Decode(v)
	}
	var m manifest
	if err := get("/manifests/"+digest, manifestAccept, &m); err != nil {
		return nil, fmt.Errorf("read the pushed image from %s: %w", registry, err)
	}
	img := &Image{}
	if len(m.Manifests) > 0 { // an index: one manifest per platform (attestations carry no platform)
		var first *manifest
		for _, d := range m.Manifests {
			if d.Platform == nil || d.Platform.OS == "unknown" {
				continue
			}
			var pm manifest
			if err := get("/manifests/"+d.Digest, manifestAccept, &pm); err != nil {
				return nil, err
			}
			img.Platforms = append(img.Platforms, d.Platform.OS+"/"+d.Platform.Architecture)
			img.Size += uint64(d.Size + pm.Config.Size + layerBytes(pm.Layers)) //nolint:gosec // sizes are non-negative
			if first == nil {
				first = &pm
			}
		}
		if first == nil {
			return img, nil
		}
		m = *first
	} else {
		img.Size = uint64(m.Config.Size + layerBytes(m.Layers)) //nolint:gosec // sizes are non-negative
	}
	var cfg struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Config       struct {
			User         string              `json:"User"`
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
			Entrypoint   []string            `json:"Entrypoint"`
			Cmd          []string            `json:"Cmd"`
		} `json:"config"`
	}
	if err := get("/blobs/"+m.Config.Digest, "*/*", &cfg); err != nil {
		return nil, fmt.Errorf("read the pushed image's config: %w", err)
	}
	if len(img.Platforms) == 0 && cfg.OS != "" {
		img.Platforms = []string{cfg.OS + "/" + cfg.Architecture}
	}
	img.User = cfg.Config.User
	for p := range cfg.Config.ExposedPorts {
		n, _, _ := strings.Cut(p, "/")
		if v, err := strconv.ParseUint(n, 10, 16); err == nil {
			img.Ports = append(img.Ports, uint32(v))
		}
	}
	sort.Slice(img.Ports, func(i, j int) bool { return img.Ports[i] < img.Ports[j] })
	img.StartCommand = shellJoin(append(append([]string{}, cfg.Config.Entrypoint...), cfg.Config.Cmd...))
	return img, nil
}

func layerBytes(ls []descriptor) int64 {
	var n int64
	for _, l := range ls {
		n += l.Size
	}
	return n
}

func shellJoin(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\$`;&|<>(){}*?!#~") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}
