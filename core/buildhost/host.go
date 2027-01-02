// Package buildhost builds images on this machine for a Kild server that runs on
// another one (docs/36 `buildnodes`, D412). The agent of a node has one.
//
// It answers kild.builder.v1 in the place of Kild's own builders. A build gets
// one of a few places: a directory, a cgroup below that of all builds, and a
// process tree in namespaces of its own whose root is a user without rights on
// this machine. The tree has the builder and its BuildKit, stays warm for the
// next build and is ended as a whole. The source and the image go through an
// address on loopback that only this build knows the login of (gateway.go).
//
// Nothing of a build is kept here: its events stay in the builder, whose memory
// is limited, and go from there to whoever asks. This process may be the agent,
// which runs as root and must not grow with what a build prints.
package buildhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/telemetry/cgroup"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/gen/kild/component/v1/componentv1connect"
)

// Builders are the components this can run: those that build on the machine they are on.
var Builders = []string{"b/dockerfile", "b/railpack", "b/nixpacks"}

// MostMessage is the largest message, in bytes, that anybody reads from a
// builder: a build that got hold of it must not fill the memory of the agent or
// of the server. Kild's builders stay far below.
const MostMessage = 1 << 20

// OfCommand says that a build failed because one of its commands did. The text
// names that command, so nothing in it tells anything about the machine.
func OfCommand(text string) bool {
	return strings.Contains(text, "did not complete successfully") // BuildKit's words
}

// The codes of a kild.builder.v1.BuildProblem.
const (
	Checking     = "checking"      // it does not know yet
	Gone         = "gone"          // it does not have that build any more
	Busy         = "busy"          // other builds have every place
	LowDisk      = "low_disk"      // too little space to start
	DiskFull     = "disk_full"     // it ran out during the build
	NoServer     = "no_server"     // it did not reach the server for the source or the image
	NoStart      = "start"         // the builder or its BuildKit does not start
	Stopped      = "stopped"       // the agent stops, or this machine left
	NotLinux     = "not_linux"     //
	NoRoot       = "no_root"       //
	NoCgroups    = "no_cgroups"    //
	NoNamespaces = "no_namespaces" //
)

// Options configure a Host.
type Options struct {
	Dir    string            // the places are in here
	Cgroup string            // of all builds, from the root of the hierarchy
	Server http.RoundTripper // asks the server; only path, query, headers and body of a request count
	Log    *slog.Logger
	// Init runs Init of this package, and Builder a component named by one more argument.
	Init, Builder []string
	FirstUID      func() uint32        // place n has the 65536 users from here plus n*65536 on
	Stop          func() time.Duration // how long what is ended may take to be gone
	Start         func() time.Duration // how long a builder may take to answer
	Look          func() time.Duration // between two looks at a running build
	// Peer is the user at the other end of a unix socket.
	Peer func(net.Conn) (uid int, ok bool)

	tree func(p *place, component, token string) (*tree, error) // tests
	free func(path string) uint64                               // tests
}

// Host builds for a server.
type Host struct {
	o Options

	closing sync.Mutex // before mu: a second one would wait for the places that the first one keeps
	mu      sync.Mutex
	closed  bool
	places  []*place
	builds  map[string]*oneBuild // by the right of each
}

// place is where one build at a time runs. What is not mu's belongs to its build.
type place struct {
	n     int
	dir   string
	build *oneBuild // mu
	idle  *time.Timer

	tree      *tree
	component string // what tree runs
}

// oneBuild is a build that runs, or did a moment ago.
type oneBuild struct {
	deployment string
	cancel     context.CancelCauseFunc
	watchers   int         // mu
	left       *time.Timer // mu; runs while nobody watches

	ready  chan struct{} // closed once the builder has it, or done is
	inner  *builderv1.BuildRequest
	client builderv1connect.BuilderServiceClient // nil when it never got that far

	done   chan struct{} // closed once it is over, with these:
	usage  *builderv1.BuildUsage
	result *builderv1.BuildResult
	err    error
}

// New makes a Host, and ends what one before it left on this machine.
func New(o Options) *Host {
	h := &Host{o: o, builds: map[string]*oneBuild{}}
	if h.o.free == nil {
		h.o.free = Free
	}
	if h.o.tree == nil {
		h.o.tree = h.isolated
		h.sweep()
	}
	return h
}

