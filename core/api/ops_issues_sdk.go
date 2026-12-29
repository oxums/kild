package api

// The key of a service for errors from Sentry's SDKs, and the source maps of its deployments (D384). The
// addresses the SDKs send to are in ops_issues_ingest.go.
//
// The switch, the key and the allowed origins are one record of the service and not a part of its settings: turning
// it on needs no deployment, and a rollback does not bring an old key back.

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/net/idna"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/issues"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/static"
	"github.com/lu2000luk/kild/core/store"
)

const kindIssueKey = "issues.key"

// issueKey is what is stored of a service's key. The key is public by design: every visitor of a page has it.
type issueKey struct {
	Number  int64     `json:"number"` // the project id of the DSN: SDKs want digits
	Key     string    `json:"key"`
	Old     string    `json:"old,omitempty"` // the one before, until OldEnds
	OldEnds time.Time `json:"oldEnds,omitzero"`
	On      bool      `json:"on"`
	Origins []string  `json:"origins,omitempty"` // empty: every one
	MadeAt  time.Time `json:"madeAt"`

	service string
	project string
}

// fits reports whether a key a request brought is this one, or the one before.
func (k *issueKey) fits(key string, now time.Time) bool {
	return key != "" && (key == k.Key || key == k.Old && now.Before(k.OldEnds))
}

// allows reports whether pages of an origin may send. Servers and tunnels send none.
func (k *issueKey) allows(origin string) bool {
	return origin == "" || len(k.Origins) == 0 || slices.Contains(k.Origins, strings.ToLower(origin))
}

// issueKeys is every service's key in memory: the addresses are open to the internet, and none of their requests
// asks the database who it is for.
type issueKeys struct {
	mu        sync.RWMutex
	loaded    bool
	byService map[string]*issueKey // never changed once they are in here
	byNumber  map[int64]*issueKey
}

// on are the services that take errors.
func (k *issueKeys) on() (out []string) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	for id, x := range k.byService {
		if x.On {
			out = append(out, id)
		}
	}
	return out
}

func (s *Server) loadIssueKeys(ctx context.Context) error {
	k := &s.issues().keys
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.loaded {
		return nil
	}
	byService, byNumber := map[string]*issueKey{}, map[int64]*issueKey{}
	for p := (store.Page{Limit: 500}); ; {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: kindIssueKey}, p)
		if err != nil {
			return err
		}
		for _, r := range l.Items {
			x := &issueKey{service: r.ID, project: r.ScopeID}
			if err := json.Unmarshal(r.Data, x); err != nil {
				s.log.Warn("a service's key for errors cannot be read; make a new one on its Errors page", "service", r.ID, "err", err)
				continue
			}
			byService[r.ID], byNumber[x.Number] = x, x
		}
		if l.Next == "" {
			break
		}
		p.After = l.Next
	}
	k.byService, k.byNumber, k.loaded = byService, byNumber, true
	return nil
}

// issueKeyOf is a service's key, or nil.
func (s *Server) issueKeyOf(service string) *issueKey {
	k := &s.issues().keys
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.byService[service]
}

func (s *Server) saveIssueKey(ctx context.Context, x *issueKey) error {
	data, err := json.Marshal(x)
	if err != nil {
		return err
	}
	if err := s.st.PutRecord(ctx, &store.Record{Kind: kindIssueKey, ID: x.service, Scope: "project", ScopeID: x.project, Data: data}); err != nil {
		return err
	}
	k := &s.issues().keys
	k.mu.Lock()
	defer k.mu.Unlock()
	if old := k.byService[x.service]; old != nil {
		delete(k.byNumber, old.Number)
	}
	k.byService[x.service], k.byNumber[x.Number] = x, x
	s.issueSDKChanged(x.project, x.service, "")
	return nil
}

// issueSDKChanged tells who looks that a service's key or counts changed, or the source maps of a deployment.
func (s *Server) issueSDKChanged(project, service, deployment string) {
	s.bus.PublishEphemeral(store.NewEvent(context.Background(), domain.TopicProject(project)+".issues", "issues.sdk.changed", project, map[string]any{"service": service, "deployment": deployment}))
}

