package api

// The MCP server's curated tool set (D157, docs/10 "MCP server"). Every API
// operation as its own tool is about 160 tools and well over 100k tokens of
// definitions before the agent does anything, so by default (mcp.tools.mode
// curated) a session gets a short list of operations for the common jobs
// (mcp.tools.core), plus:
//
//   - search-operations: finds any other operation the session may call, with
//     its input schema (GitHub's dynamic toolsets, Cloudflare's search tool);
//   - call-operation: calls one by name (Cloudflare's execute, without code);
//   - check-deployment: a deployment's state, waiting for it to settle, and
//     for a failed one its error lines and the known fixes (Vercel's build
//     logs tool, Railway's get-logs, core/fixes).
//
// They all run through invokeOp, so the caller's token, roles, scopes and the
// audit log apply exactly as for the HTTP API. Sources: Anthropic, "Writing
// effective tools for agents" (2025-09-11); Cloudflare, "Code Mode: give
// agents an entire API in 1,000 tokens"; github/github-mcp-server
// docs/server-configuration.md; MCP 2026-07-28 server/tools.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/fixes"
	"github.com/lu2000luk/kild/core/mcp"
)

var (
	setMCPMode = config.NewEnum("mcp.tools.mode", "curated", []string{"curated", "operations"}, config.GroupOf("MCP"),
		config.Desc("Tool set", "curated: the operations in mcp.tools.core plus search-operations and call-operation, which reach every other one of the connection's groups (keeps the agent's context small). operations: every API operation as its own tool. A client can pick with ?tools=curated or ?tools=operations."))
	setMCPCore = config.NewString("mcp.tools.core",
		"list-projects,list-environments,get-environment-view,list-environment-deployments,get-deployment,resource-logs,search-project-logs,"+
			"query-telemetry,get-telemetry-query-schema,resource-variables,get-changeset,stage-change,discard-change,apply-changeset,"+
			"list-templates,deploy-template,redeploy-resource,rollback-deployment,explain-error,list-issues,get-issue",
		config.GroupOf("MCP"),
		config.Desc("Curated tools", "Operations offered as their own tools in curated mode (comma-separated operation ids, as in the API reference). Every other operation of the connection's groups (mcp.default_groups) stays reachable through search-operations and call-operation."))
	setMCPSearchLimit = config.NewInt("mcp.search.limit", 5, config.Range(1, 50), config.GroupOf("MCP"), config.IsAdvanced(),
		config.Desc("Search results", "How many operations search-operations returns, each with its input schema, unless the agent asks for another number."))
	setMCPWaitMax = config.NewDuration("mcp.wait.max", 50*time.Second, config.UnitOf("ms"), config.Range(0, 600_000), config.GroupOf("MCP"), config.IsAdvanced(),
		config.Desc("Longest wait", "The longest check-deployment waits for a deployment to settle in one call. Keep it under your MCP clients' tool timeout; the agent calls again to keep waiting."))
	setMCPWaitInterval = config.NewDuration("mcp.wait.interval", 2*time.Second, config.UnitOf("ms"), config.Range(200, 60_000), config.GroupOf("MCP"), config.IsAdvanced(),
		config.Desc("Wait poll interval", "How often check-deployment looks at a deployment while it waits."))
	setMCPDocsURL = config.NewString("mcp.docs_url", "https://github.com/oxums/kild/blob/master/site/src/content/docs/", config.GroupOf("MCP"), config.IsAdvanced(),
		config.Desc("Docs for agents", "Where the MCP server's instructions and tool descriptions link Kild's docs, so an agent can look things up: the docs site (https://docs.example.com/, pages as path/ and llms-full.txt) or its Markdown sources (a GitHub …/blob/<branch>/site/src/content/docs/ address). Empty: no links."))
	setMCPDiagnoseLines = config.NewInt("mcp.diagnose.log_lines", 30, config.Range(0, 1000), config.GroupOf("MCP"), config.IsAdvanced(),
		config.Desc("Error lines in a diagnosis", "How many of a failed deployment's newest error and warning lines check-deployment returns (0: none)."))
)

