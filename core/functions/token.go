package functions

// A function's way to Kild's data API (D358): a token of its own, which core/dataapi
// checks, and an address on this server that serves the data API and nothing else.
//
// The token says only which function it is and when it ends. What it opens is
// read from the canvas at every request (Grant): the resources the function's
// own variables refer to in the environment's head revision. So a connection
// that is removed is refused at the next request and an open one is cut within
// functions.token.recheck, and a new connection works without a deployment.
//
// Kild gives the token to runners that can hand it over (capabilities.data_api),
// beside the manifest and never in it: runners keep manifests on disk. A
// function gets its first one right before it is deployed; the reconciler
// replaces it at half its life, so a call that starts always finds one good for
// that long (SPIRE does it at half, the kubelet at 80 %:
// https://kubernetes.io/docs/concepts/storage/projected-volumes/).
//
// A preview of a pull request from a fork gets none: its code is nobody's in
// the project (D15).

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/vars"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
)

var (
	SetTokenTTL = config.NewDuration("functions.token.ttl", 15*time.Minute, config.UnitOf("ms"), config.Range(60_000, 24*3_600_000), config.GroupOf("Functions"),
		config.Desc("Function token lifetime", "How long the token a function gets for Kild's data API (KILD_TOKEN) is good. Kild replaces it at half this time. It bounds how long one that leaked is of any use, which is only in the function it was made for. "+
			"Keep it at least three times as long as the longest call, or the calls start without a warm instance. A shorter time counts for new tokens, which every function gets at the next reconcile; one that was given before still ends when it said."))
	SetTokenRecheck = config.NewDuration("functions.token.recheck", 10*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.GroupOf("Functions"),
		config.Desc("Function token re-check", "What a function may reach is read from the canvas at every request. One that stays open (a watch, a long statement) is checked again this often, and ended when its connection is gone."))
)

// DataAPI is what the core gives functions of its data API; nil: nothing.
type DataAPI struct {
	Handler http.Handler // dataapi.Server
	// Mint makes a token of function fid.
	Mint func(envID, fid string, until time.Time) (string, error)
	// Origin is the data API's public address for a project, scheme and host only:
	// requests to it (KV_URL and QUEUE_URL variables) take the short way too.
	Origin func(projectID string) string
	// Head is an environment's head document, from memory.
	Head func(ctx context.Context, envID string) (*domain.Document, error)
	// Fork: the environment is the preview of a pull request from a fork.
	Fork func(ctx context.Context, envID string) (bool, error)
}

// ---- what a function may reach ----

// Connection is a resource a function's variables refer to: a line on the canvas.
type Connection struct {
	ID       string
	Resource *domain.Resource
	Verbs    []string // of core/dataapi
	Vars     []string // the function's variables that refer to it
}

// Connections are the connections of function fid in doc, by name. A shared
// variable draws no line (core/api wireViews), so what it refers to gives no
// right; the same for traffic that was seen.
func Connections(doc *domain.Document, fid string) []Connection {
	fn := doc.Resources[fid]
	if fn == nil || fn.Kind != domain.KindFunction {
		return nil
	}
	of, keys := map[string]*Connection{}, map[string]map[string]bool{}
	vars.NewResolver(doc).Edges(fid, func(from, to string) {
		id, key, _ := strings.Cut(to, "/")
		r := doc.Resources[id]
		if id == fid || id == "shared" || r == nil {
			return
		}
		if of[id] == nil {
			of[id], keys[id] = &Connection{ID: id, Resource: r}, map[string]bool{}
		}
		keys[id][key] = true
		if _, name, _ := strings.Cut(from, "/"); !slices.Contains(of[id].Vars, name) {
			of[id].Vars = append(of[id].Vars, name)
		}
	})
	out := make([]Connection, 0, len(of))
	for id, c := range of {
		c.Verbs = verbs(c.Resource.Kind, keys[id])
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b Connection) int { return strings.Compare(a.Resource.Name, b.Resource.Name) })
	return out
}

