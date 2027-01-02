// Package image is the host image service (docs/05, "Host image service"):
// one image and layer store per node, built on containerd's content store,
// that every backend on the node gets images from.
//
// It pulls for one architecture (the workload's; refusing images that lack
// it), unpacks to the backend's snapshotter, authenticates to registries,
// de-duplicates concurrent pulls of the same image, refuses to pull onto a
// nearly full disk, and garbage-collects images no workload uses.
//
// Both the agent (kild.agent.v1 image calls) and c/container use it against
// the same containerd namespace, so they share one store.
package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	containerd "github.com/containerd/containerd/v2/client"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/remotes"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	dockerconfig "github.com/containerd/containerd/v2/core/remotes/docker/config"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Auth is a registry login for one pull.
type Auth struct {
	Host     string // the only host it goes to; "": the image's own
	Username string
	Password string // or a token
}

// id tells logins apart without showing them.
func (a *Auth) id() string {
	if a == nil {
		return ""
	}
	sum := sha256.Sum256([]byte(a.Host + "\x00" + a.Username + "\x00" + a.Password))
	return hex.EncodeToString(sum[:8])
}

// Registry is a configured registry.
type Registry struct {
	Host     string `json:"host"` // "ghcr.io", "registry.local:5000"
	Username string `json:"username"`
	Password string `json:"password"`
	Insecure bool   `json:"insecure"` // plain HTTP (localhost always falls back to HTTP)
}

// Options configure a Service.
type Options struct {
	Client      *containerd.Client
	Snapshotter string // "" = containerd's default (overlayfs)
	Registries  []Registry
	// CertsDir holds containerd-style hosts.toml and certificates per registry
	// host (mirrors, private CAs). "" = /etc/containerd/certs.d.
	CertsDir               string
	MaxConcurrentDownloads int
	// MinFreeBytes: refuse to pull when the content store's disk has less free space.
	MinFreeBytes uint64
	// ContentRoot is the directory whose free space is checked ("" = /var/lib/containerd).
	ContentRoot      string
	ProgressInterval time.Duration
	// StallLimit ends a pull that fetches nothing for this long (0: never), so
	// that nobody waits for a registry that no longer answers. Unpacking does
	// not count: it says nothing of how far it is.
	StallLimit time.Duration
	// SourceMinSpeed is the least a registry of Sources has to send, in bytes a
	// second, for the image's own not to be asked instead (0: any speed will do).
	SourceMinSpeed int
	// NoUnpack: only fetch the layers, for a backend that does not run on a
	// snapshot of them (c/microvm makes a block image, D357).
	NoUnpack bool
}

// Service is the image service. It is safe for concurrent use.
type Service struct {
	o Options

	mu      sync.Mutex
	pulling map[string]*pull // key: ref + platform

	away away // registries of Sources that did not answer
}

type pull struct {
	done chan struct{}
	img  containerd.Image
	err  error
	subs []func(Progress)
}

// Progress is one pull progress report.
type Progress struct {
	Status     string // "resolving", "downloading", "unpacking", "done"
	DoneBytes  uint64
	TotalBytes uint64
	Layers     []Layer // filesystem layers in manifest order, once the manifest is read
	Cached     bool    // the image was complete locally: nothing was pulled
}

// Layer is one filesystem layer of a pull.
type Layer struct {
	ID      string // short digest (12 hex)
	Status  string // "waiting", "downloading", "downloaded", "done" (unpacked), "exists" (was already local)
	Current uint64 // bytes fetched
	Total   uint64
	From    string // the registry it came from, when that is not the image's own (Sources)
}

// blob is a descriptor a pull walks.
type blob struct {
	size  int64
	layer bool
	had   bool // complete in the content store before this pull
}

func shortID(dg string) string {
	if i := strings.IndexByte(dg, ':'); i >= 0 {
		dg = dg[i+1:]
	}
	return dg[:min(12, len(dg))]
}

// New builds a Service.
func New(o Options) *Service {
	if o.CertsDir == "" {
		o.CertsDir = "/etc/containerd/certs.d"
	}
	if o.ContentRoot == "" {
		o.ContentRoot = "/var/lib/containerd"
	}
	if o.MaxConcurrentDownloads <= 0 {
		o.MaxConcurrentDownloads = 3
	}
	if o.ProgressInterval <= 0 {
		o.ProgressInterval = 500 * time.Millisecond
	}
	return &Service{o: o, pulling: map[string]*pull{}}
}

