package functions

// Toolchains (D363): what compiles a language to WebAssembly is an image of
// its own, built once by Kild's builder on a pinned base image (Get) and kept
// in Kild's registry. A compile starts from it by digest, so it downloads
// nothing and works without internet; nothing of a function is in it, so every
// project shares it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/function/wasm/presets"
)

var buildGroup = config.GroupOf("Functions")

// SetWasmImages are the base images of the toolchains, by language.
var SetWasmImages = func() map[string]config.StringSetting {
	out := map[string]config.StringSetting{}
	for _, l := range presets.Languages {
		out[l.ID] = config.NewString("functions.wasm.build.images."+l.ID, l.Image, buildGroup, config.IsAdvanced(), config.CheckedBy(checkImage),
			config.Desc(l.Label+" build image", "The image "+l.Label+" functions of f/wasm are compiled in, pinned by digest so that a compile gives the same result tomorrow. Kild adds the language's WebAssembly tools to it when you press Get. "+
				"Point it at a mirror, or at a newer release of the same image; then Get the toolchain again."))
	}
	return out
}()

// checkImage keeps an image name from being anything else in a Dockerfile.
func checkImage(ref string) error {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsFunc(ref, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune("\"'\\$`<>", r) }) {
		return fmt.Errorf("%q is not an image reference: write it like docker.io/library/rust:1.90-slim@sha256:<digest>", ref)
	}
	return nil
}

var SetToolchainTimeout = config.NewDuration("functions.wasm.build.toolchain_timeout", 30*time.Minute, config.UnitOf("ms"), config.Range(60_000, 6*3_600_000), buildGroup, config.IsAdvanced(),
	config.Desc("Toolchain download timeout", "How long getting a language's WebAssembly toolchain may take. Only the first compile of a language waits for it."))

var SetWasmProgress = config.NewDuration("functions.wasm.build.progress_interval", 250*time.Millisecond, config.UnitOf("ms"), config.Range(50, 10_000), buildGroup, config.IsAdvanced(),
	config.Desc("Toolchain progress", "How often pages hear how far a toolchain's download is."))

// ImageStore is the part of Kild's registry toolchains and compiles are kept in (*registry.Registry).
type ImageStore interface {
	Resolve(ctx context.Context, repo, ref string) (registry.Descriptor, error)
	ImageSize(ctx context.Context, repo, digest string) (int64, error)
	Tags(ctx context.Context, repo string) ([]string, error)
	Delete(ctx context.Context, repo, ref string) error
}

// Toolchain states.
const (
	ToolchainMissing = "missing"
	ToolchainGetting = "getting"
	ToolchainReady   = "ready"
	ToolchainFailed  = "failed"
)

// EventToolchain says that a toolchain changed: topic instance, subject the language.
const EventToolchain = "function.toolchain"

// Toolchain is what compiles one language.
type Toolchain struct {
	Language   string `json:"language" doc:"rust, go, javascript or python: spec.preset of a function on f/wasm."`
	Label      string `json:"label"`
	Runtime    string `json:"runtime" doc:"Its version, like rust 1.90."`
	State      string `json:"state" enum:"missing,getting,ready,failed"`
	SizeBytes  int64  `json:"sizeBytes" doc:"ready: what it takes in Kild's registry. Otherwise about how much Get downloads."`
	DoneBytes  int64  `json:"doneBytes,omitempty" doc:"getting: downloaded so far."`
	TotalBytes int64  `json:"totalBytes,omitempty" doc:"getting: of about how many."`
	Error      string `json:"error,omitempty" doc:"failed: what happened and how to fix it."`
	Image      string `json:"image" doc:"The base image (functions.wasm.build.images.<language>)."`
}

// getting is one Get that runs; everybody who needs the toolchain waits for the same one.
type getting struct {
	cancel      context.CancelCauseFunc
	ended       chan struct{}
	done, total int64 // under Service.toolMu
	ref         string
	err         error // both set before ended closes
}

var (
	errToolchainCancelled = errors.New("getting the toolchain was cancelled: compile again, or press Get, to start it over")
	errStopping           = errors.New("the server is shutting down, so this was stopped: compile again in a moment")
)

// toolchainKind is the record of the image Kild built for a language (its ID).
// Only that digest is used: whoever reaches the registry, a build among them,
// could push something else under the tag, and it would run over every
// project's code.
const toolchainKind = "function.toolchain"

type pinned struct {
	Tag    string `json:"tag"` // toolchainImage's: another one is of other settings, or of another Kild
	Digest string `json:"digest"`
}