// dropIssueKeys removes the keys of services that are gone and that no undo brings back; service "": looks at every one.
func (s *Server) dropIssueKeys(ctx context.Context, service string) {
	k := &s.issues().keys
	k.mu.RLock()
	var gone []string
	for id := range k.byService {
		if service == "" || id == service {
			gone = append(gone, id)
		}
	}
	k.mu.RUnlock()
	for _, id := range gone {
		if _, err := s.index.env(ctx, id); !errors.Is(err, store.ErrNotFound) || s.mayReturn(ctx, "", id) { // D379
			continue
		}
		if err := s.dropIssueKey(ctx, id); err != nil {
			s.log.Warn("the key for errors of a deleted service was not removed; it adds errors to nothing", "service", id, "err", err)
		}
	}
}

func (s *Server) dropIssueKey(ctx context.Context, service string) error {
	if err := s.st.DeleteRecord(ctx, kindIssueKey, service); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	k := &s.issues().keys
	k.mu.Lock()
	defer k.mu.Unlock()
	if x := k.byService[service]; x != nil {
		delete(k.byService, service)
		delete(k.byNumber, x.Number)
	}
	return nil
}

func newIssueKey(service, project string, taken func(int64) bool) (*issueKey, error) {
	x := &issueKey{service: service, project: project, MadeAt: time.Now().UTC()}
	for {
		n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
		if err != nil {
			return nil, err
		}
		if x.Number = 1_000_000_000 + n.Int64(); !taken(x.Number) { // ten digits: more than some SDKs' integers hold is refused by them
			break
		}
	}
	var err error
	x.Key, err = randomIssueKey()
	return x, err
}

func randomIssueKey() (string, error) {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	return hex.EncodeToString(b), err
}

// ---- views ----

// IssueKeyView is how a service takes errors from Sentry's SDKs.
type IssueKeyView struct {
	Enabled     bool           `json:"enabled"`
	DSN         string         `json:"dsn,omitempty" doc:"The value for SENTRY_DSN. Absent before it was turned on for the first time, and while Kild does not know its own address."`
	Address     string         `json:"address,omitempty" doc:"Where SDKs send to."`
	Number      int64          `json:"number,omitempty" doc:"The project number of the DSN."`
	Key         string         `json:"key,omitempty" doc:"The public key of the DSN. Everybody who opens a page with the SDK has it. It adds errors to this service and does nothing else."`
	OldKeyUntil time.Time      `json:"oldKeyUntil,omitzero" doc:"The key from before the last renewal works until then."`
	Origins     []string       `json:"origins" nullable:"false" doc:"Pages that may send, such as https://shop.example.com. Empty: every page."`
	Counts      IssueKeyCounts `json:"counts"`
	Warnings    []string       `json:"warnings" nullable:"false" doc:"What would keep errors from arriving, and what to do about it."`
	CanEdit     bool           `json:"canEdit"`
}

// IssueKeyCounts says what arrived since Kild started.
type IssueKeyCounts struct {
	Received int64     `json:"received" doc:"Errors taken."`
	Ignored  int64     `json:"ignored" doc:"Traces, sessions, replays and other things that are not errors. Kild does not keep them, and tells the SDK to stop sending them."`
	Limited  int64     `json:"limited" doc:"Told to wait, because of issues.sdk.rate, issues.sdk.address_rate or a full queue."`
	Refused  int64     `json:"refused" doc:"With a wrong key or from a page that may not send."`
	Broken   int64     `json:"broken" doc:"Could not be read, or were too large."`
	LastAt   time.Time `json:"lastAt,omitzero" doc:"When the newest error arrived."`
}

// IssueKeyChange changes how a service takes errors. Absent fields stay.
type IssueKeyChange struct {
	Enabled *bool     `json:"enabled,omitempty" doc:"Off: the address answers 404. The key stays for when you turn it on again."`
	Renew   bool      `json:"renew,omitempty" doc:"Make a new key. The one before works for issues.sdk.key_overlap longer. Until then renewing again is refused: send endOld first."`
	EndOld  bool      `json:"endOld,omitempty" doc:"The key from before a renewal stops working now, for example because somebody floods it."`
	Origins *[]string `json:"origins,omitempty" maxItems:"50" doc:"Pages that may send, such as https://shop.example.com. Empty: every page."`
}

