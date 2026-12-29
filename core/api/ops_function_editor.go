package api

// The function editor (D122, docs/10): VS Code for the Web on one function
// (core/fneditor), a per-user working copy of the function's code that the
// editor saves into and the Code tab follows live, tests that run that
// working copy as a development copy (functions.DevInvoke), and "Ask agent
// to edit", an assistant exchange scoped to the function that may only write
// the working copy. Deploying is the ordinary save-function (PUT
// /v1/functions/{id}) followed by discarding the working copy.

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/fneditor"
	"github.com/lu2000luk/kild/core/functions"
	"github.com/lu2000luk/kild/core/store"
)

// The assistant may write a working copy: like its draft, it deploys nothing.
func init() { assistantWrites = append(assistantWrites, "put-function-workcopy") }

const (
	workcopyKind  = "function.workcopy" // records, scope user; id <function>:<user>
	eventWorkcopy = "function.workcopy" // ephemeral, on env.<id>: {functionId, userId, version, client, session}
)

// FunctionWorkcopy is your working copy of a function's code: what the
// editor shows and saves, tests run and Deploy deploys.
type FunctionWorkcopy struct {
	FunctionID    string         `json:"functionId"`
	EnvironmentID string         `json:"environmentId"`
	Spec          functions.Spec `json:"spec"`
	FileList      []FunctionFile `json:"fileList,omitempty" nullable:"false" doc:"With code=false: the files of spec without their contents."`
	BaseRevision  int64          `json:"baseRevision" doc:"The revision the working copy started from: send it as baseRevision when deploying (PUT /v1/functions/{id})."`
	Head          int64          `json:"head" doc:"The environment's head revision now."`
	Version       int64          `json:"version" doc:"Changes with every save; send it back as baseVersion. 0: you have no working copy (it is the head's code)."`
	Dirty         bool           `json:"dirty" doc:"It differs from the head revision's code."`
	Stale         bool           `json:"stale" doc:"Someone saved different code after baseRevision: deploying is refused (409 function_changed) until you overwrite theirs or discard yours."`
	Client        string         `json:"client,omitempty" doc:"What saved it last: vscode, dashboard, assistant or api."`
	Session       string         `json:"session,omitempty" doc:"The session id the last save sent (an editor ignores its own saves' events)."`
	UpdatedAt     *time.Time     `json:"updatedAt,omitempty"`

	changed map[string]int64 // path ("" for the rest of the spec) → the version that last changed it; nil: unknown
}

// withoutCode leaves the files' contents out of wc.
func (wc *FunctionWorkcopy) withoutCode() {
	wc.FileList, wc.Spec.Files = fileList(wc.Spec.Files), nil
}

type workcopyData struct {
	Spec         functions.Spec `json:"spec"`
	BaseRevision int64          `json:"baseRevision"`
	Version      int64          `json:"version"`
	Client       string         `json:"client,omitempty"`
	Session      string         `json:"session,omitempty"`
	// Changed is the version that last changed each path ("" for the rest of the spec), so a save from an
	// older version merges when it touches other files. Records from before it have none.
	Changed map[string]int64 `json:"changed,omitempty"`
}

// FunctionWorkcopyPut changes your working copy. Send spec to replace it
// whole, or files/delete/entry to change only those.
type FunctionWorkcopyPut struct {
	Spec        *functions.Spec   `json:"spec,omitempty" doc:"The whole new spec (code, entry, triggers, limits)."`
	Files       []functions.File  `json:"files,omitempty" doc:"Files to add or replace, by path; the others stay."`
	Delete      []string          `json:"delete,omitempty" doc:"Paths of files to remove."`
	Rename      map[string]string `json:"rename,omitempty" doc:"Old path → new path (the entry follows its file)."`
	Entry       string            `json:"entry,omitempty" doc:"The new entry file."`
	BaseVersion *int64            `json:"baseVersion,omitempty" doc:"The version you edited. If it changed since (another tab, the dashboard, the agent), your save still goes through when it touches other files than theirs (they merge); when the same file changed on both sides it is refused with 409 workcopy_changed. Omit to overwrite. A save that changes nothing succeeds without a new version."`
	Client      string            `json:"client,omitempty" enum:"vscode,dashboard,assistant,api," doc:"Who saves (shown to the other editors)."`
	Session     string            `json:"session,omitempty" maxLength:"64" doc:"A random id per editor tab: saves with the same session never conflict with each other, and the editor can ignore its own events."`
}

// FunctionAgentAsk asks the assistant to edit a function's working copy.
type FunctionAgentAsk struct {
	Text           string `json:"text" minLength:"1" maxLength:"20000" doc:"What to change."`
	ConversationID string `json:"conversationId,omitempty" doc:"Continue this conversation; empty starts one."`
	File           string `json:"file,omitempty" doc:"The file the user is looking at, for context."`
}

