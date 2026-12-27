package api

// Suggested fixes (D399): "Suggest fixes" on the card of a failed deployment.
// core/assistant/fixes.go asks the model; this file gathers what it reads,
// says which settings a suggestion may touch, and tries each change with
// stage-change's own code and the caller's rights. A suggestion is staged by
// stage-change like any other edit, so it goes live when a person deploys it.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/ai"
	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/initsys"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
)

var setFixKeep = config.NewInt("assistant.fixes.keep", 50, config.Range(1, 1000), config.GroupOf("AI"), config.IsAdvanced(),
	config.Desc("Fix suggestions kept", "For how many deployments each person's suggested fixes are remembered, so that opening one again asks and costs nothing. The oldest go first."))

// recFixes is the kind of the records that remember them.
const recFixes = "assistant.fixes"

// fixFields are the settings a suggestion may change: how the service is
// built, started and watched, and what it may use. Everything else is a
// person's to change: what runs before a deploy and as which user, who reaches
// the service and what it reaches, where it runs, what it keeps. A new setting
// is not in here until somebody looked at it.
var fixFields = []string{"rootDirectory", "builder", "dockerfilePath", "staticDir", "startCommand",
	"healthcheckPath", "healthcheckCommand", "healthcheckTimeout", "livenessChecks", "livenessInterval", "livenessThreshold",
	"restartPolicy", "restartMaxRetries", "memoryLimit", "cpuLimit", "maxConnections", "replicas", "architecture"}

// fixReads are more settings the model gets to see and may not change.
var fixReads = append([]string{"preDeployCommand", "cronSchedule", "sleepWhenIdle"}, fixFields...)

// FixSuggestions is what "Suggest fixes" found for a deployment.
type FixSuggestions struct {
	Suggestions []FixSuggestionView `json:"suggestions" nullable:"false" doc:"The most likely fix first; at most three. Empty before anybody asked, and when none was found."`
	None        string              `json:"none,omitempty" doc:"Asked, and nothing was found: why, and where to look next."`
	CanAsk      bool                `json:"canAsk" doc:"You may ask: it needs the right to stage changes here."`
	Asking      bool                `json:"asking,omitempty" doc:"You asked, and the model is still answering."`
	AskedAt     *time.Time          `json:"askedAt,omitempty" doc:"When you asked last."`
	Model       string              `json:"model,omitempty"`
	Usage       *ai.TokenUsage      `json:"usage,omitempty" doc:"Tokens it took."`
}

// FixSuggestionView is one suggested fix: a change to the service, or steps for a person.
type FixSuggestionView struct {
	Title   string               `json:"title"`
	Why     string               `json:"why"`
	Change  *assistant.FixChange `json:"change,omitempty" doc:"The change. Stage it with POST /v1/environments/{id}/changeset/changes: op update, this deployment's resourceId, and this as patch."`
	Changes []StagedChange       `json:"changes,omitempty" nullable:"false" doc:"The change as the review of staged changes shows it: each setting before and after, on top of what you have staged now."`
	State   string               `json:"state,omitempty" enum:"ready,staged,applied,outdated" doc:"Of a change: ready to stage, staged in your draft, applied already, or outdated: problem says why it no longer fits."`
	Problem string               `json:"problem,omitempty"`
	Steps   []fixes.Step         `json:"steps,omitempty" nullable:"false" doc:"Instead of a change: what to do by hand. Only a step that names a check can be run by Kild; the model wrote the other commands."`
}

// FixAskOutput is what a command printed, sent along with the question.
type FixAskOutput struct {
	Check    string `json:"check,omitempty" maxLength:"64" doc:"The check it is from."`
	Command  string `json:"command,omitempty" maxLength:"2000" doc:"The command."`
	Text     string `json:"text" maxLength:"1048576" doc:"What it printed. All outputs share assistant.fixes.output_bytes."`
	ExitCode int    `json:"exitCode,omitempty"`
	Pasted   bool   `json:"pasted,omitempty" doc:"A person pasted it."`
}

// fixAsk is a request that runs: whoever asks the same meanwhile waits for it.
type fixAsk struct {
	done chan struct{}
	err  error
}

func fixesID(p *auth.Principal, d *domain.Deployment) string { return d.ID + ":" + p.User.ID }

// fixFailed refuses to look for the failure of a deployment that has none.
func fixFailed(d *domain.Deployment) error {
	if d.State == domain.DeployFailed || d.State == domain.DeployCrashed {
		return nil
	}
	return problem(http.StatusConflict, "not_failed", "This deployment has not failed", "It is "+string(d.State)+", so there is nothing to fix. Open the one that failed: Deployments lists them.")
}

