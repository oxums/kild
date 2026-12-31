package api

// Dynamic template inputs and template domains (docs/templates.md "Inputs",
// "Sources and security", "Domains"; D-row in docs/01-decisions.md).
//
//   - Inputs with a source get their options from a JSON document the server
//     fetches (core/templates/source.go): POST /v1/templates/options. Bundled
//     templates may fetch any public https host; imported ones only the hosts
//     in templates.sources.allowed_hosts (OWASP SSRF Prevention Cheat Sheet:
//     allow-list, resolved-address check, no redirects to private addresses).
//   - x-kild.domains become the service's public domains when it is staged,
//     through the same config.domains + preparePorts path the Domains
//     settings use: generated <name>-<random>.<ui.forms.domains.base> hosts,
//     TCP/UDP proxies with a public port from the pool.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/templates"
	"github.com/lu2000luk/kild/core/vars"
)

var (
	setSourcesAllowedHosts = config.NewString("templates.sources.allowed_hosts", "",
		config.Desc("Hosts imported templates may fetch", "Hosts (comma-separated, *.example.com for subdomains) whose JSON an imported or pasted template may fetch for its input options. Bundled templates may use any public https host. Empty: imported templates use their fallback options."),
		config.In(config.ScopeInstance), config.IsAdvanced())
	setSourcesAllowPrivate = config.NewBool("templates.sources.allow_private", false,
		config.Desc("Let template sources reach private addresses", "Fetch template input options from loopback, private and link-local addresses too. Off protects this server's network and cloud metadata endpoints from templates (SSRF). Turn on only for tests and labs."),
		config.In(config.ScopeInstance), config.IsAdvanced(), config.IsDangerous())
	setSourcesAllowHTTP = config.NewBool("templates.sources.allow_http", false,
		config.Desc("Let template sources use plain http", "Fetch template input options over unencrypted http too. Off: https only."),
		config.In(config.ScopeInstance), config.IsAdvanced(), config.IsDangerous())
	setSourcesTimeout = config.NewDuration("templates.sources.timeout", 5*time.Second,
		config.Desc("Template source timeout", "How long fetching a template input's options may take before its fallback options are shown."),
		config.UnitOf("ms"), config.Range(500, 60_000), config.In(config.ScopeInstance), config.IsAdvanced())
	setSourcesMaxBytes = config.NewInt("templates.sources.max_bytes", 4<<20,
		config.Desc("Template source size cap", "Largest JSON document a template input's options are read from."),
		config.UnitOf("bytes"), config.Range(1024, 64<<20), config.In(config.ScopeInstance), config.IsAdvanced())
	setSourcesTTL = config.NewDuration("templates.sources.cache_ttl", 30*time.Minute,
		config.Desc("Template source cache", "How long fetched input options (versions…) are reused before they are fetched again."),
		config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), config.In(config.ScopeInstance), config.IsAdvanced())
	setSourcesErrorTTL = config.NewDuration("templates.sources.error_ttl", time.Minute,
		config.Desc("Template source retry delay", "After a failed fetch, how long its fallback options are shown before it is tried again."),
		config.UnitOf("ms"), config.Range(0, 3_600_000), config.In(config.ScopeInstance), config.IsAdvanced())
	setSourcesMaxOptions = config.NewInt("templates.sources.max_options", 200,
		config.Desc("Most fetched options", "Cap on the options one input offers from its source, whatever its template's limit."),
		config.Range(1, 5000), config.In(config.ScopeInstance), config.IsAdvanced())
	setSourcesUserAgent = config.NewString("templates.sources.user_agent", "",
		config.Desc("Template source User-Agent", "User-Agent sent when fetching input options. Empty: Kild/<version> (+https://github.com/oxums/kild). Some APIs (PaperMC) refuse generic agents."),
		config.In(config.ScopeInstance), config.IsAdvanced())
)

// sourceFetcher caches every template source of this server.
var sourceFetcher = &templates.Fetcher{}