// keepEnded is how long a build that is over can still be asked for its result:
// the connection may have been cut in its last second.
const keepEnded = time.Minute

var errStopped = errors.New("the agent of this machine stops")

// problem is an error of this machine: another one may build the same.
func problem(code string, free, need uint64, err error) error {
	e := connect.NewError(connect.CodeUnavailable, err)
	if d, derr := connect.NewErrorDetail(&builderv1.BuildProblem{Code: code, FreeBytes: free, NeedBytes: need, Detail: err.Error()}); derr == nil {
		e.AddDetail(d)
	}
	return e
}

// Mount serves the builders on mux, under /components/<name>/ as other components of an agent.
func (h *Host) Mount(mux *http.ServeMux) {
	for _, id := range Builders {
		p := "/components/" + strings.TrimPrefix(id, "b/")
		_, next := builderv1connect.NewBuilderServiceHandler(&service{h: h, component: id})
		mux.Handle(p+"/", http.StripPrefix(p, next))
	}
}

type service struct {
	builderv1connect.UnimplementedBuilderServiceHandler
	h         *Host
	component string
}

func (s *service) Cancel(_ context.Context, req *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	for _, b := range s.h.builds {
		if b.inner.BuildId == req.Msg.BuildId && !over(b) {
			b.cancel(connect.NewError(connect.CodeCanceled, errors.New("cancelled by the server")))
			return connect.NewResponse(&builderv1.CancelResponse{Cancelled: true}), nil
		}
	}
	return connect.NewResponse(&builderv1.CancelResponse{}), nil
}

func over(b *oneBuild) bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

var rightRe = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`) // a part of a path

func (s *service) Build(ctx context.Context, req *connect.Request[builderv1.BuildRequest], stream *connect.ServerStream[builderv1.BuildResponse]) error {
	r := req.Msg
	if err := check(r); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	b, err := s.h.find(s.component, r)
	if err != nil {
		return err
	}
	defer s.h.leave(b, time.Duration(r.Remote.DetachMs)*time.Millisecond)
	return watch(ctx, b, stream.Send)
}

// check refuses what the server never asks a machine for. That it does not is
// how a mistake there can never send a login of a repository out.
func check(r *builderv1.BuildRequest) error {
	_, git := r.GetSource().GetKind().(*builderv1.Source_Git)
	_, image, ok := strings.Cut(r.ImageRef, "/")
	switch {
	case r.Remote == nil || !rightRe.MatchString(r.Remote.Right):
		return errors.New("a build on another machine needs its right (remote.right)")
	case r.BuildId == "" || r.Remote.Deployment == "":
		return errors.New("a build on another machine needs build_id and remote.deployment")
	case git:
		return errors.New("a build on another machine gets its source packed, and never a repository")
	case !ok || image == "":
		return fmt.Errorf("%q is no image to build", r.ImageRef)
	case r.Isolation != nil || r.GetResources().GetCgroup() != "" || len(r.GetCache().GetImports())+len(r.GetCache().GetExports()) > 0:
		return errors.New("a build on another machine has no microVM, no cgroup and no caches of the server")
	}
	for _, c := range slices.Concat(r.Remote.Shared.GetImports(), r.Remote.Shared.GetExports()) {
		if c.GetType() != "registry" || !sharedRe.MatchString(c.GetAttrs()["ref"]) || len(c.GetSecretAttrs()) > 0 {
			return errors.New("the build cache that machines share is in the server's registry, and needs no login")
		}
	}
	return nil
}

// sharedRe is a repository with its tag, and no host: a build asks nobody but its server for a cache.
var sharedRe = regexp.MustCompile(`^[a-z0-9]+([._/-]+[a-z0-9]+)*:[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

// shared are the caches that machines share, as BuildKit takes them: always as an
// image manifest, which is all the server accepts, and never worth a failed build.
func shared(from []*buildcachev1.CacheRef, export bool) (out []*buildcachev1.CacheRef) {
	for _, r := range from {
		attrs := map[string]string{"ref": r.Attrs["ref"]}
		if export {
			attrs["image-manifest"], attrs["oci-mediatypes"], attrs["ignore-error"] = "true", "true", "true"
			for _, k := range []string{"mode", "compression"} {
				if v := r.Attrs[k]; v != "" {
					attrs[k] = v
				}
			}
		}
		out = append(out, &buildcachev1.CacheRef{Type: "registry", Attrs: attrs})
	}
	return out
}

// find is the build r is about, which starts with the first call for it.
// Whoever got it says so when he goes (leave).
func (h *Host) find(component string, r *builderv1.BuildRequest) (*oneBuild, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.builds[r.Remote.Right]
	switch {
	case b != nil:
	case h.closed:
		return nil, problem(Stopped, 0, 0, errStopped)
	case r.Remote.Attach:
		return nil, problem(Gone, 0, 0, errors.New("this machine does not have the build any more: its agent was restarted, or nobody watched it for too long"))
	default:
		ctx, cancel := context.WithCancelCause(context.Background()) // it goes on while the connection is cut
		b = &oneBuild{deployment: r.Remote.Deployment, cancel: cancel, inner: inner(r), ready: make(chan struct{}), done: make(chan struct{})}
		h.builds[r.Remote.Right] = b
		go h.run(ctx, b, component, r)
	}
	b.watchers++
	if b.left != nil {
		b.left.Stop()
		b.left = nil
	}
	return b, nil
}

// leave ends a build that nobody watched for the time detach.
func (h *Host) leave(b *oneBuild, detach time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if b.watchers--; b.watchers > 0 || over(b) {
		return
	}
	b.left = time.AfterFunc(detach, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if b.watchers == 0 {
			b.cancel(problem(Gone, 0, 0, fmt.Errorf("the server did not ask for this build for %s", detach)))
		}
	})
}

