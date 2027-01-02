package buildnodes

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/oxums/kild/core/build"
	"github.com/oxums/kild/core/buildhost"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/logmark"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/registry"
	"github.com/oxums/kild/core/router/gate"
	"github.com/oxums/kild/core/toolcache/folders"
	buildcachev1 "github.com/oxums/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/oxums/kild/gen/kild/builder/v1"
	"github.com/oxums/kild/gen/kild/builder/v1/builderv1connect"
)

// try is one build on one machine, and what that machine may do for it.
type try struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	m     *Manager
	place nodes.BuildPlace
	right string
	build Running // which one, also when it is over

	j       *Job
	trouble string // why it is the machine's fault that nothing came of it

	// Of Manager.mu.
	over   bool
	cancel context.CancelCauseFunc // nil while it does not run
	src    *source                 // nil: nothing to fetch
	grant  *registry.Grant         // nil: nothing to hand in yet
	cache  *registry.CacheGrant    // nil: it shares no cache
}

// keepRights is how long a right that ended is still known, so that a request
// that comes late is told from one with a right that never was.
const keepRights = 10 * time.Minute

// run has the machine build. trouble says that the next one should try.
func (t *try) run() (trouble string, err error) {
	defer t.drop()
	c := newLocal(t)
	err = t.j.Node(builderv1connect.NewBuilderServiceClient(c, "http://node"))
	c.wait()
	return t.trouble, err
}

// drop ends the right and gives the place on the machine to the next build.
func (t *try) drop() {
	if t == nil {
		return
	}
	m := t.m
	m.mu.Lock()
	g, cache := t.grant, t.cache
	t.over, t.cancel, t.src, t.j = true, nil, nil, nil // j has secrets
	m.mu.Unlock()
	if g != nil {
		g.Drop()
	}
	cache.Drop()
	time.AfterFunc(keepRights, func() { m.mu.Lock(); defer m.mu.Unlock(); delete(m.tries, t.right) })
	m.changed(t.place.ID)
	m.assign()
}

// Build answers whoever reads this build as a builder would.
func (t *try) Build(ctx context.Context, _ *connect.Request[builderv1.BuildRequest], out *connect.ServerStream[builderv1.BuildResponse]) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	t.m.mu.Lock()
	t.cancel = cancel
	t.m.mu.Unlock()
	t.m.changed(t.place.ID)
	res, err := t.image(ctx, out.Send)
	if errors.Is(context.Cause(ctx), errEvicted) {
		t.trouble = "It is being emptied"
	}
	if err != nil {
		return err
	}
	return out.Send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: res}})
}