// sourcePolicy is what fetching a template's sources may do; trusted for bundled templates.
func (s *Server) sourcePolicy(trusted bool) templates.FetchPolicy {
	c := config.Instance
	ua := strings.TrimSpace(setSourcesUserAgent.Get(s.cfg, c))
	if ua == "" {
		ua = "Kild/" + firstNonEmpty(s.version, "dev") + " (+https://github.com/oxums/kild)"
	}
	var hosts []string
	for _, h := range strings.Split(setSourcesAllowedHosts.Get(s.cfg, c), ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}
	return templates.FetchPolicy{Trusted: trusted, AllowedHosts: hosts, AllowPrivate: setSourcesAllowPrivate.Get(s.cfg, c), AllowHTTP: setSourcesAllowHTTP.Get(s.cfg, c),
		Timeout: setSourcesTimeout.Get(s.cfg, c), MaxBytes: int64(setSourcesMaxBytes.Get(s.cfg, c)), TTL: setSourcesTTL.Get(s.cfg, c),
		ErrorTTL: setSourcesErrorTTL.Get(s.cfg, c), MaxOptions: setSourcesMaxOptions.Get(s.cfg, c), UserAgent: ua}
}

// optionsFunc is RenderInput.Options: an input's options from its setting,
// else from its source (fetched, cached, or its fallback).
func (s *Server) optionsFunc(ctx context.Context, chain config.Chain, trusted bool) func(templates.Input, map[string]string) []string {
	pol := s.sourcePolicy(trusted)
	return func(in templates.Input, values map[string]string) []string {
		if o := s.inputOptions(in, chain); len(o) > 0 {
			return o
		}
		o, _ := sourceFetcher.OptionsFor(ctx, in, values, pol)
		return o.Options
	}
}

// TemplateOptionsInput asks for one input's options.
type TemplateOptionsInput struct {
	TemplateID string            `json:"templateId,omitempty" doc:"A bundled template's id. Give this or source."`
	Source     string            `json:"source,omitempty" maxLength:"1048576" doc:"A template or Compose file (YAML)."`
	Format     string            `json:"format,omitempty" enum:"auto,compose,coolify,dokploy," doc:"As in deploy."`
	Dokploy    string            `json:"dokployConfig,omitempty" maxLength:"1048576"`
	Input      string            `json:"input" doc:"The input's name."`
	Values     map[string]string `json:"values,omitempty" doc:"The values chosen so far: a source's URL and when use them."`
}

func (s *Server) registerTemplateOptions() {
	huma.Register(s.api, huma.Operation{OperationID: "template-input-options", Method: http.MethodPost, Path: "/v1/templates/options", Tags: []string{"Templates"},
		Summary: "Options of a template input",
		Description: "The options of an input whose template fetches them (x-kild.inputs[].source), for the values chosen so far: fetched by the server and cached for templates.sources.cache_ttl. " +
			"When the source can't be used (offline, not allowed for an imported template, a bad answer) the template's fallback options come back with fallback true and the reason. An input without a source returns its own options."},
		func(ctx context.Context, in *struct{ Body TemplateOptionsInput }) (*struct{ Body templates.Options }, error) {
			if _, err := me(ctx); err != nil {
				return nil, s.fail(err)
			}
			chain := config.Chain{{Scope: config.ScopeInstance}}
			dti := &DeployTemplateInput{TemplateID: in.Body.TemplateID, Source: in.Body.Source, Format: in.Body.Format, Dokploy: in.Body.Dokploy}
			t, err := s.loadTemplate(dti, chain)
			if err != nil {
				return nil, s.fail(err)
			}
			var input *templates.Input
			for i := range t.Inputs {
				if t.Inputs[i].Name == in.Body.Input {
					input = &t.Inputs[i]
				}
			}
			if input == nil {
				return nil, s.fail(fmt.Errorf("input %q: %w (the template's inputs are listed by GET /v1/templates/{id})", in.Body.Input, store.ErrNotFound))
			}
			opts, fetched := sourceFetcher.OptionsFor(ctx, *input, t.Resolve(in.Body.Values, nil), s.sourcePolicy(dti.TemplateID != ""))
			if !fetched {
				opts = templates.Options{Options: input.Options, Labels: input.Labels}
				if o := s.inputOptions(*input, chain); len(o) > 0 {
					opts.Options = o
				}
			}
			if opts.Options == nil {
				opts.Options = []string{}
			}
			return &struct{ Body templates.Options }{opts}, nil
		})
}

