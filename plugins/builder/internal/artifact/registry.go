// Package artifact turns a CI artifact into an image without BuildKit: safe
// extraction, an ELF check, and an OCI image assembled on a base image and
// pushed through the distribution API. b/gh uses it today; b/gl and b/fj
// (docs/17) share it.
package artifact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Media types of Docker's image format, which registries still serve for most bases.
const (
	DockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	DockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	DockerConfig       = "application/vnd.docker.container.image.v1+json"
	DockerLayerGzip    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
)

const manifestAccept = ocispec.MediaTypeImageIndex + ", " + ocispec.MediaTypeImageManifest + ", " + DockerManifestList + ", " + DockerManifest

// ErrNotFound is returned (wrapped) when a registry answers 404.
var ErrNotFound = errors.New("not found")

// Repo is one repository on one registry host.
type Repo struct{ Host, Name string }

func (r Repo) String() string { return r.Host + "/" + r.Name }

// Registry is a small distribution-API client: anonymous or Basic auth with
// Bearer token challenges answered, one token per repository and access.
type Registry struct {
	HTTP     *http.Client
	Insecure func(host string) bool                // plain HTTP for this host
	Creds    func(host string) (user, pass string) // nil or empty: anonymous
	UA       string

	mu     sync.Mutex
	tokens map[string]string // host repo access → Authorization value
}

func (r *Registry) base(repo Repo) string {
	scheme := "https"
	if r.Insecure != nil && r.Insecure(repo.Host) {
		scheme = "http"
	}
	return scheme + "://" + repo.Host + "/v2/" + repo.Name
}

func (r *Registry) creds(host string) (string, string) {
	if r.Creds == nil {
		return "", ""
	}
	return r.Creds(host)
}

func tokenKey(repo Repo, push bool) string { return repo.String() + " " + strconv.FormatBool(push) }

// do sends a request with the cached authorization. A body-less request that
// gets a 401 answers the challenge and is sent again once.
func (r *Registry) do(ctx context.Context, method, u string, repo Repo, push bool, hdr http.Header, body io.Reader, size int64) (*http.Response, error) {
	send := func() (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, u, body)
		if err != nil {
			return nil, err
		}
		for k, v := range hdr {
			req.Header[k] = v
		}
		if body != nil {
			req.ContentLength = size
		}
		if r.UA != "" {
			req.Header.Set("User-Agent", r.UA)
		}
		r.mu.Lock()
		auth := r.tokens[tokenKey(repo, push)]
		r.mu.Unlock()
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		return r.HTTP.Do(req)
	}
	res, err := send()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w. Check that the registry is running and reachable from this host", method, repo.Host, err)
	}
	if res.StatusCode != http.StatusUnauthorized || body != nil {
		return res, nil
	}
	challenge := res.Header.Get("WWW-Authenticate")
	drain(res)
	auth, err := r.answer(ctx, repo, push, challenge)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.tokens == nil {
		r.tokens = map[string]string{}
	}
	r.tokens[tokenKey(repo, push)] = auth
	r.mu.Unlock()
	return send()
}

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// answer turns a WWW-Authenticate challenge into an Authorization value.
func (r *Registry) answer(ctx context.Context, repo Repo, push bool, challenge string) (string, error) {
	user, pass := r.creds(repo.Host)
	scheme, _, _ := strings.Cut(challenge, " ")
	switch strings.ToLower(scheme) {
	case "basic":
		if user == "" {
			return "", fmt.Errorf("%s needs a username and password: set registryUsername and registryPassword in the builder's settings", repo.Host)
		}
		req, _ := http.NewRequest(http.MethodGet, "/", nil)
		req.SetBasicAuth(user, pass)
		return req.Header.Get("Authorization"), nil
	case "bearer":
	default:
		return "", fmt.Errorf("%s refused access to %s and sent no usable challenge (%q)", repo.Host, repo.Name, challenge)
	}
	p := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(challenge, -1) {
		p[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(p["realm"])
	if err != nil || (realm.Scheme != "https" && realm.Scheme != "http") {
		return "", fmt.Errorf("%s sent a token challenge with an unusable realm %q", repo.Host, p["realm"])
	}
	q := realm.Query()
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	access := "pull"
	if push {
		access = "pull,push"
	}
	q.Set("scope", "repository:"+repo.Name+":"+access)
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	if user != "" {
		req.SetBasicAuth(user, pass)
	}
	res, err := r.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("get a registry token from %s: %w", realm.Host, err)
	}
	defer drain(res)
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the token service %s refused access to %s (%s): the image may be private or the name misspelled", realm.Host, repo.Name, res.Status)
	}
	var tok struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&tok); err != nil {
		return "", fmt.Errorf("read the token from %s: %w", realm.Host, err)
	}
	if tok.Token == "" {
		tok.Token = tok.AccessToken
	}
	if tok.Token == "" {
		return "", fmt.Errorf("the token service %s sent an empty token", realm.Host)
	}
	return "Bearer " + tok.Token, nil
}