// verbs is what a connection allows, given the keys of the resource it refers
// to. One that takes only the narrower of a resource's two tokens gets no more
// than that token would.
func verbs(kind domain.ResourceKind, keys map[string]bool) []string {
	only := func(narrow string, full ...string) bool {
		if !keys[narrow] {
			return false
		}
		return !slices.ContainsFunc(full, func(k string) bool { return keys[k] })
	}
	switch kind {
	case domain.KindQueue:
		if only("QUEUE_PUBLISH_TOKEN", "QUEUE_TOKEN", "AWS_SECRET_ACCESS_KEY", "SQS_SECRET_ACCESS_KEY") {
			return []string{dataapi.VerbPublish}
		}
		return []string{dataapi.VerbPublish, dataapi.VerbConsume}
	case domain.KindKV:
		if only("KV_READ_TOKEN", "KV_TOKEN", "REDIS_URL", "REDIS_PASSWORD", "REDIS_PUBLIC_URL") {
			return []string{dataapi.VerbRead}
		}
		return []string{dataapi.VerbRead, dataapi.VerbWrite}
	case domain.KindBucket, domain.KindDatabase, domain.KindService: // a service that is no database is refused where it is opened
		return []string{dataapi.VerbRead, dataapi.VerbWrite}
	}
	return nil
}

// Grant is dataapi.Options.Grant: which resource function fid of envID calls
// ref (an id, or a name in any case), and what it may do there. Only what it is
// connected to is looked at, so the answer says nothing of the rest.
func (s *Service) Grant(ctx context.Context, envID, fid, ref string) (id string, verbs []string, err error) {
	if s.Data == nil {
		return "", nil, dataapi.ErrNoTokens
	}
	if fork, err := s.fork(ctx, envID); err != nil {
		return "", nil, err
	} else if fork {
		return "", nil, dataapi.ErrNoTokens
	}
	doc, err := s.Data.Head(ctx, envID)
	if err != nil {
		return "", nil, err
	}
	all := Connections(doc, fid)
	i := slices.IndexFunc(all, func(c Connection) bool { return c.ID == ref })
	if i < 0 {
		i = slices.IndexFunc(all, func(c Connection) bool { return strings.EqualFold(c.Resource.Name, ref) })
	}
	if i < 0 {
		return "", nil, dataapi.ErrNoEdge
	}
	return all[i].ID, all[i].Verbs, nil
}

type forkSeen struct {
	fork bool
	at   time.Time
}

// fork is Data.Fork, asked again after functions.token.recheck.
func (s *Service) fork(ctx context.Context, envID string) (bool, error) {
	if v, ok := s.forks.Load(envID); ok && time.Since(v.(forkSeen).at) < SetTokenRecheck.Get(s.Config, config.Instance) {
		return v.(forkSeen).fork, nil
	}
	fork, err := s.Data.Fork(ctx, envID)
	if err != nil {
		return false, fmt.Errorf("whether environment %s is a fork's preview: %w", envID, err)
	}
	s.forks.Store(envID, forkSeen{fork, time.Now()})
	return fork, nil
}

// TokenState is why function r has no token on runner ("" and "": it gets one).
func (s *Service) TokenState(ctx context.Context, envID, runner string) (state, reason string) {
	if s.Data == nil {
		return "off", "This server serves no data API to functions."
	}
	if runner == "" {
		return "no_runner", "The function has no runner yet. Pick one in its settings."
	}
	fork, err := s.fork(ctx, envID)
	if err != nil {
		return "unknown", "Kild could not read whether this environment belongs to a pull request from a fork, so it gives no token meanwhile. Try again in a moment."
	}
	if fork {
		return "fork", "Previews of pull requests from forks get no token, because nobody in the project wrote their code. What they ask of the data API is refused."
	}
	caps, err := s.lastCaps(ctx, runner)
	if err != nil {
		return "unknown", sentence(err.Error()) + "."
	}
	if !caps.GetDataApi() {
		return "unsupported", runner + " does not hand out function tokens yet. Use the function's variables: they carry each resource's address and token."
	}
	return "", ""
}