// HostArch is the architecture of this machine, in OCI terms.
func HostArch() string { return runtime.GOARCH }

// Platform is the OCI platform for a Linux workload of arch ("" = the host's).
func Platform(arch string) ocispec.Platform {
	if arch == "" {
		arch = HostArch()
	}
	return platforms.Normalize(ocispec.Platform{OS: "linux", Architecture: arch})
}

// Normalize turns "nginx:alpine" into "docker.io/library/nginx:alpine".
// A reference with neither tag nor digest gets ":latest".
func Normalize(ref string) (string, error) {
	n, err := reference.ParseDockerRef(strings.TrimSpace(ref))
	if err != nil {
		return "", fmt.Errorf("%q is not an image reference (%v). Use the form registry/name:tag or name@sha256:<digest>", ref, err)
	}
	return n.String(), nil
}

// WithDigest pins ref to digest when one is given: "name@sha256:…".
func WithDigest(ref, digest string) (string, error) {
	n, err := Normalize(ref)
	if err != nil || digest == "" {
		return n, err
	}
	named, err := reference.ParseNormalizedNamed(n)
	if err != nil {
		return "", err
	}
	return reference.TrimNamed(named).String() + "@" + digest, nil
}

// Ensure returns the image for ref and arch, pulling and unpacking it if it
// is not complete locally. Concurrent calls for the same image with the same
// login share one pull; another login makes its own, so nobody gets an image
// through somebody else's. An image that is here already is not asked about
// again (no backend does: whoever names it can start it on this machine).
// auth, when set, overrides the configured credentials for this pull.
func (s *Service) Ensure(ctx context.Context, ref, arch string, auth *Auth, progress func(Progress)) (containerd.Image, error) {
	return s.EnsureFrom(ctx, ref, arch, auth, nil, progress)
}

// EnsureFrom is Ensure for an image some of whose layers are elsewhere too.
func (s *Service) EnsureFrom(ctx context.Context, ref, arch string, auth *Auth, from *Sources, progress func(Progress)) (containerd.Image, error) {
	name, err := Normalize(ref)
	if err != nil {
		return nil, err
	}
	plat := Platform(arch)
	if img, err := s.o.Client.GetImage(ctx, name); err == nil {
		ok := false
		if s.o.NoUnpack {
			_, _, _, missing, err := images.Check(ctx, img.ContentStore(), img.Target(), platforms.Only(plat))
			ok = err == nil && len(missing) == 0
		} else {
			ok, _ = img.IsUnpacked(ctx, s.o.Snapshotter)
		}
		if ok && matchesPlatform(ctx, img, plat) {
			if progress != nil {
				progress(Progress{Status: "done", Cached: true})
			}
			return s.withPlatform(img, plat), nil
		}
	}
	if auth != nil && auth.Host == "" {
		host, _, _ := strings.Cut(name, "/")
		auth = &Auth{Host: host, Username: auth.Username, Password: auth.Password}
	}
	key := name + "|" + platforms.Format(plat) + "|" + auth.id()
	s.mu.Lock()
	p, running := s.pulling[key]
	if !running {
		p = &pull{done: make(chan struct{})}
		s.pulling[key] = p
	}
	if progress != nil {
		p.subs = append(p.subs, progress)
	}
	s.mu.Unlock()
	if !running {
		// The pull outlives a cancelled caller so another caller can still use it;
		// the namespace comes along with the context's values.
		go func() {
			img, err := s.pull(context.WithoutCancel(ctx), name, plat, auth, from, func(pr Progress) {
				s.mu.Lock()
				subs := slices.Clone(p.subs)
				s.mu.Unlock()
				for _, f := range subs {
					f(pr)
				}
			})
			s.mu.Lock()
			p.img, p.err = img, err
			delete(s.pulling, key)
			s.mu.Unlock()
			close(p.done)
		}()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.done:
		if p.err != nil {
			return nil, p.err
		}
		return s.withPlatform(p.img, plat), nil
	}
}

// withPlatform returns img bound to plat, so RootFS and Config read that
// platform's manifest even when the image is a multi-platform index.
func (s *Service) withPlatform(img containerd.Image, plat ocispec.Platform) containerd.Image {
	return containerd.NewImageWithPlatform(s.o.Client, img.Metadata(), platforms.Only(plat))
}