// askFixes asks the model and remembers the answer. It goes on when the
// caller leaves (a closed sheet), since the answer is paid for by then.
func (s *Server) askFixes(ctx context.Context, p *auth.Principal, d *domain.Deployment, outputs []FixAskOutput) (err error) {
	mine := &fixAsk{done: make(chan struct{})}
	if v, runs := s.fixAsks.LoadOrStore(fixesID(p, d), mine); runs {
		other := v.(*fixAsk)
		select {
		case <-other.done:
			return other.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { mine.err = err; s.fixAsks.Delete(fixesID(p, d)); close(mine.done) }()
	ctx = context.WithoutCancel(ctx)

	chain, pr, e, err := s.aiScope(ctx, p, d.EnvironmentID, "")
	if err != nil {
		return err
	}
	if !assistant.Enabled(s.cfg, chain) {
		return problem(http.StatusUnprocessableEntity, "assistant_off", "The assistant is off here",
			"Suggesting fixes is part of the assistant, which is turned off for this project. Turn on assistant.enabled in Settings → AI, or follow the steps on the card.")
	}
	doc, err := s.fixDraft(ctx, p, e)
	if err != nil {
		return err
	}
	res := doc.draft.Resources[d.ResourceID]
	if res == nil {
		return problem(http.StatusConflict, "service_gone", "The service was deleted", "This deployment's service is no longer in the environment, or its deletion is staged, so there is nothing to change. Discard the deletion in Changes if you still need it.")
	}
	ask := assistant.FixAsk{Chain: chain, WorkspaceID: pr.WorkspaceID, UserID: p.User.ID, Quotes: s.fixQuotes(ctx, chain, e, d, res, outputs),
		Config: fixSchema(res.Kind), Image: fixImageOf(res) != "",
		Try: func(ctx context.Context, c *assistant.FixChange) string {
			if why := fixUnfit(res, c); why != "" {
				return why
			}
			if c.Source != nil {
				if why := s.fixImage(ctx, chain, e, doc.draft, res, c.Source.Image); why != "" {
					return why
				}
			}
			in := &changeIn{ID: e.ID}
			in.Body.Op, in.Body.ResourceID, in.Body.Patch = "update", d.ResourceID, fixPatch(c)
			_, err := s.stageOr(ctx, p, e, in, true)
			var pb *Problem
			switch {
			case errors.As(err, &pb):
				return pb.Title + ": " + pb.Detail
			case err != nil:
				return strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")
			}
			if changes, err := doc.with(doc.draft, d.ResourceID, c); err == nil && len(changes) == 0 {
				return "it changes nothing: the service is set like this already."
			}
			return ""
		}}
	for _, c := range fixes.Checks() {
		ask.Checks = append(ask.Checks, c.ID)
	}
	ans, err := s.aiState().assistant.SuggestFixes(ctx, ask)
	switch {
	case errors.Is(err, ai.ErrNoProvider):
		return problem(http.StatusUnprocessableEntity, "no_provider", "No model provider", "Suggesting fixes needs a model, and "+ai.ErrNoProvider.Error()+".")
	case errors.Is(err, ai.ErrSpend):
		return problem(http.StatusUnprocessableEntity, "spend_limit", "The AI limit is reached", sentence(err.Error()))
	case err != nil:
		// What the provider or the loop said is the explanation the user needs.
		return problem(http.StatusUnprocessableEntity, "fixes_not_written", "The model gave no usable answer", sentence(strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")))
	}
	now := time.Now().UTC()
	out := FixSuggestions{Suggestions: []FixSuggestionView{}, None: ans.None, AskedAt: &now, Model: ans.Model, Usage: ans.Usage}
	for _, a := range ans.Suggestions {
		v := FixSuggestionView{Title: a.Title, Why: a.Why, Change: a.Change}
		for _, c := range a.Commands {
			v.Steps = append(v.Steps, fixStep(c))
		}
		doc.refresh(d.ResourceID, &v) // what it was when it was suggested, for when it is applied
		out.Suggestions = append(out.Suggestions, v)
	}
	rec := &store.Record{Kind: recFixes, ID: fixesID(p, d), Scope: "user", ScopeID: p.User.ID, Data: mustJSON(out)}
	if err := s.st.PutRecord(ctx, rec); err != nil {
		return err
	}
	return s.pruneFixes(ctx, p.User.ID)
}

func (s *Server) pruneFixes(ctx context.Context, user string) error {
	list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: recFixes, Scope: "user", ScopeIDs: []string{user}, Newest: true}, store.Page{Limit: 1000})
	if err != nil {
		return err
	}
	for _, r := range list.Items[min(setFixKeep.Get(s.cfg, config.Instance), len(list.Items)):] {
		if err := s.st.DeleteRecord(ctx, recFixes, r.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// fixSuggestions is what p was suggested for d, with each change held against the draft as it is now.
func (s *Server) fixSuggestions(ctx context.Context, p *auth.Principal, d *domain.Deployment) (*FixSuggestions, error) {
	out := &FixSuggestions{Suggestions: []FixSuggestionView{}}
	_, asking := s.fixAsks.Load(fixesID(p, d))
	rec, err := s.st.GetRecord(ctx, recFixes, fixesID(p, d))
	switch {
	case errors.Is(err, store.ErrNotFound):
		out.Asking, out.CanAsk = asking, s.can(ctx, p, authz.Stage, d.EnvironmentID)
		return out, nil
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(rec.Data, out); err != nil {
		return nil, err
	}
	out.Asking, out.CanAsk = asking, s.can(ctx, p, authz.Stage, d.EnvironmentID)
	if !slices.ContainsFunc(out.Suggestions, func(v FixSuggestionView) bool { return v.Change != nil }) {
		return out, nil
	}
	e, err := s.st.GetEnvironment(ctx, d.EnvironmentID)
	if err != nil {
		return nil, err
	}
	doc, err := s.fixDraft(ctx, p, e)
	if err != nil {
		return nil, err
	}
	for i := range out.Suggestions {
		doc.refresh(d.ResourceID, &out.Suggestions[i])
	}
	return out, nil
}

// ---- what the model reads ----

// fixQuotes is all the model reads. Secrets are masked at the end, in one place.
func (s *Server) fixQuotes(ctx context.Context, chain config.Chain, e *domain.Environment, d *domain.Deployment, res *domain.Resource, outputs []FixAskOutput) []assistant.Quote {
	snap := deploy.ReadSnapshot(d)
	image := imageOfSpec(res)
	qs := []assistant.Quote{{What: "the failure", Text: string(mustJSON(map[string]any{
		"state": d.State, "step": d.Step, "message": d.Message, "started": d.CreatedAt, "ended": d.FinishedAt,
		"image": cmp.Or(snap.Image, image), "architecture": cmp.Or(snap.Architecture, s.deploy.Architecture(res, e.ProjectID, e.ID)), "emulated": snap.Emulated, "machine": snap.NodeName,
	}))}}
	if h := fixes.Explain(d.Message); h != nil {
		qs = append(qs, assistant.Quote{What: "what Kild knows about such a failure", Text: string(mustJSON(h))})
	}
	each := assistant.SetFixOutputs.Get(s.cfg, chain) / max(len(outputs), 1)
	for _, o := range outputs {
		what := "the output of a command that Kild ran on the machine"
		if o.Pasted {
			what = "the output of a command, pasted by a person"
		}
		text := "$ " + cmp.Or(o.Command, o.Check) + "\n" + middle(fixes.Clean([]byte(o.Text)), each)
		if o.ExitCode != 0 {
			text += fmt.Sprintf("\n(exit code %d)", o.ExitCode)
		}
		qs = append(qs, assistant.Quote{What: what, Text: text})
	}
	sp := specOf(res)
	service := map[string]any{"name": res.Name, "kind": res.Kind, "settings": pickKeys(sp.Config, fixReads), "variables": fixVars(res)}
	if sp.Source != nil {
		service["source"] = sp.Source
	}
	if snap.Resource != nil { // somebody may have changed it since
		was, now := pickKeys(specOf(snap.Resource).Config, fixReads), pickKeys(sp.Config, fixReads)
		if !reflect.DeepEqual(was, now) {
			service["settingsWhenItFailed"] = was
		}
	}
	qs = append(qs, assistant.Quote{What: "the service, with what is staged for it", Text: string(mustJSON(service))})
	if image = fixImageOf(res); image != "" {
		if tags := s.fixTags(ctx, e.ProjectID, image); len(tags) > 0 {
			qs = append(qs, assistant.Quote{What: "tags of the image at its registry", Text: strings.Join(tags, " ")})
		}
	}
	if n := assistant.SetFixLog.Get(s.cfg, chain); n > 0 {
		if log := s.fixLog(ctx, d, n); log != "" {
			qs = append(qs, assistant.Quote{What: "the log of the failed deployment", Text: log})
		}
	}
	red := s.redactorOf(e.ID)
	for i := range qs {
		qs[i].Text, _ = red.redact(fixes.Clean([]byte(qs[i].Text)))
	}
	return qs
}

func pickKeys(cfg map[string]any, keys []string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		if v, ok := cfg[k]; ok {
			out[k] = v
		}
	}
	return out
}

// fixVars is a service's variables without what is secret or looks like it.
func fixVars(res *domain.Resource) map[string]string {
	out := map[string]string{}
	for k, v := range res.Variables {
		if out[k] = v.Value; vars.IsSealed(v) || secretByName(k, v.Value) {
			out[k] = "(a secret, not shown)"
		}
	}
	return out
}

// middle keeps the beginning and the end of a long output: which of them matters depends on the command.
func middle(text string, n int) string {
	if len(text) <= n {
		return text
	}
	head, _ := fixes.Clip(text, n/2, false)
	tail, _ := fixes.Clip(text, n/2, true)
	return head + "\n… (cut) …\n" + tail
}

// fixLog is the end of a deployment's log, and the errors from before it, in at most n bytes.
func (s *Server) fixLog(ctx context.Context, d *domain.Deployment, n int) string {
	lines := s.logs.lines(ctx, d.ResourceID, 0, 5000, &logFilter{deploymentID: d.ID})
	var out []string // the newest first
	i := len(lines) - 1
	for room := n * 3 / 4; i >= 0; i-- {
		t := clip(lines[i].Text, 1000)
		if room -= len(t) + 1; room < 0 {
			break
		}
		out = append(out, t)
	}
	for room, first := n/4, true; i >= 0; i-- {
		if lines[i].Level != "error" {
			continue
		}
		t := clip(lines[i].Text, 1000)
		if room -= len(t) + 1; room < 0 {
			break
		}
		if first {
			out, first = append(out, "…"), false
		}
		out = append(out, t)
	}
	slices.Reverse(out)
	return strings.Join(out, "\n")
}

const maxFixTags = 80

// fixTags are the tags of image's repository around the one that runs, nil when its registry does not say.
func (s *Server) fixTags(ctx context.Context, projectID, image string) []string {
	if s.cache.reg == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(registry.InProject(ctx, projectID), 5*time.Second)
	defer cancel()
	tags, err := s.cache.reg.RemoteTags(ctx, image, 5000)
	if err != nil {
		return nil
	}
	tags = slices.DeleteFunc(tags, func(t string) bool { // signatures and single commits
		return strings.HasPrefix(t, "sha256-") || strings.HasPrefix(t, "sha-") || strings.HasSuffix(t, ".sig") || strings.HasSuffix(t, ".att") || strings.HasSuffix(t, ".sbom")
	})
	slices.Sort(tags)
	if len(tags) > maxFixTags {
		_, _, now := registry.SplitImageRef(image)
		at, _ := slices.BinarySearch(tags, now)
		from := min(max(at-maxFixTags/2, 0), len(tags)-maxFixTags)
		tags = tags[from : from+maxFixTags]
	}
	return tags
}

// ---- what a suggestion may be ----

// fixSchema is what the settings form of a kind says about the fields of fixFields: type, range, choices, unit.
func fixSchema(k domain.ResourceKind) map[string]any {
	var sc struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	_ = json.Unmarshal(configSchemaFor(k), &sc) // a schema of our own
	out := map[string]any{}
	for _, f := range fixFields {
		p := sc.Properties[f]
		if p == nil {
			continue
		}
		o := map[string]any{"type": []any{p["type"], "null"}}
		for _, key := range []string{"minimum", "maximum", "multipleOf", "pattern"} {
			if v, ok := p[key]; ok {
				o[key] = v
			}
		}
		if enum, ok := p["enum"].([]any); ok {
			o["enum"] = append(slices.Clone(enum), nil)
		}
		ui, _ := p["x-ui"].(map[string]any)
		var words []string
		for _, w := range []any{p["title"], p["description"], ui["help"]} {
			if t, _ := w.(string); t != "" {
				words = append(words, strings.TrimSuffix(t, ".")+".")
			}
		}
		if ui["widget"] == "bytes" {
			words = append(words, "In bytes.")
		} else if u, ok := ui["unit"]; ok {
			words = append(words, fmt.Sprintf("Unit: %v.", u))
		}
		if d, ok := p["default"]; ok && d != "" {
			words = append(words, fmt.Sprintf("Default: %v.", string(mustJSON(d))))
		}
		o["description"] = strings.Join(words, " ")
		out[f] = o
	}
	return out
}

func fixPatch(c *assistant.FixChange) *ResourcePatch {
	rp := &ResourcePatch{}
	if c.Source != nil {
		rp.Source = &SourceView{Image: c.Source.Image}
	}
	if len(c.Config) > 0 {
		rp.Config = map[string]any{}
		for k, v := range c.Config {
			rp.Config[k] = v
		}
	}
	if len(c.Variables) > 0 {
		rp.Variables = map[string]*string{}
		for k, v := range c.Variables {
			rp.Variables[k] = v
		}
	}
	return rp
}

// fixImageOf is the image of a service whose tag a suggestion may change. Not a database's: another version may not read its data.
func fixImageOf(res *domain.Resource) string {
	if res.Kind != domain.KindService {
		return ""
	}
	return imageOfSpec(res)
}

// fixUnfit says why a change is not one for this service ("" when it is), as far as that can be known at once.
func fixUnfit(res *domain.Resource, c *assistant.FixChange) string {
	if c.Source != nil {
		now := fixImageOf(res)
		host, repo, _ := registry.SplitImageRef(now)
		h, r, _ := registry.SplitImageRef(c.Source.Image)
		switch {
		case now == "":
			return "source.image can't be changed here."
		case h != host || r != repo:
			return "source.image names another image. Only the tag of " + now + " may change."
		}
	}
	for k, v := range c.Variables {
		cur, exists := res.Variables[k]
		if exists && (vars.IsSealed(cur) || secretByName(k, cur.Value)) || !exists && v != nil && secretByName(k, *v) {
			return "the variable " + k + " is a secret, which only a person sets. Say so in a command's text."
		}
		if v == nil {
			continue
		}
		if made, err := vars.ExpandFunctions(*v); err != nil || made != *v {
			return "the variable " + k + " would get a generated value. Give it a plain one."
		}
		if len(*v) > 2000 || fixes.Clean([]byte(*v)) != strings.TrimRight(*v, "\n\t ") {
			return "the value of " + k + " has to be plain text of at most 2000 characters."
		}
	}
	return ""
}

// fixImage looks an image up: a tag the model made up would only fail at the next deploy.
func (s *Server) fixImage(ctx context.Context, chain config.Chain, e *domain.Environment, doc *domain.Document, res *domain.Resource, image string) string {
	arch := s.deploy.Architecture(res, e.ProjectID, e.ID)
	if _, err := s.imagePlatforms(registry.InProject(ctx, e.ProjectID), image, arch); err != nil {
		why := registry.UnknownWhy(err)
		if errors.Is(err, errNoRegistry) {
			why = "Kild's own registry is off, so it can't ask"
		}
		return image + " could not be looked up. " + why + "."
	}
	if w := s.cannotRun(ctx, chain, doc, "", image, arch); w != nil {
		return w.Message
	}
	return ""
}

// fixStep is the model's step in the form of a hint's, so a card shows both the same way.
func fixStep(c assistant.FixCommand) fixes.Step {
	st := fixes.Step{Text: c.Text, Command: c.Command}
	if k, ok := fixes.CheckByID(c.Check); ok {
		if k.Port {
			st.Port = strconv.Itoa(c.Port)
		}
		lines := k.Commands(initsys.Host(), st.Port)
		if k.Root {
			for i := range lines {
				lines[i] = "sudo " + lines[i]
			}
		}
		st.Check, st.Root, st.Command, st.Text = k.ID, k.Root, strings.Join(lines, "\n"), cmp.Or(c.Text, k.Title)
	} else if c.Command != "" {
		st.Manual = "the model wrote it"
	}
	return st
}

// ---- what became of a suggestion ----

// fixDoc is an environment as it is, and as the caller's draft makes it.
type fixDoc struct {
	vc     *viewCtx
	draft  *domain.Document
	limit  int
	usedOf func(string) int64
}

// fixDraft reads the environment and the caller's draft, in one snapshot.
func (s *Server) fixDraft(ctx context.Context, p *auth.Principal, e *domain.Environment) (*fixDoc, error) {
	out := &fixDoc{limit: s.serviceVolumeLimit(e), usedOf: s.usedFn(e.ID)}
	err := s.st.Read(ctx, func(ops store.Ops) (err error) {
		if out.vc, err = s.viewCtxTx(ctx, ops, e); err != nil {
			return err
		}
		if _, _, out.draft, err = s.draftViews(ctx, ops, p, e.ID, out.vc); out.draft == nil {
			out.draft = out.vc.doc
		}
		return err
	})
	return out, err
}

// with is doc with c made to resource id, and what that changes in it.
func (f *fixDoc) with(doc *domain.Document, id string, c *assistant.FixChange) ([]StagedChange, error) {
	mp, err := mergePatchOf(doc, id, doc.Resources[id], fixPatch(c), f.limit, f.usedOf)
	if err != nil {
		return nil, err
	}
	next, err := domain.ApplyPatches(doc, []domain.Patch{{ResourceID: id, Op: domain.PatchUpdate, Value: mustJSON(mp)}})
	if err != nil {
		return nil, err
	}
	return changesetView(&domain.Changeset{}, doc, next, domain.Diff(doc, next), f.vc).Changes, nil
}

// refresh holds a suggested change against the draft: what it would change now, or that it no longer fits.
func (f *fixDoc) refresh(id string, v *FixSuggestionView) {
	if v.Change == nil {
		return
	}
	v.State, v.Problem = "outdated", ""
	res := f.draft.Resources[id]
	if res == nil {
		v.Problem = "The service was deleted, or its deletion is staged."
		return
	}
	var changes []StagedChange
	fits := fixUnfit(res, v.Change) == ""
	if fits {
		var err error
		changes, err = f.with(f.draft, id, v.Change)
		fits = err == nil
	}
	if !fits {
		v.Problem = "The service has changed since this was suggested. Ask again for one that fits it."
		return
	}
	if len(changes) > 0 {
		v.State, v.Changes = "ready", changes
		return
	}
	v.State = "applied" // it is all there, in what is live too
	if f.vc.doc.Resources[id] == nil {
		v.State = "staged" // the whole service is
	} else if changes, err := f.with(f.vc.doc, id, v.Change); err == nil && len(changes) > 0 {
		v.State, v.Changes = "staged", changes
	}
}

func (s *Server) registerFixSuggestions() {
	tags := []string{"Assistant"} // never a tool: no model asks a model
	type out struct {
		Body *FixSuggestions
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-fix-suggestions", Method: http.MethodGet, Path: "/v1/deployments/{id}/fix-suggestions", Tags: tags,
		Summary: "Suggested fixes of a failed deployment",
		Description: "What you were suggested for this deployment when you last asked (suggest-fixes); reading it asks nobody and costs nothing. " +
			"Each change is held against your draft as it is now: state says whether it can be staged, is staged, went live, or no longer fits. " +
			"Suggestions belong to whoever asked: other people ask for themselves."},
		func(ctx context.Context, in *idPath) (*out, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.fixSuggestions(ctx, p, d)
			return &out{v}, s.fail(err)
		})

	type suggestFixesIn struct {
		ID   string `path:"id"`
		Body struct {
			Outputs []FixAskOutput `json:"outputs,omitempty" maxItems:"8" doc:"What commands printed: runs of checks (POST /v1/fixes/checks/{id}/run) and pasted ones."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "suggest-fixes", Method: http.MethodPost, Path: "/v1/deployments/{id}/fix-suggestions", Tags: tags, MaxBodyBytes: 16 << 20, // eight of the longest outputs
		Summary: "Suggest fixes for a failed deployment",
		Description: "Asks the assistant's model once for up to three fixes and remembers them. It reads the failure, the end of the deployment's log, the service's settings and the outputs you send, all with secrets masked. " +
			"A suggestion is either a change to this service or commands to run by hand. A change may only touch a fixed list of settings, plain variables and the image's tag, and is tried first with the same checks and rights as staging it yourself. " +
			"Nothing is staged, run or deployed: stage a change with stage-change. " +
			"It needs the right to stage changes, the assistant (assistant.enabled) and a model provider, and counts toward your and the workspace's AI limits. It takes assistant.fixes.model (empty: ai.model), assistant.fixes.timeout and assistant.fixes.max_turns. " +
			"Asking twice at the same time asks the model once. Answers 409 not_failed or service_gone, and 422 assistant_off, no_provider, spend_limit or fixes_not_written, each with what to do."},
		func(ctx context.Context, in *suggestFixesIn) (*out, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Stage, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if err := fixFailed(d); err != nil {
				return nil, err
			}
			if err := s.askFixes(ctx, p, d, in.Body.Outputs); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.fixSuggestions(ctx, p, d)
			return &out{v}, s.fail(err)
		})
}