// ---- the address on this server ----

// door listens for what runners pass on. It is this machine's own loopback
// address: a request of a function to it passes no egress rule, so it serves
// the data API and nothing else, and no other machine can reach it. Programs on
// this machine can, so runners show a key, and say with it which function asks.
type door struct {
	mu   sync.Mutex
	ln   net.Listener
	srv  *http.Server
	key  string
	told map[string]bool // runners that have the address and the key
}

// The runner puts these in place of what the function sent under the names.
const (
	doorHeader     = "X-Kild-Door"
	functionHeader = "X-Kild-Function"
)

// behindDoor passes on what a runner sent, as the function it named.
func (s *Service) behindDoor(key string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		shown, id := r.Header.Get(doorHeader), r.Header.Get(functionHeader)
		r.Header.Del(doorHeader)
		r.Header.Del(functionHeader)
		if subtle.ConstantTimeCompare([]byte(shown), []byte(key)) != 1 || id == "" {
			dataapi.Problem(w, http.StatusForbidden, "only_runners", "Only for Kild's function runners",
				"This port is how functions reach the data API, through their runner. From anywhere else, use this server's own address with a resource token (KV_TOKEN, QUEUE_TOKEN) or an API token.")
			return
		}
		s.Data.Handler.ServeHTTP(w, r.WithContext(dataapi.FromFunction(r.Context(), strings.TrimSuffix(unversioned(id), devSuffix))))
	})
}

func (s *Service) openDoor() (address, key string, err error) {
	d := &s.door
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ln == nil {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", "", fmt.Errorf("the data API could not listen on 127.0.0.1 for functions: %w", err)
		}
		d.ln, d.key, d.told = ln, rand.Text(), map[string]bool{}
		d.srv = &http.Server{Handler: s.behindDoor(d.key), ReadHeaderTimeout: SetGatewayHeaderTimeout.Get(s.Config, config.Instance)}
		go func(srv *http.Server) { _ = srv.Serve(ln) }(d.srv)
		s.Log.Debug("data API for functions listening", "addr", ln.Addr().String())
	}
	return d.ln.Addr().String(), d.key, nil
}

func (s *Service) closeDoor() {
	s.door.mu.Lock()
	srv := s.door.srv
	s.door.ln, s.door.srv, s.door.told = nil, nil, nil
	s.door.mu.Unlock()
	if srv != nil {
		closeGracefully(srv)
	}
}

func (s *Service) toldDoor(runner string, now bool) (before bool) {
	s.door.mu.Lock()
	defer s.door.mu.Unlock()
	before = s.door.told[runner]
	if now && s.door.told != nil {
		s.door.told[runner] = true
	}
	return before
}

// ---- handing tokens over ----

// tokenFor is a function as its runner knows it: a development copy and an old
// version (runnerID) have the token of the function they are of.
type tokenFor struct{ on, envID, projectID string }

// giveTokens gives each function a new token on runner, or takes a fork's away.
func (s *Service) giveTokens(ctx context.Context, runner string, fns ...tokenFor) error {
	if s.Data == nil || len(fns) == 0 {
		return nil
	}
	caps, err := s.lastCaps(ctx, runner)
	if err != nil || !caps.GetDataApi() {
		return err
	}
	c, err := s.Client(runner)
	if err != nil {
		return err
	}
	req := &functionv1.SetDataApiRequest{}
	if req.Address, req.Key, err = s.openDoor(); err != nil {
		return err
	}
	until := time.Now().Add(SetTokenTTL.Get(s.Config, config.Instance))
	for _, f := range fns {
		a := &functionv1.DataAccess{FunctionId: f.on}
		fork, err := s.fork(ctx, f.envID)
		if err == nil && !fork {
			a.Token, err = s.Data.Mint(f.envID, strings.TrimSuffix(unversioned(f.on), devSuffix), until)
			a.EndsAtMs, a.Origin = until.UnixMilli(), s.Data.Origin(f.projectID)
		}
		if err != nil { // the others get theirs, and this one keeps what it has until that ends
			s.Log.Warn("a function gets no new token for the data API; trying again at the next reconcile", "runner", runner, "function", f.on, "err", err)
			continue
		}
		req.Functions = append(req.Functions, a)
	}
	if _, err := c.SetDataApi(ctx, connect.NewRequest(req)); err != nil {
		return fmt.Errorf("function runner %s did not take the functions' tokens for the data API: %s", runner, dataapi.Mask(msgOf(err)))
	}
	s.toldDoor(runner, true)
	return nil
}