// image has the machine build and hand in the image, and looks at what came.
func (t *try) image(ctx context.Context, send func(*builderv1.BuildResponse) error) (*builderv1.BuildResult, error) {
	m, j, cfg := t.m, t.j, t.m.o.Config
	say := func(text string) {
		_ = send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: text}}}) // the next event says that nobody listens
	}
	reg := m.o.Registry()
	room := func() error { return m.room(reg.Dir()) }
	if err := room(); err != nil { // before minutes go into it
		return nil, err
	}
	if err := j.pack(ctx, m, say); err != nil {
		return nil, err
	}
	repo, tag, _ := strings.Cut(strings.TrimPrefix(j.Request.ImageRef, registry.RefHost(cfg)+"/"), ":")
	most := int64(setUpload.Get(cfg, config.Instance))
	bases := 0
	if SetSmart.Get(cfg, j.Chain) {
		bases = SetBases.Get(cfg, config.Instance)
	}
	grant, err := reg.Grant(registry.GrantOptions{Repo: repo, Tag: tag, Arch: j.arch(), Max: most, Room: room, Bases: bases,
		TooMuch: fmt.Sprintf("it is larger than %s, the most a build on a node may upload (build.nodes.upload_max). Make it smaller, or raise that: kild config set %s %d", size(uint64(most)), setUpload.Key, 2*most), //nolint:gosec // bounded by config
		Refused: func(what string) { m.refuse(t.place.ID, t.build, what) }})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	req, limits, err := t.request(ctx)
	if err != nil {
		return nil, err
	}
	var cache *registry.CacheGrant
	if s := req.Remote.Shared; s != nil {
		o := registry.GrantOptions{Arch: j.arch(), Max: most, Room: room, TooMuch: "it is larger than " + size(uint64(most)) + " (build.nodes.upload_max)", //nolint:gosec // bounded by config
			Refused: func(what string) { m.refuse(t.place.ID, t.build, what) }}
		var read []string
		for _, r := range s.Imports {
			read = append(read, r.Attrs["ref"])
		}
		for _, r := range s.Exports {
			o.Repo, o.Tag, _ = strings.Cut(r.Attrs["ref"], ":")
		}
		if cache, err = reg.CacheGrant(read, o, grant); err != nil { // no reason to build nothing
			say("Note: this build neither gets nor sends the build cache that the machines share: " + err.Error())
			cache, req.Remote.Shared = nil, nil
		}
	}
	m.mu.Lock()
	t.src, t.grant, t.cache = j.src, grant, cache
	m.mu.Unlock()
	if limits.Any() {
		say("This build may use " + limits.String())
	}
	for _, n := range limits.Notes {
		say("Note: " + n)
	}
	stop := t.progress(ctx, grant)
	res, usage, err := t.follow(ctx, req, func(ev *builderv1.BuildResponse) error {
		if m := fromStep.FindStringSubmatch(ev.GetStepStarted().GetName()); m != nil && publicImage(m[1]) {
			grant.Base(m[1]) // long before the build asks which layers are here
		}
		return send(ev)
	}, say)
	stop()
	cpu := uint64(0)
	if usage.GetDurationMs() > 0 {
		cpu = usage.CpuUsec / uint64(usage.DurationMs) //nolint:gosec // it is more than 0
	}
	if used := limits.Used(usage.GetMemoryPeakBytes(), cpu); used != "" {
		say(used)
	}
	if err != nil {
		switch fault := grant.Fault(); {
		case ctx.Err() != nil:
		case fault != nil: // the machine only heard that something is wrong here
			t.trouble = ""
			err = connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the server did not take the image: %w", fault))
		case usage.GetKilled() > 0 && t.trouble == "":
			err = connect.NewError(connect.CodeAborted, errors.New(sentence(message(err))+" "+t.killed(limits, usage)))
		}
		return nil, err
	}
	got, err := grant.Take()
	if err != nil {
		if !errors.As(err, new(*registry.WrongProcessor)) { // that is a mistake in a Dockerfile, not in the machine
			m.refuse(t.place.ID, t.build, "an image that was not taken: "+err.Error())
		}
		return nil, connect.NewError(connect.CodeAborted, fmt.Errorf("%s says that the build worked, and Kild does not take what it sent: %s", t.place.Name, shown(notTaken(err))))
	}
	if cache != nil {
		switch kept, err := cache.Keep(); {
		case err != nil:
			say("Note: the other machines do not get the build cache of this build: " + shown(err.Error()) + ". The image is fine")
		case kept:
			say("The other machines have the build cache of this build now")
		default: // BuildKit ended its upload, or the agent knows nothing of it
			say("Note: " + t.place.Name + " sent no build cache, so the other machines do not get that of this build. The image is fine. If this stays so, update its agent: kild nodes update " + t.place.Name)
		}
	}
	sent, _ := grant.Progress()
	saved, from := grant.Saved()
	j.at(t.is(build.Place{Sent: sent, Size: sent, Done: true, Saved: saved, SavedFrom: from}))
	// The name and the digest are from here. What else it says is only shown.
	out := &builderv1.BuildResult{ImageRef: j.Request.ImageRef, Digest: got.Digest, Platforms: []string{"linux/" + j.arch()},
		ChangedFilesTotal: res.GetChangedFilesTotal(), ChangedFilesKnown: res.GetChangedFilesKnown()}
	for _, f := range res.GetChangedFiles()[:min(len(res.GetChangedFiles()), mostFiles)] {
		out.ChangedFiles = append(out.ChangedFiles, nodes.Clean(f, mostName))
	}
	for _, b := range res.GetBaseImages()[:min(len(res.GetBaseImages()), SetBases.Get(cfg, config.Instance))] {
		if publicImage(b.GetRef()) && (b.GetDigest() == "" || digestRe.MatchString(b.GetDigest())) {
			out.BaseImages = append(out.BaseImages, &builderv1.BaseImage{Ref: b.Ref, Digest: b.Digest})
		}
	}
	return out, nil
}