// FunctionAgentResult is the assistant's answer and what it changed.
type FunctionAgentResult struct {
	Conversation assistant.ConversationView `json:"conversation"`
	Before       FunctionWorkcopy           `json:"before" doc:"The working copy before: put it back (PUT spec) to undo."`
	After        FunctionWorkcopy           `json:"after"`
	Changed      []string                   `json:"changed" doc:"Paths the assistant added, changed or removed."`
}

// FunctionEditorStatus is whether the VS Code editor can open here.
type FunctionEditorStatus struct {
	fneditor.Status
	Enabled bool   `json:"enabled" doc:"functions.editor.enabled for the function's environment (true without one)."`
	Path    string `json:"path,omitempty" doc:"With a function: the editor page to open."`
}

// workcopyMu orders read-check-write of working copies (one server writes them).
var workcopyMu sync.Mutex

func workcopyID(fnID, userID string) string { return fnID + ":" + userID }

// workcopy reads the caller's working copy of r (the head's code when they have none).
func (s *Server) workcopy(ctx context.Context, p *auth.Principal, e *domain.Environment, head *domain.Revision, id string, r *domain.Resource) (FunctionWorkcopy, error) {
	headSpec := *functions.Of(r)
	wc := FunctionWorkcopy{FunctionID: id, EnvironmentID: e.ID, Spec: headSpec, BaseRevision: head.Number, Head: head.Number}
	rec, err := s.st.GetRecord(ctx, workcopyKind, workcopyID(id, p.User.ID))
	if errors.Is(err, store.ErrNotFound) {
		return wc, nil
	}
	if err != nil {
		return wc, err
	}
	var d workcopyData
	if err := json.Unmarshal(rec.Data, &d); err != nil {
		return wc, nil // unreadable: start over from the head
	}
	at := rec.UpdatedAt
	wc.Spec, wc.BaseRevision, wc.Version, wc.Client, wc.Session, wc.UpdatedAt, wc.changed = d.Spec, d.BaseRevision, d.Version, d.Client, d.Session, &at, d.Changed
	wc.Dirty = !sameCode(wc.Spec, headSpec)
	if wc.Dirty && d.BaseRevision != head.Number {
		wc.Stale = !sameCode(headSpec, *functions.Of(s.resourceAt(ctx, e.ID, d.BaseRevision, id)))
	}
	return wc, nil
}

// sameCode compares what a working copy edits (not Kild's own fields).
func sameCode(a, b functions.Spec) bool {
	a.Tier, b.Tier, a.Origin, b.Origin = "", "", nil, nil
	return reflectEqualJSON(a, b)
}

// applyWorkcopy changes sp as in asks.
func applyWorkcopy(sp functions.Spec, in FunctionWorkcopyPut) (functions.Spec, error) {
	if in.Spec != nil {
		sp = *in.Spec
	}
	files := slices.Clone(sp.Files)
	for old, nu := range in.Rename {
		i := slices.IndexFunc(files, func(f functions.File) bool { return f.Path == old })
		if i < 0 {
			return sp, fmt.Errorf("%w: there is no file %s to rename", store.ErrInvalid, old)
		}
		if slices.ContainsFunc(files, func(f functions.File) bool { return f.Path == nu }) {
			return sp, fmt.Errorf("%w: %s already exists: delete it or pick another name", store.ErrInvalid, nu)
		}
		files[i].Path = nu
		if sp.Entry == old {
			sp.Entry = nu
		}
	}
	for _, p := range in.Delete {
		files = slices.DeleteFunc(files, func(f functions.File) bool { return f.Path == p })
		if sp.Entry == p {
			sp.Entry = ""
		}
	}
	for _, f := range in.Files {
		if i := slices.IndexFunc(files, func(x functions.File) bool { return x.Path == f.Path }); i >= 0 {
			files[i].Content, files[i].Encoding = f.Content, f.Encoding
		} else {
			files = append(files, f)
		}
	}
	sp.Files = files
	if in.Entry != "" {
		sp.Entry = in.Entry
	}
	if sp.Entry == "" && len(files) > 0 {
		sp.Entry = files[0].Path
	}
	return sp, nil
}