// giveToken is giveTokens before a deploy. A failure does not stop it: the
// function may not need one, and the reconciler tries again.
func (s *Service) giveToken(ctx context.Context, runner string, m *functionv1.Manifest) {
	f := tokenFor{m.FunctionId, m.EnvironmentId, m.ProjectId}
	if strings.HasSuffix(f.on, devSuffix) {
		s.copies.Store(f.on, f)
	}
	if err := s.giveTokens(ctx, runner, f); err != nil {
		s.Log.Warn("a function starts without a token for the data API; trying again at the next reconcile", "runner", runner, "function", m.FunctionId, "err", err)
	}
}

// renewTokens replaces the tokens on runner that are past half their life or
// last longer than functions.token.ttl says now, and all of them when it does not
// have this server's address: it started again, or Kild did.
func (s *Service) renewTokens(ctx context.Context, runner string, caps *functionv1.Capabilities, has map[string]*functionv1.Deployment, fns map[string]tokenFor) {
	if s.Data == nil || !caps.GetDataApi() {
		return
	}
	now, ttl := time.Now(), SetTokenTTL.Get(s.Config, config.Instance)
	half, whole := now.Add(ttl/2).UnixMilli(), now.Add(ttl).UnixMilli()
	all := !s.toldDoor(runner, false)
	var due []tokenFor
	for _, id := range slices.Sorted(maps.Keys(has)) {
		f, ok := fns[id]
		if v, dev := s.copies.Load(id); dev && !ok && s.keepDev(id) {
			f, ok = v.(tokenFor), true
		}
		if ends := has[id].TokenEndsAtMs; !ok || !all && ends >= half && ends <= whole {
			continue
		}
		if fork, err := s.fork(ctx, f.envID); err == nil && fork && has[id].TokenEndsAtMs == 0 {
			continue // it has none, as it should
		}
		due = append(due, f)
	}
	if err := s.giveTokens(ctx, runner, due...); err != nil {
		s.Log.Warn("functions' tokens for the data API were not renewed; trying again at the next reconcile", "runner", runner, "functions", len(due), "err", err)
	}
}

// tokenPause is how long the reconciler may rest without a token getting old.
func (s *Service) tokenPause() time.Duration { return SetTokenTTL.Get(s.Config, config.Instance) / 4 }

// ---- keeping tokens out of what is kept and shown ----

// maskedClient is a runner whose log lines come without tokens: a function that
// prints its environment prints its token.
type maskedClient struct {
	functionv1connect.FunctionServiceClient
}

func (c maskedClient) Logs(ctx context.Context, req *connect.Request[functionv1.LogsRequest]) (*connect.Response[functionv1.LogsResponse], error) {
	res, err := c.FunctionServiceClient.Logs(ctx, req)
	if err == nil {
		maskLines(res.Msg.Lines)
	}
	return res, err
}

func maskLines(ls []*functionv1.LogLine) {
	for _, l := range ls {
		l.Text = dataapi.Mask(l.Text)
		for k, v := range l.Attrs {
			l.Attrs[k] = dataapi.Mask(v)
		}
	}
}

// maskAnswer takes tokens out of what a test run answered: it is shown in the
// dashboard. What a function answers its own callers is its own business.
func (res *Response) maskAnswer() {
	res.Body = []byte(dataapi.Mask(string(res.Body)))
	for _, vs := range res.Header {
		for i, v := range vs {
			vs[i] = dataapi.Mask(v)
		}
	}
}
