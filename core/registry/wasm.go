package registry

// WebAssembly components as OCI artifacts (D123): one manifest with one
// application/wasm layer, the layout of the CNCF TAG Runtime
// (https://tag-runtime.cncf.io/wgs/wasm/deliverables/wasm-oci-artifact/) that
// `wkg oci push` writes and containerd, Spin and wasmCloud read. Reading also
// takes Spin's older layer type and what `oras push app.wasm:application/wasm`
// makes: the layer decides, whatever the config's type is.
//
// What is stored is always Kild's own manifest around the bytes, also for a
// pulled artifact: the same component is then one revision however often and
// from wherever it comes, and nothing else of a foreign manifest (a subject,
// annotations) reaches the repository. Wasm.Source keeps the upstream's digest.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

const (
	mtWasmConfig = "application/vnd.wasm.config.v0+json"
	mtWasm       = "application/wasm"
	mtWasmOld    = "application/vnd.wasm.content.layer.v1+wasm"         // Spin, wasm-to-oci
	mtSpinApp    = "application/vnd.fermyon.spin.application.v1+config" // the layer that makes an artifact a Spin application
	titleKey     = "org.opencontainers.image.title"                     // the file name, where wkg and oras put it
	loopHeader   = "Kild-Registry-Loop"                                 // carries Registry.self on PullWasm's requests
	wasmMagic    = "\x00asm"
	elfMagic     = "\x7fELF"
)

// Wasm is a WebAssembly component stored as an OCI artifact: one manifest with one layer.
type Wasm struct {
	Digest   string // of the component's bytes, "sha256:..."
	Size     int64
	Manifest string // the artifact's manifest digest: what names it in a repository
	Title    string // org.opencontainers.image.title: the file's name; may be empty
	Source   string // PullWasm: the reference pinned to what it pointed at, "ghcr.io/o/app@sha256:..."
}

// ErrNotWasm wraps why bytes are not a component a runner can take.
var ErrNotWasm = errors.New("not a WebAssembly component")

// PushWasm stores the component body in repo. max bounds its size (ErrTooLarge).
// native are the digests of precompiled components (.cwasm) an admin trusts;
// any other one is refused, since it is native code.
func (r *Registry) PushWasm(ctx context.Context, repo string, body io.Reader, max int64, title string, native ...string) (Wasm, error) {
	return r.storeWasm(ctx, repo, body, max, title, "", native)
}