// is adds which machine it is about.
func (t *try) is(p build.Place) build.Place {
	p.Node, p.Name, p.Arch, p.Emulated = t.place.ID, t.place.Name, t.place.Arch, t.place.Arch != t.j.arch()
	return p
}

// What a machine may say about a build. Kild's builders stay far below: BuildKit
// passes on at most 32 KiB of what a command prints at a time.
const (
	mostSteps = 20_000
	mostName  = 300
	mostError = 4000
	mostLine  = 64 << 10
	mostLines = 1000 // passed on at a time
	mostFiles = 50
)

var (
	digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	imageRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,250}(:[A-Za-z0-9_][A-Za-z0-9._-]{0,127})?(@sha256:[0-9a-f]{64})?$`)
)

// fromStep is a step that starts from an image, as BuildKit names it: a Dockerfile's with
// the digest, Railpack's with the tag alone.
var fromStep = regexp.MustCompile(`^(?:\[[^\]]*\] FROM |docker-image://)(\S+/\S+)$`)

// publicImage says whether this server may ask for an image because a machine
// named it: only at a registry with a name on the internet. Otherwise a machine
// could have it call addresses in its own network.
func publicImage(ref string) bool {
	if !imageRe.MatchString(ref) {
		return false
	}
	host, _, more := strings.Cut(ref, "/")
	if !more || !strings.ContainsAny(host, ".:") && host != "localhost" {
		return true // Docker Hub
	}
	host, _, _ = strings.Cut(host, ":")
	switch host[strings.LastIndexByte(host, '.')+1:] {
	case host, "internal", "local", "localhost", "lan", "home", "arpa":
		return false
	}
	return net.ParseIP(host) == nil
}

// request is what the machine gets, made from nothing: what only the server's
// own builder has, or a machine must not see, is not in it.
func (t *try) request(ctx context.Context) (*builderv1.BuildRequest, build.Limits, error) {
	j, cfg, from := t.j, t.m.o.Config, t.j.Request
	limits, err := build.LimitsFor(cfg, j.Chain, build.Machine{CPUMillis: uint32(t.place.CPUCores * 1000), MemoryBytes: uint64(max(0, t.place.MemoryTotal))}, false)
	if err != nil {
		return nil, limits, err
	}
	var settings []byte
	if t.m.o.Settings != nil {
		if settings, err = t.m.o.Settings(ctx, j.Instance); err != nil {
			return nil, limits, connect.NewError(connect.CodeUnavailable, fmt.Errorf("the settings of the builder could not be read, so nothing was built: %w", err))
		}
	}
	src := &builderv1.Source{RootDir: from.GetSource().GetRootDir(), ConfigPath: from.GetSource().GetConfigPath(), DockerfileInline: from.GetSource().GetDockerfileInline()}
	if j.src != nil {
		src.Kind = &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Digest: j.src.digest, Checkout: j.src.checkout}}
	}
	cache := from.GetCache()
	mounts := cache.GetMountNamespace()
	if k := cache.GetOwnKey(); k != "" { // so an agent that does not know own_key keeps its cache mounts apart too
		mounts += "\x00" + k
	}
	r := &builderv1.BuildRequest{
		BuildId: j.Deployment + "." + rand.Text(), Source: src, BuildArgs: from.BuildArgs, Options: from.Options,
		Platforms: []string{"linux/" + j.arch()}, ImageRef: from.ImageRef,
		Resources: &builderv1.BuildResources{TimeoutMs: from.GetResources().GetTimeoutMs(), CpuMillis: uint32(limits.CPU.Value), MemoryBytes: limits.Memory.Value}, //nolint:gosec // bounded by config
		// Only what tells the layers and cache mounts of one service from those of
		// another. An agent that does not know own_key yet builds without a cache.
		Cache: &buildcachev1.CacheDescriptors{Disabled: cache.GetDisabled() || cache.GetOwnKey() != "", MountNamespace: mounts,
			OwnKey: cache.GetOwnKey(), Fresh: cache.GetFresh(), DropBefore: cache.GetDropBefore(), Clear: cache.GetClear()},
		CacheOwner: from.CacheOwner,
	}
	for _, s := range from.Secrets {
		r.Secrets = append(r.Secrets, &builderv1.SecretMount{Id: s.Id, Value: s.Value})
	}
	if !j.Untrusted { // its Dockerfile could send them anywhere
		r.RegistryLogins = from.RegistryLogins
	}
	if f := from.GetFolders(); f != nil && t.m.o.Cache != nil { // it asks through this server, which adds the token
		f = proto.CloneOf(f)
		f.Url, f.Token = "", ""
		r.Folders = f
	}
	var shared *buildcachev1.CacheDescriptors
	if j.Share && !j.Untrusted { // the code of a fork writes nothing that others build with
		if s := build.SharedCache(cache, cfg); len(s.Imports)+len(s.Exports) > 0 {
			shared = s
		}
	}
	r.Remote = &builderv1.Remote{
		Right: t.right, Deployment: j.Deployment, BuilderConfig: string(settings),
		CpuMillis:   uint32(max(minCPU, t.place.CPUCores*10*float64(t.percent(setCPU)))),
		MemoryBytes: max(minMemory, uint64(max(0, t.place.MemoryTotal))/100*uint64(t.percent(setMemory))),             //nolint:gosec // bounded by config
		Weight:      uint32(setWeight.Get(cfg, config.Instance)), AtOnce: uint32(setAtOnce.Get(cfg, config.Instance)), //nolint:gosec // bounded by config
		MinFreeDisk: uint64(setMinDisk.Get(cfg, config.Instance)), //nolint:gosec // bounded by config
		IdleMs:      setIdle.Get(cfg, config.Instance).Milliseconds(), DetachMs: setDetach.Get(cfg, config.Instance).Milliseconds(),
		Pids: build.Pids(cfg), Shared: shared,
	}
	return proto.CloneOf(r), limits, nil // the job may be read somewhere else meanwhile
}