// changedPaths lists the files that differ between a and b.
func changedPaths(a, b functions.Spec) []string {
	out := []string{}
	of := func(sp functions.Spec) map[string]functions.File {
		m := map[string]functions.File{}
		for _, f := range sp.Files {
			m[f.Path] = f
		}
		return m
	}
	ma, mb := of(a), of(b)
	for p, c := range mb {
		if old, ok := ma[p]; !ok || old.Content != c.Content || old.Binary() != c.Binary() {
			out = append(out, p)
		}
	}
	for p := range ma {
		if _, ok := mb[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Server) editorCache() *fneditor.Cache {
	v, _ := editorCaches.LoadOrStore(s, sync.OnceValue(func() *fneditor.Cache {
		dir := s.dataDir
		if dir == "" {
			dir = filepath.Join(os.TempDir(), "kild")
		}
		return &fneditor.Cache{Dir: filepath.Join(dir, "editor"), Config: s.cfg, Log: s.log.With("area", "fneditor")}
	}))
	return v.(func() *fneditor.Cache)()
}

var editorCaches sync.Map // *Server → the VS Code build cache (kept here, not in Server, to keep this feature in one file)

// putWorkcopy writes the caller's working copy of function id.
func (s *Server) putWorkcopy(ctx context.Context, p *auth.Principal, id string, in FunctionWorkcopyPut) (FunctionWorkcopy, error) {
	e, head, r, err := s.fnResource(ctx, p, authz.Stage, id)
	if err != nil {
		return FunctionWorkcopy{}, err
	}
	if functions.Of(r).Fetched() {
		return FunctionWorkcopy{}, problem(http.StatusConflict, "function_fetched", "Its code comes from a repository or a build",
			r.Name+" takes its code from its source at every deploy, so there is nothing to edit here. Edit it in the repository, or set its source back to Manual in Settings.")
	}
	if functions.Of(r).Artifact != nil {
		return FunctionWorkcopy{}, problem(http.StatusConflict, "function_compiled", "Its code is a compiled component",
			r.Name+" runs a WebAssembly component, so there are no files to edit here. Change its source, build it, and upload the new .wasm file (PUT /v1/functions/"+id+"/artifact).")
	}
	workcopyMu.Lock()
	defer workcopyMu.Unlock()
	cur, err := s.workcopy(ctx, p, e, head, id, r)
	if err != nil {
		return cur, err
	}
	var moved func(string) (*functions.File, bool)
	if in.BaseVersion != nil {
		moved = func(path string) (*functions.File, bool) {
			v, changed := cur.changed[path]
			changed = changed && v > *in.BaseVersion && !sameVersion(*in.BaseVersion, cur.Version)
			if i := slices.IndexFunc(cur.Spec.Files, func(f functions.File) bool { return f.Path == path }); i >= 0 {
				return &cur.Spec.Files[i], changed
			}
			return nil, changed
		}
	}
	have := [][]functions.File{cur.Spec.Files, functions.Of(r).Files}
	if in.Files, err = fillFiles(in.Files, moved, have...); err != nil {
		return cur, err
	}
	if in.Spec != nil {
		if in.Spec.Files, err = fillFiles(in.Spec.Files, moved, have...); err != nil {
			return cur, err
		}
	}
	client := in.Client
	if client == "" {
		client = "api"
	}
	if p.Token != nil && strings.HasPrefix(p.Token.ID, "assistant:") {
		client = "assistant"
	}
	d, err := nextWorkcopy(cur, in, r.Name, client, time.Now())
	if err != nil || d == nil {
		return cur, err // d nil: nothing changes, so no new version, no event, never a conflict
	}
	if err := d.Spec.Check(functions.SetFilesMax.Get(s.cfg, config.Instance)); err != nil {
		return cur, err
	}
	if err := s.st.PutRecord(ctx, &store.Record{Kind: workcopyKind, ID: workcopyID(id, p.User.ID), Scope: "user", ScopeID: p.User.ID, Data: mustJSON(d)}); err != nil {
		return cur, err
	}
	s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicEnv(e.ID), Kind: eventWorkcopy, SubjectID: id, ActorID: p.User.ID, Time: time.Now(),
		Data: map[string]any{"functionId": id, "userId": p.User.ID, "version": d.Version, "client": client, "session": in.Session}})
	return s.workcopy(ctx, p, e, head, id, r)
}

// nextWorkcopy is what a save writes: nil when it changes nothing, 409 workcopy_changed when a file
// it touches also changed elsewhere after its baseVersion; otherwise it merges onto the current copy.
func nextWorkcopy(cur FunctionWorkcopy, in FunctionWorkcopyPut, name, client string, now time.Time) (*workcopyData, error) {
	sp, err := applyWorkcopy(cur.Spec, in)
	if err != nil {
		return nil, err
	}
	sp.Origin = nil
	touched := touchedPaths(cur.Spec, sp)
	if len(touched) == 0 {
		return nil, nil
	}
	if clash := workcopyClash(cur, in, touched); len(clash) > 0 {
		return nil, problem(http.StatusConflict, "workcopy_changed", "Changed on both sides", workcopyClashText(name, cur, clash, now))
	}
	d := &workcopyData{Spec: sp, BaseRevision: cur.BaseRevision, Version: nextWorkcopyVersion(cur.Version, now), Client: client, Session: in.Session, Changed: map[string]int64{}}
	if cur.Version != 0 {
		maps.Copy(d.Changed, cur.changed)
	}
	for _, t := range touched {
		d.Changed[t] = d.Version
	}
	return d, nil
}

// maxSafeVersion is the largest integer a JavaScript number holds exactly.
const maxSafeVersion = 1<<53 - 1