func matchesPlatform(ctx context.Context, img containerd.Image, plat ocispec.Platform) bool {
	ps, err := images.Platforms(ctx, img.ContentStore(), img.Target())
	if err != nil {
		return false
	}
	m := platforms.Only(plat)
	for _, p := range ps {
		if m.Match(p) {
			return true
		}
	}
	return false
}

func (s *Service) pull(ctx context.Context, name string, plat ocispec.Platform, auth *Auth, from *Sources, progress func(Progress)) (containerd.Image, error) {
	if free, low := s.low(); low {
		return nil, fmt.Errorf("not pulling %s: only %.1f GiB free on the disk holding %s, below the %.1f GiB floor (image.pull.min_free_gib). "+
			"Free space with `kild agent images prune`, or lower the floor", name, gb(free), s.o.ContentRoot, gb(s.o.MinFreeBytes))
	}
	progress(Progress{Status: "resolving"})
	var (
		mu      sync.Mutex
		handled = map[string]blob{}
		order   []string // digests as the pull found them: layers in manifest order
		total   uint64
		came    = map[string]string{} // by digest: from which of the sources
	)
	report := func() Progress {
		p := s.progress(ctx, &mu, handled, &order, &total)
		mu.Lock()
		defer mu.Unlock()
		for dg, host := range came {
			for i := range p.Layers {
				if p.Layers[i].ID == shortID(dg) {
					p.Layers[i].From = host
				}
			}
		}
		return p
	}
	cs := s.o.Client.ContentStore()
	// Runs before the fetch handler, so a blob already in the store is one this pull reuses.
	handler := images.HandlerFunc(func(ctx context.Context, d ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		dg := d.Digest.String()
		mu.Lock()
		_, seen := handled[dg]
		mu.Unlock()
		if seen {
			return nil, nil
		}
		b := blob{size: d.Size, layer: images.IsLayerType(d.MediaType)}
		if info, err := cs.Info(ctx, d.Digest); err == nil && info.Size == d.Size {
			b.had = true
		}
		mu.Lock()
		if _, seen := handled[dg]; !seen {
			handled[dg] = b
			order = append(order, dg)
			total += uint64(max(0, d.Size))
		}
		mu.Unlock()
		return nil, nil
	})
	pctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := make(chan struct{})
	reported := make(chan struct{})
	go func() { // poll the content store for bytes written, like `ctr pull`
		defer close(reported)
		t := time.NewTicker(s.o.ProgressInterval)
		defer t.Stop()
		w := stallWatch{limit: s.o.StallLimit, moved: time.Now()}
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				p := report()
				progress(p)
				if w.stalled(p, time.Now()) {
					cancel(&Stalled{For: s.o.StallLimit, Done: p.DoneBytes, Total: p.TotalBytes})
				}
			}
		}
	}()
	own := s.resolver(ctx, auth, false)
	opts := []containerd.RemoteOpt{
		containerd.WithPlatformMatcher(platforms.Only(plat)),
		containerd.WithMaxConcurrentDownloads(s.o.MaxConcurrentDownloads),
		containerd.WithImageHandler(handler),
	}
	if !s.o.NoUnpack {
		opts = append(opts, containerd.WithPullUnpack, containerd.WithPullSnapshotter(s.o.Snapshotter))
	}
	pull := func(r remotes.Resolver) (containerd.Image, error) {
		return s.o.Client.Pull(pctx, name, append(slices.Clone(opts), containerd.WithResolver(r))...)
	}
	first := own
	if from != nil && len(from.Layers) > 0 {
		first = sourced{Resolver: own, s: s, from: from.within(s.o.StallLimit), came: func(dg, host string) {
			mu.Lock()
			defer mu.Unlock()
			came[dg] = host
		}}
	}
	img, err := pull(first)
	// Wrong bytes came now, or before this agent started again: once more without
	// them, and from the image's own registry alone.
	for dropped := map[string]bool{}; err != nil && pctx.Err() == nil; {
		mu.Lock()
		layers, used := maps.Clone(handled), maps.Clone(came)
		mu.Unlock()
		if !spoiled(ctx, cs, layers, used, dropped) {
			break
		}
		mu.Lock()
		came = used
		mu.Unlock()
		img, err = pull(own)
	}
	close(stop)
	<-reported
	if err != nil {
		if st := (*Stalled)(nil); errors.As(context.Cause(pctx), &st) {
			return nil, fmt.Errorf("pull %s: %w", name, st)
		}
		return nil, Explain(err, name, plat)
	}
	last := report()
	for i := range last.Layers {
		if l := &last.Layers[i]; l.Status != "exists" {
			l.Status, l.Current = "done", l.Total
		}
	}
	last.Status, last.DoneBytes = "done", last.TotalBytes
	progress(last)
	return img, nil
}