// BuildKit does not work with less (core/build).
const minCPU, minMemory = 250, 512 << 20

// percent is the part of the machine that all its builds may use together.
func (t *try) percent(of config.IntSetting) int {
	if p := of.Get(t.m.o.Config, config.Instance); p > 0 {
		return p
	}
	if t.place.Role == nodes.RoleBuilds {
		return 90
	}
	return 50
}

// follow has the machine build and passes on what it says, each thing once, also
// when the connection breaks and the build is taken up again.
func (t *try) follow(ctx context.Context, req *builderv1.BuildRequest, send func(*builderv1.BuildResponse) error, say func(string)) (res *builderv1.BuildResult, usage *builderv1.BuildUsage, err error) {
	cfg, name := t.m.o.Config, t.place.Name
	conn := t.m.o.Machines.Conn(t.place.ID, strings.TrimPrefix(t.j.Component, "b/"))
	c := builderv1connect.NewBuilderServiceClient(conn.HTTPClient, conn.BaseURL, connect.WithReadMaxBytes(buildhost.MostMessage))
	defer func() {
		if err != nil { // it may go on there, for nobody. One that is away ends it by itself (detach_ms)
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), build.StopTimeout(cfg))
			defer cancel()
			_, _ = c.Cancel(cctx, connect.NewRequest(&builderv1.CancelRequest{BuildId: req.BuildId}))
		}
	}()
	pass := t.passer(send)
	passed := 0 // events, of all that the build has from its start on
	var lost time.Time
	for {
		n := 0
		stream, err := c.Build(ctx, connect.NewRequest(req))
		for err == nil && res == nil && stream.Receive() { // the result is the last
			if !lost.IsZero() {
				lost = time.Time{}
				say(name + " is back, and the build goes on")
			}
			switch ev := stream.Msg(); ev.GetEvent().(type) {
			case *builderv1.BuildResponse_Result:
				res = ev.GetResult()
			case *builderv1.BuildResponse_Usage:
				usage = ev.GetUsage()
			default:
				if n++; n <= passed { // it starts from the beginning again
					continue
				}
				passed = n
				if err := pass(ev); err != nil {
					_ = stream.Close()
					return nil, usage, err
				}
			}
		}
		if err == nil {
			err = stream.Err()
			_ = stream.Close()
		}
		if err == nil && res != nil {
			return res, usage, nil
		}
		if ctx.Err() != nil {
			return nil, usage, connect.NewError(connect.CodeCanceled, context.Cause(ctx))
		}
		if err == nil {
			t.trouble = "Its answer ended without a result"
			return nil, usage, connect.NewError(connect.CodeAborted, errors.New(t.trouble))
		}
		away := notSent(err)
		if !away && !errors.As(err, new(*nodes.Unknown)) {
			t.trouble = t.why(err)
			return nil, usage, connect.NewError(connect.CodeOf(err), errors.New(shown(message(err))))
		}
		if lost.IsZero() {
			lost = time.Now()
			say("The connection to " + name + " is lost. Kild waits for it to come back, and what was started there goes on meanwhile")
		}
		if most := setDetach.Get(cfg, config.Instance); time.Since(lost) > most {
			t.trouble = fmt.Sprintf("The connection to it was lost and did not come back within %s (build.nodes.reconnect_timeout)", most)
			return nil, usage, connect.NewError(connect.CodeAborted, errors.New(t.trouble))
		}
		// It may have the build now. If not it says so, and starts none.
		req.Remote.Attach = req.Remote.Attach || !away
		select {
		case <-ctx.Done():
		case <-time.After(min(setLook.Get(cfg, config.Instance), time.Second)):
		}
	}
}