func (s *Service) pins(ctx context.Context) (map[string]pinned, error) {
	l, err := s.Store.ListRecords(ctx, store.RecordFilter{Kind: toolchainKind}, store.Page{Limit: 100})
	if err != nil {
		return nil, err
	}
	out := map[string]pinned{}
	for _, r := range l.Items {
		var p pinned
		if json.Unmarshal(r.Data, &p) == nil {
			out[r.ID] = p
		}
	}
	return out, nil
}

// ready is the digest of l's toolchain, or registry.ErrNotFound.
func (s *Service) ready(ctx context.Context, pins map[string]pinned, l *presets.Language) (string, error) {
	_, repo, tag := s.toolchainImage(l)
	p := pins[l.ID]
	if p.Tag != tag || p.Digest == "" {
		return "", registry.ErrNotFound
	}
	d, err := s.Images.Resolve(ctx, repo, p.Digest)
	return d.Digest, err
}

func unknownLanguage(id string) error {
	return fmt.Errorf("%w: %q is not a language Kild compiles to WebAssembly: use one of %s", store.ErrInvalid, id, strings.Join(presets.IDs(), ", "))
}

// toolchainImage is the Dockerfile of a language's toolchain, and the repository and tag it is kept under.
func (s *Service) toolchainImage(l *presets.Language) (dockerfile, repo, tag string) {
	dockerfile = presets.Toolchain(l.ID, SetWasmImages[l.ID].Get(s.Config, config.Instance))
	sum := sha256.Sum256([]byte(dockerfile + "\x00" + runtime.GOARCH))
	return dockerfile, "kild/toolchains/wasm-" + l.ID, hex.EncodeToString(sum[:8])
}

// Toolchains lists every language's.
func (s *Service) Toolchains(ctx context.Context) []Toolchain {
	pins, err := s.pins(ctx)
	out := make([]Toolchain, 0, len(presets.Languages))
	for i := range presets.Languages {
		out = append(out, s.toolchainState(ctx, &presets.Languages[i], pins, err))
	}
	return out
}

// Toolchain is one language's.
func (s *Service) Toolchain(ctx context.Context, language string) (Toolchain, error) {
	l := presets.Of(language)
	if l == nil {
		return Toolchain{}, unknownLanguage(language)
	}
	return s.toolchainRow(ctx, l), nil
}

func (s *Service) toolchainRow(ctx context.Context, l *presets.Language) Toolchain {
	pins, err := s.pins(ctx)
	return s.toolchainState(ctx, l, pins, err)
}

func (s *Service) toolchainState(ctx context.Context, l *presets.Language, pins map[string]pinned, unread error) Toolchain {
	t := Toolchain{Language: l.ID, Label: l.Label, Runtime: l.Runtime, State: ToolchainMissing, SizeBytes: l.Download[runtime.GOARCH], Image: SetWasmImages[l.ID].Get(s.Config, config.Instance)}
	s.toolMu.Lock()
	g, failed := s.gets[l.ID], s.getErrs[l.ID]
	if g != nil {
		t.State, t.DoneBytes, t.TotalBytes = ToolchainGetting, g.done, g.total
	}
	s.toolMu.Unlock()
	if g != nil {
		return t
	}
	if s.Images == nil {
		t.State, t.Error = ToolchainFailed, sentence(invalid(errRegistryOff))+"."
		return t
	}
	if unread != nil {
		t.State, t.Error = ToolchainFailed, "Kild could not read from its database whether the toolchain is here: "+unread.Error()+". Try again; if it stays, look at the server's log."
		return t
	}
	_, repo, _ := s.toolchainImage(l)
	if digest, err := s.ready(ctx, pins, l); err == nil {
		t.State = ToolchainReady
		if n, err := s.Images.ImageSize(ctx, repo, digest); err == nil {
			t.SizeBytes = n
		}
	} else if failed != "" {
		t.State, t.Error = ToolchainFailed, failed
	}
	return t
}

func (s *Service) toolchainChanged(l *presets.Language) {
	ctx := context.Background()
	s.Publish(store.NewEvent(ctx, domain.TopicInstance, EventToolchain, l.ID, s.toolchainRow(ctx, l)))
}

// GetToolchain starts getting a toolchain, unless it is here or on its way.
func (s *Service) GetToolchain(ctx context.Context, language string) (Toolchain, error) {
	l := presets.Of(language)
	if l == nil {
		return Toolchain{}, unknownLanguage(language)
	}
	if s.Images == nil {
		return Toolchain{}, errRegistryOff
	}
	pins, err := s.pins(ctx)
	if err != nil {
		return Toolchain{}, err
	}
	if _, err := s.ready(ctx, pins, l); err != nil {
		s.getToolchain(l)
	}
	return s.toolchainRow(ctx, l), nil
}