func (s *Server) issueKeyView(ctx context.Context, project, env, service string, res *domain.Resource, edit bool) *IssueKeyView {
	v := &IssueKeyView{Origins: []string{}, Warnings: []string{}, CanEdit: edit, Counts: s.issues().gate.counts(service)}
	base := s.issuesAddress()
	x := s.issueKeyOf(service)
	if x == nil {
		x = &issueKey{}
	}
	v.Enabled, v.Number, v.Key = x.On, x.Number, x.Key
	if x.Origins != nil {
		v.Origins = x.Origins
	}
	if time.Now().Before(x.OldEnds) {
		v.OldKeyUntil = x.OldEnds
	}
	warn := func(format string, a ...any) { v.Warnings = append(v.Warnings, fmt.Sprintf(format, a...)) }
	if !issues.SetEnabled.Get(s.cfg, config.Instance) {
		warn("Grouping errors is off for all of Kild, so nothing sent is kept. Turn on issues.enabled.")
	} else if !s.issues().svc.Enabled(project, env) {
		warn("Grouping errors is off for this project, so nothing sent is kept. Turn on issues.project.")
	}
	u, err := url.Parse(base)
	switch {
	case base == "":
		warn("Kild does not know the address it is reached at, so there is no DSN to copy. Set server.public_url, or issues.sdk.url when your apps reach Kild at another address.")
		return v
	case err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https":
		warn("%q is not an address SDKs can send to: write it like https://kild.example.com, in issues.sdk.url or server.public_url.", base)
		return v
	}
	v.Address = base
	if x.Key != "" {
		v.DSN = fmt.Sprintf("%s://%s@%s%s/%d", u.Scheme, x.Key, u.Host, strings.TrimRight(u.Path, "/"), x.Number)
	}
	if h := u.Hostname(); h == "localhost" || h == "127.0.0.1" || h == "::1" {
		warn("%s is reached from this machine only: browsers of visitors and services in containers cannot send there. Set server.public_url to the address Kild has from outside, or issues.sdk.url.", base)
	} else if u.Scheme == "http" && issuePagesSecure(res) {
		warn("This service is served over https, and browsers do not let such a page send to %s (mixed content). Serve Kild over https and set server.public_url or issues.sdk.url to that address. Errors from the server side arrive anyway.", base)
	}
	return v
}

// issuesAddress is where SDKs reach this Kild.
func (s *Server) issuesAddress() string {
	return cmp.Or(strings.TrimRight(strings.TrimSpace(issues.SetSDKURL.Get(s.cfg, config.Instance)), "/"), s.publicURL())
}

// issuePagesSecure: it has a name on the internet, which Kild's router serves over https.
func issuePagesSecure(r *domain.Resource) bool {
	var spec struct {
		Config struct {
			Domains []struct {
				Host string `json:"host"`
			} `json:"domains"`
		} `json:"config"`
	}
	if r == nil || json.Unmarshal(r.Spec, &spec) != nil {
		return false
	}
	return slices.ContainsFunc(spec.Config.Domains, func(d struct {
		Host string `json:"host"`
	}) bool {
		return d.Host != "" && !strings.HasSuffix(d.Host, "localhost")
	})
}

// issueOrigin checks an origin somebody typed.
func issueOrigin(v string) (string, error) {
	v = strings.ToLower(strings.TrimRight(strings.TrimSpace(v), "/"))
	u, err := url.Parse(v)
	if err == nil && u.Host != "" && v == u.Scheme+"://"+u.Host { // as a browser writes it: without the usual port, and names in ASCII
		host := u.Hostname()
		if ascii, err := idna.Lookup.ToASCII(host); err == nil && !strings.Contains(host, ":") {
			host = ascii
		}
		port := u.Port()
		if port == map[string]string{"http": "80", "https": "443"}[u.Scheme] {
			port = ""
		}
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		if u.Host = host; port != "" {
			u.Host += ":" + port
		}
		v = u.Scheme + "://" + u.Host
	}
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || v != u.Scheme+"://"+u.Host || strings.Contains(v, "*") {
		return "", problem(http.StatusUnprocessableEntity, "bad_origin", "Not the address of a page",
			fmt.Sprintf("%.200q is not an origin: write scheme and name only, such as https://shop.example.com or http://localhost:5173, without a path and without *. To allow every page, leave the list empty.", v))
	}
	return v, nil
}

// ---- operations ----

type issueKeyIn struct {
	ID string `path:"id" doc:"The service's id."`
}

type issueKeySetIn struct {
	ID   string `path:"id" doc:"The service's id."`
	Body IssueKeyChange
}

// SourceMapsView is the source maps of a deployment.
type SourceMapsView struct {
	Items []issues.SourceMap `json:"items" nullable:"false"`
	Read  bool               `json:"read" doc:"The files of the deployment were looked at. false: it is not live yet, its service takes no errors from SDKs, or it is about to happen."`
	Note  string             `json:"note,omitempty" doc:"What was left out, or why they could not be read."`
}