func drain(res *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	_ = res.Body.Close()
}

// statusErr reads a registry error answer.
func statusErr(what string, res *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
	msg := strings.TrimSpace(string(b))
	var e struct {
		Errors []struct{ Code, Message string } `json:"errors"`
	}
	if json.Unmarshal(b, &e) == nil && len(e.Errors) > 0 {
		msg = e.Errors[0].Code + ": " + e.Errors[0].Message
	}
	err := fmt.Errorf("%s: %s %s", what, res.Status, msg)
	if res.StatusCode == http.StatusNotFound {
		err = fmt.Errorf("%w (%w)", err, ErrNotFound)
	}
	return err
}

// Manifest fetches a manifest or index by tag or digest.
func (r *Registry) Manifest(ctx context.Context, repo Repo, ref string) (body []byte, mediaType string, err error) {
	res, err := r.do(ctx, http.MethodGet, r.base(repo)+"/manifests/"+ref, repo, false, http.Header{"Accept": {manifestAccept}}, nil, 0)
	if err != nil {
		return nil, "", err
	}
	defer drain(res)
	if res.StatusCode != http.StatusOK {
		return nil, "", statusErr("get manifest "+repo.String()+":"+ref, res)
	}
	body, err = io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return nil, "", err
	}
	mediaType = res.Header.Get("Content-Type")
	var probe struct {
		MediaType string `json:"mediaType"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.MediaType != "" {
		mediaType = probe.MediaType
	}
	if d, err := digest.Parse(ref); err == nil && d.Validate() == nil && digest.FromBytes(body) != d {
		return nil, "", fmt.Errorf("the manifest %s from %s does not match its digest", ref, repo)
	}
	return body, mediaType, nil
}

// Platform is "os/arch[/variant]".
type Platform struct{ OS, Arch, Variant string }

// ParsePlatform reads "linux/arm64/v8".
func ParsePlatform(s string) Platform {
	parts := strings.SplitN(s, "/", 3)
	p := Platform{OS: "linux", Arch: parts[0]}
	if len(parts) > 1 {
		p.OS, p.Arch = parts[0], parts[1]
	}
	if len(parts) > 2 {
		p.Variant = parts[2]
	}
	return p
}

func (p Platform) String() string {
	s := p.OS + "/" + p.Arch
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}

func (p Platform) matches(o *ocispec.Platform) bool {
	return o != nil && o.OS == p.OS && o.Architecture == p.Arch && (p.Variant == "" || o.Variant == "" || o.Variant == p.Variant)
}

func isIndex(mt string) bool { return mt == ocispec.MediaTypeImageIndex || mt == DockerManifestList }

// ResolvePlatform fetches ref's manifest for one platform, walking an index.
func (r *Registry) ResolvePlatform(ctx context.Context, repo Repo, ref string, p Platform) (*ocispec.Manifest, string, error) {
	body, mt, err := r.Manifest(ctx, repo, ref)
	if err != nil {
		return nil, "", err
	}
	if isIndex(mt) {
		var idx ocispec.Index
		if err := json.Unmarshal(body, &idx); err != nil {
			return nil, "", fmt.Errorf("read the index of %s:%s: %w", repo, ref, err)
		}
		var have []string
		var pick *ocispec.Descriptor
		for i, d := range idx.Manifests {
			if d.Platform == nil || d.Platform.OS == "unknown" {
				continue
			}
			have = append(have, d.Platform.OS+"/"+d.Platform.Architecture)
			if pick == nil && p.matches(d.Platform) {
				pick = &idx.Manifests[i]
			}
		}
		if pick == nil {
			return nil, "", fmt.Errorf("%s:%s has no %s image (it has %s): choose a base image built for %s with the baseImage setting", repo, ref, p, strings.Join(have, ", "), p)
		}
		if body, mt, err = r.Manifest(ctx, repo, pick.Digest.String()); err != nil {
			return nil, "", err
		}
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, "", fmt.Errorf("read the manifest of %s:%s: %w", repo, ref, err)
	}
	if mt == "" {
		mt = ocispec.MediaTypeImageManifest
	}
	return &m, mt, nil
}

// Blob opens a blob for reading.
func (r *Registry) Blob(ctx context.Context, repo Repo, d digest.Digest) (io.ReadCloser, error) {
	res, err := r.do(ctx, http.MethodGet, r.base(repo)+"/blobs/"+d.String(), repo, false, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		defer drain(res)
		return nil, statusErr("get blob "+d.String()+" from "+repo.String(), res)
	}
	return res.Body, nil
}

// BlobJSON reads a small JSON blob (a config) and checks its digest.
func (r *Registry) BlobJSON(ctx context.Context, repo Repo, d digest.Digest, v any) error {
	rc, err := r.Blob(ctx, repo, d)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(io.LimitReader(rc, 8<<20))
	if err != nil {
		return err
	}
	if digest.FromBytes(b) != d {
		return fmt.Errorf("blob %s from %s does not match its digest", d, repo)
	}
	return json.Unmarshal(b, v)
}

// HasBlob reports whether repo already holds a blob.
func (r *Registry) HasBlob(ctx context.Context, repo Repo, d digest.Digest) bool {
	res, err := r.do(ctx, http.MethodHead, r.base(repo)+"/blobs/"+d.String(), repo, true, nil, nil, 0)
	if err != nil {
		return false
	}
	drain(res)
	return res.StatusCode == http.StatusOK
}

// startUpload opens an upload session; with from set it first asks for a
// cross-repository mount. mounted true: the blob is already there.
func (r *Registry) startUpload(ctx context.Context, repo Repo, d digest.Digest, from string) (mounted bool, location string, err error) {
	u := r.base(repo) + "/blobs/uploads/"
	if from != "" {
		u += "?" + url.Values{"mount": {d.String()}, "from": {from}}.Encode()
	}
	res, err := r.do(ctx, http.MethodPost, u, repo, true, nil, nil, 0)
	if err != nil {
		return false, "", err
	}
	defer drain(res)
	switch res.StatusCode {
	case http.StatusCreated:
		return true, "", nil
	case http.StatusAccepted:
	default:
		return false, "", statusErr("start an upload to "+repo.String(), res)
	}
	loc, err := res.Request.URL.Parse(res.Header.Get("Location"))
	if err != nil || res.Header.Get("Location") == "" {
		return false, "", fmt.Errorf("%s started an upload without a usable Location", repo.Host)
	}
	return false, loc.String(), nil
}

// PutBlob uploads a blob in one request unless the repository has it.
func (r *Registry) PutBlob(ctx context.Context, repo Repo, d digest.Digest, size int64, body io.Reader) error {
	if r.HasBlob(ctx, repo, d) {
		return nil
	}
	_, loc, err := r.startUpload(ctx, repo, d, "")
	if err != nil {
		return err
	}
	return r.finishUpload(ctx, repo, loc, d, size, body)
}

func (r *Registry) finishUpload(ctx context.Context, repo Repo, loc string, d digest.Digest, size int64, body io.Reader) error {
	u, err := url.Parse(loc)
	if err != nil {
		return err
	}
	q := u.Query()
	q.Set("digest", d.String())
	u.RawQuery = q.Encode()
	res, err := r.do(ctx, http.MethodPut, u.String(), repo, true, http.Header{"Content-Type": {"application/octet-stream"}}, body, size)
	if err != nil {
		return err
	}
	defer drain(res)
	if res.StatusCode != http.StatusCreated {
		return statusErr("upload blob "+d.String()+" to "+repo.String(), res)
	}
	return nil
}

// CopyBlob makes a blob of src available in dst: a cross-repository mount
// when both are on one registry (no bytes move), else a streamed copy.
// mounted reports which happened.
func (r *Registry) CopyBlob(ctx context.Context, src, dst Repo, d ocispec.Descriptor) (mounted bool, err error) {
	from := ""
	if src.Host == dst.Host {
		from = src.Name
	} else if r.HasBlob(ctx, dst, d.Digest) {
		return false, nil
	}
	mounted, loc, err := r.startUpload(ctx, dst, d.Digest, from)
	if err != nil || mounted {
		return mounted, err
	}
	rc, err := r.Blob(ctx, src, d.Digest)
	if err != nil {
		return false, err
	}
	defer func() { _ = rc.Close() }()
	return false, r.finishUpload(ctx, dst, loc, d.Digest, d.Size, rc)
}

// PutManifest pushes a manifest under tag and returns its digest.
func (r *Registry) PutManifest(ctx context.Context, repo Repo, tag, mediaType string, body []byte) (digest.Digest, error) {
	res, err := r.do(ctx, http.MethodPut, r.base(repo)+"/manifests/"+tag, repo, true, http.Header{"Content-Type": {mediaType}}, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return "", err
	}
	defer drain(res)
	if res.StatusCode != http.StatusCreated {
		return "", statusErr("push the manifest to "+repo.String()+":"+tag, res)
	}
	return digest.FromBytes(body), nil
}

// ParseRef splits an image reference as Docker reads it: "debian:12" is
// docker.io/library/debian:12. The tag is "latest" when none is given; a
// digest reference keeps "@sha256:…" out of the tag and returns it as ref.
func ParseRef(s string) (host, name, ref string, err error) {
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return "", "", "", fmt.Errorf("image reference %q is not valid", s)
	}
	rest := s
	host = "docker.io"
	if h, r, ok := strings.Cut(s, "/"); ok && (strings.ContainsAny(h, ".:") || h == "localhost") {
		host, rest = h, r
	}
	if i := strings.Index(rest, "@"); i >= 0 {
		name, ref = rest[:i], rest[i+1:]
		if _, err := digest.Parse(ref); err != nil {
			return "", "", "", fmt.Errorf("image reference %q has a bad digest: %w", s, err)
		}
	} else {
		name, ref = rest, "latest"
		if i := strings.LastIndex(rest, ":"); i > strings.LastIndex(rest, "/") {
			name, ref = rest[:i], rest[i+1:]
		}
	}
	if host == "docker.io" && !strings.Contains(name, "/") {
		name = "library/" + name
	}
	if name == "" || ref == "" || name != strings.ToLower(name) {
		return "", "", "", fmt.Errorf("image reference %q is not valid (names are lowercase: host/name:tag)", s)
	}
	return host, name, ref, nil
}

// APIHost is where a registry's API answers: Docker Hub's is not docker.io.
func APIHost(host string) string {
	if host == "docker.io" || host == "index.docker.io" {
		return "registry-1.docker.io"
	}
	return host
}