// notSent: the machine is away, so it did not even hear of it. One that was removed is no such case.
func notSent(err error) bool {
	return errors.As(err, new(*nodes.Unreachable)) && connect.CodeOf(err) == connect.CodeUnavailable
}

// passer cuts what a machine says to size and sends it on. What nobody here
// shows is left out, and so is Hold, which would have this server put limits on
// one of its own processes.
func (t *try) passer(send func(*builderv1.BuildResponse) error) func(*builderv1.BuildResponse) error {
	most := setLogMax.Get(t.m.o.Config, config.Instance)
	steps, left := 0, most
	return func(ev *builderv1.BuildResponse) error {
		if left < 0 {
			return nil
		}
		if left -= proto.Size(ev) + 64*(1+strings.Count(ev.GetLog().GetText(), "\n")); left < 0 { // an empty line takes space in a log too
			return send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{Text: fmt.Sprintf("What the build prints from here on is not kept: it is more than %s (build.nodes.log_max)", size(uint64(most)))}}}) //nolint:gosec // bounded by config
		}
		switch e := ev.GetEvent().(type) {
		case *builderv1.BuildResponse_StepStarted:
			if steps++; steps <= mostSteps {
				return send(&builderv1.BuildResponse{TimeMs: ev.TimeMs, Event: &builderv1.BuildResponse_StepStarted{StepStarted: &builderv1.StepStarted{
					StepId: cut(e.StepStarted.GetStepId(), mostName), Name: plain(nodes.Clean(e.StepStarted.GetName(), mostError))}}})
			}
		case *builderv1.BuildResponse_StepFinished:
			if f := e.StepFinished; steps <= mostSteps {
				return send(&builderv1.BuildResponse{TimeMs: ev.TimeMs, Event: &builderv1.BuildResponse_StepFinished{StepFinished: &builderv1.StepFinished{
					StepId: cut(f.GetStepId(), mostName), Cached: f.GetCached(), DurationMs: f.GetDurationMs(), Error: shown(f.GetError())}}})
			}
		case *builderv1.BuildResponse_Log:
			id, stream := cut(e.Log.GetStepId(), mostName), cut(e.Log.GetStream(), 20)
			for lines := range slices.Chunk(strings.Split(strings.TrimRight(e.Log.GetText(), "\n"), "\n"), mostLines) {
				for i, l := range lines {
					lines[i] = plain(cut(l, mostLine))
				}
				if err := send(&builderv1.BuildResponse{TimeMs: ev.TimeMs, Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{StepId: id, Text: strings.Join(lines, "\n"), Stream: stream}}}); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// plain takes the mark (core/logmark) from a line when more than its looks come
// from it: a card with links to a CI run, an alert that memory ran out. A build
// may use the others.
func plain(line string) string {
	if m, _ := logmark.Parse(line); m == "ci" || m == "killed" {
		return " " + line // marks count at the start only
	}
	return line
}

// shown is an error in the words of a machine, short and without what a terminal acts on.
func shown(text string) string {
	lines := strings.Split(cut(text, mostError), "\n")
	for i, l := range lines {
		lines[i] = nodes.Clean(l, mostError)
	}
	return strings.Join(lines, "\n")
}

// cut shortens a text to n bytes, never inside a character.
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// progress tells how much of the image has come, until stop.
func (t *try) progress(ctx context.Context, g *registry.Grant) (stop func()) {
	if t.j.Progress <= 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(t.j.Progress)
		defer tick.Stop()
		for was := int64(0); ; {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if sent, known := g.Progress(); sent != was {
				was = sent
				t.j.at(t.is(build.Place{Sent: sent, Size: known}))
			}
		}
	}()
	return func() { cancel(); <-done }
}