// watch sends everything of a build from its first event on, and how it ended.
func watch(ctx context.Context, b *oneBuild, send func(*builderv1.BuildResponse) error) error {
	select {
	case <-b.ready:
	case <-ctx.Done():
		return ctx.Err()
	}
	if b.client != nil { // it has the build by its id for a while, so this only follows it. A later one here has another login
		stream, err := b.client.Build(ctx, connect.NewRequest(b.inner))
		for err == nil && stream.Receive() {
			if m := stream.Msg(); m.GetHold() == nil && m.GetUsage() == nil && m.GetResult() == nil {
				err = send(m)
			}
		}
		if stream != nil {
			_ = stream.Close()
		}
	}
	select {
	case <-b.done: // run says how it ended
	case <-ctx.Done():
		return ctx.Err()
	}
	if b.usage != nil {
		if err := send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Usage{Usage: b.usage}}); err != nil {
			return err
		}
	}
	if b.err != nil {
		return b.err
	}
	return send(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Result{Result: b.result}})
}

func (h *Host) run(ctx context.Context, b *oneBuild, component string, r *builderv1.BuildRequest) {
	result, err := h.build(ctx, b, component, r)
	if err == nil && result == nil {
		err = connect.NewError(connect.CodeInternal, errors.New("the builder returned no result"))
	}
	if ctx.Err() != nil { // whatever it said: this is why
		result, err = nil, context.Cause(ctx)
	}
	b.cancel(nil)
	h.mu.Lock()
	defer h.mu.Unlock()
	b.result, b.err = result, err
	close(b.done)
	if b.client == nil {
		close(b.ready)
	}
	if b.left != nil {
		b.left.Stop()
	}
	time.AfterFunc(keepEnded, func() { h.mu.Lock(); defer h.mu.Unlock(); delete(h.builds, r.Remote.Right) })
}

// inner is what the builder gets of a request; the addresses of its gateway follow.
func inner(r *builderv1.BuildRequest) *builderv1.BuildRequest {
	in := proto.CloneOf(r)
	in.Remote = nil
	in.Resources = &builderv1.BuildResources{TimeoutMs: r.GetResources().GetTimeoutMs()} // the place has the limits
	if r.Cache != nil {
		c := r.Cache
		in.Cache = &buildcachev1.CacheDescriptors{Disabled: c.Disabled, MountNamespace: c.MountNamespace, OwnKey: c.OwnKey, Fresh: c.Fresh, DropBefore: c.DropBefore, Clear: c.Clear}
	}
	if s := r.Remote.GetShared(); s != nil {
		if in.Cache == nil {
			in.Cache = &buildcachev1.CacheDescriptors{}
		}
		in.Cache.Imports, in.Cache.Exports = shared(s.Imports, false), shared(s.Exports, true)
	}
	return in
}