// nextWorkcopyVersion is the version of a new save: milliseconds, which stay exact in the editors'
// JavaScript (nanoseconds did not: every baseVersion came back rounded and every second save
// conflicted with itself), and always above the last one.
func nextWorkcopyVersion(last int64, now time.Time) int64 {
	v := now.UnixMilli()
	if last <= maxSafeVersion && v <= last {
		v = last + 1
	}
	return v
}

// sameVersion also matches a nanosecond version from before, as a JavaScript client rounded it.
func sameVersion(a, b int64) bool {
	return a == b || (a > maxSafeVersion && float64(a) == float64(b))
}

// touchedPaths lists what next changes in cur: file paths, and "" for the rest of the spec (entry, triggers, limits).
func touchedPaths(cur, next functions.Spec) []string {
	out := changedPaths(cur, next)
	cur.Files, next.Files = nil, nil
	if !sameCode(cur, next) {
		out = append(out, "")
	}
	return out
}

// workcopyClash lists the touched paths someone else also changed after in.BaseVersion: a save from an
// older version merges when it touches other files, and a tab never conflicts with its own saves.
func workcopyClash(cur FunctionWorkcopy, in FunctionWorkcopyPut, touched []string) []string {
	if in.BaseVersion == nil || sameVersion(*in.BaseVersion, cur.Version) || (in.Session != "" && in.Session == cur.Session) {
		return nil
	}
	var out []string
	for _, t := range touched {
		if v, ok := cur.changed[t]; cur.changed == nil || (ok && v > *in.BaseVersion) {
			out = append(out, t)
		}
	}
	return out
}

// workcopyClashText says which files, where and when, in plain words.
func workcopyClashText(name string, cur FunctionWorkcopy, clash []string, now time.Time) string {
	files := make([]string, len(clash))
	for i, c := range clash {
		files[i] = cmp.Or(c, "its triggers and limits (.kild/function.json)")
	}
	when := ""
	if cur.UpdatedAt != nil {
		when = " " + agoText(now.Sub(*cur.UpdatedAt))
	}
	return fmt.Sprintf("%s of %s also changed %s%s, after the version you edited. Load theirs, compare the two, or overwrite theirs with yours.",
		strings.Join(files, ", "), name, whereSaved(cur.Client), when)
}

func whereSaved(client string) string {
	switch client {
	case "vscode":
		return "in the VS Code editor"
	case "dashboard":
		return "in the dashboard's Code tab"
	case "assistant":
		return "by the agent"
	case "api":
		return "through the API"
	}
	return "in another editor"
}

