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
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"golang.org/x/net/publicsuffix"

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
// built and watched, and what it may use. Everything else is a person's to
// change: who reaches the service and what it reaches, as which user it runs,
// where, what it keeps, and the commands beside the start command. That one is a
// command from a model which Kild would run, so it has rules of its own
// (fixStart), and a person approves the exact text before it is staged
// (FixSuggestionView.Approve). A new setting is not in here until somebody
// looked at it.
var fixFields = []string{"rootDirectory", "builder", "dockerfilePath", "staticDir",
	"healthcheckPath", "healthcheckTimeout", "livenessChecks", "livenessInterval", "livenessThreshold",
	"restartPolicy", "restartMaxRetries", "memoryLimit", "cpuLimit", "maxConnections", "replicas", "architecture", "startCommand"}

// fixCommands are the service's commands, which the model reads without the passwords in them.
var fixCommands = []string{"startCommand", "healthcheckCommand", "preDeployCommand"}

// fixReads are all settings the model gets to see.
var fixReads = slices.Concat(fixFields, []string{"healthcheckCommand", "preDeployCommand", "cronSchedule", "sleepWhenIdle"})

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
	Approve bool                 `json:"approve,omitempty" doc:"The change sets the command the service starts with, and a model wrote it. Show the person config.startCommand before and after, and stage it only when they approve that exact text."`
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
	red := s.redactorOf(e.ID)
	plain := func(cmd string) bool { t, _ := red.redact(cmd); return t == cmd } // as the model reads it, nothing is masked
	ask := assistant.FixAsk{Chain: chain, WorkspaceID: pr.WorkspaceID, UserID: p.User.ID, Quotes: s.fixQuotes(ctx, chain, e, d, res, outputs),
		Config: fixSchema(res.Kind), Image: fixImageOf(res) != "",
		Try: func(ctx context.Context, c *assistant.FixChange) string {
			if why := fixUnfit(doc.draft, d.ResourceID, c); why != "" {
				return why
			}
			if v, sets := c.Config["startCommand"]; sets {
				was, _ := specOf(res).Config["startCommand"].(string)
				if shown, _ := fixSettings(map[string]any{"startCommand": was})["startCommand"].(string); shown != was || !plain(was) {
					return "the start command holds a secret that was not shown to you, so you can't replace it." + fixByHand
				}
				if cmd, _ := v.(string); !plain(cmd) {
					return "config.startCommand holds a secret, which everybody who may see the settings could read. Let the service read it from a variable."
				}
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

// pruneFixes forgets what a person asked longest ago, beyond the limit, and what is about deleted deployments.
func (s *Server) pruneFixes(ctx context.Context, user string) error {
	list, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: recFixes, Scope: "user", ScopeIDs: []string{user}, Newest: true}, store.Page{Limit: 1000})
	if err != nil {
		return err
	}
	slices.SortFunc(list.Items, func(a, b *store.Record) int { return b.UpdatedAt.Compare(a.UpdatedAt) }) // an old deployment may be the last one asked about
	ids := make([]string, len(list.Items))
	for i, r := range list.Items {
		ids[i], _, _ = strings.Cut(r.ID, ":") // fixesID
	}
	kept := ids[:min(setFixKeep.Get(s.cfg, config.Instance), len(ids))]
	there, err := s.st.ListDeployments(ctx, store.DeploymentFilter{IDs: kept}, store.Page{Limit: len(kept)})
	if err != nil {
		return err
	}
	for i, r := range list.Items {
		if i < len(kept) && (there.Next != "" || slices.ContainsFunc(there.Items, func(d *domain.Deployment) bool { return d.ID == ids[i] })) {
			continue // Next: not all fit on one page (store.page.max_limit), so a missing one says nothing
		}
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
	service := map[string]any{"name": res.Name, "kind": res.Kind, "settings": fixSettings(sp.Config), "variables": fixVars(res)}
	if sp.Source != nil {
		service["source"] = sp.Source
	}
	if snap.Resource != nil { // somebody may have changed it since
		was, now := fixSettings(specOf(snap.Resource).Config), fixSettings(sp.Config)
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

func fixSettings(cfg map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range fixReads {
		v, ok := cfg[k]
		if !ok {
			continue
		}
		if t, isText := v.(string); isText && slices.Contains(fixCommands, k) {
			v = reShortFlag.ReplaceAllString(t, "${1}[REDACTED]")
		}
		out[k] = v
	}
	return out
}

// reShortFlag is a password given to a client by a flag that does not say so. Those that say so are in tokenPatterns.
var reShortFlag = regexp.MustCompile(`(\b(?:redis-cli\b[^|;&]*?\s-a\s*|(?:mysql|mariadb)[\w-]*\b[^|;&]*?\s-p|sshpass\s+-p\s*|curl\b[^|;&]*?\s(?:-u|--user)[\s=]*[^\s:]*:)["']?)[^\s"']+`)

// fixVars is what the model reads of a service's variables: every name, and
// the values nobody could hide a secret in. Names tell too little for the
// opposite: a password also stands in a REDIS_URL or in a flag.
func fixVars(res *domain.Resource) map[string]string {
	out := map[string]string{}
	for k, v := range res.Variables {
		shown := plainValue(v.Value)
		switch {
		case vars.IsSealed(v) || secretByName(k, v.Value):
			shown = "(a secret, not shown)"
		case shown == "" && v.Value != "":
			shown = "(set, not shown)"
		}
		out[k] = shown
	}
	return out
}

// valuePart is a word or a number. Small and capital letters and digits mix in short parts only (v2, 512Mi), not as in a password or a key.
const valuePart = `(?:[A-Z]?[a-z]{1,20}|[A-Za-z]{1,12}|\d{1,10}|\d{1,8}[A-Za-z]{1,3}|[A-Za-z]{1,4}\d{1,3})`

var (
	// rePlainWords is a number, a switch, a version, a few words: 512m, true, eu-west-1, dist/index.js.
	rePlainWords = regexp.MustCompile(`^-?` + valuePart + `(?:[-_.:,/]` + valuePart + `){0,2}$`)
	// rePlainHost is a host without a scheme: smtp.example.com:587, 0.0.0.0:3000, [::]:80.
	rePlainHost = regexp.MustCompile(`^(?:(?:[a-z][a-z0-9-]{0,30}\.){1,5}[a-z]{2,20}|\d{1,3}(?:\.\d{1,3}){3}|\[?::1?\]?)(?::\d{1,5})?$`)
	rePlainPath = regexp.MustCompile(`^(?:\.{0,2}|~)/(?:` + pathPart + `/){0,12}(?:` + pathPart + `)?$`)
	// reMemoryFlags are the flags by which Node and Java learn how much memory they may use.
	reMemoryFlags = regexp.MustCompile(`^(?:(?:--max-old-space-size=\d{1,7}|-Xm[sx]\d{1,7}[kKmMgG]?|-XX:(?:Max|Initial)RAMPercentage=\d{1,3}(?:\.\d+)?)(?: |$))+$`)
	// reInside is a host of the same environment or container. Out there a path can be a secret, as of a webhook.
	reInside = regexp.MustCompile(`^(?:[\w-]+(?:\.internal)?|127(?:\.\d{1,3}){3}|\[::1\])$`)
	// reAddress is an address: up to its host, the host, the port, and the rest.
	reAddress = regexp.MustCompile(`^((?:jdbc:)?[a-z][a-z0-9+.-]*://)([^\s/?#]*@)?([\w.-]+|\[[0-9a-fA-F:]+\])(:\d{1,5})?([/?#][^\s@]*)?$`)
)

const pathPart = `[-_.@]{0,2}(?:` + valuePart + `|[A-Za-z]{1,20}\d{1,3})(?:[-_.]` + valuePart + `){0,3}`

// plainValue is v as the model may read it, "" when it may not: of an address
// only where it goes, of a value made from others the names of those.
func plainValue(v string) string {
	if refs := vars.Parse(v); len(refs) > 0 {
		var names []string
		for _, r := range refs {
			if r.Func == "" {
				names = append(names, "${{ "+r.Raw+" }}")
			}
		}
		switch {
		case len(names) == 0:
			return ""
		case len(refs) == 1 && refs[0].Start == 0 && refs[0].End == len(v):
			return names[0]
		}
		return "(made with " + strings.Join(names, ", ") + ")"
	}
	if m := reAddress.FindStringSubmatch(v); m != nil {
		if m[2] != "" {
			m[2] = "…@"
		}
		if len(m[5]) > 1 && (!reInside.MatchString(m[3]) || !rePlainPath.MatchString(m[5])) {
			m[5] = m[5][:1] + "…"
		}
		return strings.Join(m[1:], "")
	}
	if rePlainWords.MatchString(v) || rePlainHost.MatchString(v) || rePlainPath.MatchString(v) || reMemoryFlags.MatchString(v) {
		return v
	}
	return ""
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
		if p == nil || f == "startCommand" && k != domain.KindService {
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

const fixByHand = " Say in a command's text what to set instead."

// fixUnfit says why a change is not one for this service ("" when it is), as far as that can be known at once.
//
// What a log says can lead a model to a change that looks like a fix and does
// harm. A person reads each change before it is staged, but not everybody knows
// what LD_PRELOAD does. So only what can do little gets that far: numbers,
// switches, words, paths, and addresses inside the environment.
func fixUnfit(doc *domain.Document, id string, c *assistant.FixChange) string {
	const byHand = fixByHand
	res := doc.Resources[id]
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
	for k, v := range c.Config {
		t, _ := v.(string)
		if t != "" && (k == "healthcheckPath" && !reFixPath.MatchString(t) || slices.Contains(fixFolders, k) && !reFixFolder.MatchString(t)) {
			return "config." + k + " has to be a plain path to something inside, without .., ? and names that begin with a dot."
		}
		if k == "startCommand" {
			if why := fixStart(doc, res, t, c.Variables); why != "" {
				return "config.startCommand " + why + byHand
			}
		}
		if k == "staticDir" && t != "" && !reOutput.MatchString(t) {
			return "config.staticDir has to be a folder that a build writes to, such as dist, build, out or public: everybody can read what is in it." + byHand
		}
	}
	for k, v := range c.Variables {
		cur, exists := res.Variables[k]
		if exists && (vars.IsSealed(cur) || secretByName(k, cur.Value)) || !exists && v != nil && secretByName(k, *v) {
			return "the variable " + k + " is a secret, which only a person sets." + byHand
		}
		if reGuarded.MatchString(k) {
			return "the variable " + k + " may decide what code runs, who gets in, what everybody can see or what is deleted, which only a person changes." + byHand
		}
		if reStage.MatchString(k) && (v == nil || !strings.HasPrefix(strings.ToLower(*v), "prod")) || v != nil && reDevelop.MatchString(*v) && !reLogName.MatchString(k) {
			return "the variable " + k + " may switch the app to development, which can open pages that show or run code to everybody. Only production fits here." + byHand
		}
		if v == nil {
			continue
		}
		if was := plainValue(cur.Value); cur.Value != "" && (was == "" || strings.ContainsAny(was, "…(")) && len(vars.Parse(*v)) == 0 {
			return "what " + k + " is now was not shown to you in full, so you can't replace it." + byHand
		}
		if !fixValue(doc, res, k, *v) {
			return "the value of " + k + " has to be a number, a switch, a word, the address of a service of this environment (http://api:3000), a reference under the same name (${{ Postgres." + k + " }}), or an absolute path when the name ends in _DIR, _PATH or _FILE (what people can open or download: in a folder such as public or uploads). It can't give every right, open something to everybody, or name an account at another service." + byHand
		}
	}
	return ""
}

var fixFolders = []string{"rootDirectory", "dockerfilePath", "staticDir"}

var (
	reFixFolder = regexp.MustCompile(`^/?(?:[\w@][\w.@+-]*/)*[\w@][\w.@+-]*/?$`)
	reFixPath   = regexp.MustCompile(`^/(?:[\w~-][\w.~-]*/?)*$`)
	// reOutput is a folder made for everybody to read, and reServed are the variables that name one.
	reOutput = regexp.MustCompile(`(?:^|/)(?:_?site|dist|build|out|output|public|www|html|static|static_?files|assets|media|uploads?|downloads?|docs|export)(?:/|$)`)
	reServed = regexp.MustCompile(`(?i)web|www|docs?_|document|static|public|serve|html|site|asset|media|upload|download|share`)
	// reGuarded are the names a person changes, whatever the value.
	reGuarded = regexp.MustCompile(`(?i)` + strings.Join([]string{
		// It loads code, or takes traffic and packages from elsewhere.
		`^(?:ld|dyld)_|^(?:(?:node|gem|lua|gconv)_|python|class)?path$|^(?:perl5|ruby)lib$|^php(?:rc$|_ini)|^python(?:home|userbase)$|^gem_home$|startup_hook|proxy|regist`,
		// It says who gets in, and how often somebody may try.
		`auth|log_?in|sign_?(?:in|up)|passw|admin|allow|anonym|guest|permission|access|captcha|invit|firewall|(?:white|block)_?list|rate_?limit|throttl|lockout`,
		`(?:^|_)(?:sso|saml|oidc|ldap|mfa|2fa|t?otp|jwt|acls?)(?:_|$)`,
		// It guards something.
		`tls|ssl|cert|verify|secur|csrf|cors|samesite|trust|safe|strict|protect|priv|sandbox|danger|bypass|check$|encrypt|hmac|bcrypt|scrypt|argon|pbkdf|salt|rounds$|read_?only`,
		// It opens what is for developers, or shows something to everybody.
		`debug|inspect|introspect|playground|graphiql|swagger|console|pprof|developm|(?:^|_)(?:dev|demo|jmx)(?:_|$)|visibil|expos|(?:^|_)public$`,
		// It deletes data.
		`drop|reset|wipe|purge|truncat|delet|erase|destroy|clean|fresh|overwrit|data_?loss|synchroni|(?:^|_)(?:sync|alter|force|ddl)(?:_|$)|seed|retention`,
	}, "|"))
	// reStage are the names by which frameworks tell development from production.
	reStage = regexp.MustCompile(`(?i)(?:^|_)env(?:ironment)?$|profiles_active$`)
	// reDevelop is the same as a value (GIN_MODE=debug), and reLogName where it only makes a log longer.
	reDevelop = regexp.MustCompile(`(?i)^(?:dev(?:el(?:op(?:ment)?)?)?|debug)$`)
	reLogName = regexp.MustCompile(`(?i)log|level|verbos`)
	// rePower is who may do everything, or everybody. reUserName is where the number 0 means the first of them.
	rePower    = regexp.MustCompile(`(?i)^(?:root|admin|administrator|superuser|public(?:-read(?:-write)?)?|everyone|anyone|world)$`)
	reUserName = regexp.MustCompile(`(?i)(?:^|_)p?[ug]id$|(?:user|group)(?:_?id)?$`)
	// reOutside name a place at somebody else's service: there one word is enough to send everything to a stranger.
	reOutside = regexp.MustCompile(`(?i)bucket|account|tenant|channel|topic|project|organi[sz]ation|(?:^|_)org(?:_|$)|workspace|merchant|wallet|paypal|chat_?id|_id$`)
	// reFlagName take flags or a command: there one word can run something (-rdebug, env).
	reFlagName = regexp.MustCompile(`(?i)(?:opts?|options|args?|flags?)$|cmd|command|shell|exec|script|editor|pager`)
	// rePathName are places of data, and reCodePath those among them that a program runs or takes its settings from.
	rePathName = regexp.MustCompile(`(?i)_(?:dir|directory|folder|root|path|file)$`)
	reCodePath = regexp.MustCompile(`(?i)conf|credential|plugin|module|extension|hook|script|exec|bin|lib|profil|startup|init|template`)
	// reWebFile is where everybody can open what an app keeps: in its public folder, or beside its pages.
	reWebFile = regexp.MustCompile(`(?:^|/)(?:_?site|public|static(?:_?files)?|wwwroot|htdocs)(?:/|$)|/(?:www|html)/[^/]+\.\w+$`)
	// reNumbers is a number or a version. Where a host is expected some are an address: 203.7, 3405803783.
	reNumbers  = regexp.MustCompile(`^-?\d+(?:\.\d+){0,2}[A-Za-z%]{0,3}$`)
	reHostName = regexp.MustCompile(`(?i)host|addr|ur[li]|server|endpoint|domain|origin|peer|upstream|target|broker`)
)

// What a start command of a suggestion does not have. The person approves its
// exact text, but a line of shell can hide what it does from many who read it.
// So the rules read it as the shell does: startText.
var (
	reStartVar = regexp.MustCompile(`\$(?:([A-Za-z_]\w*)|\{([A-Za-z_]\w*)(?::?-([\w./-]*))?\})`) // $PORT, ${PORT:-3000}
	// reStartFine is ordinary, though a rule below would catch it. npm may only run a script: it knows install and exec by a dozen names.
	reStartFine  = regexp.MustCompile(`(?i)\bnpm(?:\s+(?:(?:-[wC]|--(?:prefix|workspace|loglevel))\s+[\w@./-]+|-[^\s;&|]+))*\s+(?:run(?:-script)?|start|restart|test)\b|--?log-?level[= ]\w+|\bmigrat(?:e|ion:run) --force\b|\bset -e\b|/dev/(?:std(?:out|err)|null|shm|(?:\./)?u?random)(?:$|[\s;&|:,])|\[::1?\]|\*\.\w|/\*(?:$|[\s:])|\(\)`)
	reStartShell = regexp.MustCompile("[^ -~]|[<>`\\\\$*?(){}\\[\\]]|(?:^|[^|])\\|(?:[^|]|$)")
	reStartSets  = regexp.MustCompile(`(?:^|[\s;&|])[A-Za-z_]\w*\+?=`)
	// reStartTool downloads, sends, installs, deletes, copies, prints every variable, or becomes somebody else.
	reStartTool = regexp.MustCompile(`(?i)(?:^|[\s;&|/])(?:curl|wget|aria2c|ncat|netcat|nc|socat|telnet|openssl|ssh|scp|sftp|ftp|tftp|rsync|rclone|git|dig|drill|host|getent|nslookup|ping|base64|xxd|eval|source|env|printenv|export|set|unset|declare|echo|printf|cat|tee|tar|xargs|find|rm|dd|shred|mv|cp|ln|chmod|chown|kill|npm|npx|pnpx|bunx|uvx|pipx|dlx|dnx|corepack|apt|apt-get|apk|dnf|microdnf|yum|pacman|zypper|dpkg|rpm|brew|nix|pip[\d.]*|ensurepip|easy_install|gem|cpanm?|pecl|pear|sudo|su|doas|gosu|chroot|mount|nsenter|unshare|busybox)(?:$|[\s;&|])|(?:^|[;&|])\s*\.\s`)
	reStartAdds = regexp.MustCompile(`(?i)\b(?:pnpm|yarn|bun|deno|go|cargo|composer|uv|poetry|pdm|pipenv|rye|bundle|dotnet|conda|mamba|luarocks)(?:\s+(?:-\S+(?:\s+[^\s-]\S*)?|workspaces?\s+\S+|self|pm))*\s+(?:install|i|a|ci|add|x|get|u|up|update|upgrade|tool|create|dlx|require|create-project|global|link|init|new|plugin|binstall)(?:$|[\s;&|])|\bdeno\s.*\b(?:npm|jsr):|\buv\s.*\s--with|\bgo\s.*@`)
	// reStartCode is code in the command itself (node -e), which nobody checks, or a file that a stranger may have put there.
	reStartCode = regexp.MustCompile(`(?i)\b(?:node(?:js)?|bun|deno|python|pypy|perl|j?ruby|php|lua(?:jit)?|tsx|ts-node|elixir|iex|erl|groovy|julia|rscript)[\d.]*(?:\s+(?:-[wxidcs]\s+\S+|-\S+(?:\s+\d+)?))*\s+-[a-z]*[ecpi](?:$|[\s;&|])|\bphp[\d.]*(?:\s+-\S+)*\s+-[a-z]*r(?:$|[\s;&|])|--(?:eval|print)(?:$|[\s=])|\bdata:|/(?:tmp|dev|proc|sys)(?:/|$|[\s;&|:,])|(?:^|[\s/=])(?:uploads?|attachments?)/`)
	reStartGlue = regexp.MustCompile(`(?i)\s-[a-z]*[ecpr]["']`) // perl -e'…'
	// reStartServe lets everybody open the app's own files, or the whole disk.
	reStartServe = regexp.MustCompile(`(?i)\bhttp\.server\b|simplehttpserver|\b(?:serve|http-server|file-server|static-web-server|miniserve|httpd|sirv|php[\d.]*\s[^;&|]*-t)\b(?:[^;&|]*[\s=])?(?:\.{1,2}/?|/)(?:$|[\s;&|])`)
	// reStartWord starts what is for developers, or deletes data.
	reStartWord = regexp.MustCompile(`(?i)(?:^|[\s.:=_-])(?:dev|develop|development|debug|jdwp|reset|fresh|refresh|drop(?:db|user)?|wipe|purge|truncate|delete|destroy|erase|flush(?:all|db)?|clean|data-loss|undo|rollback|downgrade|revert|(?:schema|fixtures?):(?:load|sync))(?:$|[\s:;&=_-])|[\s:]down(?:$|[\s:;&])`)
	// reStartFlag is a flag and its value. reStartOpen are the flags that reGuarded takes for more than they are.
	reStartFlag = regexp.MustCompile(`(?:^|\s)--?([A-Za-z][\w.-]+)(?:=\S*|\s[^\s-]\S*)?`)
	reStartOpen = regexp.MustCompile(`(?i)access-?log|^(?:proxy-headers|expose-gc|strictport|allow-(?:net|env|read|write|sys)|djava\.security\.egd)$`)
	// reStartKeeps is a flag that locks something, unless reStartNo: --no-auth.
	reStartKeeps = regexp.MustCompile(`(?i)auth|pass|token|tls|ssl|cert|verif|protect|encrypt|acl|secure`)
	reStartNo    = regexp.MustCompile(`(?i)^(?:no|dis|skip|in|allow|without)`)
	reStartAddr  = regexp.MustCompile(`[A-Za-z][\w+.-]*://[^\s;&|,]*|\d{1,3}(?:\.\d{1,3}){3}`)
	reStartPart  = regexp.MustCompile(`([^\s;&|,=]+)=?`)
	// reStartHost is a word that can be a host: up to it, the host, a port and a path. reStartFile and what follows
	// a flag of reStartMod end like one, but are a file (main.py), a class (com.acme.App) or a module (-m src.app).
	reStartHost = regexp.MustCompile(`^(.*@|//|[a-z]+:/*|-[A-Za-z])?(\.?\w[\w-]*(?:\.[\w-]+)+)\.?((?::(?:\d*|https?))?(?:/.*)?)$`)
	reStartFile = regexp.MustCompile(`^\w.*\.(?:py|sh|ru|pl|rs|so|md|cc|ml|zip|[A-Z]\w*[a-z]\w*)$|^\.env\.`)
	reStartMod  = regexp.MustCompile(`^(?:-m|-A|--app|--settings)=?$`)
)

// startNew is what cmd has that was, the command of today, does not: a
// beginning that both share, up to an && or a ; or all of was, runs already.
func startNew(was, cmd string) string {
	n := 0
	for n < min(len(was), len(cmd)) && was[n] == cmd[n] {
		n++
	}
	if n > 0 && n == len(was) && (n == len(cmd) || cmd[n] == ' ') {
		return cmd[n:]
	}
	return cmd[max(strings.LastIndex(cmd[:n], "&&"), strings.LastIndex(cmd[:n], ";"), 0):]
}

// startText is cmd as the shell reads it: without its quotes, and with each
// variable's value from set, its default, or nothing.
func startText(cmd string, set map[string]*string) string {
	text := reStartVar.ReplaceAllStringFunc(cmd, func(ref string) string {
		m := reStartVar.FindStringSubmatch(ref)
		if v := set[m[1]+m[2]]; v != nil && len(vars.Parse(*v)) == 0 {
			return *v
		}
		return m[3]
	})
	return reStartFine.ReplaceAllString(strings.NewReplacer(`"`, "", "'", "").Replace(text), " ")
}

// startHosts are the words of a command that can be a host out there, though no scheme says so.
func startHosts(text string) (out []string) {
	prev := ""
	for _, m := range reStartPart.FindAllStringSubmatch(text, -1) {
		if h := reStartHost.FindStringSubmatch(m[1]); h != nil && (m[0] == m[1] || h[3] != "") { // else a name: -Dserver.name=
			suffix, icann := publicsuffix.PublicSuffix(strings.ToLower(strings.Trim(h[2], ".")))
			surely := h[1]+h[3] != "" || strings.EqualFold(prev, "-h") || strings.ContainsAny(prev, "-=") && reHostName.MatchString(prev)
			if (icann || strings.Contains(suffix, ".")) && (surely || !reStartFile.MatchString(h[2]) && !reStartMod.MatchString(prev)) {
				out = append(out, h[2])
			}
		} else if _, err := netip.ParseAddr(m[1]); err == nil {
			out = append(out, m[1])
		}
		prev = m[0]
	}
	return out
}

// fixStart says why a suggestion may not have res start with cmd ("" when it
// may), when it sets the variables set too. Empty is the image's own command.
func fixStart(doc *domain.Document, res *domain.Resource, cmd string, set map[string]*string) string {
	was, _ := specOf(res).Config["startCommand"].(string)
	added := startNew(was, cmd)
	old, text := startText(was, nil), startText(added, set)
	switch {
	case res.Kind != domain.KindService:
		return "is not one for a database."
	case strings.Contains(cmd, "REDACTED") || strings.Contains(cmd, "{{"):
		return "has a mask or a reference in it, and a command can hold neither."
	case reStartShell.MatchString(text):
		return "has to be plain: no pipe, no redirect, no backslash, no code, and nothing the shell fills in but a variable such as $PORT."
	case reStartSets.MatchString(text):
		return "sets a variable. Put that into variables."
	case reStartTool.MatchString(text) || reStartAdds.MatchString(text):
		return "has to start a program that is in the image. It can't download, install, send, delete, copy or print anything."
	case reStartCode.MatchString(text) || reStartGlue.MatchString(added):
		return "has code in it, or runs a file that anybody could have written. It has to start a file of the app."
	case reStartServe.MatchString(text):
		return "would let everybody open the app's own files. It has to serve a folder that a build writes to, such as dist or public."
	case reStartWord.MatchString(text):
		return "may start what is for developers, or delete data."
	}
	guarded := func(flag string) bool {
		return reGuarded.MatchString(strings.NewReplacer("-", "_", ".", "_").Replace(flag)) && !reStartOpen.MatchString(flag)
	}
	for _, m := range reStartFlag.FindAllStringSubmatch(text, -1) {
		if guarded(m[1]) && !strings.Contains(old, strings.TrimSpace(m[0])) {
			return "has the flag " + m[1] + ", which may decide who gets in, what everybody can see or what is deleted."
		}
	}
	for _, m := range reStartFlag.FindAllStringSubmatch(old, -1) {
		if reStartKeeps.MatchString(m[1]) && !reStartNo.MatchString(m[1]) && !strings.Contains(cmd, m[1]) {
			return "leaves out the flag " + m[1] + ", which may be what keeps strangers out."
		}
	}
	for _, a := range append(reStartAddr.FindAllString(text, -1), startHosts(text)...) {
		host := a
		if strings.Contains(a, "://") {
			m := reAddress.FindStringSubmatch(a)
			if m == nil || m[2] != "" {
				return "has an address with a login or a part Kild can't read."
			}
			host = m[3]
			if len(m[5]) > 1 && !fixInside(doc, host) {
				host += m[5] // out there the path says whose place it is
			}
		}
		if !strings.Contains(old, a) && !fixHost(doc, res, host) {
			return "names " + host + ", which is no service of this environment."
		}
	}
	return ""
}

// fixValue reports whether a suggestion may set the variable name of res to v.
func fixValue(doc *domain.Document, res *domain.Resource, name, v string) bool {
	if refs := vars.Parse(v); len(refs) > 0 {
		// Under another name it could end up where people read it, such as in a page (NEXT_PUBLIC_…).
		return len(refs) == 1 && refs[0].Start == 0 && refs[0].End == len(v) && refs[0].NS != "" && strings.EqualFold(refs[0].Key, name)
	}
	user := reUserName.MatchString(name)
	if reOutside.MatchString(name) && !user || rePower.MatchString(v) || strings.Trim(v, "-0") == "" && user {
		return false
	}
	if reNumbers.MatchString(v) {
		return !reHostName.MatchString(name) || !strings.Contains(v, ".") && len(v) <= 7
	}
	if reMemoryFlags.MatchString(v) {
		return true
	}
	if reFlagName.MatchString(name) {
		return false
	}
	if m := reAddress.FindStringSubmatch(v); m != nil {
		// Out there the path says whose place it is (hooks.slack.com/services/…): only the variable that goes there already may get another.
		cur := reAddress.FindStringSubmatch(res.Variables[name].Value)
		ours := fixInside(doc, m[3]) || cur != nil && strings.EqualFold(cur[3], m[3])
		return m[2] == "" && (m[5] == "" || m[5] == "/" || ours && reFixPath.MatchString(m[5])) && fixHost(doc, res, m[3])
	}
	host := v
	if h, _, err := net.SplitHostPort(v); err == nil {
		host = h
	}
	switch {
	case fixHost(doc, res, host):
		return true
	case strings.HasPrefix(v, "/"):
		return rePlainPath.MatchString(v) && rePathName.MatchString(name) && !reCodePath.MatchString(name) &&
			(reServed.MatchString(name) && reOutput.MatchString(v) || !reServed.MatchString(name) && !reWebFile.MatchString(v))
	}
	return rePlainWords.MatchString(v) && !strings.ContainsAny(v, ".:/") // with one of these it could be anybody's address
}

// fixInside reports whether host is this container or a service of the environment.
func fixInside(doc *domain.Document, host string) bool {
	host = strings.ToLower(strings.Trim(host, "[]"))
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	if host == "localhost" {
		return true
	}
	for _, h := range domain.EffectiveHostnames(doc) {
		if host == h || host == h+".internal" {
			return true
		}
	}
	return false
}

// fixHost reports the same, or that the service goes to host already.
func fixHost(doc *domain.Document, res *domain.Resource, host string) bool {
	if fixInside(doc, host) {
		return true
	}
	for _, v := range res.Variables {
		if m := reAddress.FindStringSubmatch(v.Value); m != nil && !vars.IsSealed(v) && strings.EqualFold(m[3], host) {
			return true
		}
	}
	return false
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
	_, v.Approve = v.Change.Config["startCommand"]
	res := f.draft.Resources[id]
	if res == nil {
		v.Problem = "The service was deleted, or its deletion is staged."
		return
	}
	var changes []StagedChange
	fits := fixUnfit(f.draft, id, v.Change) == ""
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
		Description: "Asks the assistant's model once for up to three fixes and remembers them. It reads the failure, the end of the deployment's log, the service's settings, the names of its variables with the values of the plain ones, the tags of its image and the outputs you send. Secrets that Kild recognises are masked. " +
			"A suggestion is either a change to this service or commands to run by hand. A change may only touch a fixed list of settings, the image's tag, and variables with harmless values; never a secret, another image or a command, except the one the service starts with. A suggestion with approve sets that one: show the person the exact command before and after, and stage it only when they say yes. Each change is tried first with the same checks and rights as staging it yourself. " +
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
