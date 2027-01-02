// Package vars is Kild's variable engine (docs/11-platform-core.md
// "Variables"): ${{ … }} references, the dependency graph and its cycle
// check, image exports, the platform-provided set (KILD_* with RAILWAY_*
// aliases), resolution of a resource's final environment for a deployment,
// sealed values (encrypted at rest, never returned), template functions and
// suggested variables.
package vars

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/oxums/kild/core/domain"
)

// Variable references (docs/11-platform-core.md "Variables"): parsing
// ${{ … }} tokens, resolving them to graph nodes, cycle checks, the
// image-based exports and the platform-provided set.

// Ref is one ${{ … }} token of a value.
type Ref struct {
	Start, End int    // byte offsets of the whole token in the value
	Raw        string // inner text, trimmed
	Func       string // function name, for a call like secret(32)
	Args       []string
	NS         string // text before the first dot: "shared", a resource name or hostname
	Key        string // variable name; empty for a function call
}

var funcCall = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*\((.*)\)$`)

// Parse finds every ${{ … }} in value. An unclosed ${{ is literal text.
func Parse(value string) []Ref {
	var out []Ref
	for off := 0; ; {
		i := strings.Index(value[off:], "${{")
		if i < 0 {
			return out
		}
		start := off + i
		j := strings.Index(value[start+3:], "}}")
		if j < 0 {
			return out
		}
		end := start + 3 + j + 2
		ref := Ref{Start: start, End: end, Raw: strings.TrimSpace(value[start+3 : end-2])}
		if m := funcCall.FindStringSubmatch(ref.Raw); m != nil {
			ref.Func = m[1]
			if a := strings.TrimSpace(m[2]); a != "" {
				for _, p := range strings.Split(a, ",") {
					ref.Args = append(ref.Args, strings.TrimSpace(p))
				}
			}
		} else if ns, key, ok := strings.Cut(ref.Raw, "."); ok {
			ref.NS, ref.Key = strings.TrimSpace(ns), strings.TrimSpace(key)
		} else {
			ref.Key = ref.Raw
		}
		out = append(out, ref)
		off = end
	}
}

// ---- resolution ----

// Resolver resolves references within one document. Graph nodes are
// "<resourceId>/<KEY>" and "shared/<KEY>".
type Resolver struct {
	d      *domain.Document
	byName map[string]string // lower(name) → id
	hosts  map[string]string // id → effective hostname, computed on first need
}

func NewResolver(d *domain.Document) *Resolver {
	v := &Resolver{d: d, byName: make(map[string]string, len(d.Resources))}
	for id, r := range d.Resources {
		if r != nil {
			v.byName[strings.ToLower(r.Name)] = id
		}
	}
	return v
}

// Doc is the document the resolver reads.
func (v *Resolver) Doc() *domain.Document { return v.d }

// target is the resource a namespace names (a name, case-insensitive, or a hostname).
func (v *Resolver) target(ns string) string {
	if id, ok := v.byName[strings.ToLower(ns)]; ok {
		return id
	}
	if v.hosts == nil {
		v.hosts = domain.EffectiveHostnames(v.d)
	}
	ns = strings.ToLower(ns)
	for id, h := range v.hosts {
		if h == ns {
			return id
		}
	}
	return ""
}

// Has reports whether a namespace names a resource of the document.
func (v *Resolver) Has(ns string) bool { return v.target(ns) != "" }

// resolve returns the node ref points at from resource self ("" for shared
// values) and the kind of key it found ("user", "export", "platform",
// "shared"); both empty when unknown. Function calls resolve to nothing.
func (v *Resolver) Resolve(self string, ref Ref) (node, kind string) {
	if ref.Func != "" || ref.Key == "" {
		return "", ""
	}
	if strings.EqualFold(ref.NS, "shared") {
		if _, ok := v.d.SharedVariables[ref.Key]; ok {
			return "shared/" + ref.Key, "shared"
		}
		return "", ""
	}
	id := self
	if ref.NS != "" {
		id = v.target(ref.NS)
	}
	r := v.d.Resources[id]
	if r == nil {
		return "", ""
	}
	if _, ok := r.Variables[ref.Key]; ok {
		return id + "/" + ref.Key, "user"
	}
	if _, ok := Exports(r)[ref.Key]; ok {
		return id + "/" + ref.Key, "export"
	}
	if key := platformKey(ref.Key, r.Kind); key != "" && (key != "KILD_PUBLIC_DOMAIN" || PublicDomain(r) != "") {
		return id + "/" + key, "platform"
	}
	return "", ""
}

// platformKey is the KILD_ name of a platform variable a kind of resource has (RAILWAY_ aliases map to it), or "".
func platformKey(key string, kind domain.ResourceKind) string {
	for _, p := range PlatformDefs {
		if (p.Kind == "" || p.Kind == kind) && (p.Name == key || p.Alias != "" && p.Alias == key) {
			return p.Name
		}
	}
	return ""
}

// IsSealed reports whether a variable's value is write-only.
func IsSealed(v domain.Variable) bool { return v.Sealed || v.SecretRef != "" }

// edges calls f for every reference that leaves the resource's variable
// values and export templates: from (the referencing key's node) → to.
func (v *Resolver) Edges(id string, f func(from, to string)) {
	r := v.d.Resources[id]
	if r == nil {
		return
	}
	for _, k := range sortedKeys(r.Variables) {
		if vv := r.Variables[k]; !IsSealed(vv) {
			for _, ref := range Parse(vv.Value) {
				if to, _ := v.Resolve(id, ref); to != "" {
					f(id+"/"+k, to)
				}
			}
		}
	}
	ex := Exports(r)
	for _, k := range sortedKeys(ex) {
		for _, ref := range Parse(ex[k].Template) {
			if to, _ := v.Resolve(id, ref); to != "" {
				f(id+"/"+k, to)
			}
		}
	}
}

// graph is the dependency graph: node → the nodes its value references, in a
// deterministic order. Platform keys are leaves; sealed values have no edges.
func (v *Resolver) graph() (nodes []string, edges map[string][]string) {
	edges = map[string][]string{}
	add := func(from, to string) {
		if _, ok := edges[from]; !ok {
			nodes = append(nodes, from)
		}
		edges[from] = append(edges[from], to)
	}
	for _, id := range sortedKeys(v.d.Resources) {
		v.Edges(id, add)
	}
	for _, k := range sortedKeys(v.d.SharedVariables) {
		if sv := v.d.SharedVariables[k]; !IsSealed(sv) {
			for _, ref := range Parse(sv.Value) {
				if to, _ := v.Resolve("", ref); to != "" {
					add("shared/"+k, to)
				}
			}
		}
	}
	return nodes, edges
}

// label is a node as people write it: "API.DATABASE_URL", "shared.KEY".
func (v *Resolver) Label(node string) string {
	id, key, _ := strings.Cut(node, "/")
	if id == "shared" {
		return "shared." + key
	}
	if r := v.d.Resources[id]; r != nil {
		return r.Name + "." + key
	}
	return node
}

// Cycle returns the first reference cycle as a readable path whose last
// element repeats the first, or nil.
func Cycle(d *domain.Document) []string {
	v := NewResolver(d)
	nodes, edges := v.graph()
	const (
		white = iota
		grey
		black
	)
	color := map[string]int{}
	var stack []string
	var found []string
	var visit func(n string) bool
	visit = func(n string) bool {
		color[n] = grey
		stack = append(stack, n)
		for _, m := range edges[n] {
			switch color[m] {
			case grey:
				i := slices.Index(stack, m)
				for _, s := range stack[i:] {
					found = append(found, v.Label(s))
				}
				found = append(found, v.Label(m))
				return true
			case white:
				if visit(m) {
					return true
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[n] = black
		return false
	}
	for _, n := range nodes {
		if color[n] == white && visit(n) {
			return found
		}
	}
	return nil
}

// CheckCycles rejects variable edits (nil deletes) to resource resID
// of draft that would make references form a cycle.
func CheckCycles(draft *domain.Document, resID string, edits map[string]*string) error {
	if len(edits) == 0 {
		return nil
	}
	d := draft.Clone()
	r := d.Resources[resID]
	if r == nil {
		return nil
	}
	if r.Variables == nil {
		r.Variables = map[string]domain.Variable{}
	}
	for k, val := range edits {
		if val == nil {
			delete(r.Variables, k)
			continue
		}
		cur := r.Variables[k]
		cur.Value = *val
		r.Variables[k] = cur
	}
	if path := Cycle(d); path != nil {
		return fmt.Errorf("%w: variable references form a cycle: %s", domain.ErrInvalid, strings.Join(path, " → "))
	}
	return nil
}

// references is the ids of other resources that resource id references
// through its variables and exports, sorted.
func (v *Resolver) References(id string) []string {
	seen := map[string]bool{}
	v.Edges(id, func(_, to string) {
		if rid, _, _ := strings.Cut(to, "/"); rid != id && rid != "shared" {
			seen[rid] = true
		}
	})
	return sortedKeys(seen)
}

func ReferencesOf(d *domain.Document, id string) []string {
	return NewResolver(d).References(id)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- exports ----

type Export struct {
	Template    string
	Description string
}

// imageExports: shortcut: image-name table until templates declare exports (P1).
var imageExports = map[string]map[string]Export{
	"postgres": {"DATABASE_URL": {"postgresql://${{ POSTGRES_USER }}:${{ POSTGRES_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:5432/${{ POSTGRES_DB }}", "Connection URL of this Postgres database on the private network"}},
	"mysql":    {"DATABASE_URL": {"mysql://${{ MYSQL_USER }}:${{ MYSQL_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:3306/${{ MYSQL_DATABASE }}", "Connection URL of this MySQL database on the private network"}},
	"redis":    {"REDIS_URL": {"redis://default:${{ REDIS_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:6379", "Connection URL of this Redis on the private network"}},
	"mongo":    {"MONGO_URL": {"mongodb://${{ MONGO_INITDB_ROOT_USERNAME }}:${{ MONGO_INITDB_ROOT_PASSWORD }}@${{ KILD_PRIVATE_DOMAIN }}:27017", "Connection URL of this MongoDB on the private network"}},
}

func init() {
	imageExports["mariadb"] = imageExports["mysql"]
	imageExports["valkey"] = imageExports["redis"]
}

// imageName is an image reference's repository name without registry, path or tag ("ghcr.io/a/postgres:16" → "postgres").
func imageName(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, "/"); i >= 0 {
		image = image[i+1:]
	}
	image, _, _ = strings.Cut(image, ":")
	return strings.ToLower(image)
}

// Exports is what the resource exports by its image; a user variable of the same name wins.
func Exports(r *domain.Resource) map[string]Export {
	sp := specOf(r)
	if sp.Source == nil || sp.Source.Image == "" {
		return nil
	}
	out := map[string]Export{}
	for k, e := range imageExports[imageName(sp.Source.Image)] {
		if _, user := r.Variables[k]; !user {
			out[k] = e
		}
	}
	return out
}

// ---- platform-provided variables (D25, docs/11-platform-core.md) ----

// PlatformVar is one variable Kild provides.
type PlatformVar struct {
	Name        string
	Alias       string // RAILWAY_ name, or ""
	Description string
	Value       string
	RunOnly     bool // set on deployments only, not at build time
	// Secret values are redacted like sealed ones: in logs, views and the deployment (a queue's tokens).
	Secret bool
	// Kind, when set, is the only kind of resource that has the value: on others the name is free.
	Kind domain.ResourceKind
}

// PlatformDefs is the platform set in display order (values filled by PlatformVars).
var PlatformDefs = []PlatformVar{
	{Name: "KILD", Description: "Always 1. Lets code detect that it runs on Kild"},
	{Name: "KILD_PROJECT_NAME", Alias: "RAILWAY_PROJECT_NAME", Description: "Name of the project the service belongs to"},
	{Name: "KILD_PROJECT_ID", Alias: "RAILWAY_PROJECT_ID", Description: "ID of the project the service belongs to"},
	{Name: "KILD_ENVIRONMENT_NAME", Alias: "RAILWAY_ENVIRONMENT_NAME", Description: "Name of the environment of this service instance"},
	{Name: "KILD_ENVIRONMENT_ID", Alias: "RAILWAY_ENVIRONMENT_ID", Description: "ID of the environment of this service instance"},
	{Name: "KILD_SERVICE_NAME", Alias: "RAILWAY_SERVICE_NAME", Description: "Name of the service"},
	{Name: "KILD_SERVICE_ID", Alias: "RAILWAY_SERVICE_ID", Description: "ID of the service"},
	{Name: "KILD_ARCHITECTURE", Description: "CPU architecture the service runs on: amd64, arm64 or riscv64"},
	{Name: "KILD_VERSION", Description: "The Kild version running the instance"},
	{Name: "KILD_PRIVATE_DOMAIN", Description: "The private DNS name, <service>.internal. Inside a replica, once some of them belong to a node: that replica's own name"},
	{Name: "KILD_GENERIC_INTERNAL_ADDRESS", Alias: "RAILWAY_PRIVATE_DOMAIN", Description: "The private DNS name of the service as a whole, the same in every replica"},
	{Name: "KILD_PEERS_ADDRESS", Description: "A private DNS name that answers with the address of every replica that is ready, for programs that find each other"},
	{Name: "KILD_PUBLIC_DOMAIN", Alias: "RAILWAY_PUBLIC_DOMAIN", Description: "The service's primary public domain, automatic or custom"},
	{Name: "KILD_TCP_PROXY_DOMAIN", Alias: "RAILWAY_TCP_PROXY_DOMAIN", Description: "Public host of the service's TCP proxy"},
	{Name: "KILD_TCP_PROXY_PORT", Alias: "RAILWAY_TCP_PROXY_PORT", Description: "Public port of the service's TCP proxy"},
	{Name: "KILD_TCP_APPLICATION_PORT", Alias: "RAILWAY_TCP_APPLICATION_PORT", Description: "The internal port the TCP proxy forwards to"},
	{Name: "KILD_UDP_PROXY_DOMAIN", Description: "Public host of the service's first UDP port"},
	{Name: "KILD_UDP_PROXY_PORT", Description: "Public port of the service's first UDP port"},
	{Name: "KILD_UDP_APPLICATION_PORT", Description: "The internal port the UDP port forwards to"},
	{Name: "PORT", Description: "The service's HTTP port (yours wins if you set PORT)"},
	{Name: "KILD_GIT_COMMIT_SHA", Alias: "RAILWAY_GIT_COMMIT_SHA", Description: "The deployed commit"},
	{Name: "KILD_GIT_COMMIT_MESSAGE", Alias: "RAILWAY_GIT_COMMIT_MESSAGE", Description: "Message of the deployed commit"},
	{Name: "KILD_GIT_AUTHOR", Alias: "RAILWAY_GIT_AUTHOR", Description: "Author of the deployed commit"},
	{Name: "KILD_GIT_BRANCH", Alias: "RAILWAY_GIT_BRANCH", Description: "The deployed branch"},
	{Name: "KILD_GIT_REPO_OWNER", Alias: "RAILWAY_GIT_REPO_OWNER", Description: "Owner of the repository"},
	{Name: "KILD_GIT_REPO_NAME", Alias: "RAILWAY_GIT_REPO_NAME", Description: "Name of the repository"},
	{Name: "KILD_GIT_PR_NUMBER", Description: "The pull request, in PR environments"},
	{Name: "KILD_DEPLOYMENT_ID", Alias: "RAILWAY_DEPLOYMENT_ID", Description: "The deployment", RunOnly: true},
	{Name: "KILD_REPLICA_ID", Alias: "RAILWAY_REPLICA_ID", Description: "This replica's id", RunOnly: true},
	{Name: "KILD_REPLICA_INDEX", Description: "This replica's number, starting at 1", RunOnly: true},
	{Name: "KILD_REPLICA_REGION", Alias: "RAILWAY_REPLICA_REGION", Description: "The region of the node it runs on, once the node has one", RunOnly: true},
	{Name: "KILD_NODE", Description: "The name of the node it runs on, server for the server's own machine", RunOnly: true},
	{Name: "KILD_VOLUME_NAME", Alias: "RAILWAY_VOLUME_NAME", Description: "The first attached volume's name", RunOnly: true},
	{Name: "KILD_VOLUME_MOUNT_PATH", Alias: "RAILWAY_VOLUME_MOUNT_PATH", Description: "Where the first attached volume is mounted", RunOnly: true},
	{Name: "KILD_VOLUMES", Description: "Every attached volume, as JSON: [{\"name\",\"mountPath\"}]", RunOnly: true},
	// A queue's own values (D207): what a service connected to it references.
	{Name: "QUEUE_URL", Description: "The queue's data API address: POST /messages, /pull, /ack"},
	{Name: "QUEUE_TOKEN", Description: "A token that may publish to and consume from the queue", Secret: true},
	{Name: "QUEUE_PUBLISH_TOKEN", Description: "A token that may only publish to the queue", Secret: true},
	// A key-value store's own values (D207, D271).
	{Name: "KV_URL", Description: "The key-value store's data API address: GET and PUT /keys/{key}"},
	{Name: "KV_TOKEN", Description: "A token that may read and write the store's keys", Secret: true},
	{Name: "KV_READ_TOKEN", Description: "A token that may only read the store's keys", Secret: true},
	// Connection strings (P3c, D320): set while the store's or queue's is on.
	{Name: "REDIS_URL", Kind: domain.KindKV, Description: "The store's connection string for Redis clients, on the private network", Secret: true},
	{Name: "REDIS_HOST", Kind: domain.KindKV, Description: "The store's private host for Redis clients"},
	{Name: "REDIS_PORT", Kind: domain.KindKV, Description: "The store's port for Redis clients"},
	{Name: "REDIS_PASSWORD", Kind: domain.KindKV, Description: "The key Redis clients sign in with, as the user default", Secret: true},
	{Name: "REDIS_PUBLIC_URL", Kind: domain.KindKV, Description: "The connection string from outside, over TLS (while Reachable from outside is on)", Secret: true},
	{Name: "SQS_QUEUE_URL", Kind: domain.KindQueue, Description: "The queue's URL for SQS clients, on the private network"},
	{Name: "AWS_ENDPOINT_URL_SQS", Kind: domain.KindQueue, Description: "The endpoint AWS SDKs send SQS requests to"},
	{Name: "AWS_REGION", Kind: domain.KindQueue, Description: "A region, which AWS SDKs insist on; Kild accepts any"},
	{Name: "AWS_ACCESS_KEY_ID", Kind: domain.KindQueue, Description: "The access key AWS SDKs sign SQS requests with"},
	{Name: "AWS_SECRET_ACCESS_KEY", Kind: domain.KindQueue, Description: "The access key's secret", Secret: true},
	{Name: "SQS_ACCESS_KEY_ID", Kind: domain.KindQueue, Description: "AWS_ACCESS_KEY_ID under another name, for a service that also uses a bucket"},
	{Name: "SQS_SECRET_ACCESS_KEY", Kind: domain.KindQueue, Description: "AWS_SECRET_ACCESS_KEY under another name, for a service that also uses a bucket", Secret: true},
	{Name: "SQS_PUBLIC_QUEUE_URL", Kind: domain.KindQueue, Description: "The queue's URL from outside (while Reachable from outside is on)"},
}

// Platform is what the platform values of one resource are computed from.
// Fields left empty leave their variables out.
type Platform struct {
	Project    *domain.Project
	Env        *domain.Environment
	ResourceID string
	Resource   *domain.Resource
	Host       string // effective hostname
	Version    string
	Arch       string
	// DefaultPort is the HTTP port of a service that sets none (deploy.service.default_port; 0: 8080).
	DefaultPort int
	// TCPHost is ui.forms.domains.tcp_host: the host of TCP/UDP addresses ("" automatic, TCPHost).
	TCPHost string
	// PublicHost is the host of server.public_url when it names this server to other machines ("" otherwise, config.PublicHost).
	PublicHost string
	// Via is where people reach the ports a server carries for services that run
	// elsewhere, by its id (config.domains, via; D436). "": not known.
	Via func(server string) string
	// Node is the node it runs on, or a mark for it.
	Node string
	// Known once a deployment exists:
	DeploymentID string
	Git          Git
	Volumes      []Volume
}

// Git is the deployed commit.
type Git struct {
	CommitSHA, CommitMessage, Author, Branch, RepoOwner, RepoName, PRNumber string
}

// Volume is one attached volume.
type Volume struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
}

// PlatformVars is the platform set of a resource with values, in display order. Empty values are left out.
func PlatformVars(p Platform) []PlatformVar {
	sp := specOf(p.Resource)
	if p.Arch == "" {
		// shortcut: single node, so workloads run on the server's architecture; take it from the placement node once multi-node lands.
		p.Arch = runtime.GOARCH
	}
	values := map[string]string{
		"KILD": "1", "KILD_SERVICE_NAME": p.Resource.Name, "KILD_SERVICE_ID": p.ResourceID,
		"KILD_ARCHITECTURE": p.Arch, "KILD_VERSION": p.Version, "KILD_PUBLIC_DOMAIN": PublicDomain(p.Resource),
		"KILD_DEPLOYMENT_ID":  p.DeploymentID,
		"KILD_NODE":           p.Node,
		"KILD_GIT_COMMIT_SHA": p.Git.CommitSHA, "KILD_GIT_COMMIT_MESSAGE": p.Git.CommitMessage, "KILD_GIT_AUTHOR": p.Git.Author,
		"KILD_GIT_BRANCH": p.Git.Branch, "KILD_GIT_REPO_OWNER": p.Git.RepoOwner, "KILD_GIT_REPO_NAME": p.Git.RepoName,
		"KILD_GIT_PR_NUMBER": p.Git.PRNumber,
	}
	if p.Project != nil {
		values["KILD_PROJECT_NAME"], values["KILD_PROJECT_ID"] = p.Project.Name, p.Project.ID
	}
	if p.Env != nil {
		values["KILD_ENVIRONMENT_NAME"], values["KILD_ENVIRONMENT_ID"] = p.Env.Name, p.Env.ID
	}
	if p.Host != "" && !isolateFunction(p.Resource) { // an isolate function has no network attachment, so no private name (yet)
		values["KILD_PRIVATE_DOMAIN"] = p.Host + ".internal"
		values["KILD_GENERIC_INTERNAL_ADDRESS"] = values["KILD_PRIVATE_DOMAIN"]
		values["KILD_PEERS_ADDRESS"] = "all." + p.Host + ".internal"
	}
	if port := HTTPPort(p.Resource, p.DefaultPort); port > 0 {
		values["PORT"] = strconv.Itoa(port)
	}
	for _, d := range sp.Config.Domains {
		k := "KILD_" + strings.ToUpper(d.Kind)
		if _, have := values[k+"_PROXY_DOMAIN"]; !have && (d.Kind == "tcp" || d.Kind == "udp") { // the first one's, also while nobody knows its address
			values[k+"_PROXY_DOMAIN"], values[k+"_APPLICATION_PORT"] = BracketHost(PortHost(d.Host, d.Via, p.Via, p.TCPHost, p.PublicHost)), itoa(d.Port)
			values[k+"_PROXY_PORT"] = itoa(d.PublicPort)
		}
	}
	if len(p.Volumes) > 0 {
		values["KILD_VOLUME_NAME"], values["KILD_VOLUME_MOUNT_PATH"] = p.Volumes[0].Name, p.Volumes[0].MountPath
		b, _ := json.Marshal(p.Volumes)
		values["KILD_VOLUMES"] = string(b)
	}
	if f, ok := kindValues.Load(p.Resource.Kind); ok {
		for k, v := range f.(func(Platform) map[string]string)(p) {
			values[k] = v
		}
	}
	out := make([]PlatformVar, 0, len(PlatformDefs))
	for _, d := range PlatformDefs {
		if d.Value = values[d.Name]; d.Value != "" {
			out = append(out, d)
		}
	}
	return out
}

var kindValues sync.Map // domain.ResourceKind → func(Platform) map[string]string

// SetKindValues adds platform values to every resource of kind k, computed by
// f (a queue's QUEUE_URL and tokens, a key-value store's KV_URL and tokens,
// set by their features at startup).
// Only names listed in PlatformDefs are kept.
func SetKindValues(k domain.ResourceKind, f func(Platform) map[string]string) { kindValues.Store(k, f) }

// kindOnly reports whether a platform value belongs to one kind of resource
// and may be off (a store's connection string).
func kindOnly(name string) bool {
	return slices.ContainsFunc(PlatformDefs, func(d PlatformVar) bool { return d.Name == name && d.Kind != "" })
}

// platformSecret reports whether a platform value is redacted like a sealed one.
func platformSecret(name string) bool {
	for _, d := range PlatformDefs {
		if d.Name == name {
			return d.Secret
		}
	}
	return false
}

// TCPHost is the host people connect to for a TCP/UDP port stored with
// host: override (ui.forms.domains.tcp_host) when set; for a *.localhost
// name, which only browsers resolve (RFC 6761 lets resolvers answer
// loopback, but Windows, Java and most clients don't, D78), public (the host
// of server.public_url, when it names this server to other machines), else
// localhost; else host. web/src/forms/widgets/Domains.tsx tcpHost is the
// same rule, with the dashboard's own host for public.
func TCPHost(host, override, public string) string {
	if o := strings.TrimSpace(override); o != "" {
		return o
	}
	if h := strings.ToLower(strings.TrimSuffix(host, ".")); h == "localhost" || strings.HasSuffix(h, ".localhost") {
		if public = strings.TrimSpace(public); public != "" {
			return public
		}
		return "localhost"
	}
	return host
}

// PortHost is the host people connect to for a public port: TCPHost, or with via
// the address of the server that carries it, which carrier knows.
func PortHost(host, via string, carrier func(server string) string, override, public string) string {
	switch {
	case via == "":
		return TCPHost(host, override, public)
	case carrier == nil:
		return ""
	}
	return carrier(via)
}

// BracketHost puts an IPv6 literal in brackets ([2001:db8::1]), as a URL
// host, so "${host}:${port}" is a valid address; names and IPv4 stay as they are.
func BracketHost(h string) string {
	if strings.Contains(h, ":") && !strings.HasPrefix(h, "[") {
		return "[" + h + "]"
	}
	return h
}

func itoa(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// PublicDomain is a resource's primary public host: its first generated or
// custom domain, else the host of its URL; "" when it has none.
func PublicDomain(r *domain.Resource) string {
	sp := specOf(r)
	for _, d := range sp.Config.Domains {
		if d.Kind != "tcp" && d.Kind != "udp" && d.Host != "" {
			return d.Host
		}
	}
	if u := sp.URL; u != "" {
		if !strings.Contains(u, "://") {
			u = "https://" + u
		}
		if pu, err := url.Parse(u); err == nil {
			return pu.Hostname()
		}
	}
	return ""
}

// HTTPPort is the port a resource serves HTTP on: a user PORT variable that is
// a plain number, else the first HTTP domain's port, else def (8080 when 0)
// for services; 0 for other kinds, which serve no HTTP by default.
func HTTPPort(r *domain.Resource, def int) int {
	if v, ok := r.Variables["PORT"]; ok && !IsSealed(v) {
		if n, err := strconv.Atoi(strings.TrimSpace(v.Value)); err == nil && n > 0 && n < 65536 {
			return n
		}
	}
	for _, d := range specOf(r).Config.Domains {
		if d.Kind != "tcp" && d.Kind != "udp" && d.Port > 0 {
			return d.Port
		}
	}
	if r.Kind == domain.KindService {
		if def <= 0 {
			def = 8080 // Railway's convention: apps read PORT
		}
		return def
	}
	if r.Kind == domain.KindVM {
		return 80 // nobody gives a system a PORT: its web server listens where web servers do. A domain can name another port
	}
	return 0
}

// ---- the parts of Resource.Spec this package reads ----

type spec struct {
	Source *struct {
		Image  string `json:"image,omitempty"`
		Repo   string `json:"repo,omitempty"`
		Branch string `json:"branch,omitempty"`
	} `json:"source,omitempty"`
	URL      string `json:"url,omitempty"`
	Function *struct {
		Tier string `json:"tier"`
	} `json:"function,omitempty"`
	Config struct {
		Domains []struct {
			Kind       string `json:"kind"`
			Host       string `json:"host"`
			Via        string `json:"via"`
			Port       int    `json:"port"`
			PublicPort int    `json:"publicPort"`
		} `json:"domains"`
	} `json:"config"`
}

// isolateFunction reports whether r is a function that runs in its runner's
// runtime (f/deno, f/workerd), not in a container (core/functions TierIsolate).
func isolateFunction(r *domain.Resource) bool {
	f := specOf(r).Function
	return r != nil && r.Kind == domain.KindFunction && f != nil && f.Tier == "isolate"
}

func specOf(r *domain.Resource) spec {
	var s spec
	if r != nil && len(r.Spec) > 0 {
		_ = json.Unmarshal(r.Spec, &s) // a malformed spec reads as empty, as everywhere else
	}
	return s
}

// ---- template functions ----

type CatalogParam struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Optional    bool   `json:"optional,omitempty"`
	Default     string `json:"default,omitempty"`
}

type CatalogFunction struct {
	Name        string         `json:"name"`
	Signature   string         `json:"signature" doc:"How to write it, e.g. secret(length, alphabet)."`
	Description string         `json:"description"`
	Params      []CatalogParam `json:"params"`
}

var Functions = []CatalogFunction{
	{Name: "secret", Signature: "secret(length, alphabet)", Description: "Random string, generated once when deployed and stored",
		Params: []CatalogParam{
			{Name: "length", Description: "Number of characters", Optional: true, Default: "32"},
			{Name: "alphabet", Description: "Characters to pick from", Optional: true, Default: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"},
		}},
	{Name: "randomInt", Signature: "randomInt(min, max)", Description: "Random integer between min and max inclusive, generated once",
		Params: []CatalogParam{
			{Name: "min", Description: "Smallest value"},
			{Name: "max", Description: "Largest value"},
		}},
}