// Meta tool names: kebab-case like the operation ids, and never one of them.
const (
	toolSearch = "search-operations"
	toolCall   = "call-operation"
	toolCheck  = "check-deployment"
)

// ---- tool definitions ----

func metaTools() []mcp.Tool {
	return []mcp.Tool{
		{Name: toolSearch, Title: "Find an API operation",
			Description: "Searches every Kild API operation this connection may call that is not already a tool: renaming and deleting projects and environments, " +
				"pausing and restarting services, databases, previews, sandboxes, functions, templates and more. Returns the best matches with their " +
				"input schema; call one with call-operation. Search with a few words for the job (\"rename project\", \"query database\"); an empty " +
				"query lists the groups and how many operations each has. It says so when a better match is in a group this connection does not have.",
			InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{` +
				`"query":{"type":"string","description":"Words for the job, or an operation id. Empty: list the groups."},` +
				`"group":{"type":"string","description":"Only this group (an API tag such as Domains, Databases, Volumes)."},` +
				`"limit":{"type":"integer","minimum":1,"maximum":50,"description":"How many results (default mcp.search.limit)."},` +
				`"includeSchema":{"type":"boolean","description":"Include each result's input schema (default true). False lists names only, for a quick look."}}}`),
			OutputSchema: json.RawMessage(`{"type":"object","properties":{` +
				`"operations":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"title":{"type":"string"},"group":{"type":"string"},` +
				`"method":{"type":"string"},"path":{"type":"string"},"readOnly":{"type":"boolean"},"destructive":{"type":"boolean"},"description":{"type":"string"},"inputSchema":{}},` +
				`"required":["name","method","path"]}},` +
				`"groups":{"type":"array","items":{"type":"object","properties":{"name":{"type":"string"},"operations":{"type":"integer"},"examples":{"type":"array","items":{"type":"string"}}}}},` +
				`"matched":{"type":"integer"}},"required":["matched"]}`),
			Annotations: &mcp.Annotations{Title: "Find an API operation", ReadOnlyHint: true, IdempotentHint: true}},
		{Name: toolCall, Title: "Call an API operation",
			Description: "Calls one Kild API operation by its name from search-operations, with its arguments: path and query parameters by name, the JSON " +
				"request body under \"body\". It runs with this connection's token, so its roles and scopes decide (a token with the stage scope stages but " +
				"never applies). Operations that delete need \"confirm\": true in the arguments, once the user agreed.",
			InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{` +
				`"name":{"type":"string","description":"The operation's name (operation id), e.g. update-project."},` +
				`"arguments":{"type":"object","description":"Its arguments, as its input schema in search-operations describes."}}}`),
			Annotations: &mcp.Annotations{Title: "Call an API operation", DestructiveHint: true}},
		{Name: toolCheck, Title: "Check a deployment",
			Description: "A deployment's state, optionally waiting up to waitSeconds for it to settle (active, failed, crashed, cancelled…). For a failed or " +
				"crashed one it adds its newest error lines and the known fixes for them (what happened, why, the exact steps), so call this first when a " +
				"deploy fails. Deployment ids come from apply-changeset, redeploy-resource or list-environment-deployments.",
			InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["deploymentId"],"properties":{` +
				`"deploymentId":{"type":"string","description":"The deployment, dep_…"},` +
				`"waitSeconds":{"type":"integer","minimum":0,"description":"Wait up to this long for it to settle (capped by mcp.wait.max). 0: answer now."}}}`),
			OutputSchema: json.RawMessage(`{"type":"object","required":["deploymentId","state","settled"],"properties":{` +
				`"deploymentId":{"type":"string"},"state":{"type":"string"},"settled":{"type":"boolean"},"message":{"type":"string"},"step":{"type":"string"},` +
				`"resourceId":{"type":"string"},"environmentId":{"type":"string"},"waitedSeconds":{"type":"number"},` +
				`"transitions":{"type":"array","items":{"type":"object"}},"errorLines":{"type":"array","items":{"type":"string"}},` +
				`"hints":{"type":"array","items":{"type":"object"}},"next":{"type":"array","items":{"type":"string"}}}}`),
			Annotations: &mcp.Annotations{Title: "Check a deployment", ReadOnlyHint: true, IdempotentHint: true}},
	}
}

// ---- curated mode ----

// coreIDs is mcp.tools.core as a list.
func (b *mcpBackend) coreIDs() []string {
	var out []string
	for _, id := range strings.Split(setMCPCore.Get(b.s.cfg, config.Instance), ",") {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// coreAllowed: the curated list is the owner's choice, so mcp.default_groups
// does not hide it; read_only and an explicit ?groups= still do.
func (b *mcpBackend) coreAllowed(t *opTool) bool {
	if b.readOnly && !t.tool.Annotations.ReadOnlyHint {
		return false
	}
	return !b.explicitGroups || b.allowed(t)
}

// callable: a tool or an operation this session may call by name.
func (b *mcpBackend) callable(id string) *opTool {
	t := b.s.opTools()[id]
	if t == nil {
		return nil
	}
	if b.allowed(t) || (b.mode == "curated" && slices.Contains(b.coreIDs(), id) && b.coreAllowed(t)) {
		return t
	}
	return nil
}

func (b *mcpBackend) curatedTools() []mcp.Tool {
	cat := b.s.opTools()
	out := []mcp.Tool{}
	for _, id := range b.coreIDs() {
		if t := cat[id]; t != nil && b.coreAllowed(t) {
			out = append(out, b.withDocs(t.tool))
		}
	}
	for _, m := range metaTools() {
		if m.Name == toolCheck && b.callable("get-deployment") == nil {
			continue
		}
		if b.readOnly { // so nothing that call-operation reaches writes
			m.Annotations = &mcp.Annotations{Title: m.Title, ReadOnlyHint: true, IdempotentHint: true}
		}
		out = append(out, b.withDocs(m))
	}
	return out
}

// ---- docs links ----

// mcpDocs are the docs pages agents get links to, as files under
// site/src/content/docs.
var mcpDocs = []struct{ key, title, file string }{
	{"intro", "Introduction", "getting-started/introduction.mdx"},
	{"concepts", "Concepts", "concepts.mdx"},
	{"golden", "First deploy", "getting-started/golden-path.mdx"},
	{"install", "Install", "getting-started/install.mdx"},
	{"ql", "Query language (kQL)", "reference/query-language.mdx"},
	{"api", "API reference", "reference/api/index.md"},
	{"settings", "Settings reference", "reference/settings/index.md"},
	{"cli", "CLI reference", "reference/cli/index.md"},
	{"troubleshooting", "Troubleshooting", "guides/troubleshooting.mdx"},
	{"errors", "Errors found in logs", "guides/errors.mdx"},
	{"travel", "Time travel", "guides/time-travel.mdx"},
	{"workflows", "Workflows", "guides/workflows.mdx"},
}

// toolDocs is the page a tool's description links.
var toolDocs = map[string]string{"query-telemetry": "ql", "get-telemetry-query-schema": "ql", "explain-error": "troubleshooting", "list-issues": "errors", "get-issue": "errors", "get-errors-key": "errors", "set-errors-key": "errors", "list-source-maps": "errors",
	"list-workflows": "workflows", "get-workflow-run": "workflows", "start-workflow": "workflows", "retry-workflow-run": "workflows",
	"stage-change": "concepts", "apply-changeset": "concepts", toolSearch: "api", toolCall: "api", toolCheck: "troubleshooting"}

// docsSource: the docs address is the Markdown sources, not the built site.
func docsSource(base string) bool {
	return strings.Contains(base, "/blob/") || strings.Contains(base, "/raw/") || strings.Contains(base, "githubusercontent.com")
}

// docsLink is a page's address under mcp.docs_url; "" when it is empty.
func docsLink(base, file string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return ""
	}
	if docsSource(base) {
		return base + "/" + file
	}
	page := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(file, ".mdx"), ".md"), "index")
	return base + "/" + strings.TrimSuffix(page, "/") + "/"
}

func (b *mcpBackend) docsLink(key string) string {
	for _, d := range mcpDocs {
		if d.key == key {
			return docsLink(setMCPDocsURL.Get(b.s.cfg, config.Instance), d.file)
		}
	}
	return ""
}

// docsInstructions list the docs for the server instructions.
func (b *mcpBackend) docsInstructions() string {
	base := setMCPDocsURL.Get(b.s.cfg, config.Instance)
	if strings.TrimSpace(base) == "" {
		return ""
	}
	var parts []string
	for _, d := range mcpDocs {
		parts = append(parts, d.title+" "+docsLink(base, d.file))
	}
	out := " Kild's docs, to look things up when a tool result is not enough: " + strings.Join(parts, "; ") + "."
	if !docsSource(base) {
		out += " All of them in one file: " + strings.TrimRight(base, "/") + "/llms-full.txt."
	}
	return out
}

// withDocs adds the link of the tool's docs page to its description.
func (b *mcpBackend) withDocs(t mcp.Tool) mcp.Tool {
	if u := b.docsLink(toolDocs[t.Name]); u != "" {
		t.Description += " Docs: " + u
	}
	return t
}

// ---- search-operations ----

type opMatch struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Group       string          `json:"group,omitempty"`
	Method      string          `json:"method"`
	Path        string          `json:"path"`
	ReadOnly    bool            `json:"readOnly"`
	Destructive bool            `json:"destructive,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