// planDomains fills the plan's domains: a generated host per HTTP domain
// (<name>-<random>.<ui.forms.domains.base>, as the Domains settings make
// them), the proxy host of TCP/UDP ones, pending with the setting to set
// when there is no generated-domain base, and refuses more than the
// ui.forms.domains limits allow.
func (s *Server) planDomains(p *templates.Plan, chain config.Chain) error {
	base := strings.Trim(strings.TrimSpace(config.UIDomainsBase.Get(s.cfg, chain)), ".")
	portBase := base // TCP and UDP ports are the router's: an exposure carries websites only
	// The default publisher's base (D126; net.publish.via), else the router's.
	if pub, err := s.deployPublish(context.Background(), chain, ""); err == nil && pub.Base != "" {
		base = pub.Base
	}
	suffix := config.UIDomainsSuffix.Get(s.cfg, chain)
	maxWeb, maxPorts := config.UIDomainsMax.Get(s.cfg, chain), config.UIDomainsMaxTCP.Get(s.cfg, chain)
	maxGen := config.UIDomainsMaxGen.Get(s.cfg, chain)
	tcpHost := strings.TrimSpace(config.UIDomainsTCPHost.Get(s.cfg, chain))
	whys := map[string]string{} // host → websitesOnly: one lookup each
	for i := range p.Resources {
		r := &p.Resources[i]
		web, ports := 0, 0
		for _, d := range r.Domains {
			if d.Kind == "http" {
				web++
			} else {
				ports++
			}
		}
		if web > maxWeb {
			return problem(http.StatusUnprocessableEntity, "domain_limit", "Too many domains for "+r.Name,
				fmt.Sprintf("The template gives %s %d public domains; this project allows %d per service (ui.forms.domains.max). Raise it in Settings › Networking, or leave that service out.", r.Name, web, maxWeb))
		}
		if web > maxGen { // every http domain of a template becomes a generated one
			return problem(http.StatusUnprocessableEntity, "domain_limit", "Too many generated domains for "+r.Name,
				fmt.Sprintf("The template gives %s %d public domains, each a generated one; this project allows %d generated domains per service (ui.forms.domains.max_generated). Raise it in Settings › Networking (kild config set ui.forms.domains.max_generated %d), or leave that service out.", r.Name, web, maxGen, web))
		}
		if ports > maxPorts {
			return problem(http.StatusUnprocessableEntity, "domain_limit", "Too many TCP/UDP proxies for "+r.Name,
				fmt.Sprintf("The template gives %s %d public TCP/UDP ports; this project allows %d per service (ui.forms.domains.max_tcp). Raise it in Settings › Networking (kild config set ui.forms.domains.max_tcp %d), or leave that service out.", r.Name, ports, maxPorts, ports))
		}
		taken := map[string]bool{s.dashboardHost(): true}
		told := false
		for j := range r.Domains {
			d := &r.Domains[j]
			base := base
			if d.Kind != "http" {
				base = portBase
			}
			if d.Kind != "http" && (tcpHost != "" || base != "") { // an explicit TCP/UDP host needs no domain base
				d.Host = cmp.Or(tcpHost, d.Kind+"."+base) // as the Domains settings store it; shown and exported through vars.TCPHost (localhost for .localhost bases)
				if _, ok := whys[d.Host]; !ok {
					whys[d.Host] = s.websitesOnly(chain, d.Host)
				}
				if why := whys[d.Host]; why != "" && !told {
					told = true
					p.Notes = append(p.Notes, fmt.Sprintf("%s gets the address %s for its %s port, but %s. Once it is added, %s", r.Name, d.Host, strings.ToUpper(d.Kind), why, websitesOnlyFix(d.Kind)))
				}
				continue
			}
			if base == "" {
				then := "deploy " + r.Name + " again."
				if d.Kind == "http" {
					then = "press Generate domain in " + r.Name + "'s Settings › Networking."
				}
				d.Pending = "This server has no generated-domain base, so it can't get a public address yet. Set ui.forms.domains.base (Settings › Networking, or kild config set ui.forms.domains.base apps.example.com) to a domain whose wildcard DNS record points here, then " + then
				continue
			}
			for n := 0; n < 8 && (d.Host == "" || taken[d.Host]); n++ {
				d.Host = generatedHost(r.Name, base, suffix, fmt.Sprintf("%v/%d/%d", chain, j, n))
			}
			d.Host = uniqueHost(d.Host, taken) // each of a service's domains its own host, also with no random suffix
			taken[d.Host] = true
		}
	}
	return nil
}