func (h *Host) build(ctx context.Context, b *oneBuild, component string, r *builderv1.BuildRequest) (*builderv1.BuildResult, error) {
	p, err := h.take(ctx, b, r.Remote)
	if err != nil {
		return nil, err
	}
	warm := false // whether what runs here may go on for the next build
	defer func() { h.give(p, warm, r) }()
	if p.tree != nil && (p.component != component || p.tree.over()) {
		h.end(p) // with its cgroup, so this comes before the limits
	}
	if err := h.limit(p, r); err != nil {
		return nil, problem(NoCgroups, 0, 0, err)
	}
	client, err := h.builder(ctx, p, component, r.Remote.BuilderConfig)
	if err != nil {
		return nil, problem(NoStart, 0, 0, err)
	}
	gw, err := openGateway(h.o.Server, r.Remote.Right, r.Remote.Shared, time.Duration(r.Remote.DetachMs)*time.Millisecond, h.o.Look(), h.o.Log)
	if err != nil {
		return nil, problem(NoStart, 0, 0, err)
	}
	defer gw.close()
	gw.give(b.inner)

	ctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	looked := make(chan struct{})
	go func() { defer close(looked); b.usage = h.look(ctx, p, r.Remote.MinFreeDisk, end) }()
	b.client = client
	close(b.ready)
	result, ended, err := h.follow(ctx, client, b.inner)
	died, cause := p.tree.over(), context.Cause(ctx)
	end(nil)
	<-looked
	// A builder that ended the commands of a build itself clears what it left, which nobody
	// could do once the builder is gone.
	warm = r.Cache.GetClear() && ended && !died && b.usage.GetKilled() == 0 && connect.CodeOf(err) != connect.CodeUnavailable
	switch code := connect.CodeOf(err); {
	case err == nil:
		warm = true
	case cause != nil:
		return nil, cause
	case b.usage.GetKilled() > 0: // the server knows the words, and trying again ends the same way
		return nil, connect.NewError(connect.CodeAborted, errors.New(message(err)))
	case died:
		return nil, problem(NoStart, 0, 0, errors.New("the builder ended in the middle of the build"+p.tree.said()))
	case gw.broken.Load(): // the source is asked for once, and for the image BuildKit gave up
		warm = true
		return nil, problem(NoServer, 0, 0, errors.New(message(err)))
	case code == connect.CodeResourceExhausted, strings.Contains(err.Error(), "no space left on device") && !OfCommand(err.Error()):
		return nil, problem(DiskFull, h.o.free(p.dir), r.Remote.MinFreeDisk, errors.New(message(err)))
	case code == connect.CodeUnavailable:
		if strings.Contains(err.Error(), brokenState) { // a power cut in the middle of a write: it would never start again
			h.forget(p)
		}
		return nil, problem(NoStart, 0, 0, errors.New(message(err)))
	default: // its own code or its Dockerfile
		warm = true
	}
	return result, err
}

// brokenState is how the builder says that BuildKit ended by itself while it started.
const brokenState = "buildkitd exited while starting"

func message(err error) string {
	if ce := new(connect.Error); errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// follow starts the build and waits for its end. ended is false when its builder
// may still be at it. One that has to clear the cache is told to end the build,
// as it goes on for a while when somebody only stops to listen.
func (h *Host) follow(ctx context.Context, c builderv1connect.BuilderServiceClient, r *builderv1.BuildRequest) (result *builderv1.BuildResult, ended bool, err error) {
	own, leave := context.WithCancel(context.WithoutCancel(ctx))
	defer leave()
	defer context.AfterFunc(ctx, func() {
		h.mu.Lock()
		closed := h.closed
		h.mu.Unlock()
		if !r.Cache.GetClear() || closed {
			leave()
			return
		}
		time.AfterFunc(h.o.Stop(), leave)
		_, _ = c.Cancel(own, connect.NewRequest(&builderv1.CancelRequest{BuildId: r.BuildId}))
	})()
	defer func() { ended = own.Err() == nil }() // before leave
	stream, err := c.Build(own, connect.NewRequest(r))
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = stream.Close() }()
	for stream.Receive() {
		if m := stream.Msg().GetResult(); m != nil {
			result, m.Sbom, m.Provenance = m, nil, nil // nobody asks for them, and it is kept for a while
		}
	}
	return result, false, stream.Err()
}