// OpenWasm opens the component of artifact manifest in repo; the caller closes it.
// Being used again counts as new for registry.retention.keep.
func (r *Registry) OpenWasm(_ context.Context, repo, manifest string) (Wasm, io.ReadCloser, error) {
	if err := checkRepo(repo); err != nil {
		return Wasm{}, nil, err
	}
	gone := fmt.Errorf("the component %s is not in %s of Kild's registry: it was removed because newer ones took its place, or never uploaded; upload or pull it again, and raise registry.retention.keep to keep more of them: %w", manifest, repo, ErrNotFound)
	d, err := r.resolve(repo, manifest)
	if errors.Is(err, ErrNotFound) {
		return Wasm{}, nil, gone
	} else if err != nil {
		return Wasm{}, nil, err
	}
	hx, _ := parseDigest(d.Digest) // resolve checked it
	touch(r.linkPath(repo, kManifests, hx))
	m, err := r.readManifest(hx)
	if err != nil {
		return Wasm{}, nil, r.diskErr("read manifest", err)
	}
	layer, err := wasmLayer(m)
	if err != nil {
		return Wasm{}, nil, fmt.Errorf("%s in %s: %w; upload the .wasm file again", manifest, repo, err)
	}
	lhx, err := parseDigest(layer.Digest)
	if err != nil {
		return Wasm{}, nil, err
	}
	if !r.hasBlob(repo, lhx) {
		return Wasm{}, nil, gone
	}
	f, err := os.Open(r.blobPath(lhx))
	if errors.Is(err, os.ErrNotExist) {
		return Wasm{}, nil, gone
	} else if err != nil {
		return Wasm{}, nil, r.diskErr("open the component", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close() // read-only
		return Wasm{}, nil, r.diskErr("open the component", err)
	}
	return Wasm{Digest: layer.Digest, Size: st.Size(), Manifest: d.Digest, Title: fileName(layer.Annotations[titleKey])}, f, nil
}

func checkRepo(repo string) error {
	if !validName(repo) {
		return errf(400, "NAME_INVALID", "%q is not a valid repository name (lowercase letters, digits and . _ - separators, / between components)", repo)
	}
	return nil
}

// storeWasm streams body into the blob store, checking its first bytes before
// anything is written, and links it in repo as an artifact. want is the digest
// the bytes must have; empty: any.
func (r *Registry) storeWasm(ctx context.Context, repo string, body io.Reader, limit int64, title, want string, native []string) (Wasm, error) {
	if err := checkRepo(repo); err != nil {
		return Wasm{}, err
	}
	src := &capped{ctx: ctx, r: body, limit: limit, left: max(limit, 0)}
	head := make([]byte, 8)
	n, _ := io.ReadFull(src, head) // src.err says why reading failed; a short file is componentKind's to explain
	if src.err != nil {
		return Wasm{}, src.failure()
	}
	precompiled := bytes.HasPrefix(head, []byte(elfMagic)) && len(native) > 0 // its digest decides, below
	if err := componentKind(head[:n]); err != nil && !precompiled {
		return Wasm{}, err
	}
	u, err := r.newUpload(repo)
	if err != nil {
		return Wasm{}, err
	}
	defer u.mu.Unlock()
	if err := r.appendChunk(u, io.MultiReader(bytes.NewReader(head), src), -1); err != nil {
		r.dropUpload(u)
		var re *regErr
		if src.err != nil {
			err = src.failure()
		} else if errors.As(err, &re) { // reading went well, so writing failed
			err = r.diskErr("store the component", re.cause)
		}
		return Wasm{}, err
	}
	hx := hex.EncodeToString(u.h.Sum(nil))
	w := Wasm{Digest: "sha256:" + hx, Size: u.size, Title: fileName(title)}
	if want != "" && want != w.Digest {
		r.dropUpload(u)
		return Wasm{}, fmt.Errorf("the registry sent bytes with digest %s for the layer %s, so nothing was stored: they were damaged or replaced on the way; try again, and push the artifact again if it keeps failing", w.Digest, want)
	}
	if precompiled && !slices.Contains(native, w.Digest) {
		r.dropUpload(u)
		return Wasm{}, fmt.Errorf("%w: it is a precompiled .cwasm that no admin trusts (%s): native code runs outside the sandbox and could take over this server's functions; upload the .wasm file it was compiled from, or have an admin add that digest to functions.wasm.allow_precompiled", ErrNotWasm, w.Digest)
	}
	if err := r.commit(u, hx); err != nil {
		r.dropUpload(u)
		return Wasm{}, err
	}

	// created is required by the readers (oci-wasm) and would make the same
	// component a new artifact at every upload, so it is the epoch, as
	// reproducible image builds do. component is required for a component.
	// shortcut: its imports and exports stay empty, fill them when something
	// other than the runner (which reads the component itself) needs them.
	cfg, err := json.Marshal(map[string]any{
		"created": "1970-01-01T00:00:00Z", "architecture": "wasm", "os": "wasip2",
		"layerDigests": []string{w.Digest},
		"component":    map[string]any{"exports": []string{}, "imports": []string{}},
	})
	if err != nil {
		return Wasm{}, err
	}
	layer := descriptor{MediaType: mtWasm, Digest: w.Digest, Size: w.Size}
	if w.Title != "" {
		layer.Annotations = map[string]string{titleKey: w.Title}
	}
	sum := sha256.Sum256(cfg)
	chx := hex.EncodeToString(sum[:])
	mf, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": mtOCIManifest,
		"config": descriptor{MediaType: mtWasmConfig, Digest: "sha256:" + chx, Size: int64(len(cfg))},
		"layers": []descriptor{layer},
	})
	if err != nil {
		return Wasm{}, err
	}
	// A collection between these steps leaves the new blobs alone (registry.gc.grace).
	r.content.RLock()
	if err = writeOnce(r.blobPath(chx), cfg); err == nil {
		err = r.linkBlob(repo, chx)
	}
	r.content.RUnlock()
	if err != nil {
		return Wasm{}, r.diskErr("store the component's config", err)
	}
	sum = sha256.Sum256(mf)
	w.Manifest = "sha256:" + hex.EncodeToString(sum[:])
	_, err = r.storeManifest(repo, w.Manifest, mtOCIManifest, mf, nil)
	return w, err
}