type opGroup struct {
	Name       string   `json:"name"`
	Operations int      `json:"operations"`
	Examples   []string `json:"examples"`
}

type searchOut struct {
	Operations []opMatch  `json:"operations,omitempty"`
	Groups     []*opGroup `json:"groups,omitempty"`
	Matched    int        `json:"matched"`
}

// opScore ranks an operation for the query's words: the id counts most, then
// the summary and the group, then the path, then the description.
func opScore(id string, t *opTool, words []string) int {
	if len(words) == 1 && words[0] == id {
		return 1000
	}
	summary := strings.ToLower(t.tool.Title)
	desc := strings.ToLower(t.tool.Description)
	tags := strings.ToLower(strings.Join(t.tags, " "))
	path := strings.ToLower(t.path)
	score, hits := 0, 0
	for _, w := range words {
		s := 0
		if strings.Contains(id, w) {
			s += 6
		}
		if strings.Contains(summary, w) {
			s += 4
		}
		if strings.Contains(tags, w) {
			s += 3
		}
		if strings.Contains(path, w) {
			s += 2
		}
		if strings.Contains(desc, w) {
			s++
		}
		if s > 0 {
			hits++
		}
		score += s
	}
	return score * hits // every word that matches counts more than one word matching often
}

func searchWords(q string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(q), func(r rune) bool { return r == ' ' || r == ',' || r == '/' || r == '_' }) {
		if len(w) > 1 || len(strings.Fields(q)) == 1 {
			out = append(out, strings.TrimSuffix(w, "s")) // "domains" finds "domain"
		}
	}
	return out
}