func (s *Server) registerIssuesSDKAPI() {
	tags := []string{"Issues"}
	huma.Register(s.api, huma.Operation{OperationID: "get-errors-key", Method: http.MethodGet, Path: "/v1/services/{id}/errors-key", Tags: tags,
		Summary: "How a service takes errors from Sentry's SDKs", Description: "The DSN for SENTRY_DSN, which pages may send, and what arrived since Kild started."},
		func(ctx context.Context, in *issueKeyIn) (*struct{ Body *IssueKeyView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Read, in.ID)
			if err == nil {
				err = s.loadIssueKeys(ctx)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			_, _, editErr := s.Authz.Env(ctx, p, authz.Edit, e.ID)
			return &struct{ Body *IssueKeyView }{s.issueKeyView(ctx, pr.ID, e.ID, in.ID, r, editErr == nil)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "set-errors-key", Method: http.MethodPost, Path: "/v1/services/{id}/errors-key", Tags: tags,
		Summary: "Take errors from Sentry's SDKs, or stop",
		Description: "Needs edit. Turning it on makes a public key the first time, and no deployment. Give the answered dsn to the SDK as SENTRY_DSN. " +
			"From then on the source maps of the service's deployments are kept, so that errors in browsers show the original code."},
		func(ctx context.Context, in *issueKeySetIn) (*struct{ Body *IssueKeyView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resource(ctx, p, authz.Edit, in.ID)
			if err == nil {
				err = s.loadIssueKeys(ctx)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			if r.Kind != domain.KindService && r.Kind != domain.KindStatic && r.Kind != domain.KindFunction {
				return nil, problem(http.StatusUnprocessableEntity, "no_code", "Nothing here sends errors", "Only services, static sites and functions run your code. Turn it on for the one that has the SDK in it.")
			}
			if err := s.changeIssueKey(ctx, pr, in.ID, r.Name, in.Body); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body *IssueKeyView }{s.issueKeyView(ctx, pr.ID, e.ID, in.ID, r, true)}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "list-source-maps", Method: http.MethodGet, Path: "/v1/deployments/{id}/sourcemaps", Tags: tags,
		Summary: "The source maps Kild has of a deployment", Description: "Only their names and sizes. The newest issues.sourcemaps.keep deployments of a service keep theirs."},
		func(ctx context.Context, in *idPath) (*struct{ Body *SourceMapsView }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, project := &SourceMapsView{}, s.projectOf(ctx, d.EnvironmentID)
			if v.Items, v.Read, v.Note, err = s.issues().svc.MapsOf(ctx, project, d.ResourceID, d.ID); err != nil {
				return nil, s.failIssues(err)
			}
			v.Note = cmp.Or(v.Note, s.issues().svc.MapsOff(project, d.EnvironmentID))
			return &struct{ Body *SourceMapsView }{v}, nil
		})

	s.mux.HandleFunc("POST /v1/deployments/{id}/sourcemaps", s.uploadSourceMap)
	schemas := s.api.OpenAPI().Components.Schemas
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "upload-source-map", Method: http.MethodPost, Path: "/v1/deployments/{id}/sourcemaps", Tags: tags,
		Summary: "Upload a source map of a deployment",
		Description: "For builds that take their source maps out of the image or are made elsewhere. The body is the .map file, path the address of the script it is for, as the browser asks for it. One of the same path is replaced. Needs edit. " +
			"At most issues.sourcemaps.max_file_bytes, and issues.sourcemaps.max_bytes for all of a deployment. kild issues sourcemaps upload sends a whole folder.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Description: "The deployment's id.", Schema: &huma.Schema{Type: "string"}},
			{Name: "path", In: "query", Required: true, Description: "Such as /assets/index-a1b2.js, with or without .map.", Schema: &huma.Schema{Type: "string"}}},
		RequestBody: &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Type: "object", AdditionalProperties: true}}}},
		Responses:   map[string]*huma.Response{"200": {Description: "The stored source map", Content: map[string]*huma.MediaType{"application/json": {Schema: schemas.Schema(reflect.TypeOf(issues.SourceMap{}), true, "")}}}}})
}