// websitesOnly says why nobody can connect to a TCP or UDP port by host, "" when nothing speaks against it.
func (s *Server) websitesOnly(chain config.Chain, host string) string {
	if s.deploy == nil {
		return ""
	}
	host = vars.TCPHost(host, "", config.PublicHost(s.cfg))
	ctx, cancel := context.WithTimeout(context.Background(), setPortTestTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	proxied, asked, err := s.deploy.CheckPortName(ctx, host)
	if asked && err == nil && !proxied {
		return "" // a record of its own leads past a wildcard
	}
	pubs, _ := s.deploy.Publishers(ctx, chain)
	if p, ok := deploy.WildcardCover(pubs, host); ok && p.Kind != deploy.PublishRouter {
		return fmt.Sprintf("that name leads into %s (%s), which carries websites only", p.Name, p.Component)
	}
	if proxied {
		return "that name leads to Cloudflare's proxy, which carries websites only"
	}
	return ""
}

func websitesOnlyFix(kind string) string {
	name := "give ports a name of their own: a DNS record that is \"DNS only\" and has this server's IP address, then kild config set ui.forms.domains.tcp_host <name>"
	if kind == "udp" {
		return name
	}
	return "use \"Make an HTTP address\" in the port's menu (people connect with Kild TCP), or " + name
}

const hostAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// generatedHost is <name>-<suffix>.<base> within the 63-character label
// limit, like web/src/forms/widgets/Domains.tsx generateDomain. The suffix
// is derived from seed (the environment's config chain) and the name, so the
// preview shows the host that adding the template really creates.
func generatedHost(name, base string, suffix int, seed string) string {
	head := domain.Slugify(name)
	if head == "" {
		head = "app"
	}
	sum := sha256.Sum256([]byte(seed + "\x00" + name))
	tail := make([]byte, min(max(suffix, 0), len(sum)))
	for i := range tail {
		tail[i] = hostAlphabet[int(sum[i])%len(hostAlphabet)]
	}
	if len(tail) > 0 {
		head = strings.TrimRight(head[:min(len(head), 63-len(tail)-1)], "-") + "-" + string(tail)
	} else {
		head = strings.TrimRight(head[:min(len(head), 63)], "-")
	}
	return head + "." + base
}

// uniqueHost is host, or host with -2, -3… after its first label when taken
// has it (as web/src/forms/widgets/Domains.tsx uniqueHost).
func uniqueHost(host string, taken map[string]bool) string {
	label, rest, dotted := strings.Cut(host, ".")
	if dotted {
		rest = "." + rest
	}
	for n := 2; taken[host]; n++ {
		tail := "-" + strconv.Itoa(n)
		host = strings.TrimRight(label[:min(len(label), 63-len(tail))], "-") + tail + rest
	}
	return host
}

// domainConfig is a plan's domains as config.domains entries (what the
// Domains settings store); TCP/UDP get their public port from preparePorts.
// A web domain on another port than the service's PORT (the PORT variable,
// else the first web domain's port, as vars.HTTPPort) gets it as its
// targetPort (D73): MinIO's S3 API and console, each on its own domain.
func domainConfig(ds []templates.PlanDomain, port string) []any {
	svc, err := strconv.Atoi(strings.TrimSpace(port))
	for _, d := range ds {
		if err != nil && d.Kind == "http" && d.Port > 0 {
			svc, err = d.Port, nil
		}
	}
	out := make([]any, 0, len(ds))
	for _, d := range ds {
		kind := d.Kind
		if kind == "http" {
			kind = "generated"
		}
		m := map[string]any{"kind": kind, "host": d.Host, "port": float64(d.Port)} // numbers as JSON decodes them (cfgNum)
		if kind == "generated" && d.Port > 0 && d.Port != svc {
			m["targetPort"] = float64(d.Port)
		}
		if d.PublicPort > 0 && kind != "generated" { // x-kild.domains publicPort (D82): preparePorts checks it is free
			m["publicPort"] = float64(d.PublicPort)
		}
		out = append(out, m)
	}
	return out
}