// ---- places ----

// take waits for a place. What is left of an older build of the same deployment
// ends first, and so does one that nobody watches when every place is taken: the
// server was restarted and does not know it any more.
func (h *Host) take(ctx context.Context, b *oneBuild, r *builderv1.Remote) (*place, error) {
	atOnce := int(max(1, r.AtOnce))
	for {
		p, old := h.pick(b, atOnce)
		if p != nil {
			if err := h.room(p, r.MinFreeDisk); err != nil {
				h.end(p)
				h.release(p)
				return nil, err
			}
			go h.clear(func(x *place) bool { return x.n >= atOnce }) // somebody lowered the number, so no build comes there any more
			return p, nil
		}
		if old == nil {
			return nil, problem(Busy, 0, 0, fmt.Errorf("%d builds run on this machine, as many as may (build.nodes.concurrency)", atOnce))
		}
		old.cancel(problem(Gone, 0, 0, errors.New("the server started this build again")))
		select {
		case <-old.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// pick is a free place, or the build that has to end first; neither: all are taken.
func (h *Host) pick(b *oneBuild, atOnce int) (p *place, old *oneBuild) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.grow(atOnce)
	for _, x := range h.places {
		if x.build != nil && x.build.deployment == b.deployment {
			return nil, x.build
		}
	}
	for _, x := range h.places[:atOnce] { // the first one has the warmest cache
		switch {
		case x.build == nil && p == nil:
			p = x
		case x.build != nil && x.build.watchers == 0: // or it is only being cleaned (claim)
			old = x.build
		}
	}
	if p != nil {
		p.build = b
		if p.idle != nil {
			p.idle.Stop()
			p.idle = nil
		}
		return p, nil
	}
	return nil, old
}

// grow has at least n places, and one for every cache that was here before this
// process. Callers hold mu.
func (h *Host) grow(n int) {
	if h.places == nil {
		before, _ := os.ReadDir(h.o.Dir) // none, while nothing was ever built here
		for _, d := range before {
			if i, err := strconv.Atoi(d.Name()); err == nil && i < checkPlace {
				n = max(n, i+1)
			}
		}
	}
	for i := len(h.places); i < n; i++ {
		h.places = append(h.places, &place{n: i, dir: filepath.Join(h.o.Dir, strconv.Itoa(i))})
	}
}

// checkPlace is the number of the place in which Check tries. No build has it.
const checkPlace = 1 << 10

// clear deletes the caches in free places, those that which picks.
func (h *Host) clear(which func(*place) bool) {
	h.mu.Lock()
	if !h.closed {
		h.grow(0)
	}
	all := slices.Clone(h.places)
	h.mu.Unlock()
	for _, x := range all {
		if !which(x) {
			continue
		}
		if c := h.claim(x); c != nil {
			h.forget(x)
			h.release(x)
			close(c.done)
		}
	}
}

// Clear deletes the build caches of this machine: it is not for builds any more.
// A build that runs goes on, and keeps its own until the next time.
func (h *Host) Clear() { h.clear(func(*place) bool { return true }) }

// give returns a place. Its processes go on for the next build only after one
// that ended by itself.
func (h *Host) give(p *place, warm bool, r *builderv1.BuildRequest) {
	if !warm {
		h.end(p)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	p.build = nil
	if p.tree == nil || h.closed {
		return
	}
	idle := time.Duration(r.Remote.IdleMs) * time.Millisecond
	if r.Cache.GetClear() { // its builder is at that now
		idle = max(idle, h.o.Stop())
	}
	p.idle = time.AfterFunc(idle, func() {
		if c := h.claim(p); c != nil {
			h.end(p)
			h.release(p)
			close(c.done)
		}
	})
}

// claim keeps builds out of a free place until it is released and done is
// closed: they wait for it as for a build. nil: a build has the place.
func (h *Host) claim(p *place) *oneBuild {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p.build != nil {
		return nil
	}
	p.build = &oneBuild{cancel: func(error) {}, done: make(chan struct{})}
	return p.build
}

func (h *Host) release(p *place) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p.build = nil
}

// end ends everything that runs in a place.
func (h *Host) end(p *place) {
	if p.tree == nil {
		return
	}
	if err := p.tree.End(h.o.Stop()); err != nil {
		h.o.Log.Warn("what is left of a build could not be ended; it is tried again before the next one", "place", p.dir, "err", err)
	}
	p.tree = nil
	h.clean(p.dir)
}

// forget deletes a place's cache. A build made what is in there, so nothing in
// it is followed out of it: this process may be root.
func (h *Host) forget(p *place) {
	h.end(p)
	if err := os.RemoveAll(p.dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		h.o.Log.Warn("could not delete a build cache", "folder", p.dir, "err", err)
	}
}

// room makes sure that a build has space. Caches of builds are the first to go:
// a machine must not stop building because of what it built.
func (h *Host) room(p *place, need uint64) error {
	if err := makeDir(h.o.Dir); err != nil {
		return problem(NoStart, 0, 0, err)
	}
	if h.o.free(h.o.Dir) >= need {
		return nil
	}
	h.forget(p)
	h.Clear()
	if have := h.o.free(h.o.Dir); have < need {
		return problem(LowDisk, have, need, fmt.Errorf("only %d bytes are free at %s", have, h.o.Dir))
	}
	h.o.Log.Info("deleted the build caches of this machine, as its disk was nearly full", "folder", h.o.Dir)
	return nil
}

// limit holds all builds to what they may have together, and this one to its own.
func (h *Host) limit(p *place, r *builderv1.BuildRequest) error {
	if h.o.Cgroup == "" {
		return nil
	}
	set := func(cpu uint32, memory uint64, pids uint32) []cgroup.Limit {
		text := func(n uint64) string {
			if n == 0 {
				return "max"
			}
			return strconv.FormatUint(n, 10)
		}
		return []cgroup.Limit{{File: "cpu.max", Value: cgroup.CPUMax(cpu), Must: cpu > 0}, {File: "memory.max", Value: text(memory), Must: memory > 0},
			{File: "memory.swap.max", Value: "0"}, // with swap a build over its limit makes the whole machine slow instead
			{File: "pids.max", Value: text(uint64(pids)), Must: pids > 0}}
	}
	// Its weight counts beside the services' cgroup, so it is the outermost one's.
	top, _, _ := strings.Cut(strings.TrimPrefix(h.o.Cgroup, "/"), "/")
	w := strconv.Itoa(int(min(max(r.Remote.Weight, 1), 10_000)))
	return errors.Join(
		cgroup.Make("/"+top, []cgroup.Limit{{File: "cpu.weight", Value: w}, {File: "io.weight", Value: w}}),
		cgroup.Make(h.o.Cgroup, set(r.Remote.CpuMillis, r.Remote.MemoryBytes, 0)),
		cgroup.Make(h.cgroup(p), set(r.GetResources().GetCpuMillis(), r.GetResources().GetMemoryBytes(), r.Remote.Pids)))
}

func (h *Host) cgroup(p *place) string { return path.Join(h.o.Cgroup, strconv.Itoa(p.n)) }

// look watches a running build until ctx ends: what it uses, and the disk. It
// ends the build before the disk is full, as the services need it too.
func (h *Host) look(ctx context.Context, p *place, need uint64, end context.CancelCauseFunc) *builderv1.BuildUsage {
	read := func() cgroup.Sample {
		if h.o.Cgroup == "" {
			return cgroup.Sample{Time: time.Now()}
		}
		s, err := cgroup.Read(h.cgroup(p))
		if err != nil {
			s.Time = time.Now()
		}
		return s
	}
	first := read()
	last, peak := first, first.MemoryBytes
	t := time.NewTicker(h.o.Look())
	defer t.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-t.C:
			if have := h.o.free(p.dir); have > 0 && have < need/2 {
				end(problem(DiskFull, have, need, fmt.Errorf("only %d bytes were left at %s", have, p.dir)))
			}
		}
		if s := read(); s.CPUUsageUsec >= last.CPUUsageUsec {
			last, peak = s, max(peak, s.MemoryBytes)
		}
	}
	u := &builderv1.BuildUsage{MemoryPeakBytes: peak, DurationMs: last.Time.Sub(first.Time).Milliseconds()}
	if last.CPUUsageUsec > first.CPUUsageUsec {
		u.CpuUsec = last.CPUUsageUsec - first.CPUUsageUsec
	}
	if last.OOMKills > first.OOMKills {
		u.Killed, u.OverLimit = uint32(min(last.OOMKills-first.OOMKills, 1<<30)), last.OOMs > first.OOMs //nolint:gosec // bounded
	}
	return u
}