func (b *mcpBackend) search(args json.RawMessage) *mcp.Result {
	var in struct {
		Query         string `json:"query"`
		Group         string `json:"group"`
		Limit         int    `json:"limit"`
		IncludeSchema *bool  `json:"includeSchema"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return toolError("The arguments are not what search-operations takes: " + err.Error() + ". Send {\"query\": \"words for the job\"}.")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = setMCPSearchLimit.Get(b.s.cfg, config.Instance)
	}
	limit = min(limit, 50)
	schema := in.IncludeSchema == nil || *in.IncludeSchema
	cat := b.s.opTools()
	ids := b.s.aiState().catalog.order
	inGroup := func(t *opTool) bool {
		return in.Group == "" || slices.ContainsFunc(t.tags, func(tag string) bool { return strings.EqualFold(tag, in.Group) })
	}
	out := searchOut{}
	words := searchWords(in.Query)
	if len(words) == 0 {
		byName := map[string]*opGroup{}
		for _, id := range ids {
			t := cat[id]
			if b.callable(id) == nil || !inGroup(t) || len(t.tags) == 0 {
				continue
			}
			g := byName[t.tags[0]]
			if g == nil {
				g = &opGroup{Name: t.tags[0]}
				byName[g.Name] = g
				out.Groups = append(out.Groups, g)
			}
			g.Operations++
			if len(g.Examples) < 4 {
				g.Examples = append(g.Examples, id)
			}
			out.Matched++
		}
		sort.Slice(out.Groups, func(i, j int) bool { return out.Groups[i].Name < out.Groups[j].Name })
		return jsonResult(out, fmt.Sprintf("%d operations in %d groups. Search with words for the job, or with group to list one group.", out.Matched, len(out.Groups)))
	}
	type scored struct {
		id    string
		score int
	}
	var hits []scored
	var beyond scored // the best match in a group this connection does not have
	for _, id := range ids {
		t := cat[id]
		if !inGroup(t) {
			continue
		}
		sc := opScore(id, t, words)
		if b.callable(id) == nil {
			if sc > beyond.score && b.otherGroup(id) {
				beyond = scored{id, sc}
			}
		} else if sc > 0 {
			hits = append(hits, scored{id, sc})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	out.Matched = len(hits)
	out.Operations = []opMatch{}
	for _, h := range hits[:min(limit, len(hits))] {
		t := cat[h.id]
		m := opMatch{Name: h.id, Title: t.tool.Title, Method: t.method, Path: t.path, ReadOnly: t.tool.Annotations.ReadOnlyHint,
			Destructive: t.tool.Annotations.DestructiveHint, Description: t.tool.Description}
		if len(t.tags) > 0 {
			m.Group = t.tags[0]
		}
		if schema {
			m.InputSchema = t.tool.InputSchema
		}
		out.Operations = append(out.Operations, m)
	}
	note := fmt.Sprintf("%d of %d matches. Call one with call-operation {\"name\": …, \"arguments\": {…}}.", len(out.Operations), out.Matched)
	if out.Matched == 0 {
		note = "No operation matches. Try other words, or an empty query to list the groups."
	}
	if beyond.id != "" && (len(hits) == 0 || beyond.score > hits[0].score) {
		note += " " + b.howToReach(beyond.id)
	}
	return jsonResult(out, note)
}

// ---- call-operation ----

func (b *mcpBackend) callOperation(ctx context.Context, args json.RawMessage) (*mcp.Result, error) {
	var in struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.Name == "" {
		return toolError("call-operation needs {\"name\": \"<operation id>\", \"arguments\": {…}}: find the name and its arguments with search-operations."), nil
	}
	if in.Name == toolCall {
		return toolError("call-operation calls API operations, not itself: pass the operation's name, e.g. {\"name\": \"update-project\", \"arguments\": {…}}."), nil
	}
	if b.callable(in.Name) == nil && b.otherGroup(in.Name) {
		return toolError(b.howToReach(in.Name)), nil
	}
	if b.callable(in.Name) == nil {
		return toolError(fmt.Sprintf("There is no operation %q this connection may call. Find the right name with search-operations (this connection: %s).", in.Name, b.describe())), nil
	}
	a := in.Arguments
	if len(a) == 0 || string(a) == "null" {
		a = json.RawMessage(`{}`)
	}
	return b.Call(ctx, in.Name, a)
}

// otherGroup: only this connection's groups keep it from the operation.
func (b *mcpBackend) otherGroup(id string) bool {
	t, all := b.s.opTools()[id], *b
	all.groups, all.explicitGroups = nil, false
	return t != nil && b.callable(id) == nil && all.allowed(t)
}

// howToReach says how to give the connection the group of an operation.
func (b *mcpBackend) howToReach(id string) string {
	group := strings.Join(b.s.opTools()[id].tags, ",")
	if b.explicitGroups {
		return fmt.Sprintf("%s is in the group %s, which groups= in this connection's address leaves out. The user can add it there.", id, group)
	}
	return fmt.Sprintf("%s is in the group %s, which connections do not have by default. The user can put groups=all in this connection's address, "+
		"or an administrator can add the group for every connection: kild config set mcp.default_groups %q.", id, group, strings.Join(append(slices.Clone(b.groups), group), ","))
}

// describe says what narrows this connection, for messages.
func (b *mcpBackend) describe() string {
	var parts []string
	if b.readOnly {
		parts = append(parts, "read_only, so reading operations only")
	}
	if b.groups != nil {
		parts = append(parts, "groups "+strings.Join(b.groups, ","))
	} else {
		parts = append(parts, "every group")
	}
	return strings.Join(parts, "; ")
}

// ---- check-deployment ----

// settled deployments do not move on by themselves, or only in days.
func settled(d *domain.Deployment) bool {
	return d.State.Terminal() || d.State == domain.DeployActive || d.State == domain.DeploySleeping || d.State == domain.DeployPaused || deploy.Kept(d)
}

type depCheck struct {
	DeploymentID  string                         `json:"deploymentId"`
	State         domain.DeploymentState         `json:"state"`
	Settled       bool                           `json:"settled"`
	Message       string                         `json:"message,omitempty"`
	Step          string                         `json:"step,omitempty"`
	ResourceID    string                         `json:"resourceId,omitempty"`
	EnvironmentID string                         `json:"environmentId,omitempty"`
	WaitedSeconds float64                        `json:"waitedSeconds"`
	Transitions   []*domain.DeploymentTransition `json:"transitions,omitempty"`
	ErrorLines    []string                       `json:"errorLines,omitempty"`
	Hints         []*fixes.Hint                  `json:"hints,omitempty"`
	Next          []string                       `json:"next,omitempty"`
}

func (b *mcpBackend) checkDeployment(ctx context.Context, args json.RawMessage) *mcp.Result {
	var in struct {
		DeploymentID string `json:"deploymentId"`
		WaitSeconds  int    `json:"waitSeconds"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.DeploymentID == "" {
		return toolError("check-deployment needs {\"deploymentId\": \"dep_…\"}: list-environment-deployments shows an environment's deployments.")
	}
	get := b.callable("get-deployment")
	if get == nil {
		return toolError("This connection may not read deployments (" + b.describe() + "). Connect with the Deployments group.")
	}
	wait := min(time.Duration(in.WaitSeconds)*time.Second, setMCPWaitMax.Get(b.s.cfg, config.Instance))
	interval := setMCPWaitInterval.Get(b.s.cfg, config.Instance)
	start := time.Now()
	var detail struct {
		Deployment  domain.Deployment              `json:"deployment"`
		Transitions []*domain.DeploymentTransition `json:"transitions"`
	}
	for {
		code, body, err := b.s.invokeOp(ctx, b.p, b.r, b.ua(), get, mustJSON(map[string]string{"id": in.DeploymentID}))
		if err != nil {
			return toolError(err.Error())
		}
		if code >= 400 {
			return opResult(code, body, b.limit())
		}
		if err := json.Unmarshal(body, &detail); err != nil {
			return toolError("get-deployment answered something unexpected: " + err.Error())
		}
		if settled(&detail.Deployment) || time.Since(start)+interval > wait {
			break
		}
		select {
		case <-ctx.Done():
			return toolError("Stopped waiting: the request was cancelled. Call check-deployment again to see where it is.")
		case <-time.After(interval):
		}
	}
	d := detail.Deployment
	out := depCheck{DeploymentID: d.ID, State: d.State, Settled: settled(&d), Message: d.Message, Step: d.Step, ResourceID: d.ResourceID,
		EnvironmentID: d.EnvironmentID, WaitedSeconds: time.Since(start).Round(100 * time.Millisecond).Seconds()}
	if n := len(detail.Transitions); n > 0 {
		out.Transitions = detail.Transitions[max(0, n-6):] // the newest few tell the story
	}
	var note string
	switch {
	case d.State == domain.DeployFailed || d.State == domain.DeployCrashed:
		b.diagnose(ctx, &out)
		note = fmt.Sprintf("Deployment %s %s", d.ID, d.State)
		if d.Message != "" {
			note += ": " + d.Message
		}
		note += "."
	case !out.Settled:
		note = fmt.Sprintf("Still %s after %.0fs. Call check-deployment again with waitSeconds to keep waiting.", d.State, out.WaitedSeconds)
		out.Next = []string{"check-deployment again with waitSeconds", "resource-logs with deploymentId=" + d.ID + " to follow the build"}
	case deploy.Kept(&d):
		note = fmt.Sprintf("Deployment %s does not serve any more. It stays for the workflow runs that began in it. They are listed by: kild workflows runs --deployment %[1]s", d.ID)
	default:
		note = fmt.Sprintf("Deployment %s is %s.", d.ID, d.State)
	}
	return jsonResult(out, note)
}

// diagnose adds a failed deployment's newest error lines and the known
// fixes for them and for its status messages.
func (b *mcpBackend) diagnose(ctx context.Context, out *depCheck) {
	texts := []string{out.Message}
	for _, t := range out.Transitions {
		texts = append(texts, t.Message)
	}
	if n := setMCPDiagnoseLines.Get(b.s.cfg, config.Instance); n > 0 && out.ResourceID != "" {
		if logs := b.callable("resource-logs"); logs != nil {
			read := func(levels string) []string {
				a := map[string]any{"id": out.ResourceID, "deploymentId": out.DeploymentID, "limit": n}
				if levels != "" {
					a["levels"] = levels
				}
				code, body, err := b.s.invokeOp(ctx, b.p, b.r, b.ua(), logs, mustJSON(a))
				if err != nil || code >= 400 {
					return nil
				}
				var lines []struct {
					Text string `json:"text"`
				}
				_ = json.Unmarshal(body, &lines)
				var s []string
				for _, l := range lines {
					if t := strings.TrimSpace(l.Text); t != "" {
						s = append(s, clip(t, 500))
					}
				}
				return s
			}
			out.ErrorLines = read("error,warn")
			if len(out.ErrorLines) == 0 {
				out.ErrorLines = read("") // no line has a level: the newest lines usually hold the error
			}
		}
	}
	out.Hints = explainAll(append(texts, out.ErrorLines...))
	out.Next = []string{"resource-logs with deploymentId=" + out.DeploymentID + " for every line"}
	if len(out.Hints) > 0 {
		out.Next = append([]string{"follow the steps in hints"}, out.Next...)
	}
	out.Next = append(out.Next, "rollback-deployment on the last active deployment to restore service", "stage-change to fix the configuration, then apply-changeset")
}

// explainAll is the known fix of each text, each failure once.
func explainAll(texts []string) []*fixes.Hint {
	var out []*fixes.Hint
	seen := map[string]bool{}
	for _, t := range texts {
		if t == "" {
			continue
		}
		if h := fixes.Explain(t); h != nil && !seen[h.Code] {
			seen[h.Code] = true
			out = append(out, h)
		}
	}
	return out
}

// ---- results ----

func (b *mcpBackend) ua() string { return "Kild MCP; " + b.r.UserAgent() }

func (b *mcpBackend) limit() int { return setMCPResultMax.Get(b.s.cfg, config.Instance) }

func toolError(msg string) *mcp.Result { return &mcp.Result{Text: msg, IsError: true} }

// jsonResult is v as structured content, its JSON as the text (the spec asks
// for both, for clients that read only text) after a one-line note.
func jsonResult(v any, note string) *mcp.Result {
	b, _ := json.Marshal(v)
	return &mcp.Result{Text: note + "\n" + string(b), Structured: v}
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// trimList fits a JSON list (or an object holding one in items) under limit
// bytes by keeping its first items, so what the agent gets is still valid
// JSON. ok is false when body is not such a list.
func trimList(body []byte, limit int) (out []byte, kept, total int, ok bool) {
	var list []json.RawMessage
	var obj map[string]json.RawMessage
	inItems := false
	if json.Unmarshal(body, &list) != nil {
		if json.Unmarshal(body, &obj) != nil || json.Unmarshal(obj["items"], &list) != nil {
			return nil, 0, 0, false
		}
		inItems = true
	}
	if len(list) == 0 {
		return nil, 0, 0, false
	}
	room := limit - 300 // the note
	n, size := len(list), len(body)
	for n > 0 && size > room {
		n--
		size -= len(list[n]) + 1 // the item and its comma
	}
	if inItems {
		obj["items"] = mustJSON(list[:n])
		out, _ = json.Marshal(obj)
	} else {
		out = mustJSON(list[:n])
	}
	return out, n, len(list), true
}

// mcpProblemText renders a problem document as what happened, why and the fix,
// for an agent; the document itself follows, for its other fields.
func mcpProblemText(code int, body []byte) string {
	var p Problem
	if json.Unmarshal(body, &p) != nil || (p.Title == "" && p.Detail == "") {
		return fmt.Sprintf("Failed with HTTP %d: %s", code, string(body))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Failed with HTTP %d", code)
	if p.Code != "" {
		fmt.Fprintf(&b, " (%s)", p.Code)
	}
	b.WriteString(": ")
	b.WriteString(p.Title)
	if p.Detail != "" && p.Detail != p.Title {
		b.WriteString(". " + p.Detail)
	}
	b.WriteString("\n")
	if h := p.Hint; h != nil {
		fmt.Fprintf(&b, "What: %s\nWhy: %s\nFix:\n", h.Title, h.Why)
		for i, s := range h.Steps {
			fmt.Fprintf(&b, "  %d. %s", i+1, s.Text)
			if s.Command != "" {
				fmt.Fprintf(&b, " `%s`", s.Command)
			}
			b.WriteString("\n")
		}
	} else if fix := statusFix(code, p.Code); fix != "" {
		b.WriteString("Fix: " + fix + "\n")
	}
	b.WriteString(string(bytes.TrimSpace(body)))
	return b.String()
}

// statusFix is the next step for a failure the catalog does not know.
func statusFix(status int, code string) string {
	switch {
	case code == "confirmation_required":
		return "this needs the user's confirmation: ask them, then call again with the confirmation the detail names."
	case status == http.StatusUnauthorized:
		return "the token expired or was revoked: create a new one in Settings → MCP server and update the client's Authorization header."
	case status == http.StatusForbidden:
		return "this token's roles or scopes do not allow it (a token with the stage scope stages but never applies; ?read_only only reads). Ask the user to do it in the dashboard, or to connect with a token that may."
	case status == http.StatusNotFound:
		return "check the id: list the parent first (list-projects, list-environments, get-environment-view) and use an id from there."
	case status == http.StatusConflict:
		return "something changed meanwhile: read it again (get-changeset for drafts) and retry with the current state."
	case status == http.StatusUnprocessableEntity || status == http.StatusBadRequest:
		return "the arguments do not fit: fix what the detail and errors say (search-operations with the operation's name shows its input schema)."
	case status == http.StatusTooManyRequests:
		return "rate limited: wait retryAfterSeconds, then retry."
	case status >= 500:
		return "Kild failed on its side: retry once; if it fails again, tell the user to look at Settings → Doctor and the server log."
	}
	return ""
}