// Stalled is why a pull that made no progress was ended.
type Stalled struct {
	For         time.Duration
	Done, Total uint64
}

func (s *Stalled) Error() string {
	at := "before the registry said what is in the image"
	if s.Total > 0 {
		at = fmt.Sprintf("at %.1f of %.1f MB", float64(s.Done)/1e6, float64(s.Total)/1e6)
	}
	return fmt.Sprintf("the download stalled: nothing arrived for %s (%s). The registry or the network in between stopped answering; "+
		"check this machine's connection to the registry and try again, or raise pullStallMs of the container component if the connection is that slow", s.For, at)
}

// stallWatch says when a pull has fetched nothing for limit.
type stallWatch struct {
	limit time.Duration
	moved time.Time
	done  uint64
	total uint64
}

func (w *stallWatch) stalled(p Progress, now time.Time) bool {
	if p.DoneBytes != w.done || p.TotalBytes != w.total || p.Status == "unpacking" {
		w.done, w.total, w.moved = p.DoneBytes, p.TotalBytes, now
	}
	return w.limit > 0 && now.Sub(w.moved) >= w.limit
}

func (s *Service) progress(ctx context.Context, mu *sync.Mutex, handled map[string]blob, order *[]string, total *uint64) Progress {
	cs := s.o.Client.ContentStore()
	active := map[string]int64{} // by digest; ingest refs are "<kind>-<digest>"
	if st, err := cs.ListStatuses(ctx, ""); err == nil {
		for _, x := range st {
			active[x.Ref[strings.IndexByte(x.Ref, '-')+1:]] = x.Offset
		}
	}
	mu.Lock()
	defer mu.Unlock()
	var done uint64
	var layers []Layer
	for _, dg := range *order {
		b := handled[dg]
		size := uint64(max(0, b.size))
		l := Layer{ID: shortID(dg), Total: size}
		if info, err := cs.Info(ctx, digest.Digest(dg)); err == nil && info.Size == b.size {
			done += size
			l.Status, l.Current = "downloaded", size
			if b.had {
				l.Status = "exists"
			}
		} else if off, ok := active[dg]; ok {
			done += uint64(max(0, off))
			l.Status, l.Current = "downloading", min(uint64(max(0, off)), size)
		} else {
			l.Status = "waiting"
		}
		if b.layer {
			layers = append(layers, l)
		}
	}
	status := "downloading"
	if done >= *total && *total > 0 {
		status = "unpacking"
	}
	return Progress{Status: status, DoneBytes: min(done, *total), TotalBytes: *total, Layers: layers}
}

// resolver authenticates with auth at its own host, else with the configured registry logins,
// honouring containerd's certs.d (mirrors, private CAs) and insecure hosts.
// stranger: somebody else named the registry, so it is asked on the internet only, unless
// this machine has settings of its own for it.
func (s *Service) resolver(ctx context.Context, auth *Auth, stranger bool) remotes.Resolver {
	creds := func(host string) (string, string, error) {
		if auth != nil && auth.Password != "" && LoginHost(auth.Host) == LoginHost(host) { // never a mirror's, nor another host an index names
			return auth.Username, auth.Password, nil
		}
		if r := s.registry(host); r != nil {
			return r.Username, r.Password, nil
		}
		return "", "", nil
	}
	hosts := func(host string) ([]docker.RegistryHost, error) {
		o := dockerconfig.HostOptions{Credentials: creds, HostDir: dockerconfig.HostDirFromRoot(s.o.CertsDir)}
		r := s.registry(host)
		if r != nil && r.Insecure {
			o.DefaultScheme = "http"
		}
		if dir, err := o.HostDir(host); stranger && r == nil && (err != nil || dir == "") {
			o.UpdateClient = func(c *http.Client) error { return onInternet(c, host) }
		}
		return dockerconfig.ConfigureHosts(ctx, o)(host)
	}
	return docker.NewResolver(docker.ResolverOptions{Hosts: hosts})
}

func (s *Service) registry(host string) *Registry {
	for i := range s.o.Registries {
		r := &s.o.Registries[i]
		if strings.EqualFold(r.Host, host) || r.Host == "docker.io" && host == "registry-1.docker.io" {
			return r
		}
	}
	return nil
}