func (s *Server) changeIssueKey(ctx context.Context, pr *domain.Project, service, name string, in IssueKeyChange) error {
	st := s.issues()
	st.keyMu.Lock() // one change after the other: two that turn it on at once would make two keys
	defer st.keyMu.Unlock()
	var x issueKey
	was := s.issueKeyOf(service)
	switch {
	case was != nil:
		x = *was
	case in.Enabled == nil || !*in.Enabled:
		return problem(http.StatusConflict, "no_key", "Not turned on yet", "This service has no key for errors yet. Send enabled true first (kild issues key <service> --on).")
	default:
		n, err := newIssueKey(service, pr.ID, func(n int64) bool {
			st.keys.mu.RLock()
			defer st.keys.mu.RUnlock()
			return st.keys.byNumber[n] != nil
		})
		if err != nil {
			return err
		}
		x = *n
	}
	x.service, x.project = service, pr.ID
	var did []string
	if in.Origins != nil {
		list := []string{}
		for _, v := range *in.Origins {
			o, err := issueOrigin(v)
			if err != nil {
				return err
			}
			if !slices.Contains(list, o) {
				list = append(list, o)
			}
		}
		x.Origins = list
		did = append(did, "origins")
	}
	if in.EndOld {
		x.Old, x.OldEnds = "", time.Time{}
		did = append(did, "old key ended")
	}
	if in.Renew && !in.EndOld && x.Old != "" && time.Now().Before(x.OldEnds) {
		return problem(http.StatusConflict, "old_key_works", "The key was renewed not long ago",
			fmt.Sprintf("The one before still works until %s, for pages and deployments that have it. Renewing again would end it now. If nothing uses it any more, end it first (kild issues key <service> --end-old), then renew.", x.OldEnds.UTC().Format("2006-01-02 15:04 UTC")))
	}
	if in.Renew {
		k, err := randomIssueKey()
		if err != nil {
			return err
		}
		x.Old, x.OldEnds, x.Key = x.Key, time.Now().Add(issues.SetSDKOverlap.Get(s.cfg, config.Instance)).UTC(), k
		if in.EndOld {
			x.Old, x.OldEnds = "", time.Time{}
		}
		did = append(did, "renewed")
	}
	if in.Enabled != nil && *in.Enabled != x.On {
		x.On = *in.Enabled
		did = append(did, map[bool]string{true: "on", false: "off"}[x.On])
	}
	if len(did) == 0 {
		return nil
	}
	if err := s.saveIssueKey(ctx, &x); err != nil {
		return err
	}
	if err := audit.RecordWith(context.WithoutCancel(ctx), s.cfg, s.st, audit.Entry{Action: "issue.key", TargetKind: "resource", TargetID: service, TargetName: name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
		Meta: map[string]any{"changed": did}}); err != nil {
		s.log.Warn("audit", "action", "issue.key", "err", err)
	}
	if x.On && (was == nil || !was.On) {
		s.issueMapsDue(context.WithoutCancel(ctx), service)
	}
	return nil
}

// issueMapsDue has the source maps of what a service serves now read, if they were not.
func (s *Server) issueMapsDue(ctx context.Context, service string) {
	d, err := s.servingNow(ctx, service)
	if err != nil {
		s.log.Warn("the source maps of a service will be read with its next deployment", "service", service, "err", err)
	}
	if d != nil {
		s.issues().svc.Deployed(service, d.ID)
	}
}

func (s *Server) servingNow(ctx context.Context, service string) (*domain.Deployment, error) {
	env, err := s.index.env(ctx, service)
	if err != nil {
		return nil, err
	}
	serving, err := s.st.ServingDeployments(ctx, env)
	if err != nil {
		return nil, err
	}
	return serving[service], nil
}

// issueLive is which deployment answers now, and since when.
func (s *Server) issueLive(ctx context.Context, service string) (issues.Live, error) {
	d, err := s.servingNow(ctx, service)
	if err != nil || d == nil {
		return issues.Live{}, err
	}
	out := issues.Live{Deployment: d.ID, Commit: deploy.ReadSnapshot(d).CommitSha, Since: d.CreatedAt}
	ts, err := s.st.ListDeploymentTransitions(ctx, d.ID)
	for _, t := range ts {
		if t.To == domain.DeployActive {
			out.Since = t.At
			break
		}
	}
	return out, err
}