// fileName is title as a plain file name: it comes from a client or a foreign
// manifest and ends up in lists, logs and headers.
func fileName(title string) string {
	t := strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return -1
	}, title)
	t = path.Base(strings.ReplaceAll(t, `\`, "/"))
	if t == "." || t == "/" || len(t) > 255 {
		return ""
	}
	return t
}

// capped reads at most limit bytes of r and stops when ctx ends. err is why
// it failed (nil at a normal end), which appendChunk's error does not keep.
type capped struct {
	ctx         context.Context
	r           io.Reader
	limit, left int64
	err         error
}

func (c *capped) Read(p []byte) (int, error) {
	if c.err = c.ctx.Err(); c.err != nil {
		return 0, c.err
	}
	if int64(len(p))-1 > c.left {
		p = p[:c.left+1] // the one byte too many is enough to know
	}
	n, err := c.r.Read(p)
	if c.left -= int64(n); c.left < 0 {
		err = ErrTooLarge
	}
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return n, err
}

func (c *capped) failure() error {
	if errors.Is(c.err, ErrTooLarge) {
		return fmt.Errorf("%w: the component is larger than %d bytes", ErrTooLarge, c.limit)
	}
	return fmt.Errorf("the component did not arrive completely, so nothing was stored; try again: %w", c.err)
}

// componentKind says from a file's first 8 bytes whether it is a component
// (https://github.com/WebAssembly/component-model/blob/main/design/mvp/Binary.md:
// magic, a 16-bit version, a 16-bit layer that is 0 for core modules and 1 for
// components), or what it is instead.
func componentKind(head []byte) error {
	no := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrNotWasm, fmt.Sprintf(format, a...))
	}
	is := func(magic string) bool { return bytes.HasPrefix(head, []byte(magic)) }
	switch {
	case len(head) == 0:
		return no("the file is empty; build the component again and upload its .wasm file")
	case is(elfMagic):
		return no("it is an ELF file, which is what a precompiled .cwasm is: native code Kild cannot check, and it would run outside the sandbox; upload the .wasm file it was compiled from, Kild compiles it itself (an admin can trust single files by digest: functions.wasm.allow_precompiled)")
	case is("\x1f\x8b"):
		return no("it is gzip-compressed; unpack it first (`gunzip app.wasm.gz`) and upload the .wasm file")
	case is("PK\x03\x04"), is("PK\x05\x06"):
		return no("it is a zip archive; unpack it first and upload the .wasm file inside")
	case !is(wasmMagic) && !bytes.ContainsFunc(head, func(c rune) bool { return c < ' ' && !unicode.IsSpace(c) || c == unicode.ReplacementChar }):
		return no("it is text, such as a .wat source or an error page saved in place of the file; turn a .wat into a binary with `wasm-tools parse app.wat -o app.wasm`")
	case len(head) < 8:
		return no("the file has only %d bytes, so it was cut short; build or copy it again", len(head))
	case !is(wasmMagic):
		return no("it does not start like a WebAssembly file; upload the .wasm file your build wrote")
	}
	version, layer := binary.LittleEndian.Uint16(head[4:]), binary.LittleEndian.Uint16(head[6:])
	switch {
	case version == 0x0d && layer == 1:
		return nil
	case version == 1 && layer == 0:
		return no("it is a core module; build a component instead: in Rust with `cargo build --release --target wasm32-wasip2`, or turn this module into one with `wasm-tools component new app.wasm -o component.wasm` (a wasm32-wasip1 module also needs `--adapt wasi_snapshot_preview1.reactor.wasm`)")
	}
	return no("it was built with a newer or older toolchain than Kild knows (format version %d, layer %d; Kild takes version 13, layer 1); update the toolchain and Kild, then build it again", version, layer)
}

// wasmLayer is the one layer of a component's manifest; for any other
// manifest the error says what it is.
func wasmLayer(m *manifest) (descriptor, error) {
	no := func(format string, a ...any) (descriptor, error) {
		return descriptor{}, fmt.Errorf("%w: %s", ErrNotWasm, fmt.Sprintf(format, a...))
	}
	var types []string
	for _, l := range m.Layers {
		types = append(types, l.MediaType)
	}
	all := strings.Join(types, ", ")
	switch {
	case len(m.Manifests) > 0:
		return no("it is an index of other manifests")
	case len(types) == 0:
		return no("it has no layer")
	case slices.Contains(types, mtSpinApp):
		return no("it is a Spin application; push its component alone, the .wasm file `spin build` writes")
	case strings.Contains(all, ".tar"):
		return no("it is a container image, or a file pushed without its type (layer type %s)", all)
	case len(types) > 1:
		return no("it has %d layers (%s) and a component is exactly one; join components into one file first (`wac plug app.wasm --plug dependency.wasm -o joined.wasm`)", len(types), all)
	case all == mtWasm, all == mtWasmOld:
		return m.Layers[0], nil
	case strings.Contains(all, "gzip"), strings.Contains(all, "zstd"):
		return no("its layer is compressed (%s); registries take the .wasm file as it is", all)
	}
	return no("its layer has the type %q, not %s", all, mtWasm)
}

// ---- pulling from another registry ----

// refusal is an address or server PullWasm does not read from, and why.
type refusal string

func (e refusal) Error() string { return string(e) }

const refusalFix = "push the artifact to a registry such as ghcr.io, or upload the .wasm file"

var refHostRe = regexp.MustCompile(`^([a-zA-Z0-9.-]+|\[[0-9a-fA-F:]+\])(:[0-9]+)?$`)

// PullWasm copies the artifact ref names (ghcr.io/owner/app:1.2, or with @sha256:...) into repo.
//
// ref comes from a project member, so it may not make this server read what
// they cannot: its own registry (which holds other projects' code) or an
// address only this host reaches. Registries on the private network are fine,
// as for the package's other remote reads (images, tags).
func (r *Registry) PullWasm(ctx context.Context, ref, repo string, max int64, native ...string) (Wasm, error) {
	if err := checkRepo(repo); err != nil {
		return Wasm{}, err
	}
	var w Wasm
	err := r.remoteWasm(ctx, ref, max, func(layer descriptor, source, title string, body io.Reader) (err error) {
		w, err = r.storeWasm(ctx, repo, body, max, title, layer.Digest, native)
		w.Source = source
		return err
	})
	if err != nil {
		return Wasm{}, err
	}
	return w, nil
}

// ReadWasm gives the component at ref to read without keeping it: the preview
// of an import looks at what it needs. The size is checked before read is
// called; that it has the digest is not, so nothing read here may be run.
func (r *Registry) ReadWasm(ctx context.Context, ref string, max int64, read func(digest string, _ io.Reader) error) error {
	return r.remoteWasm(ctx, ref, max, func(layer descriptor, _, _ string, body io.Reader) error {
		return read(layer.Digest, io.LimitReader(body, max))
	})
}

// remoteWasm finds the component at ref in its registry and gives it to take.
func (r *Registry) remoteWasm(ctx context.Context, ref string, max int64, take func(layer descriptor, source, title string, body io.Reader) error) error {
	ref = strings.TrimSpace(ref)
	up, urepo, tag := r.remoteUpstream(ref)
	at := tag
	_, dg, pinned := strings.Cut(ref, "@")
	if pinned {
		at = dg
	}
	if !refHostRe.MatchString(up.Name) || !validName(urepo) || !tagRe.MatchString(tag) || pinned && !digestRe.MatchString(dg) {
		return fmt.Errorf("%q is not an artifact reference: write it like ghcr.io/owner/app:1.2 or ghcr.io/owner/app@sha256:<64 hex digits>, without https:// or oci:// in front", ref)
	}
	client, done := r.guardedClient()
	defer done()
	up.client = client
	err := r.pullWasm(ctx, up, urepo, tag, at, max, take)
	var no refusal
	if errors.As(err, &no) {
		err = no // the transport's "cannot reach" around it would send the user looking at the network
	}
	if err != nil {
		return fmt.Errorf("pulling %s: %w", ref, err)
	}
	return nil
}

func (r *Registry) pullWasm(ctx context.Context, up Upstream, urepo, tag, at string, limit int64, take func(layer descriptor, source, title string, body io.Reader) error) error {
	if h := hostPort(up.URL); h == RefHost(r.cfg) || h == r.Addr() {
		return refusal(up.Name + " is Kild's own registry, which holds other projects' code; " + refusalFix)
	}
	name := up.Name + "/" + urepo
	how := fmt.Sprintf("push the .wasm file itself: `wkg oci push %s:%s app.wasm`, or `oras push %s:%s app.wasm:%s`", name, tag, name, tag, mtWasm)
	top, body, _, err := r.fetchManifest(ctx, up, urepo, at, "")
	if err != nil {
		return err
	}
	type entry struct {
		Digest   string `json:"digest"`
		Platform struct {
			Architecture string `json:"architecture"`
		} `json:"platform"`
	}
	var idx struct {
		Manifests []entry `json:"manifests"`
	}
	if json.Unmarshal(body, &idx) == nil && len(idx.Manifests) > 0 { // not JSON: the next Unmarshal says so
		i := slices.IndexFunc(idx.Manifests, func(e entry) bool { return e.Platform.Architecture == "wasm" })
		if len(idx.Manifests) == 1 {
			i = 0
		}
		if i < 0 {
			return fmt.Errorf("%w: it is a multi-platform image with no entry for the architecture wasm; %s", ErrNotWasm, how)
		}
		if _, err := parseDigest(idx.Manifests[i].Digest); err != nil {
			return err
		}
		if _, body, _, err = r.fetchManifest(ctx, up, urepo, idx.Manifests[i].Digest, ""); err != nil {
			return err
		}
	}
	var m manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return fmt.Errorf("%s answered with something that is not a manifest (%w); check that it is a container registry", up.URL, err)
	}
	layer, err := wasmLayer(&m)
	if err != nil {
		return fmt.Errorf("%w; %s", err, how)
	}
	if _, err := parseDigest(layer.Digest); err != nil {
		return err
	}
	if layer.Size > limit {
		return fmt.Errorf("%w: the component has %d bytes, more than %d", ErrTooLarge, layer.Size, limit)
	}
	res, err := r.upstream(ctx, up, http.MethodGet, urepo, "/blobs/"+layer.Digest, nil)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }() // read below
	if res.StatusCode != http.StatusOK {
		return upstreamErr(up, urepo, layer.Digest, res)
	}
	title := layer.Annotations[titleKey]
	if title == "" {
		title = m.Annotations[titleKey]
	}
	return take(layer, name+"@"+top, title, res.Body)
}

// hostPort is a base URL's host with its port, as the transport dials it.
func hostPort(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return net.JoinHostPort(u.Hostname(), port)
}

// guardedClient is the HTTP client for references project members write. The
// address is checked when connecting, after DNS and at every redirect (blobs
// usually live on a CDN), as core/webhooks/outbound does; its own client does
// not fit, since it follows no redirect and cuts a long download short. The
// hosts of registry.mirror.upstreams are the admin's choice and always
// allowed. No proxy from the environment is used: it would hide the address.
func (r *Registry) guardedClient() (_ *http.Client, done func()) {
	admins := map[string]bool{}
	ups, _ := Upstreams(r.cfg)
	for _, u := range ups {
		admins[hostPort(u.URL)] = true
	}
	timeout := setMirrorTimeout.Get(r.cfg, config.Instance)
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.ResponseHeaderTimeout = timeout
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: timeout}
		if !admins[addr] {
			d.Control = func(_, address string, _ syscall.RawConn) error {
				ap, err := netip.ParseAddrPort(address)
				if err != nil {
					return err
				}
				if blockedForRefs(ap.Addr()) {
					return refusal(fmt.Sprintf("%s is at %s, a private, link-local, cloud metadata or other reserved address, which an artifact reference may not reach; %s. If it is a registry you run, an admin can allow it by adding it to registry.mirror.upstreams", addr, ap.Addr(), refusalFix))
				}
				return nil
			}
		}
		return d.DialContext(ctx, network, addr)
	}
	return &http.Client{
		Transport:     loopGuard{tr, r.self},
		CheckRedirect: redirectWithoutLogin,
	}, tr.CloseIdleConnections
}

func redirectWithoutLogin(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 { // net/http's own limit, which setting CheckRedirect turns off
		return errors.New("stopped after 10 redirects")
	}
	// net/http keeps Authorization for another port and for a subdomain.
	if first := via[0].URL; req.URL.Host != first.Host || req.URL.Scheme != first.Scheme {
		req.Header.Del("Authorization")
	}
	return nil
}

// loopGuard finds out that a request came back to this server's own registry,
// which a name, a NAT or a proxy in front can hide from the address check:
// Registry.Handler answers loopHeader with its own id.
type loopGuard struct {
	next http.RoundTripper
	id   string
}

func (g loopGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(loopHeader, g.id)
	res, err := g.next.RoundTrip(req)
	if err == nil && res.Header.Get(loopHeader) == g.id {
		_ = res.Body.Close() // refused, nothing to read
		return nil, refusal(req.URL.Host + " leads to Kild's own registry, which holds other projects' code; " + refusalFix)
	}
	return res, err
}

var (
	nat64 = netip.MustParsePrefix("64:ff9b::/96") // RFC 6052: how an IPv6-only host reaches IPv4
	// Azure's WireServer: a metadata service at a public address.
	wireServer = netip.MustParseAddr("168.63.129.16")
)

// blockedForRefs is outbound.Blocked, also for the IPv4 address in a NAT64 one.
// Private ranges are included: the answers and errors of a pull would tell a
// project member what listens there. A registry on the local network is one
// the admin names.
func blockedForRefs(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if nat64.Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte(b[12:]))
	}
	return outbound.Blocked(ip) || ip == wireServer
}