// agoText is "just now", "10 s ago", "3 min ago" or "2 h ago".
func agoText(d time.Duration) string {
	switch {
	case d < 2*time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%d s ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h ago", int(d.Hours()))
}

func (s *Server) registerFunctionEditor() {
	tags := []string{"Functions"}
	// Without the code: how the dashboard asks and is answered, so that following along never sends it.
	type wcIn struct {
		ID   string `path:"id" doc:"The function's resource id."`
		Code bool   `query:"code" default:"true" doc:"false: answer without the files' contents (fileList instead)."`
	}
	type wcOut struct{ Body FunctionWorkcopy }
	answer := func(wc FunctionWorkcopy, code bool) *wcOut {
		if !code {
			wc.withoutCode()
		}
		return &wcOut{wc}
	}

	huma.Register(s.api, huma.Operation{OperationID: "get-function-workcopy", Method: http.MethodGet, Path: "/v1/functions/{id}/workcopy", Tags: tags,
		Summary: "Your working copy of a function",
		Description: "The code you are editing (in the VS Code editor or the Code tab), not deployed yet. Without one it is the head revision's code (version 0). " +
			"Live: function.workcopy events on env.<id> ({functionId, userId, version, client}) when anyone saves theirs."},
		func(ctx context.Context, in *wcIn) (*wcOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			wc, err := s.workcopy(ctx, p, e, head, in.ID, r)
			return answer(wc, in.Code), s.fail(err)
		})

	type putIn struct {
		ID   string `path:"id"`
		Code string `query:"code" enum:"true,false" default:"true" doc:"false: answer without the files' contents (fileList instead)."` // not a bool: with a body huma puts the default back over false
		Body FunctionWorkcopyPut
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-function-workcopy", Method: http.MethodPut, Path: "/v1/functions/{id}/workcopy", Tags: tags,
		Summary: "Save your working copy of a function",
		Description: "Saves code into your working copy without deploying it: the VS Code editor calls it on every save, the Code tab as you type. Send spec for the whole spec, or files (added or replaced by path), delete, rename and entry. " +
			"Test it with POST /v1/functions/{id}/workcopy/test; deploy it with PUT /v1/functions/{id}. The assistant may call this (it deploys nothing)."},
		func(ctx context.Context, in *putIn) (*wcOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			wc, err := s.putWorkcopy(ctx, p, in.ID, in.Body)
			if err != nil {
				return nil, s.fail(err)
			}
			return answer(wc, in.Code == "true"), nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "discard-function-workcopy", Method: http.MethodDelete, Path: "/v1/functions/{id}/workcopy", Tags: tags,
		Summary: "Discard your working copy of a function", DefaultStatus: http.StatusOK,
		Description: "Drops your unsaved code: the editor shows the head revision's code again. After deploying it, the editor calls this too. Returns the working copy now (the head's code)."},
		func(ctx context.Context, in *wcIn) (*wcOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			workcopyMu.Lock()
			err = s.st.DeleteRecord(ctx, workcopyKind, workcopyID(in.ID, p.User.ID))
			workcopyMu.Unlock()
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, s.fail(err)
			}
			s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicEnv(e.ID), Kind: eventWorkcopy, SubjectID: in.ID, ActorID: p.User.ID, Time: time.Now(),
				Data: map[string]any{"functionId": in.ID, "userId": p.User.ID, "version": 0, "client": "discard"}})
			wc, err := s.workcopy(ctx, p, e, head, in.ID, r)
			return answer(wc, in.Code), s.fail(err)
		})

	type testIn struct {
		ID   string `path:"id"`
		Body FunctionTest
	}
	huma.Register(s.api, huma.Operation{OperationID: "test-function-workcopy", Method: http.MethodPost, Path: "/v1/functions/{id}/workcopy/test", Tags: tags,
		Summary: "Test your working copy of a function",
		Description: "Runs the code you are editing, not the deployed version, once as a development copy beside the deployed one (with the deployed version's variables): " +
			"an HTTP request, a schedule firing or a queue batch. Recorded as a test invocation (detail \"development version\"). " +
			"Isolate runners (f/deno, f/workerd) check it and start it on the spot. Process runners (f/source, f/oci) need its container first: start it with POST /v1/functions/{id}/workcopy/dev " +
			"and test once GET /v1/functions/{id}/workcopy/dev answers state ready; before that this answers 409 dev_copy_not_ready with its state."},
		func(ctx context.Context, in *testIn) (*struct{ Body FunctionTestResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			wc, err := s.workcopy(ctx, p, e, head, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			if wc.Spec.Fetched() {
				return nil, s.fail(fmt.Errorf("%w: %s takes its code from its source at deploy: test the deployed version (POST /v1/functions/%s/test)", store.ErrInvalid, r.Name, in.ID))
			}
			nr, chk, err := s.prepareFunction(ctx, e, head, in.ID, r, wc.Spec, "")
			if err != nil {
				return nil, s.fail(err)
			}
			if len(chk.Errors) > 0 {
				return nil, checkProblem(chk)
			}
			res, err := s.fn.DevInvoke(ctx, e.ProjectID, e.ID, in.ID, nr.Bindings[functions.Aspect], nr, testRequest(in.Body, functions.Of(nr)))
			if err != nil {
				return nil, s.fail(err)
			}
			out := FunctionTestResult{Invocation: res.Invocation, Status: res.Status, Headers: map[string]string{}}
			for k := range res.Header {
				out.Headers[strings.ToLower(k)] = res.Header.Get(k)
			}
			if utf8.Valid(res.Body) {
				out.Body = string(res.Body)
			} else {
				out.Body, out.Base64 = base64.StdEncoding.EncodeToString(res.Body), true
			}
			return &struct{ Body FunctionTestResult }{out}, nil
		})

	type logsIn struct {
		ID    string `path:"id"`
		After uint64 `query:"after" doc:"Lines after this sequence number."`
	}
	type devLog struct {
		Lines   []FunctionDevLogLine `json:"lines"`
		NextSeq uint64               `json:"nextSeq" doc:"Send it back as after for the next lines."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "function-workcopy-logs", Method: http.MethodGet, Path: "/v1/functions/{id}/workcopy/logs", Tags: tags,
		Summary: "The log of your working copy's development copy",
		Description: "What the development copy printed, including outside invocations (a crash at start), oldest first. On a process runner (f/source, f/oci) also its image build " +
			"(stream build) and Kild's start, health check and stop notes (stream system). Empty until you test (or start) the working copy, and after functions.editor.dev_idle without tests."},
		func(ctx context.Context, in *logsIn) (*struct{ Body devLog }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			lines, next, err := s.functionDevLogs(ctx, e, head, in.ID, r, in.After)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body devLog }{devLog{Lines: lines, NextSeq: next}}, nil
		})

	type askIn struct {
		ID   string `path:"id"`
		Body FunctionAgentAsk
	}
	huma.Register(s.api, huma.Operation{OperationID: "ask-function-agent", Method: http.MethodPost, Path: "/v1/functions/{id}/workcopy/agent", Tags: tags,
		Summary: "Ask the assistant to edit your working copy",
		Description: "Runs an assistant exchange about this function with its working copy as context. The assistant may change only your working copy (put-function-workcopy): it never deploys. " +
			"Answers the conversation, the working copy before and after, and the paths it changed; undo by saving before back (PUT /v1/functions/{id}/workcopy with spec)."},
		func(ctx context.Context, in *askIn) (*struct{ Body FunctionAgentResult }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, head, r, err := s.fnResource(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			before, err := s.workcopy(ctx, p, e, head, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			if before.Spec.Fetched() {
				return nil, s.fail(problem(http.StatusConflict, "function_fetched", "Its code comes from a repository or a build", "Edit it in the repository, or set its source back to Manual."))
			}
			outer, _ := ctx.Value(reqKey{}).(*http.Request)
			c, err := s.chat(ctx, p, outer, AssistantSend{ConversationID: in.Body.ConversationID, EnvironmentID: e.ID, Text: agentPrompt(r.Name, in.ID, in.Body, before)})
			if err != nil {
				return nil, s.fail(err)
			}
			if t, ok := c.Tools.(*assistantTools); ok {
				for _, op := range []string{"get-function-workcopy", "put-function-workcopy", "check-function", "get-function"} {
					if !slices.Contains(t.ids, op) {
						t.ids = append(t.ids, op)
					}
				}
			}
			c.Context["functionId"], c.Context["functionName"] = in.ID, r.Name
			c.Coding = true // editing code: the coding tasks' provider, model and effort (ai.coding.*)
			conv, err := s.aiState().assistant.Send(ctx, c)
			if conv == nil {
				return nil, s.fail(err)
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				s.log.Info("function agent exchange ended with an error", "conversation", conv.ID, "err", err)
			}
			_, head, r, err = s.fnResource(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			after, err := s.workcopy(ctx, p, e, head, in.ID, r)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body FunctionAgentResult }{FunctionAgentResult{Conversation: assistant.ViewOf(conv), Before: before, After: after, Changed: changedPaths(before.Spec, after.Spec)}}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-function-editor-status", Method: http.MethodGet, Path: "/v1/function-editor", Tags: tags,
		Summary:     "Can the VS Code editor open?",
		Description: "Whether VS Code for the Web is downloaded (first use downloads it: functions.editor.vscode.url), downloading (with progress) or failed (with why and how to fix it). With ?function=<id>, also whether the editor is on for its environment and the page to open."},
		func(ctx context.Context, in *struct {
			Function string `query:"function" doc:"A function id: also report functions.editor.enabled there."`
		}) (*struct{ Body FunctionEditorStatus }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			out := FunctionEditorStatus{Status: s.editorCache().Status(), Enabled: true}
			if in.Function != "" {
				e, _, _, err := s.fnResource(ctx, p, authz.Read, in.Function)
				if err != nil {
					return nil, s.fail(err)
				}
				out.Enabled = fneditor.SetEnabled.Get(s.cfg, s.envChain(ctx, e))
				out.Path = "/editor/functions/" + url.PathEscape(in.Function)
			}
			return &struct{ Body FunctionEditorStatus }{out}, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "prepare-function-editor", Method: http.MethodPost, Path: "/v1/function-editor/prepare", Tags: tags,
		Summary:     "Download VS Code for the Web now",
		Description: "Starts the first-use download (pinned and checksum-verified: functions.editor.vscode.url and .integrity) unless it is there or on its way; retries a failed one. Poll GET /v1/function-editor."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body fneditor.Status }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body fneditor.Status }{s.editorCache().Ensure()}, nil
		})

	s.mux.HandleFunc("GET /editor/functions/{id}", s.serveEditorPage)
	s.mux.HandleFunc("GET /editor/vscode/{key}/{path...}", s.serveEditorBuild)
	s.mux.HandleFunc("GET /editor/webview/{key}/{file}", s.serveEditorWebview)
	s.mux.HandleFunc("GET /editor/ext/{hash}/{path...}", s.serveEditorExt)
	s.registerFunctionDev()
}

// agentPrompt is the user's request with the function's working copy as context.
func agentPrompt(name, id string, in FunctionAgentAsk, wc FunctionWorkcopy) string {
	var b strings.Builder
	fmt.Fprintf(&b, "I am editing the function %q (id %s) in the code editor. Its working copy (version %d) is below. ", name, id, wc.Version)
	b.WriteString("Make the change I ask for by calling put-function-workcopy with id, baseVersion set to that version, and files holding the complete new content of every file you change " +
		"(delete and rename for removed or renamed files). Change nothing else, then tell me briefly what you changed. Call check-function with the new spec if you are unsure it compiles. " +
		"You cannot deploy: I review and deploy it myself.\n")
	if in.File != "" {
		fmt.Fprintf(&b, "I am looking at %s.\n", in.File)
	}
	fmt.Fprintf(&b, "Entry file: %s\n", wc.Spec.Entry)
	for _, f := range wc.Spec.Files {
		if f.Binary() {
			n := base64.StdEncoding.DecodedLen(len(f.Content)) - strings.Count(f.Content, "=")
			fmt.Fprintf(&b, "<file path=%q binary bytes=%d/> (binary: leave it as it is)\n", f.Path, n)
			continue
		}
		fmt.Fprintf(&b, "<file path=%q>\n%s\n</file>\n", f.Path, f.Content)
	}
	b.WriteString("\nMy request: " + in.Text)
	return b.String()
}

// serveEditorPage is /editor/functions/{id}: VS Code on the function for a
// signed-in user who may read it; a notice while VS Code is prepared.
func (s *Server) serveEditorPage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dark := r.URL.Query().Get("theme") != "light"
	back := "/"
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	w.Header().Set("Referrer-Policy", "same-origin")
	p, err := s.Auth.Authenticate(r)
	if err != nil {
		http.Redirect(w, r, "/signin?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		return
	}
	ctx := context.WithValue(r.Context(), principalKey{}, p)
	e, _, res, err := s.fnResource(ctx, p, authz.Read, id)
	if err != nil {
		var pr *Problem
		_ = errors.As(s.fail(err), &pr)
		n := fneditor.Notice{Title: "Can't open this function", Body: "Kild answered: " + err.Error(), Back: back, Dark: dark, HTTPCode: http.StatusNotFound}
		if pr != nil {
			n.Body, n.HTTPCode = pr.Detail, pr.Status
		}
		n.Fix = "Check that the link is right and that you are a member of its project (ask a project owner to add you)."
		fneditor.WriteNotice(w, n)
		return
	}
	back = "/p/" + url.PathEscape(e.ProjectID) + "/e/" + url.PathEscape(e.ID) + "?sel=" + url.QueryEscape(id) + "&tab=code"
	if !fneditor.SetEnabled.Get(s.cfg, s.envChain(ctx, e)) {
		fneditor.WriteNotice(w, fneditor.Notice{Title: "The VS Code editor is off here", Body: "functions.editor.enabled is off for this environment, so " + res.Name + " can only be edited in its Code tab.",
			Fix: "An admin can turn it on in Settings → Function editor.", Back: back, Dark: dark, HTTPCode: http.StatusForbidden})
		return
	}
	if functions.Of(res).Fetched() {
		fneditor.WriteNotice(w, fneditor.Notice{Title: "Nothing to edit here", Body: res.Name + " takes its code from a repository or a build at every deploy.",
			Fix: "Edit the code in its repository, or set its source back to Manual in its Settings.", Back: back, Dark: dark, HTTPCode: http.StatusConflict})
		return
	}
	if functions.Of(res).Artifact != nil {
		fneditor.WriteNotice(w, fneditor.Notice{Title: "Nothing to edit here", Body: res.Name + " runs a compiled WebAssembly component, so it has no files to edit.",
			Fix: "Change its source where you build it, then upload the new .wasm file in its Code tab.", Back: back, Dark: dark, HTTPCode: http.StatusConflict})
		return
	}
	cache := s.editorCache()
	st := cache.Ensure()
	switch st.State {
	case fneditor.StateReady:
	case fneditor.StateFailed:
		fneditor.WriteNotice(w, fneditor.Notice{Title: "Couldn't prepare the editor", Body: st.Error, Error: true, Fix: fneditor.DownloadFix, Retry: "/v1/function-editor/prepare", Back: back, Dark: dark, HTTPCode: http.StatusServiceUnavailable})
		return
	default:
		fneditor.WriteNotice(w, fneditor.Notice{Title: "Preparing the editor…", Body: "Kild is downloading VS Code for the Web (first use only, about 60 MB) and checking it against its checksum.",
			Status: "/v1/function-editor", Retry: "/v1/function-editor/prepare", Back: back, Dark: dark})
		return
	}
	_, hash := fneditor.Ext()
	gallery := ""
	if g := strings.TrimSpace(fneditor.SetGallery.Get(s.cfg, config.Instance)); g != "" {
		gallery = g
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	dir, _ := s.editorCache().Path(st.Key)
	if err := fneditor.WriteWorkbench(w, fneditor.Workbench{Base: "/editor/vscode/" + st.Key, ESM: fneditor.ESM(dir), ExtPath: "/editor/ext/" + hash, FunctionID: id, Name: res.Name, Dashboard: back, Dark: dark,
		Gallery: gallery, ItemURL: fneditor.SetGalleryItem.Get(s.cfg, config.Instance), Webview: strings.TrimSpace(fneditor.SetWebview.Get(s.cfg, config.Instance)),
		CompileOnSave: config.UIFunctionsCompile.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeUser, ID: p.User.ID}}),
		SamePath:      "/editor/webview/" + st.Key, ProbeMs: int(fneditor.SetProbeTimeout.Get(s.cfg, config.Instance) / time.Millisecond)}); err != nil {
		s.log.Warn("function editor page", "err", err)
	}
}

// serveEditorBuild serves the unpacked VS Code build (public, MIT-licensed
// static files). On a webview origin (<hash>.<host>, functions.editor.webview_origin)
// it serves only the webview host files: VS Code frames them from there so a
// webview never shares the editor's origin, cookies or storage.
func (s *Server) serveEditorBuild(w http.ResponseWriter, r *http.Request) {
	if fneditor.IsWebviewHost(r.Host) && !strings.HasPrefix(r.PathValue("path"), fneditor.WebviewPre) {
		writeProblem(w, http.StatusNotFound, "not_found", "Not on a webview origin", "This host only serves VS Code's webview files. Open the editor on Kild's own address.")
		return
	}
	dir, ok := s.editorCache().Path(r.PathValue("key"))
	if !ok {
		writeProblem(w, http.StatusNotFound, "not_found", "No such editor build", "Open the editor from a function's Code tab: it downloads VS Code first.")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // the key changes with the pinned build
	if strings.HasPrefix(r.PathValue("path"), fneditor.WebviewPre) {
		w.Header().Set("Access-Control-Allow-Origin", "*") // the editor page checks that the webview origin answers (D144)
	}
	http.StripPrefix("/editor/vscode/"+r.PathValue("key"), http.FileServer(http.Dir(dir))).ServeHTTP(w, r)
}

// serveEditorWebview is the same-origin webview host (D144): VS Code's
// webview host page, patched to run on Kild's own address, for browsers that
// cannot have an isolated webview origin (plain HTTP, a tunnel, an IP, a
// domain without a wildcard record). Only extensions that
// functions.editor.webview_same_origin allows get it.
func (s *Server) serveEditorWebview(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if fneditor.IsWebviewHost(r.Host) || !fneditor.WebviewFiles[file] {
		writeProblem(w, http.StatusNotFound, "not_found", "Not a webview file", "Kild's own address serves only VS Code's webview host files here (index.html, fake.html, service-worker.js).")
		return
	}
	dir, ok := s.editorCache().Path(r.PathValue("key"))
	if !ok {
		writeProblem(w, http.StatusNotFound, "not_found", "No such editor build", "Kild was updated or VS Code was downloaded again: reload the editor page.")
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
	path := filepath.Join(dir, filepath.FromSlash(fneditor.WebviewPre), file)
	if file != "index.html" && file != "index-no-csp.html" {
		http.ServeFile(w, r, path)
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, port = r.Host, "<Kild's port>"
	}
	local := port
	if p, _ := strconv.Atoi(port); p < 1024 {
		local = "8080" // a port anyone may listen on
	}
	tunnel := "ssh -L " + local + ":localhost:" + port + " you@" + host + " and open http://localhost:" + local
	if ext := r.URL.Query().Get("extensionId"); !fneditor.SameOriginAllowed(fneditor.SetSameOrigin.Get(s.cfg, config.Instance), ext) {
		name := cmp.Or(ext, "vscode")
		if len(name) > 128 {
			name = name[:128]
		}
		fneditor.WriteNotice(w, fneditor.Notice{Title: "This view needs an address of its own", Dark: true, HTTPCode: http.StatusForbidden,
			Body: "This browser can't give " + name + "'s views an isolated address (the editor is on plain HTTP, behind a tunnel, or on a domain without a wildcard record), and functions.editor.webview_same_origin doesn't let them run on Kild's own address, where they would have your Kild session.",
			Fix:  "Open Kild over HTTPS with a wildcard DNS record and certificate *." + host + " pointing at Kild, or reach it on localhost: " + tunnel + ". Or an admin allows it: kild config set functions.editor.webview_same_origin all (or add " + name + " to the list)."})
		return
	}
	page, err := os.ReadFile(path)
	if err == nil {
		page, err = fneditor.PatchWebviewHost(page)
	}
	if err != nil {
		s.log.Warn("same-origin webview host", "file", file, "err", err)
		fneditor.WriteNotice(w, fneditor.Notice{Title: "Webviews can't run on Kild's own address with this VS Code", Body: err.Error(), Error: true, Dark: true, HTTPCode: http.StatusInternalServerError,
			Fix: "Kild patches VS Code's webview host to run it on its own address, and does not recognise this build's. Set functions.editor.vscode.url, .integrity and .root back to their defaults (Settings → Function editor), " +
				"or give webviews an isolated address: HTTPS with a wildcard DNS record *." + host + ", or " + tunnel + "."})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(page)
}

// serveEditorExt serves Kild's VS Code extension (embedded).
func (s *Server) serveEditorExt(w http.ResponseWriter, r *http.Request) {
	files, hash := fneditor.Ext()
	if r.PathValue("hash") != hash {
		writeProblem(w, http.StatusNotFound, "not_found", "Old editor extension", "Kild was updated: reload the editor page.")
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.StripPrefix("/editor/ext/"+hash, http.FileServerFS(files)).ServeHTTP(w, r)
}