// CancelToolchain stops getting one; compiles that wait for it end too.
func (s *Service) CancelToolchain(ctx context.Context, language string) (Toolchain, error) {
	l := presets.Of(language)
	if l == nil {
		return Toolchain{}, unknownLanguage(language)
	}
	s.toolMu.Lock()
	g := s.gets[l.ID]
	s.toolMu.Unlock()
	if g != nil {
		g.cancel(errToolchainCancelled)
		select {
		case <-g.ended:
		case <-ctx.Done():
		}
	}
	return s.toolchainRow(ctx, l), nil
}

// RemoveToolchain frees a toolchain's space (at the registry's next collection). The next compile gets it again.
func (s *Service) RemoveToolchain(ctx context.Context, language string) (Toolchain, error) {
	l := presets.Of(language)
	if l == nil {
		return Toolchain{}, unknownLanguage(language)
	}
	if s.Images == nil {
		return Toolchain{}, errRegistryOff
	}
	_, repo, _ := s.toolchainImage(l)
	if err := s.Store.DeleteRecord(ctx, toolchainKind, l.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return Toolchain{}, err
	}
	if err := s.dropToolchains(ctx, repo, ""); err != nil {
		return Toolchain{}, err
	}
	s.toolMu.Lock()
	delete(s.getErrs, l.ID)
	s.toolMu.Unlock()
	s.toolchainChanged(l)
	return s.toolchainRow(ctx, l), nil
}