// Info describes a local image.
type Info struct {
	Ref           string
	Digest        string
	SizeBytes     uint64
	CreatedAt     time.Time
	Architectures []string
	InUse         bool
	Workloads     []string // kild.workload-id of the containers that use it
}

// List returns every image in the namespace, newest first.
func (s *Service) List(ctx context.Context) ([]Info, error) {
	imgs, err := s.o.Client.ImageService().List(ctx)
	if err != nil {
		return nil, err
	}
	used, err := s.inUse(ctx)
	if err != nil {
		return nil, err
	}
	cs := s.o.Client.ContentStore()
	out := make([]Info, 0, len(imgs))
	for _, im := range imgs {
		ws, inUse := used[im.Name]
		in := Info{Ref: im.Name, Digest: im.Target.Digest.String(), CreatedAt: im.CreatedAt, InUse: inUse, Workloads: ws}
		if ps, err := images.Platforms(ctx, cs, im.Target); err == nil {
			for _, p := range ps {
				if p.OS == "linux" && !slices.Contains(in.Architectures, p.Architecture) {
					in.Architectures = append(in.Architectures, p.Architecture)
				}
			}
		}
		if size, err := containerd.NewImageWithPlatform(s.o.Client, im, platforms.Only(Platform(""))).Size(ctx); err == nil {
			in.SizeBytes = uint64(max(0, size))
		}
		out = append(out, in)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// labelWorkload is the workload id label c/container puts on its containers
// (plugins/container/container/state.go).
const labelWorkload = "kild.workload-id"

// inUse maps the image names referenced by any container in the namespace to
// those containers' workload ids (a container without one still counts).
func (s *Service) inUse(ctx context.Context) (map[string][]string, error) {
	cs, err := s.o.Client.ContainerService().List(ctx)
	if err != nil {
		return nil, err
	}
	used := map[string][]string{}
	for _, c := range cs {
		ws := used[c.Image]
		if w := c.Labels[labelWorkload]; w != "" && !slices.Contains(ws, w) {
			ws = append(ws, w)
		}
		used[c.Image] = ws
	}
	return used, nil
}

// ErrInUse is returned when removing an image a workload uses.
var ErrInUse = errors.New("image in use")

// Remove deletes an image that no workload uses.
func (s *Service) Remove(ctx context.Context, ref string) error {
	name, err := Normalize(ref)
	if err != nil {
		return err
	}
	used, err := s.inUse(ctx)
	if err != nil {
		return err
	}
	if _, ok := used[name]; ok {
		return fmt.Errorf("%w: %s is used by a workload. Delete the workload first", ErrInUse, name)
	}
	if err := s.o.Client.ImageService().Delete(ctx, name, images.SynchronousDelete()); err != nil {
		if errdefs.IsNotFound(err) {
			return fmt.Errorf("no image %s on this node: %w", name, err)
		}
		return err
	}
	return nil
}

// Prune deletes images that no workload uses, that are not in keep, and that
// are older than minAge. Content shared with kept images stays (containerd's
// garbage collector counts references). It returns what was (or, with
// dryRun, would be) removed, the bytes their content takes, and the images
// kept because a workload uses them (with its workload ids).
func (s *Service) Prune(ctx context.Context, keep []string, minAge time.Duration, dryRun bool) ([]string, uint64, []Info, error) {
	list, err := s.List(ctx)
	if err != nil {
		return nil, 0, nil, err
	}
	kept := Kept(keep)
	var removed []string
	var bytes uint64
	var used []Info
	for _, in := range list {
		if in.InUse {
			used = append(used, in)
			continue
		}
		if kept(in.Ref, in.Digest) || time.Since(in.CreatedAt) < minAge {
			continue
		}
		if !dryRun {
			if err := s.o.Client.ImageService().Delete(ctx, in.Ref, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
				return removed, bytes, used, fmt.Errorf("remove %s: %w", in.Ref, err)
			}
		}
		removed = append(removed, in.Ref)
		bytes += in.SizeBytes
	}
	return removed, bytes, used, nil
}

// Kept says whether an image is one of refs: references in any spelling, or digests.
func Kept(refs []string) func(ref, digest string) bool {
	kept := map[string]bool{}
	for _, k := range refs {
		if n, err := Normalize(k); err == nil {
			kept[n] = true
		}
		kept[k] = true                            // a digest, or an exact name
		if _, dg, ok := strings.Cut(k, "@"); ok { // each machine reaches Kild's registry under a name of its own
			kept[dg] = true
		}
	}
	return func(ref, digest string) bool { return kept[ref] || digest != "" && kept[digest] }
}

// low is the free space of the disk that holds the images, and whether it is
// below the floor under which nothing is pulled.
func (s *Service) low() (uint64, bool) {
	free, ok := freeBytes(s.o.ContentRoot)
	return free, ok && s.o.MinFreeBytes > 0 && free < s.o.MinFreeBytes
}

// PruneNeeded is the last choice of a full disk (D373): it removes images of
// needed that no workload uses, oldest first, until the disk is above the floor
// again. The services that need them pull them when they start.
func (s *Service) PruneNeeded(ctx context.Context, needed []string, minAge time.Duration) (removed []string, bytes uint64, err error) {
	if _, low := s.low(); !low || len(needed) == 0 {
		return nil, 0, nil
	}
	list, err := s.List(ctx)
	if err != nil {
		return nil, 0, err
	}
	is := Kept(needed)
	slices.SortFunc(list, func(a, b Info) int { return a.CreatedAt.Compare(b.CreatedAt) })
	for _, in := range list {
		if in.InUse || !is(in.Ref, in.Digest) || time.Since(in.CreatedAt) < minAge {
			continue
		}
		if err := s.o.Client.ImageService().Delete(ctx, in.Ref, images.SynchronousDelete()); err != nil && !errdefs.IsNotFound(err) {
			return removed, bytes, fmt.Errorf("remove %s: %w", in.Ref, err)
		}
		removed, bytes = append(removed, in.Ref), bytes+in.SizeBytes
		if _, low := s.low(); !low {
			break
		}
	}
	return removed, bytes, nil
}

// Explain turns common pull failures into what happened, why, and the fix.
func Explain(err error, name string, plat ocispec.Platform) error {
	msg := err.Error()
	var dnsErr *net.DNSError
	switch {
	case errdefs.IsNotFound(err) && strings.Contains(msg, "no match for platform"):
		return fmt.Errorf("%s has no %s image (the registry offers other architectures only). "+
			"Build or pick an image for %s, or set the service's architecture to one the image has: %w", name, platforms.Format(plat), plat.Architecture, err)
	case errdefs.IsNotFound(err):
		return fmt.Errorf("%s was not found in its registry. Check the name and tag (it was normalised to %s), and that the image is public or a login is configured: %w", name, name, err)
	case strings.Contains(msg, "401") || strings.Contains(msg, "403") || strings.Contains(msg, "unauthorized") || strings.Contains(msg, "denied"):
		return fmt.Errorf("the registry refused access to %s. Add a login for %s in Settings → Registries, and check that it can read this repository: %w", name, hostOf(name), err)
	case strings.Contains(msg, "toomanyrequests"):
		return fmt.Errorf("the registry rate-limited pulls of %s (Docker Hub limits anonymous pulls). Add a login for %s in Settings → Registries, or wait and retry: %w", name, hostOf(name), err)
	case errors.As(err, &dnsErr) || strings.Contains(msg, "no such host"):
		return fmt.Errorf("cannot resolve the registry host for %s: this node has no DNS or no internet. Check `resolvectl status` and the network, or use a registry this node can reach: %w", name, err)
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "i/o timeout") || strings.Contains(msg, "network is unreachable"):
		return fmt.Errorf("cannot reach the registry for %s. Check the node's internet connection and firewall; for a registry on plain HTTP, mark it insecure in the c/container instance's registries: %w", name, err)
	case strings.Contains(msg, "x509") || strings.Contains(msg, "certificate"):
		return fmt.Errorf("the registry's TLS certificate for %s is not trusted. Put its CA in /etc/containerd/certs.d/<host>/ca.crt, or mark the registry insecure if it serves plain HTTP: %w", name, err)
	case strings.Contains(msg, "no space left"):
		return fmt.Errorf("the disk filled up while pulling %s. Free space with `kild agent images prune` and retry: %w", name, err)
	}
	return fmt.Errorf("pull %s: %w", name, err)
}

// hostOf is the registry of a normalised reference.
func hostOf(name string) string {
	host, _, _ := strings.Cut(name, "/")
	return host
}

func gb(b uint64) float64 { return float64(b) / (1 << 30) }