// ---- the builder ----

// builder is the running builder of a place, with the settings it has on the server.
func (h *Host) builder(ctx context.Context, p *place, component, config string) (builderv1connect.BuilderServiceClient, error) {
	if p.tree == nil {
		if err := h.start(ctx, p, component); err != nil {
			return nil, err
		}
	}
	raw, err := settings(p.dir, config)
	if err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, h.o.Start())
	defer cancel()
	_, err = componentv1connect.NewComponentServiceClient(p.tree.Client, "http://builder").Configure(cctx, connect.NewRequest(&componentv1.ConfigureRequest{Config: raw, InstanceId: "buildhost"}))
	if err != nil {
		return nil, fmt.Errorf("the builder does not take its settings: %w", err)
	}
	return builderv1connect.NewBuilderServiceClient(p.tree.Client, "http://builder", connect.WithReadMaxBytes(MostMessage)), nil
}

// settings are the server's settings of a builder, with everything about the
// machine it runs on replaced: its folders, its BuildKit and where images go.
func settings(dir, config string) ([]byte, error) {
	set := map[string]any{}
	if config != "" {
		if err := json.Unmarshal([]byte(config), &set); err != nil {
			return nil, fmt.Errorf("the server's settings of the builder are no JSON: %w", err)
		}
	}
	for k, v := range map[string]any{
		"workDir": path.Join(filepath.ToSlash(dir), "work"), "secretDir": secretDir,
		// The builder is root of namespaces of its own, which is what RootlessKit
		// would make for BuildKit; BuildKit has to know it.
		"rootless": "never", "daemonExtraArgs": []string{"--rootless"}, "buildkitAddress": "",
		"registryInsecure": true, "mirrors": false, // the gateway is on loopback, and the server's cache of images is not offered
		"platforms": []string{}, "maxParallel": 1, "allowLocalSources": false,
	} {
		set[k] = v
	}
	return json.Marshal(set)
}