// ---- what a machine asks for ----

// ServeHTTP answers a machine: /build/<right>/source is the source of its build,
// /build/<right>/v2/ takes its image and has the build cache that machines share,
// and below /build/<right>/cache/ are its cache folders. That the machine is who it says is
// proved already (nodes.Service.Handle).
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	node := m.o.node(r.Context())
	right, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/build/"), "/")
	m.mu.Lock()
	t := m.tries[right]
	var src *source
	var grant *registry.Grant
	var cache *registry.CacheGrant
	var which Running
	token, over := "", true
	if t != nil {
		src, grant, cache, which, over = t.src, t.grant, t.cache, t.build, t.over
		if !over {
			token = t.j.Request.GetFolders().GetToken()
		}
	}
	m.mu.Unlock()
	refuse := func(what string) {
		m.refuse(node, which, r.Method+" "+what)
		http.Error(w, "refused: a machine may fetch the source of a build that runs on it, and hand in its image", http.StatusForbidden)
	}
	switch {
	case t == nil:
		refuse("with a right that does not exist")
	case node == "" || node != t.place.ID:
		which = Running{} // it learns nothing of that one, and the log would blame it
		refuse("with the right of a build on another machine")
	case cache.Has("/" + rest):
		http.StripPrefix("/build/"+right, cache).ServeHTTP(w, r)
	case grant != nil && (rest == "v2" || strings.HasPrefix(rest, "v2/")): // it knows when it is over
		http.StripPrefix("/build/"+right, grant).ServeHTTP(w, r)
	case token != "" && m.o.Cache != nil && cacheFolder.MatchString(rest):
		in := r.Clone(r.Context())
		in.URL.Path, in.URL.RawPath, in.URL.RawQuery = "/v1/"+rest, "", ""
		in.Header.Set("Authorization", "Bearer "+token)
		m.o.Cache.ServeHTTP(w, in)
	case rest != "source" || r.Method != http.MethodGet && r.Method != http.MethodHead:
		refuse("/" + rest)
	case over:
		refuse("/source after the build was over")
	case src == nil:
		http.Error(w, "this build has no source", http.StatusNotFound)
	default:
		src.serve(w, r)
	}
}

// cacheFolder is what a machine may ask of the tool caches: the folders of its build,
// which the token limits further, and nothing in a tool's own protocol.
var cacheFolder = regexp.MustCompile(`^cache/[a-z0-9-]+/` + folders.Path + `[A-Za-z0-9._/-]+$`)

// refuse writes down what a machine tried and may not do.
func (m *Manager) refuse(node string, b Running, what string) {
	most := setRefusals.Get(m.o.Config, config.Instance)
	if !m.refused.Take(gate.KeyOf(node), time.Hour/time.Duration(most), most, time.Now(), 0).Allowed {
		m.unsaid.Add(1)
		return
	}
	what = nodes.Clean(what, mostName)
	m.o.Log.Warn("a node asked for something it has no right to", "node", node, "build", b.Deployment, "what", what, "more since the last line", m.unsaid.Swap(0))
	if m.o.Audit != nil {
		go m.o.Audit(context.Background(), "node.build.refused", node, map[string]string{"what": what, "build": b.Deployment, "project": b.Project, "service": b.Service}) // it asks the database
	}
}

// room is why this server writes nothing for a machine to a folder now, nil when it does.
func (m *Manager) room(dir string) error {
	need := uint64(setMinDisk.Get(m.o.Config, config.Instance)) / 2 //nolint:gosec // bounded by config
	if have := m.o.free(dir); have > 0 && have < need {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the disk of the server is full: %s free at %s, and it takes no image from a node with less than %s (half of build.nodes.min_free_disk). Free some space on the server, for example in Settings, Build cache, and deploy again", size(have), dir, size(need)))
	}
	return nil
}