// readSourceMaps finds the source maps of a deployment: among the files of a site, or in the image of a service.
func (s *Server) readSourceMaps(ctx context.Context, service, dep string, want func(string) bool, put func(io.Reader) (string, int64, error)) ([]issues.MapFile, error) {
	d, err := s.st.GetDeployment(ctx, dep)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	snap := deploy.ReadSnapshot(d)
	if h := static.FilesOf(snap.Resource); h != "" {
		set, err := s.static.FileSetOf(h)
		if err != nil {
			return nil, err
		}
		var out []issues.MapFile
		for _, p := range static.SortedPaths(set.Files) {
			if js, ok := strings.CutSuffix(p, ".map"); ok && static.IsSourceMap(p) && !strings.HasSuffix(js, ".css") {
				out = append(out, issues.MapFile{Path: js, Hash: set.Files[p].Hash, Site: true, Size: set.Files[p].Size})
			}
		}
		return out, nil
	}
	image := cmp.Or(d.ImageDigest, snap.Image)
	if image == "" || snap.Resource == nil || snap.Resource.Kind != domain.KindService || s.cache.reg == nil {
		return nil, nil
	}
	refs, _, _, err := s.cache.reg.ImageFilesTo(registry.InProject(ctx, snap.ProjectID), image, "/", cmp.Or(snap.Architecture, "amd64"),
		registry.FileLimits{Only: want, MaxFiles: 4 * issues.SetMapFiles.Get(s.cfg, config.Instance)}, put)
	if errors.Is(err, registry.ErrNoSuchPath) { // none
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]issues.MapFile, 0, len(refs))
	for _, f := range refs {
		out = append(out, issues.MapFile{Path: "/" + strings.TrimSuffix(f.Path, ".map"), Hash: f.Ref, Size: f.Size})
	}
	return out, nil
}

func (s *Server) openSiteFile(hash string) (io.ReadCloser, error) {
	if !static.ValidHash(hash) {
		return nil, os.ErrNotExist
	}
	return s.static.Blobs.Open(hash)
}

// mapUploads is how many source maps may arrive at the same time, a quarter of them for one project.
const mapUploads = 16

// uploadSourceMap is POST /v1/deployments/{id}/sourcemaps.
func (s *Server) uploadSourceMap(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r.Context())
	if p == nil {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in", "Sign in, or send a token as Authorization: Bearer kild_pat_….")
		return
	}
	d, err := s.deployment(r.Context(), p, authz.Edit, r.PathValue("id"))
	if err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	// Each one is in memory as a whole for a moment: a few at a time, and of one project not all of them.
	who := places("upload", s.projectOf(r.Context(), d.EnvironmentID), "", mapUploads)
	if !s.issues().gate.enter(who) {
		w.Header().Set("Retry-After", "5")
		writeProblem(w, http.StatusTooManyRequests, "slow_down", "Too many uploads at once", "Source maps of this project, or many others, are being uploaded right now. Send this one again in a few seconds, and one after the other.")
		return
	}
	defer s.issues().gate.leave(who)
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(issues.SetMapUploadTimeout.Get(s.cfg, config.Instance))) // a connection without one is bounded by the server's own
	limit := int64(issues.SetMapFileBytes.Get(s.cfg, config.Instance))
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var large *http.MaxBytesError
	switch {
	case errors.As(err, &large):
		writeProblem(w, http.StatusRequestEntityTooLarge, "source_map_too_large", "The source map is too large", fmt.Sprintf("It has more than %d bytes. Raise issues.sourcemaps.max_file_bytes, or build smaller chunks.", limit))
		return
	case err != nil:
		writeProblem(w, http.StatusBadRequest, "body_not_read", "The upload broke off", "The source map did not arrive whole, or took longer than issues.sourcemaps.upload_timeout: "+err.Error()+". Send it again.")
		return
	}
	select { // reading one takes a processor and some memory
	case s.issues().uploads <- struct{}{}:
		defer func() { <-s.issues().uploads }()
	case <-r.Context().Done():
		return
	}
	m, err := s.issues().svc.AddMap(r.Context(), d.ResourceID, d.ID, r.URL.Query().Get("path"), b)
	switch {
	case errors.Is(err, issues.ErrMap):
		writeProblem(w, http.StatusUnprocessableEntity, "not_a_source_map", "Not a source map", err.Error()+".")
	case errors.Is(err, issues.ErrMapsFull):
		writeProblem(w, http.StatusRequestEntityTooLarge, "source_maps_full", "Too many source maps", err.Error()+". Raise the setting, or upload only the maps of scripts that browsers load.")
	case err != nil:
		writeHumaError(w, s.failIssues(err))
	default:
		writeIssueJSON(w, m)
	}
}