// secretDir is where the builder writes the logins of a build: memory (Init).
const secretDir = "/run/kild"

// ---- the end ----

// Close ends every build and everything they started. Nothing starts after it.
func (h *Host) Close() { h.close(errStopped, false) }

// Forget is Close for a machine that builds for this server no more: the caches go too.
func (h *Host) Forget() {
	h.close(errors.New("this machine left the server"), true)
	if err := os.RemoveAll(h.o.Dir); err != nil {
		h.o.Log.Warn("could not delete the folder of builds", "folder", h.o.Dir, "err", err)
	}
}

func (h *Host) close(why error, forget bool) {
	h.closing.Lock()
	defer h.closing.Unlock()
	defer func() { h.mu.Lock(); h.places = nil; h.mu.Unlock() }()
	h.mu.Lock()
	h.closed = true
	places := h.places
	var wait []*oneBuild
	for _, b := range h.builds {
		if !over(b) {
			b.cancel(problem(Stopped, 0, 0, why))
			wait = append(wait, b)
		}
	}
	h.mu.Unlock()
	for _, b := range wait {
		<-b.done
	}
	var wg sync.WaitGroup
	for _, p := range places {
		if p.idle != nil {
			p.idle.Stop()
		}
		wg.Go(func() {
			for h.claim(p) == nil { // its idle timer may be ending it at this moment
				h.mu.Lock()
				b := p.build
				h.mu.Unlock()
				if b != nil {
					<-b.done
				}
			}
			h.end(p)
			if forget {
				h.forget(p)
			}
		})
	}
	wg.Wait()
}

// Open lets builds start again after Close or Forget: this machine joined another server.
func (h *Host) Open() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = false
}