// dropToolchains deletes repo's images but keep, a digest.
func (s *Service) dropToolchains(ctx context.Context, repo, keep string) error {
	tags, err := s.Images.Tags(ctx, repo)
	if errors.Is(err, registry.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	for _, t := range tags {
		d, err := s.Images.Resolve(ctx, repo, t)
		if err != nil || d.Digest == keep {
			continue
		}
		if err := s.Images.Delete(ctx, repo, d.Digest); err != nil && !errors.Is(err, registry.ErrNotFound) {
			return err
		}
	}
	return nil
}

// toolchain is language l's image by digest. When it is not here it is got
// first, and tell hears how far that is.
func (s *Service) toolchain(ctx context.Context, l *presets.Language, tell func(done, total int64)) (string, error) {
	if s.Images == nil {
		return "", errRegistryOff
	}
	pins, err := s.pins(ctx)
	if err != nil {
		return "", fmt.Errorf("look for the %s toolchain: %w", l.Label, err)
	}
	if digest, err := s.ready(ctx, pins, l); err == nil {
		_, repo, _ := s.toolchainImage(l)
		return registry.RefHost(s.Config) + "/" + repo + "@" + digest, nil
	} else if !errors.Is(err, registry.ErrNotFound) {
		return "", fmt.Errorf("look for the %s toolchain in Kild's registry: %w", l.Label, err)
	}
	g := s.getToolchain(l)
	tick := time.NewTicker(SetWasmProgress.Get(s.Config, config.Instance))
	defer tick.Stop()
	for {
		s.toolMu.Lock()
		done, total := g.done, g.total
		s.toolMu.Unlock()
		tell(done, total)
		select {
		case <-g.ended:
			return g.ref, g.err
		case <-ctx.Done(): // the toolchain is still got: the next compile needs it too
			return "", context.Cause(ctx)
		case <-tick.C:
		}
	}
}

// getToolchain starts getting l, or joins the Get that runs. It belongs to no
// request: whoever asked first may leave.
func (s *Service) getToolchain(l *presets.Language) *getting {
	s.toolMu.Lock()
	defer s.toolMu.Unlock()
	if g := s.gets[l.ID]; g != nil {
		return g
	}
	if s.gets == nil {
		s.gets, s.getErrs = map[string]*getting{}, map[string]string{}
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	g := &getting{cancel: cancel, ended: make(chan struct{}), total: l.Download[runtime.GOARCH]}
	if s.stopping {
		cancel(errStopping)
		g.err = errStopping
		close(g.ended)
		return g
	}
	s.gets[l.ID] = g
	delete(s.getErrs, l.ID)
	s.late.Add(1)
	go func() {
		defer s.late.Done()
		defer cancel(nil)
		s.toolchainChanged(l)
		ref, err := s.buildToolchain(ctx, l, g)
		s.toolMu.Lock()
		g.ref, g.err = ref, err
		delete(s.gets, l.ID)
		if err != nil && !errors.Is(err, errToolchainCancelled) && !errors.Is(err, errStopping) {
			s.getErrs[l.ID] = sentence(err.Error())
			s.Log.Warn("could not get a WebAssembly toolchain", "language", l.ID, "err", err)
		}
		s.toolMu.Unlock()
		close(g.ended)
		s.toolchainChanged(l)
	}()
	return g
}

// stopBuilds ends every Get and every compile, and refuses new ones: a
// toolchain may take half an hour, and Kild waits for what runs before it ends.
func (s *Service) stopBuilds() {
	s.toolMu.Lock()
	s.stopping = true
	for _, g := range s.gets {
		g.cancel(errStopping)
	}
	s.toolMu.Unlock()
	s.compMu.Lock()
	defer s.compMu.Unlock()
	for _, c := range s.turns {
		c.cancel(errStopping)
	}
}

func (s *Service) buildToolchain(ctx context.Context, l *presets.Language, g *getting) (string, error) {
	timeout := SetToolchainTimeout.Get(s.Config, config.Instance)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dockerfile, repo, tag := s.toolchainImage(l)
	steps, told, every := map[string][2]int64{}, time.Now(), SetWasmProgress.Get(s.Config, config.Instance)
	var last string // the last lines printed: the reason, when a tool fails
	ref, err := s.Engine.BuildFiles(ctx, deploy.FilesBuild{ID: domain.NewID("wtc"), Dockerfile: dockerfile, Repo: repo, Tag: tag, Timeout: timeout}, func(ev *builderv1.BuildResponse) {
		if t := ev.GetLog().GetText(); strings.TrimSpace(t) != "" {
			last = tail(last+"\n"+t, 600)
		}
		p := ev.GetProgress()
		if p == nil {
			return
		}
		steps[p.StepId] = [2]int64{p.CurrentBytes, p.TotalBytes}
		var done, total int64
		for _, b := range steps {
			done, total = done+b[0], total+b[1]
		}
		s.toolMu.Lock()
		g.done, g.total = done, max(total, l.Download[runtime.GOARCH])
		s.toolMu.Unlock()
		if time.Since(told) > every {
			told = time.Now()
			s.toolchainChanged(l)
		}
	})
	switch {
	case errors.Is(err, errToolchainCancelled), errors.Is(err, errStopping), errors.Is(err, deploy.ErrNoBuilder):
		return "", err
	case errors.Is(err, context.DeadlineExceeded):
		return "", fmt.Errorf("getting the %s toolchain took longer than %s: check the server's connection, or raise functions.wasm.build.toolchain_timeout, then press Get again", l.Label, timeout)
	case err != nil:
		return "", fmt.Errorf("getting the %s toolchain failed: %s", l.Label, toolchainHint(l, err.Error(), clean(last)))
	}
	_, digest, _ := strings.Cut(ref, "@")
	data, _ := json.Marshal(pinned{Tag: tag, Digest: digest})
	if err := s.Store.PutRecord(ctx, &store.Record{Kind: toolchainKind, ID: l.ID, Scope: "instance", Data: data}); err != nil {
		return "", fmt.Errorf("the %s toolchain is built, but Kild could not note it in its database: %w", l.Label, err)
	}
	if err := s.dropToolchains(ctx, repo, digest); err != nil { // the ones of earlier settings
		s.Log.Warn("could not remove an older WebAssembly toolchain; it stays until it is removed by hand", "language", l.ID, "err", err)
	}
	return ref, nil
}

const diskFull = "The disk is full: free space (`df -h` shows what is full; `sudo kild agent images prune` removes images that no service uses, and Settings → Build cache empties the build cache)"

// toolchainHint adds what to do to why a toolchain could not be built.
func toolchainHint(l *presets.Language, why, last string) string {
	low := strings.ToLower(why + "\n" + last)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(low, w) {
				return true
			}
		}
		return false
	}
	image := "functions.wasm.build.images." + l.ID
	mirror := ". If only Docker Hub is the problem, " + image + " may name the same image at a mirror, such as mirror.gcr.io/library/…"
	if l.ID == "go" { // its second image, presets.goBase, always comes from Docker Hub
		mirror = ""
	}
	switch {
	case has("no such host", "temporary failure in name resolution", "network is unreachable", "connection refused", "i/o timeout", "tls handshake timeout", "could not resolve", "no route to host", "connection reset"):
		return why + ". The server could not reach the internet, which it needs once per language: check its connection, DNS and firewall, then press Get again. It loads the base image from Docker Hub and the tools from their own sites, such as GitHub" + mirror + ". Languages that are ready compile without internet"
	case has("no space left on device"):
		return why + ". " + diskFull + ", then press Get again"
	case has("toomanyrequests", "rate limit"):
		return why + ". The image's registry limits how much one address may download: wait some hours (Docker Hub counts the last 6), then press Get again" + mirror
	case has("manifest unknown", "pull access denied") || has("failed to resolve source metadata") && has("not found"):
		return why + ". The base image does not exist or is private: correct " + image + " (empty it to get the default back), then press Get again"
	}
	if last != "" && !strings.Contains(why, last) {
		why += ". It ended with: " + strings.Join(strings.Fields(last), " ")
	}
	return why + ". Press Get again; if it keeps failing, set " + image + " back to its default"
}
